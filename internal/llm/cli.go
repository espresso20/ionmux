package llm

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	maxCLIStderrBytes     = 64 * 1024
	defaultCLIWallTimeout = 10 * time.Minute
	defaultCLIIdleTimeout = 180 * time.Second
)

var validCLIModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,127}$`)

// cliStrippedEnvKeys are stripped from CLI subprocess environments so official
// CLIs (agy, claude, codex, gemini) use the user's logged-in CLI subscription
// instead of accidentally billing paid API keys configured for ionmux's API mode.
var cliStrippedEnvKeys = map[string]bool{
	"GEMINI_API_KEY":               true,
	"GOOGLE_API_KEY":               true,
	"GOOGLE_GENERATIVE_AI_API_KEY": true,
	"ANTHROPIC_API_KEY":            true,
	"ANTHROPIC_AUTH_TOKEN":         true,
	"OPENAI_API_KEY":               true,
	"OPENAI_ORG_ID":                true,
	"OPENROUTER_API_KEY":           true,
	"LOCAL_API_KEY":                true,
	"MISTRAL_API_KEY":              true,
	"GROQ_API_KEY":                 true,
	"TOGETHER_API_KEY":             true,
	"FIREWORKS_API_KEY":            true,
	"DEEPSEEK_API_KEY":             true,
	"XAI_API_KEY":                  true,
	"COHERE_API_KEY":               true,
}

// SanitizedChildEnv returns os.Environ() with ionmux API key variables stripped
// so child subprocesses (CLI bridges, local inference servers) never inherit
// paid cloud credentials or ionmux's local auth token.
func SanitizedChildEnv(extra ...string) []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw)+len(extra))
	for _, kv := range raw {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			if cliStrippedEnvKeys[strings.ToUpper(kv[:idx])] {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// CLIProvider invokes an officially installed, user-authenticated AI CLI
// (agy, claude, codex, or gemini) in non-interactive print mode so standalone
// ionmux TUI/Web sessions can use existing subscriptions with $0 extra API keys
// and zero token scraping. Prompts are piped over stdin (never argv) to prevent
// flag injection, Windows .cmd metacharacter injection, ps exposure, and ARG_MAX crashes.
type CLIProvider struct {
	kind  string // "cli-agy" | "cli-claude" | "cli-codex" | "cli-gemini"
	bin   string // executable name or path (e.g. "agy", "claude", "codex", "gemini")
	model string // optional model flag passed to the CLI
}

func NewCLIProvider(kind, model string) *CLIProvider {
	k := strings.ToLower(strings.TrimSpace(kind))
	bin := "agy"
	switch k {
	case "cli-claude", "claude-cli":
		k = "cli-claude"
		bin = "claude"
	case "cli-codex", "codex-cli":
		k = "cli-codex"
		bin = "codex"
	case "cli-gemini", "gemini-cli":
		k = "cli-gemini"
		bin = "gemini"
	default:
		k = "cli-agy"
		bin = "agy"
	}
	return &CLIProvider{
		kind:  k,
		bin:   bin,
		model: strings.TrimSpace(model),
	}
}

func (c *CLIProvider) Name() string { return c.kind }

func (c *CLIProvider) Model() string {
	if c.model != "" {
		return c.bin + ":" + c.model
	}
	return c.bin + ":default"
}

func (c *CLIProvider) Available(_ context.Context) bool {
	_, err := exec.LookPath(c.bin)
	return err == nil
}

func (c *CLIProvider) StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error) {
	return c.StreamChatWithOptions(ctx, systemPrompt, messages, ChatOptions{}, onDelta)
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *CLIProvider) StreamChatWithOptions(ctx context.Context, systemPrompt string, messages []ChatMessage, opts ChatOptions, onDelta StreamCallback) (Result, error) {
	binPath, err := exec.LookPath(c.bin)
	if err != nil {
		return Result{Model: c.Model()}, fmt.Errorf("%s CLI not found in PATH", c.bin)
	}

	model := c.model
	if strings.TrimSpace(opts.Model) != "" {
		model = strings.TrimSpace(opts.Model)
	}
	effectiveModel := c.Model()
	if model != "" {
		effectiveModel = c.bin + ":" + model
	}
	if model != "" && !validCLIModelRe.MatchString(model) {
		return Result{Model: effectiveModel}, fmt.Errorf("invalid CLI model name: %q", model)
	}

	prompt := formatCLITranscript(systemPrompt, messages)
	args := c.buildArgs(model)

	runCtx := ctx
	var cancelWall context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancelWall = context.WithTimeout(ctx, defaultCLIWallTimeout)
		defer cancelWall()
	}

	cmd := exec.CommandContext(runCtx, binPath, args...)
	cmd.Env = SanitizedChildEnv()
	configureCLICmd(cmd)
	cmd.Stdin = strings.NewReader(prompt)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{Model: effectiveModel}, err
	}
	stderr := &limitedBuffer{max: maxCLIStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return Result{Model: effectiveModel}, fmt.Errorf("start %s: %w", c.bin, err)
	}

	idleTimeout := defaultCLIIdleTimeout
	if raw := strings.TrimSpace(os.Getenv("IONMUX_CLI_IDLE_TIMEOUT_SEC")); raw != "" {
		if sec, perr := strconv.Atoi(raw); perr == nil && sec >= 1 && sec <= 600 {
			idleTimeout = time.Duration(sec) * time.Second
		}
	}
	var idleTimedOut atomic.Bool
	var timerMu sync.Mutex
	timerClosed := false
	idleTimer := time.AfterFunc(idleTimeout, func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if timerClosed {
			return
		}
		idleTimedOut.Store(true)
		killCLICmd(cmd)
		_ = stdout.Close()
	})
	stopIdleTimer := func() {
		timerMu.Lock()
		if !timerClosed {
			timerClosed = true
			idleTimer.Stop()
		}
		timerMu.Unlock()
	}
	defer stopIdleTimer()

	var full strings.Builder
	var pending []byte // carries trailing incomplete UTF-8 rune bytes across reads
	reader := bufio.NewReader(stdout)
	buf := make([]byte, 1024)
	capped := false
	for {
		n, rerr := reader.Read(buf)
		if n > 0 {
			timerMu.Lock()
			if !timerClosed {
				idleTimer.Reset(idleTimeout)
			}
			timerMu.Unlock()

			combined := append(pending, buf[:n]...)
			validEnd := len(combined)
			// Hold back only a trailing incomplete UTF-8 rune (at most 3 bytes).
			for k := 1; k <= 3 && k <= len(combined); k++ {
				if utf8.RuneStart(combined[len(combined)-k]) {
					if !utf8.FullRune(combined[len(combined)-k:]) {
						validEnd = len(combined) - k
					}
					break
				}
			}
			chunk := string(combined[:validEnd])
			pending = append(pending[:0], combined[validEnd:]...)
			if chunk != "" {
				written, hitCap := appendBounded(&full, chunk, MaxStreamResponseBytes)
				if written != "" && onDelta != nil {
					if cbErr := onDelta(written); cbErr != nil {
						stopIdleTimer()
						killCLICmd(cmd)
						_ = cmd.Wait()
						return Result{Model: effectiveModel, Content: full.String()}, cbErr
					}
				}
				if hitCap {
					capped = true
					stopIdleTimer()
					killCLICmd(cmd)
					_ = cmd.Wait()
					return Result{
						Model:        effectiveModel,
						Content:      strings.TrimSpace(full.String()),
						FinishReason: "max_response_bytes",
						Truncated:    true,
					}, nil
				}
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				if len(pending) > 0 {
					written, hitCap := appendBounded(&full, string(pending), MaxStreamResponseBytes)
					if hitCap {
						capped = true
					}
					if written != "" && onDelta != nil {
						if cbErr := onDelta(written); cbErr != nil {
							stopIdleTimer()
							killCLICmd(cmd)
							_ = cmd.Wait()
							return Result{Model: effectiveModel, Content: full.String()}, cbErr
						}
					}
				}
				break
			}
			stopIdleTimer()
			killCLICmd(cmd)
			_ = cmd.Wait()
			if idleTimedOut.Load() {
				return Result{Model: effectiveModel, Content: full.String()}, &ProviderError{
					Provider: c.bin,
					Kind:     ErrKindTimeout,
					Message:  fmt.Sprintf("CLI idle timeout after %s", idleTimeout),
					Cause:    ErrStreamIdleTimeout,
				}
			}
			if runCtx.Err() != nil {
				return Result{Model: effectiveModel, Content: full.String()}, runCtx.Err()
			}
			return Result{Model: effectiveModel, Content: full.String()}, rerr
		}
	}

	stopIdleTimer()
	if err := cmd.Wait(); err != nil {
		if idleTimedOut.Load() {
			return Result{Model: effectiveModel, Content: strings.TrimSpace(full.String())}, &ProviderError{
				Provider: c.bin,
				Kind:     ErrKindTimeout,
				Message:  fmt.Sprintf("CLI idle timeout after %s", idleTimeout),
				Cause:    ErrStreamIdleTimeout,
			}
		}
		if runCtx.Err() != nil {
			return Result{Model: effectiveModel, Content: strings.TrimSpace(full.String())}, runCtx.Err()
		}
		errMsg := strings.TrimSpace(stderr.buf.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return Result{Model: effectiveModel, Content: strings.TrimSpace(full.String())}, &ProviderError{
			Provider: c.bin,
			Kind:     ErrKindServer,
			Message:  "CLI failed: " + errMsg,
			Cause:    err,
		}
	}

	finishReason := "stop"
	if capped {
		finishReason = "max_response_bytes"
	}
	return Result{
		Model:        effectiveModel,
		Content:      strings.TrimSpace(full.String()),
		FinishReason: finishReason,
		Truncated:    capped,
	}, nil
}

func (c *CLIProvider) buildArgs(model string) []string {
	switch c.kind {
	case "cli-claude":
		args := []string{"-p", "--output-format", "text"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args
	case "cli-codex":
		args := []string{"exec"}
		if model != "" {
			args = append(args, "--model", model)
		}
		args = append(args, "-")
		return args
	case "cli-gemini":
		args := []string{"-p", ""}
		if model != "" {
			args = append(args, "-m", model)
		}
		return args
	default: // cli-agy
		args := []string{"-p", "--output-format", "text", "--disable-slash-commands"}
		if model != "" {
			args = append(args, "--model", model)
		}
		return args
	}
}

func formatCLITranscript(systemPrompt string, messages []ChatMessage) string {
	var b strings.Builder
	if strings.TrimSpace(systemPrompt) != "" {
		b.WriteString("[SYSTEM]\n")
		b.WriteString(strings.TrimSpace(systemPrompt))
		b.WriteString("\n\n")
	}
	if len(messages) == 1 && messages[0].Role == "user" {
		b.WriteString(messages[0].Content)
		return b.String()
	}
	for _, m := range messages {
		role := strings.ToUpper(strings.TrimSpace(m.Role))
		if role == "" {
			role = "USER"
		}
		b.WriteString("[" + role + "]\n")
		b.WriteString(m.Content)
		b.WriteString("\n\n")
	}
	return strings.TrimSpace(b.String())
}
