package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LocalProvider talks to any OpenAI-compatible local inference server
// (Apple mlx_lm.server, vLLM, SGLang, LM Studio, Ollama, llama-server).
type LocalProvider struct {
	baseURL      string
	apiKey       string
	model        string
	label        string
	autoAdopt    bool
	mu           sync.RWMutex
	adoptedModel string
	client       *http.Client
}

func NewLocalProvider(baseURL, apiKey, model string) *LocalProvider {
	return &LocalProvider{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiKey:    apiKey,
		model:     model,
		label:     "local engine",
		autoAdopt: true,
		client:    newLocalHTTPClient(120 * time.Second),
	}
}

func (p *LocalProvider) streamIdleTimeout() time.Duration {
	if p.autoAdopt {
		if raw := strings.TrimSpace(os.Getenv("IONMUX_LOCAL_IDLE_TIMEOUT_SEC")); raw != "" {
			if sec, err := strconv.Atoi(raw); err == nil && sec >= 1 && sec <= 600 {
				return time.Duration(sec) * time.Second
			}
		}
		return 90 * time.Second
	}
	return 180 * time.Second
}

func (p *LocalProvider) errLabel() string {
	if p.label != "" {
		return p.label
	}
	return "local engine"
}

func (p *LocalProvider) Name() string { return "local" }

func (p *LocalProvider) Model() string {
	p.mu.RLock()
	am := p.adoptedModel
	p.mu.RUnlock()
	if am != "" {
		return am
	}
	return p.model
}

// isNonChatModelID identifies embedding, reranking, and speech models that
// OpenAI-compatible servers (Ollama, LM Studio, vLLM) advertise in /v1/models
// alongside chat models and should not be auto-adopted as chat defaults.
func isNonChatModelID(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	for _, tok := range []string{"embed", "rerank", "whisper", "tts", "bge-", "e5-", "gte-", "text-embedding"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

// adoptFromModelIDs automatically adopts the first chat-capable model advertised
// by /v1/models when the configured default (e.g. macOS mlx-community/...) is
// not served by the connected engine (vLLM, Ollama, SGLang, LM Studio, llama-server).
func (p *LocalProvider) adoptFromModelIDs(ids []string) {
	if !p.autoAdopt || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		if strings.EqualFold(strings.TrimSpace(id), strings.TrimSpace(p.model)) {
			p.mu.Lock()
			p.adoptedModel = ""
			p.mu.Unlock()
			return
		}
	}
	picked := ""
	for _, id := range ids {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" && !isNonChatModelID(trimmed) {
			picked = trimmed
			break
		}
	}
	if picked == "" {
		return
	}
	p.mu.Lock()
	p.adoptedModel = picked
	p.mu.Unlock()
}

func (p *LocalProvider) Available(ctx context.Context) bool {
	if p.baseURL == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	ids, err := p.ListModels(cctx)
	return err == nil && len(ids) > 0
}

// ListModels queries the OpenAI-compatible /models endpoint on the local engine.
func (p *LocalProvider) ListModels(ctx context.Context) ([]string, error) {
	if p.baseURL == "" {
		return nil, &ProviderError{Provider: p.errLabel(), Kind: ErrKindClient, Message: "base URL is empty"}
	}
	cctx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		cctx, cancel = context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(cctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, &ProviderError{Provider: p.errLabel(), Kind: ErrKindClient, Message: "invalid models URL", Cause: err}
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, &ProviderError{
			Provider: p.errLabel(),
			Kind:     classifyNetErr(cctx, err),
			Message:  fmt.Sprintf("models unreachable (%s)", sanitizeURLForError(p.baseURL)),
			Cause:    sanitizeNetErr(err),
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &ProviderError{
			Provider:   p.errLabel(),
			Kind:       HTTPStatusKind(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Message:    "models probe failed",
		}
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return nil, &ProviderError{Provider: p.errLabel(), Kind: ErrKindServer, Message: "invalid models JSON", Cause: err}
	}
	out := make([]string, 0, len(payload.Data))
	for _, d := range payload.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
			out = append(out, id)
		}
	}
	p.adoptFromModelIDs(out)
	return out, nil
}

type openAIReq struct {
	Model       string          `json:"model"`
	Messages    []openAIMessage `json:"messages"`
	Stream      bool            `json:"stream"`
	Temperature *float64        `json:"temperature,omitempty"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIStreamChunk struct {
	Model string `json:"model"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func (p *LocalProvider) StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error) {
	return p.StreamChatWithOptions(ctx, systemPrompt, messages, ChatOptions{}, onDelta)
}

