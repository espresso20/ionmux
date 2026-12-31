package llm

import (
	"context"
	"strings"
	"time"
)

// OpenAIProvider streams completions from OpenAI or any OpenAI-compatible cloud API
// (OpenRouter, Fireworks, Together, Groq, etc.).
type OpenAIProvider struct {
	inner  *LocalProvider
	apiKey string
}

func NewOpenAIProvider(baseURL, apiKey, model string) *OpenAIProvider {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	key := strings.TrimSpace(apiKey)
	inner := NewLocalProvider(base, key, strings.TrimSpace(model))
	inner.label = "openai"
	inner.autoAdopt = false
	inner.client = newHTTPClient(30 * time.Second)
	return &OpenAIProvider{
		inner:  inner,
		apiKey: key,
	}
}

func (p *OpenAIProvider) Name() string                   { return "openai" }
func (p *OpenAIProvider) Model() string                  { return p.inner.Model() }
func (p *OpenAIProvider) Available(context.Context) bool { return p.apiKey != "" }

func (p *OpenAIProvider) StreamChat(ctx context.Context, systemPrompt string, messages []ChatMessage, onDelta StreamCallback) (Result, error) {
	if p.apiKey == "" {
		return Result{Blocked: true, BlockReason: "OPENAI_API_KEY is not configured", Model: p.Model()}, nil
	}
	return p.inner.StreamChat(ctx, systemPrompt, messages, onDelta)
}

func (p *OpenAIProvider) StreamChatWithOptions(ctx context.Context, systemPrompt string, messages []ChatMessage, opts ChatOptions, onDelta StreamCallback) (Result, error) {
	if p.apiKey == "" {
		return Result{Blocked: true, BlockReason: "OPENAI_API_KEY is not configured", Model: p.Model()}, nil
	}
	return p.inner.StreamChatWithOptions(ctx, systemPrompt, messages, opts, onDelta)
}
