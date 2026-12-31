package llm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/espresso20/ionmux/internal/config"
)

// MaxStreamResponseBytes caps accumulated completion bytes per turn so a wedged
// or looping inference backend cannot exhaust daemon RAM.
const MaxStreamResponseBytes = 2 << 20 // 2 MiB

// ErrStreamIdleTimeout signals that a streaming response stopped sending bytes
// past the configured idle timeout.
var ErrStreamIdleTimeout = errors.New("stream idle timeout")

// ErrKind classifies provider errors so AIMD error-braking, circuit breakers,
// and failover routing only penalize backend infrastructure failures (never
// caller 4xx mistakes or intentional context cancellation).
type ErrKind string

const (
	ErrKindUnknown   ErrKind = "unknown"
	ErrKindClient    ErrKind = "client"
	ErrKindAuth      ErrKind = "auth"
	ErrKindRateLimit ErrKind = "rate_limit"
	ErrKindServer    ErrKind = "server"
	ErrKindTransport ErrKind = "transport"
	ErrKindTimeout   ErrKind = "timeout"
)

// ProviderError carries a structured classification for LLM backend failures.
type ProviderError struct {
	Provider   string
	Kind       ErrKind
	StatusCode int
	Message    string
	Cause      error
}

func (e *ProviderError) Error() string {
	if e == nil {
		return ""
	}
	prefix := strings.TrimSpace(e.Provider)
	if prefix == "" {
		prefix = "provider"
	}
	switch {
	case e.StatusCode > 0 && e.Message != "":
		return fmt.Sprintf("%s HTTP %d: %s", prefix, e.StatusCode, e.Message)
	case e.StatusCode > 0:
		return fmt.Sprintf("%s HTTP %d", prefix, e.StatusCode)
	case e.Message != "" && e.Cause != nil:
		return fmt.Sprintf("%s %s: %v", prefix, e.Message, e.Cause)
	case e.Message != "":
		return fmt.Sprintf("%s: %s", prefix, e.Message)
	case e.Cause != nil:
		return fmt.Sprintf("%s: %v", prefix, e.Cause)
	default:
		return prefix + " error"
	}
}

func (e *ProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// HTTPStatusKind maps an HTTP response status code to a ProviderError kind.
func HTTPStatusKind(code int) ErrKind {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return ErrKindAuth
	case code == http.StatusTooManyRequests:
		return ErrKindRateLimit
	case code >= 400 && code < 500:
		return ErrKindClient
	case code >= 500:
		return ErrKindServer
	default:
		return ErrKindUnknown
	}
}

// ClassifyError extracts the ErrKind of err, falling back to standard error
// inspection when err is not wrapped in *ProviderError.
func ClassifyError(err error) ErrKind {
	if err == nil {
		return ErrKindUnknown
	}
	var pe *ProviderError
	if errors.As(err, &pe) && pe.Kind != "" {
		return pe.Kind
	}
	if errors.Is(err, ErrStreamIdleTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return ErrKindTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) {
		if ne.Timeout() {
			return ErrKindTimeout
		}
		return ErrKindTransport
	}
	return ErrKindUnknown
}

// IsClientError reports whether err represents a caller/auth 4xx mistake that
// must never trip backend circuit breakers, AIMD error-brakes, or router penalties.
func IsClientError(err error) bool {
	if err == nil {
		return false
	}
	k := ClassifyError(err)
	return k == ErrKindClient || k == ErrKindAuth
}

// IsBackendFailure reports whether err indicates an unhealthy backend pool
// eligible for circuit-breaker counting and stateless failover retry.
func IsBackendFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	switch ClassifyError(err) {
	case ErrKindTransport, ErrKindTimeout, ErrKindServer:
		return true
	default:
		return false
	}
}

func classifyNetErr(ctx context.Context, err error) ErrKind {
	if errors.Is(err, ErrStreamIdleTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return ErrKindTimeout
	}
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrKindTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrKindTimeout
	}
	return ErrKindTransport
}

// sanitizeURLForError strips userinfo and query parameters so error messages
// never leak credentials embedded in a configured base URL.
func sanitizeURLForError(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// sanitizeNetErr scrubs userinfo and query parameters from *url.Error wrappers
// returned by http.Client.Do while preserving net.Error and context unwrapping.
func sanitizeNetErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue != nil {
		return &url.Error{
			Op:  ue.Op,
			URL: sanitizeURLForError(ue.URL),
			Err: ue.Err,
		}
	}
	return err
}

