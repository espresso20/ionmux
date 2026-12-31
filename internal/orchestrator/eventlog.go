package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/espresso20/ionmux/internal/config"
)

// EventRecord is a structured view of one line in ~/.ionmux/events.log so both
// the TUI and Swarm Monitor render live delegation streams cleanly.
type EventRecord struct {
	Timestamp string `json:"timestamp"`
	TimeShort string `json:"time_short"`
	Lane      string `json:"lane"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	TTFTMs    int64  `json:"ttft_ms"`
	TotalMs   int64  `json:"total_ms"`
	CacheHit  bool   `json:"cache_hit"`
	Error     string `json:"error,omitempty"`
	Raw       string `json:"raw"`
}

// EventLogPath returns ~/.ionmux/events.log (overridable via IONMUX_EVENT_LOG).
func EventLogPath() string {
	if p := strings.TrimSpace(os.Getenv("IONMUX_EVENT_LOG")); p != "" {
		return config.ExpandHome(p)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".ionmux", "events.log")
}

// High-precision, boundary-anchored secret redaction patterns so normal code
// identifiers (e.g. "task-orchestrator-v2", "disk-space-check") are NEVER
// corrupted while real credentials and PEM private keys are reliably redacted.
var (
	eventLogMu sync.Mutex

	// Multiline PEM private key blocks (also catches truncated blocks reaching EOF).
	pemPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)
	// HTTP auth headers, Bearer tokens (including base64 +/=), and API query params.
	secretHeaderQueryRe = regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|basic)\s+\S+|\bbearer\s+[A-Za-z0-9._\-+/=]{20,}|\bx-(?:goog-)?api-key\s*[:=]\s*[^\s"'&]+|[?&](?:api_?key|key|token)=[^&\s"']+)`)
	// Boundary-anchored provider API keys (case-sensitive prefixes so English words never match).
	secretProviderKeyRe = regexp.MustCompile(`(^|[^A-Za-z0-9_-])(sk-(?:proj-|ant-|live-|test-|svcacct-)?[A-Za-z0-9_-]{20,}|[rs]k_(?:live|test)_[A-Za-z0-9]{20,}|AIza[0-9A-Za-z_-]{35}|(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,}|gsk_[A-Za-z0-9]{20,}|hf_[A-Za-z0-9]{24,}|xox[baprs]-[A-Za-z0-9-]{10,})`)
	// JWTs (header.payload.signature).
	secretJWTRe = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	// Database / broker URIs containing embedded passwords.
	secretDBURIRe = regexp.MustCompile(`(?i)\b((?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|rediss|amqps?)://[^:\s/@]+:)([^@\s/]+)(@)`)

	evtFieldLaneRe  = regexp.MustCompile(`\blane=([^\s]+)`)
	evtFieldProvRe  = regexp.MustCompile(`\bprovider=([^\s]+)`)
	evtFieldModelRe = regexp.MustCompile(`\bmodel="((?:\\.|[^"\\])*)"`)
	evtFieldTTFTRe  = regexp.MustCompile(`\bttft=(\d+)ms`)
	evtFieldTotalRe = regexp.MustCompile(`\btotal=(\d+)ms`)
	evtFieldCacheRe = regexp.MustCompile(`\bcache_hit=(true|false)`)
	evtFieldErrRe   = regexp.MustCompile(`\berr="((?:\\.|[^"\\])*)"`)
)

// scrubSecretsWithCount redacts high-confidence credentials and PEM private key
// blocks without corrupting normal code identifiers, returning both the redacted
// text and the count of redacted matches.
func scrubSecretsWithCount(s string) (string, int) {
	if s == "" {
		return s, 0
	}
	count := 0
	out := pemPrivateKeyRe.ReplaceAllStringFunc(s, func(string) string {
		count++
		return "[REDACTED_PRIVATE_KEY]"
	})
	out = secretHeaderQueryRe.ReplaceAllStringFunc(out, func(string) string {
		count++
		return "[REDACTED]"
	})
	out = secretProviderKeyRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := secretProviderKeyRe.FindStringSubmatch(m)
		count++
		if len(sub) >= 2 {
			return sub[1] + "[REDACTED]"
		}
		return "[REDACTED]"
	})
	out = secretJWTRe.ReplaceAllStringFunc(out, func(string) string {
		count++
		return "[REDACTED_JWT]"
	})
	out = secretDBURIRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := secretDBURIRe.FindStringSubmatch(m)
		count++
		if len(sub) == 4 {
			return sub[1] + "[REDACTED]" + sub[3]
		}
		return "[REDACTED]"
	})
	return out, count
}