func (p *LocalProvider) StreamChatWithOptions(ctx context.Context, systemPrompt string, messages []ChatMessage, opts ChatOptions, onDelta StreamCallback) (Result, error) {
	var msgs []openAIMessage
	if strings.TrimSpace(systemPrompt) != "" {
		msgs = append(msgs, openAIMessage{Role: "system", Content: systemPrompt})
	}
	for _, m := range messages {
		msgs = append(msgs, openAIMessage{Role: m.Role, Content: m.Content})
	}

	explicitModel := strings.TrimSpace(opts.Model)
	targetModel := p.Model()
	if explicitModel != "" {
		targetModel = explicitModel
	}

	doRequest := func(mdl string) (*http.Response, error) {
		body, err := json.Marshal(openAIReq{
			Model:       mdl,
			Messages:    msgs,
			Stream:      true,
			Temperature: opts.Temperature,
			MaxTokens:   opts.MaxTokens,
		})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if p.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		return p.client.Do(req)
	}

	resp, err := doRequest(targetModel)
	if err != nil {
		return Result{}, &ProviderError{
			Provider: p.errLabel(),
			Kind:     classifyNetErr(ctx, err),
			Message:  fmt.Sprintf("unreachable (%s)", sanitizeURLForError(p.baseURL)),
			Cause:    sanitizeNetErr(err),
		}
	}
	// If no explicit model override was passed and a local server returns 404 (e.g.
	// vLLM or Ollama running a non-MLX model ID), auto-adopt the first live chat
	// model advertised by /v1/models and retry once. Disabled for cloud OpenAIProvider
	// so paid API keys never silently retry an unintended model instead of selfHealModel.
	if p.autoAdopt && resp.StatusCode == http.StatusNotFound && explicitModel == "" {
		if ids, lerr := p.ListModels(ctx); lerr == nil && len(ids) > 0 {
			adopted := p.Model()
			if adopted != "" && !strings.EqualFold(adopted, targetModel) {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				targetModel = adopted
				resp, err = doRequest(targetModel)
				if err != nil {
					return Result{}, &ProviderError{
						Provider: p.errLabel(),
						Kind:     classifyNetErr(ctx, err),
						Message:  fmt.Sprintf("unreachable (%s)", sanitizeURLForError(p.baseURL)),
						Cause:    sanitizeNetErr(err),
					}
				}
			}
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Result{}, &ProviderError{
			Provider:   p.errLabel(),
			Kind:       HTTPStatusKind(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(raw)),
		}
	}

	var full strings.Builder
	actualModel := targetModel
	finishReason := ""
	gotDone := false
	gotAnyChunk := false
	capped := false

	guardedBody := newIdleTimeoutReader(resp.Body, p.streamIdleTimeout())
	defer guardedBody.Close()

	scanErr := scanSSE(guardedBody,
		func(payload string) (bool, error) {
			if payload == "[DONE]" {
				gotDone = true
				return false, nil
			}
			var chunk openAIStreamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				return false, nil
			}
			if chunk.Error != nil && chunk.Error.Message != "" {
				return false, &ProviderError{
					Provider: p.errLabel(),
					Kind:     ErrKindServer,
					Message:  "stream error: " + chunk.Error.Message,
				}
			}
			gotAnyChunk = true
			if chunk.Model != "" {
				actualModel = chunk.Model
			}
			for _, ch := range chunk.Choices {
				if ch.FinishReason != "" {
					finishReason = ch.FinishReason
				}
				if ch.Delta.Content != "" {
					written, hitCap := appendBounded(&full, ch.Delta.Content, MaxStreamResponseBytes)
					if written != "" && onDelta != nil {
						if err := onDelta(written); err != nil {
							return false, err
						}
					}
					if hitCap {
						capped = true
						finishReason = "max_response_bytes"
						return true, nil
					}
				}
			}
			return false, nil
		},
		func(line string) error {
			// Catch non-SSE JSON error body sent with HTTP 200.
			if strings.HasPrefix(line, "{") && strings.Contains(line, `"error"`) {
				var errObj openAIStreamChunk
				if json.Unmarshal([]byte(line), &errObj) == nil && errObj.Error != nil && errObj.Error.Message != "" {
					return &ProviderError{
						Provider: p.errLabel(),
						Kind:     ErrKindServer,
						Message:  errObj.Error.Message,
					}
				}
			}
			return nil
		},
	)
	if scanErr != nil {
		if _, ok := scanErr.(*ProviderError); !ok {
			scanErr = &ProviderError{
				Provider: p.errLabel(),
				Kind:     classifyNetErr(ctx, scanErr),
				Cause:    scanErr,
			}
		}
		return Result{Content: full.String(), Model: actualModel, FinishReason: finishReason}, scanErr
	}
	if !capped && strings.TrimSpace(full.String()) == "" && (!gotDone || !gotAnyChunk) {
		return Result{Model: actualModel}, &ProviderError{
			Provider: p.errLabel(),
			Kind:     ErrKindServer,
			Message:  "returned empty stream",
		}
	}

	return Result{
		Content:      full.String(),
		Model:        actualModel,
		FinishReason: finishReason,
		Truncated:    capped || finishReason == "length",
	}, nil
}
