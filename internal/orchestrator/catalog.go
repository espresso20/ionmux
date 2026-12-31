package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/store"
)

// ProviderCatalogs holds available models grouped by provider.
type ProviderCatalogs struct {
	Gemini    []string  `json:"gemini"`
	Anthropic []string  `json:"anthropic"`
	OpenAI    []string  `json:"openai"`
	Local     []string  `json:"local"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	Source    string    `json:"source,omitempty"` // "live" | "cache" | "seed"
}

// Offline seed fallback using real GA model IDs when offline with no cache yet.
var (
	seedGeminiModels    = []string{"gemini-2.5-flash", "gemini-2.5-pro", "gemini-2.5-flash-lite"}
	seedAnthropicModels = []string{"claude-sonnet-4-20250514", "claude-opus-4-20250514", "claude-haiku-4-5-20251001"}
	seedOpenAIModels    = []string{"gpt-4.1", "gpt-4.1-mini", "gpt-4o", "o3", "o4-mini"}
)

const (
	catalogCacheTTL     = 6 * time.Hour
	maxCatalogRespBytes = 512 * 1024
)

var catalogHTTPClient = &http.Client{
	Timeout: 2500 * time.Millisecond,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   2500 * time.Millisecond,
			KeepAlive: 30 * time.Second,
			Control:   config.SafeDialControl,
		}).DialContext,
		TLSHandshakeTimeout: 2500 * time.Millisecond,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func modelCachePath() string {
	if p := strings.TrimSpace(os.Getenv("IONMUX_MODEL_CACHE")); p != "" {
		return config.ExpandHome(p)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "model_cache.json"
	}
	return filepath.Join(home, ".ionmux", "model_cache.json")
}

func loadCatalogCache() (ProviderCatalogs, bool) {
	raw, err := os.ReadFile(modelCachePath())
	if err != nil {
		return ProviderCatalogs{}, false
	}
	var c ProviderCatalogs
	if err := json.Unmarshal(raw, &c); err != nil {
		return ProviderCatalogs{}, false
	}
	if time.Since(c.UpdatedAt) > catalogCacheTTL {
		return c, false
	}
	c.Source = "cache"
	return c, true
}

func saveCatalogCache(c ProviderCatalogs) {
	c.UpdatedAt = time.Now().UTC()
	p := modelCachePath()
	if b, err := json.MarshalIndent(c, "", "  "); err == nil {
		_ = config.AtomicWriteFile(p, b, 0o600)
	}
}

// ProviderModels returns cached-or-live provider catalogs merged with live installed local models.
func (o *Orchestrator) ProviderModels(ctx context.Context) ProviderCatalogs {
	return o.providerModels(ctx, false)
}

// RefreshProviderModels forces a fresh live fetch from provider /models APIs and updates disk cache.
func (o *Orchestrator) RefreshProviderModels(ctx context.Context) ProviderCatalogs {
	return o.providerModels(ctx, true)
}

func (o *Orchestrator) providerModels(ctx context.Context, forceRefresh bool) ProviderCatalogs {
	cfg := o.Config()

	// Always discover installed local GPU models live (fast local check, never stale).
	var loc []string
	for _, m := range o.AvailableModels(ctx) {
		if m.Lane == store.LaneLocal {
			loc = append(loc, m.ID)
		}
	}
	loc = mergeUnique(loc, []string{cfg.LocalModel, cfg.LocalOrchestratorModel})

	// Offline Local-Only mode never phones home to external cloud model catalogs.
	if cfg.OrchestratorProvider == "local" {
		if cached, _ := loadCatalogCache(); len(cached.Gemini) > 0 {
			cached.Gemini = mergeUnique([]string{cfg.GeminiModel}, cached.Gemini)
			cached.Anthropic = mergeUnique([]string{cfg.AnthropicModel}, cached.Anthropic)
			cached.OpenAI = mergeUnique([]string{cfg.OpenAIModel}, cached.OpenAI)
			cached.Local = loc
			cached.Source = "cache"
			return cached
		}
		return ProviderCatalogs{
			Gemini:    mergeUnique([]string{cfg.GeminiModel}, seedGeminiModels),
			Anthropic: mergeUnique([]string{cfg.AnthropicModel}, seedAnthropicModels),
			OpenAI:    mergeUnique([]string{cfg.OpenAIModel}, seedOpenAIModels),
			Local:     loc,
			Source:    "seed",
		}
	}

	if !forceRefresh {
		if cached, fresh := loadCatalogCache(); fresh && len(cached.Gemini) > 0 {
			cached.Local = loc
			cached.Gemini = mergeUnique([]string{cfg.GeminiModel}, cached.Gemini)
			cached.Anthropic = mergeUnique([]string{cfg.AnthropicModel}, cached.Anthropic)
			cached.OpenAI = mergeUnique([]string{cfg.OpenAIModel}, cached.OpenAI)
			return cached
		}
	}

	var (
		pubGem, pubAnt, pubOai    []string
		liveGem, liveAnt, liveOai []string
		wg                        sync.WaitGroup
	)

	// Only query the third-party public OpenRouter catalog on explicit user refresh
	// (never silently during passive config opens when no direct API keys are set).
	if forceRefresh && (cfg.GeminiAPIKey == "" || cfg.AnthropicAPIKey == "" || cfg.OpenAIAPIKey == "") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pubGem, pubAnt, pubOai = fetchPublicOpenRouterCatalog(ctx)
		}()
	}
	if cfg.GeminiAPIKey != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			liveGem = fetchGeminiModels(ctx, cfg.GeminiAPIKey)
		}()
	}
	if cfg.AnthropicAPIKey != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			liveAnt = fetchAnthropicModels(ctx, cfg.AnthropicAPIKey)
		}()
	}
	if cfg.OpenAIAPIKey != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			liveOai = fetchOpenAIModels(ctx, cfg.OpenAIBaseURL, cfg.OpenAIAPIKey)
		}()
	}
	wg.Wait()

	gem := seedGeminiModels
	if len(liveGem) > 0 {
		gem = liveGem
	} else if len(pubGem) > 0 {
		gem = mergeUnique(pubGem, seedGeminiModels)
	}
	gem = mergeUnique([]string{cfg.GeminiModel}, gem)

	ant := seedAnthropicModels
	if len(liveAnt) > 0 {
		ant = liveAnt
	} else if len(pubAnt) > 0 {
		ant = mergeUnique(pubAnt, seedAnthropicModels)
	}
	ant = mergeUnique([]string{cfg.AnthropicModel}, ant)

	oai := seedOpenAIModels
	if len(liveOai) > 0 {
		oai = liveOai
	} else if len(pubOai) > 0 {
		oai = mergeUnique(pubOai, seedOpenAIModels)
	}
	oai = mergeUnique([]string{cfg.OpenAIModel}, oai)

	src := "seed"
	if len(liveGem) > 0 || len(liveAnt) > 0 || len(liveOai) > 0 || len(pubGem) > 0 || len(pubAnt) > 0 || len(pubOai) > 0 {
		src = "live"
	}

	cat := ProviderCatalogs{
		Gemini:    gem,
		Anthropic: ant,
		OpenAI:    oai,
		Local:     loc,
		UpdatedAt: time.Now().UTC(),
		Source:    src,
	}
	if src == "live" {
		saveCatalogCache(cat)
	}
	return cat
}

// isDeprecatedModelError detects HTTP 404 / model_not_found / deprecated model failures.
func isDeprecatedModelError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return (strings.Contains(s, "404") || strings.Contains(s, "not found") || strings.Contains(s, "not_found") || strings.Contains(s, "deprecated") || strings.Contains(s, "does not exist")) &&
		(strings.Contains(s, "model") || strings.Contains(s, "not_found") || strings.Contains(s, "deprecated"))
}

// pickReplacementModel chooses the closest active model in the same tier (flash/pro/sonnet/opus/mini).
func pickReplacementModel(oldModel string, candidates []string) string {
	oldLower := strings.ToLower(oldModel)
	tiers := []string{"flash-lite", "flash", "pro", "opus", "sonnet", "haiku", "mini", "nano", "gpt-4.1", "gpt-4o"}
	var wantTier string
	for _, t := range tiers {
		if strings.Contains(oldLower, t) {
			wantTier = t
			break
		}
	}
	if wantTier != "" {
		for _, c := range candidates {
			if c != oldModel && strings.Contains(strings.ToLower(c), wantTier) {
				return c
			}
		}
	}
	for _, c := range candidates {
		if c != oldModel && c != "" {
			return c
		}
	}
	return ""
}

// selfHealModel refreshes ONLY the single failing REST provider's live catalog
// (never triggering unsolicited calls to unrelated providers or openrouter.ai)
// and migrates away from a 404/deprecated model.
// CLI bridge providers (cli-*) are skipped so their errors never mutate REST model settings.
func (o *Orchestrator) selfHealModel(ctx context.Context, providerName, failedModel string) string {
	if strings.HasPrefix(providerName, "cli-") {
		return ""
	}
	cfg := o.Config()
	var list []string
	switch providerName {
	case "anthropic":
		if cfg.AnthropicAPIKey != "" {
			list = fetchAnthropicModels(ctx, cfg.AnthropicAPIKey)
		}
		if len(list) == 0 {
			list = seedAnthropicModels
		}
	case "openai":
		if cfg.OpenAIAPIKey != "" {
			list = fetchOpenAIModels(ctx, cfg.OpenAIBaseURL, cfg.OpenAIAPIKey)
		}
		if len(list) == 0 {
			list = seedOpenAIModels
		}
	case "gemini":
		if cfg.GeminiAPIKey != "" {
			list = fetchGeminiModels(ctx, cfg.GeminiAPIKey)
		}
		if len(list) == 0 {
			list = seedGeminiModels
		}
	default:
		return ""
	}
	next := pickReplacementModel(failedModel, list)
	if next == "" || next == failedModel {
		return ""
	}
	_, _ = o.UpdateConfig(func(cfg *config.Config) error {
		switch providerName {
		case "anthropic":
			cfg.AnthropicModel = next
		case "openai":
			cfg.OpenAIModel = next
		case "gemini":
			cfg.GeminiModel = next
		}
		return nil
	})
	return next
}

func isChatCapableOpenAIModel(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" {
		return false
	}
	for _, skip := range []string{
		"dall-e", "whisper", "tts", "embedding", "babbage", "davinci",
		"moderation", "audio", "realtime", "transcribe", "sora", "image",
	} {
		if strings.Contains(low, skip) {
			return false
		}
	}
	return strings.HasPrefix(low, "gpt-") || strings.HasPrefix(low, "o1") ||
		strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4") ||
		strings.HasPrefix(low, "chatgpt-") || strings.Contains(low, "/")
}

func fetchJSONCatalog(ctx context.Context, endpoint string, headers map[string]string, dst any) bool {
	cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := catalogHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxCatalogRespBytes)).Decode(dst) == nil
}

func fetchPublicOpenRouterCatalog(ctx context.Context) (gemini, anthropic, openai []string) {
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if !fetchJSONCatalog(ctx, "https://openrouter.ai/api/v1/models", nil, &payload) {
		return nil, nil, nil
	}
	for _, d := range payload.Data {
		id := strings.TrimSpace(d.ID)
		if strings.Contains(id, ":free") || strings.Contains(id, ":extended") {
			continue
		}
		switch {
		case strings.HasPrefix(id, "google/gemini-"):
			gemini = append(gemini, strings.TrimPrefix(id, "google/"))
		case strings.HasPrefix(id, "anthropic/claude-"):
			anthropic = append(anthropic, strings.TrimPrefix(id, "anthropic/"))
		case strings.HasPrefix(id, "openai/gpt-") || strings.HasPrefix(id, "openai/o"):
			trimmed := strings.TrimPrefix(id, "openai/")
			if isChatCapableOpenAIModel(trimmed) {
				openai = append(openai, trimmed)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(gemini)))
	sort.Sort(sort.Reverse(sort.StringSlice(anthropic)))
	sort.Sort(sort.Reverse(sort.StringSlice(openai)))
	if len(gemini) > 15 {
		gemini = gemini[:15]
	}
	if len(anthropic) > 12 {
		anthropic = anthropic[:12]
	}
	if len(openai) > 15 {
		openai = openai[:15]
	}
	return gemini, anthropic, openai
}

func mergeUnique(lists ...[]string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, list := range lists {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

func fetchGeminiModels(ctx context.Context, apiKey string) []string {
	var payload struct {
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if !fetchJSONCatalog(ctx, "https://generativelanguage.googleapis.com/v1beta/models?pageSize=100", map[string]string{
		"x-goog-api-key": apiKey,
	}, &payload) {
		return nil
	}
	var out []string
	for _, m := range payload.Models {
		supports := false
		for _, meth := range m.SupportedGenerationMethods {
			if meth == "generateContent" {
				supports = true
				break
			}
		}
		if !supports {
			continue
		}
		id := strings.TrimPrefix(m.Name, "models/")
		if strings.HasPrefix(id, "gemini-") {
			out = append(out, id)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out
}

func fetchAnthropicModels(ctx context.Context, apiKey string) []string {
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if !fetchJSONCatalog(ctx, "https://api.anthropic.com/v1/models", map[string]string{
		"x-api-key":         apiKey,
		"anthropic-version": "2023-06-01",
	}, &payload) {
		return nil
	}
	var out []string
	for _, d := range payload.Data {
		if d.ID != "" {
			out = append(out, d.ID)
		}
	}
	return out
}

func fetchOpenAIModels(ctx context.Context, baseURL, apiKey string) []string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if !fetchJSONCatalog(ctx, base+"/models", map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, &payload) {
		return nil
	}
	isDefaultOpenAI := strings.Contains(strings.ToLower(base), "api.openai.com")
	var out []string
	for _, d := range payload.Data {
		if d.ID == "" {
			continue
		}
		if isDefaultOpenAI && !isChatCapableOpenAIModel(d.ID) {
			continue
		}
		out = append(out, d.ID)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out
}