func scrubSecretText(s string) string {
	out, _ := scrubSecretsWithCount(strings.TrimSpace(s))
	return out
}

// scrubbedError preserves the underlying cause for errors.Is / errors.As
// classification (e.g. llm.ProviderError, net.Error) while returning only the
// secret-redacted message from Error().
type scrubbedError struct {
	msg   string
	cause error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.cause }

func scrubProviderError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	orig := err.Error()
	clean, n := scrubSecretsWithCount(orig)
	if n == 0 || clean == orig {
		return err
	}
	return &scrubbedError{msg: clean, cause: err}
}

func scrubLogError(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	s, _ = scrubSecretsWithCount(s)
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200]) + "..."
	}
	return s
}

func logEvent(lane, provider, model string, ttftMs, latencyMs int64, cacheHit bool, err error) {
	p := EventLogPath()
	if p == "" {
		return
	}
	eventLogMu.Lock()
	defer eventLogMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if info, serr := os.Stat(p); serr == nil && info.Size() > 5*1024*1024 {
		_ = os.Rename(p, p+".1")
	}
	f, ferr := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	errStr := "none"
	if err != nil {
		errStr = scrubLogError(err.Error())
	}
	fmt.Fprintf(f, "%s lane=%s provider=%s model=%q ttft=%dms total=%dms cache_hit=%v err=%q\n",
		time.Now().UTC().Format(time.RFC3339), lane, provider, model, ttftMs, latencyMs, cacheHit, errStr)
}

// ParseEventLine parses one events.log line into a structured EventRecord.
func ParseEventLine(line string) EventRecord {
	rec := EventRecord{Raw: line}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return rec
	}
	if fields := strings.SplitN(trimmed, " ", 2); len(fields) > 0 {
		rec.Timestamp = fields[0]
		if tIdx := strings.IndexByte(fields[0], 'T'); tIdx >= 0 && len(fields[0]) >= tIdx+9 {
			rec.TimeShort = fields[0][tIdx+1 : tIdx+9]
		}
	}
	if m := evtFieldLaneRe.FindStringSubmatch(trimmed); len(m) == 2 {
		rec.Lane = m[1]
	}
	if m := evtFieldProvRe.FindStringSubmatch(trimmed); len(m) == 2 {
		rec.Provider = m[1]
	}
	if m := evtFieldModelRe.FindStringSubmatch(trimmed); len(m) == 2 {
		if unq, err := strconv.Unquote(`"` + m[1] + `"`); err == nil {
			rec.Model = unq
		} else {
			rec.Model = m[1]
		}
	}
	if m := evtFieldTTFTRe.FindStringSubmatch(trimmed); len(m) == 2 {
		rec.TTFTMs, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := evtFieldTotalRe.FindStringSubmatch(trimmed); len(m) == 2 {
		rec.TotalMs, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := evtFieldCacheRe.FindStringSubmatch(trimmed); len(m) == 2 {
		rec.CacheHit = m[1] == "true"
	}
	if m := evtFieldErrRe.FindStringSubmatch(trimmed); len(m) == 2 {
		val := m[1]
		if unq, err := strconv.Unquote(`"` + m[1] + `"`); err == nil {
			val = unq
		}
		if val != "" && val != "none" {
			rec.Error = val
		}
	}
	return rec
}

// ReadRecentEventRecords returns up to the last limit parsed EventRecords from events.log.
func ReadRecentEventRecords(limit int) []EventRecord {
	lines := ReadRecentEvents(limit)
	out := make([]EventRecord, 0, len(lines))
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		out = append(out, ParseEventLine(ln))
	}
	return out
}

// ReadRecentEvents reads only the trailing 64 KiB of ~/.ionmux/events.log and
// returns up to the last limit lines, keeping dashboard polling O(1) in file size.
func ReadRecentEvents(limit int) []string {
	if limit <= 0 {
		limit = 30
	}
	p := EventLogPath()
	if p == "" {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	const tailWindow int64 = 64 * 1024
	var start int64
	if info.Size() > tailWindow {
		start = info.Size() - tailWindow
		_, _ = f.Seek(start, io.SeekStart)
	}
	b, err := io.ReadAll(io.LimitReader(f, tailWindow+1024))
	if err != nil || len(b) == 0 {
		return nil
	}
	if start > 0 {
		if nl := bytes.IndexByte(b, '\n'); nl >= 0 && nl+1 < len(b) {
			b = b[nl+1:]
		}
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}