// appendBounded appends delta to dst up to MaxStreamResponseBytes without
// splitting a multi-byte UTF-8 rune. It returns the appended slice and true
// when the cap has been reached.
func appendBounded(dst *strings.Builder, delta string, maxBytes int) (written string, capped bool) {
	if delta == "" {
		return "", dst.Len() >= maxBytes
	}
	rem := maxBytes - dst.Len()
	if rem <= 0 {
		return "", true
	}
	if len(delta) <= rem {
		dst.WriteString(delta)
		return delta, false
	}
	end := rem
	for end > 0 && !utf8.RuneStart(delta[end]) {
		end--
	}
	if end == 0 && rem > 0 {
		// Edge case: remaining budget is smaller than one multi-byte rune.
		return "", true
	}
	chunk := delta[:end]
	dst.WriteString(chunk)
	return chunk, true
}

// ChatMessage is a provider-agnostic chat turn.
type ChatMessage struct {
	Role    string `json:"role"` // "user" or "assistant"
	Content string `json:"content"`
}

// StreamCallback receives incremental text chunks as tokens arrive.
type StreamCallback func(delta string) error

// Result is the completed output of a provider turn.
type Result struct {
	Content      string
	Model        string
	FinishReason string
	Truncated    bool
	Blocked      bool
	BlockReason  string
}

// ChatOptions tunes generation behavior per request.
type ChatOptions struct {
	Model       string
	Temperature *float64
	MaxTokens   int
}

// Provider streams completions from either a cloud or local LLM backend.
type Provider interface {
	Name() string
	Model() string
	Available(ctx context.Context) bool
	StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error)
}

// ConfigurableProvider optionally supports per-call temperature/max_tokens overrides.
type ConfigurableProvider interface {
	Provider
	StreamChatWithOptions(ctx context.Context, systemPrompt string, messages []ChatMessage, opts ChatOptions, onDelta StreamCallback) (Result, error)
}

// newHTTPClient returns a streaming-safe HTTP client for cloud APIs with bounded
// dial/TLS/header timeouts and redirects disabled so auth headers never leak.
func newHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	return buildHTTPClient(responseHeaderTimeout, http.ProxyFromEnvironment)
}

// newLocalHTTPClient returns a streaming-safe HTTP client for local/LAN engines
// with HTTP_PROXY disabled so environment proxies cannot intercept local traffic
// or bypass SafeDialControl SSRF checks.
func newLocalHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	return buildHTTPClient(responseHeaderTimeout, nil)
}

func buildHTTPClient(responseHeaderTimeout time.Duration, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	tr := &http.Transport{
		Proxy: proxy,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   config.SafeDialControl,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   0, // streaming bodies are bounded by request context
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// scanSSE parses an HTTP Server-Sent Events stream line by line with a 4 MiB max
// token buffer, dispatching each non-empty `data:` payload to onData. If onData
// returns stop=true or a non-nil error, scanning halts immediately.
func scanSSE(body io.Reader, onData func(data string) (stop bool, err error), onNonSSE func(line string) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			if onNonSSE != nil && line != "" {
				if err := onNonSSE(line); err != nil {
					return err
				}
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		stop, err := onData(payload)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	return scanner.Err()
}

// idleTimeoutReader closes the underlying stream if no bytes arrive within
// timeout, preventing a wedged local inference engine (which already flushed
// 200 text/event-stream headers) from hanging workers and governor slots forever.
type idleTimeoutReader struct {
	rc       io.ReadCloser
	timeout  time.Duration
	timer    *time.Timer
	timedOut atomic.Bool
	mu       sync.Mutex
	closed   bool
}

func newIdleTimeoutReader(rc io.ReadCloser, timeout time.Duration) *idleTimeoutReader {
	r := &idleTimeoutReader{rc: rc, timeout: timeout}
	if timeout > 0 {
		r.timer = time.AfterFunc(timeout, func() {
			r.mu.Lock()
			if r.closed {
				r.mu.Unlock()
				return
			}
			r.timedOut.Store(true)
			_ = r.rc.Close()
			r.mu.Unlock()
		})
	}
	return r
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 && r.timer != nil {
		r.mu.Lock()
		if !r.closed {
			r.timer.Reset(r.timeout)
		}
		r.mu.Unlock()
	}
	if err != nil && !errors.Is(err, io.EOF) && r.timedOut.Load() {
		return n, fmt.Errorf("%w after %s (no token received)", ErrStreamIdleTimeout, r.timeout)
	}
	return n, err
}

func (r *idleTimeoutReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
	}
	return r.rc.Close()
}
