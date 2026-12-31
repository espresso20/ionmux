package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GeminiProvider talks directly to the Gemini REST SSE streaming endpoint.
type GeminiProvider struct {
	apiKey string
	model  string
	client *http.Client
}

func NewGeminiProvider(apiKey, model string) *GeminiProvider {
	return &GeminiProvider{
		apiKey: strings.TrimSpace(apiKey),
		model:  strings.TrimSpace(model),
		client: newHTTPClient(30 * time.Second),
	}
}

func (p *GeminiProvider) Name() string  { return "gemini" }
func (p *GeminiProvider) Model() string { return p.model }

func (p *GeminiProvider) Available(_ context.Context) bool {
	return p.apiKey != ""
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiReq struct {
	SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	Contents          []geminiContent `json:"contents"`
}

type geminiStreamResp struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

func (p *GeminiProvider) StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error) {
	if p.apiKey == "" {
		return Result{
			Blocked:     true,
			BlockReason: "GEMINI_API_KEY is not configured",
			Model:       p.model,
		}, nil
	}

	var contents []geminiContent
	for _, m := range messages {
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		contents = append(contents, geminiContent{
			Role:  role,
			Parts: []geminiPart{{Text: m.Content}},
		})
	}

	payload := geminiReq{Contents: contents}
	if strings.TrimSpace(systemPrompt) != "" {
		payload.SystemInstruction = &geminiContent{
			Parts: []geminiPart{{Text: systemPrompt}},
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return Result{}, err
	}

	endpoint := fmt.Sprintf(
		"https://generativelanguage.googleapis.com/v1beta/models/%s:streamGenerateContent?alt=sse",
		url.PathEscape(p.model),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", p.apiKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return Result{}, &ProviderError{
			Provider: "gemini",
			Kind:     classifyNetErr(ctx, err),
			Message:  "request failed",
			Cause:    err,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Result{}, &ProviderError{
			Provider:   "gemini",
			Kind:       HTTPStatusKind(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Message:    strings.TrimSpace(string(raw)),
		}
	}

	var full strings.Builder
	finishReason := ""
	var blockedRes *Result
	capped := false

	guardedBody := newIdleTimeoutReader(resp.Body, 180*time.Second)
	defer guardedBody.Close()

	scanErr := scanSSE(guardedBody, func(rawJSON string) (bool, error) {
		var chunk geminiStreamResp
		if err := json.Unmarshal([]byte(rawJSON), &chunk); err != nil {
			return false, nil
		}

		if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
			blockedRes = &Result{
				Content:     full.String(),
				Model:       p.model,
				Blocked:     true,
				BlockReason: "Gemini blocked prompt: " + chunk.PromptFeedback.BlockReason,
			}
			return true, nil
		}

		for _, cand := range chunk.Candidates {
			for _, part := range cand.Content.Parts {
				if part.Text != "" {
					written, hitCap := appendBounded(&full, part.Text, MaxStreamResponseBytes)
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
			if cand.FinishReason != "" {
				finishReason = cand.FinishReason
			}
			switch cand.FinishReason {
			case "SAFETY", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII":
				blockedRes = &Result{
					Content:      full.String(),
					Model:        p.model,
					FinishReason: cand.FinishReason,
					Blocked:      true,
					BlockReason:  "Gemini halted response: " + cand.FinishReason,
				}
				return true, nil
			}
		}
		return false, nil
	}, nil)
	if blockedRes != nil {
		return *blockedRes, nil
	}
	if scanErr != nil {
		return Result{Content: full.String(), Model: p.model}, &ProviderError{
			Provider: "gemini",
			Kind:     classifyNetErr(ctx, scanErr),
			Cause:    scanErr,
		}
	}

	return Result{
		Content:      full.String(),
		Model:        p.model,
		FinishReason: finishReason,
		Truncated:    capped || finishReason == "MAX_TOKENS",
	}, nil
}
