package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// AnthropicProvider streams completions from the Anthropic Messages API (/v1/messages).
type AnthropicProvider struct {
	apiKey string
	model  string
	client *http.Client
}

func NewAnthropicProvider(apiKey, model string) *AnthropicProvider {
	return &AnthropicProvider{
		apiKey: strings.TrimSpace(apiKey),
		model:  strings.TrimSpace(model),
		client: newHTTPClient(30 * time.Second),
	}
}

func (p *AnthropicProvider) Name() string                   { return "anthropic" }
func (p *AnthropicProvider) Model() string                  { return p.model }
func (p *AnthropicProvider) Available(context.Context) bool { return p.apiKey != "" }

type anthropicMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicReq struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	System    string         `json:"system,omitempty"`
	Messages  []anthropicMsg `json:"messages"`
	Stream    bool           `json:"stream"`
}

type anthropicEvent struct {
	Type  string `json:"type"`
	Delta struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
}

func (p *AnthropicProvider) StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error) {
	if p.apiKey == "" {
		return Result{Blocked: true, BlockReason: "ANTHROPIC_API_KEY is not configured", Model: p.model}, nil
	}

	var msgs []anthropicMsg
	for _, m := range messages {
		role := "user"
		if m.Role == "assistant" {
			role = "assistant"
		}
		msgs = append(msgs, anthropicMsg{Role: role, Content: m.Content})
	}

	body, err := json.Marshal(anthropicReq{
		Model:     p.model,
		MaxTokens: 4096,
		System:    systemPrompt,
		Messages:  msgs,
		Stream:    true,
	})
	if err != nil {
		return Result{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", p.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := p.client.Do(req)
	if err != nil {
		return Result{}, &ProviderError{
			Provider: "anthropic",
			Kind:     classifyNetErr(ctx, err),
			Message:  "request failed",
			Cause:    err,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Result{}, &ProviderError{
			Provider:   "anthropic",
			Kind:       HTTPStatusKind(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(raw)),
		}
	}

	var full strings.Builder
	finishReason := ""
	capped := false

	guardedBody := newIdleTimeoutReader(resp.Body, 180*time.Second)
	defer guardedBody.Close()

	scanErr := scanSSE(guardedBody, func(raw string) (bool, error) {
		var evt anthropicEvent
		if err := json.Unmarshal([]byte(raw), &evt); err != nil {
			return false, nil
		}
		switch evt.Type {
		case "content_block_delta":
			if evt.Delta.Text != "" {
				written, hitCap := appendBounded(&full, evt.Delta.Text, MaxStreamResponseBytes)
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
		case "message_delta":
			if evt.Delta.StopReason != "" {
				finishReason = evt.Delta.StopReason
			}
		case "error":
			return false, &ProviderError{
				Provider: "anthropic",
				Kind:     ErrKindServer,
				Message:  "stream error: " + raw,
			}
		}
		return false, nil
	}, nil)
	if scanErr != nil {
		if _, ok := scanErr.(*ProviderError); !ok {
			scanErr = &ProviderError{
				Provider: "anthropic",
				Kind:     classifyNetErr(ctx, scanErr),
				Cause:    scanErr,
			}
		}
		return Result{Content: full.String(), Model: p.model}, scanErr
	}

	return Result{
		Content:      full.String(),
		Model:        p.model,
		FinishReason: finishReason,
		Truncated:    capped || finishReason == "max_tokens",
	}, nil
}
