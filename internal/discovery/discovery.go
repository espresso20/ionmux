package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/mcpwire"
	"github.com/espresso20/ionmux/internal/sysmon"
)

// EngineStatus describes a local LLM runtime on this machine.
type EngineStatus struct {
	Name      string   `json:"name"`
	Installed bool     `json:"installed"`
	Running   bool     `json:"running"`
	Endpoint  string   `json:"endpoint"`
	Models    []string `json:"models,omitempty"`
}

// OrchestratorStatus describes a cloud/CLI orchestrator key, CLI binary, or MCP client.
type OrchestratorStatus struct {
	Name       string `json:"name"`
	KeySet     bool   `json:"key_set"`
	Offline    bool   `json:"offline,omitempty"`
	CLIPath    string `json:"cli_path,omitempty"`
	MCPWired   bool   `json:"mcp_wired,omitempty"`
	Active     bool   `json:"active,omitempty"`
	ActiveName string `json:"active_model,omitempty"`
}

// ModelPreset is a friendly shortcut for `ionmux pull <alias>`.
type ModelPreset struct {
	Alias       string `json:"alias"`
	RepoID      string `json:"repo_id"`
	VLLMRepoID  string `json:"vllm_repo_id,omitempty"`
	MinRAMGB    int    `json:"min_ram_gb"`
	Description string `json:"description"`
	Installed   bool   `json:"installed"`
}

// Report is the complete self-awareness snapshot of this machine's AI stack.
type Report struct {
	OS              string               `json:"os"`
	Arch            string               `json:"arch"`
	Chip            string               `json:"chip"`
	TotalRAMGB      float64              `json:"total_ram_gb"`
	UsedRAMGB       float64              `json:"used_ram_gb"`
	RAMTier         string               `json:"ram_tier"`
	RecommendedSpec string               `json:"recommended_spec"`
	LocalEngines    []EngineStatus       `json:"local_engines"`
	Orchestrators   []OrchestratorStatus `json:"orchestrators"`
	Presets         []ModelPreset        `json:"presets"`
	CachedMLXModels []string             `json:"cached_mlx_models"`
}

// Presets lists curated hardware-tested model shortcuts for `ionmux pull <alias>`.
var Presets = []ModelPreset{
	{Alias: "qwen-3b", RepoID: "mlx-community/Qwen2.5-Coder-3B-Instruct-4bit", VLLMRepoID: "Qwen/Qwen2.5-Coder-3B-Instruct-AWQ", MinRAMGB: 8, Description: "Ultra-fast ~2GB coder (best for summaries & boilerplate)"},
	{Alias: "qwen-7b", RepoID: "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit", VLLMRepoID: "Qwen/Qwen2.5-Coder-7B-Instruct-AWQ", MinRAMGB: 16, Description: "Sweet-spot 4.5GB daily coder"},
	{Alias: "deepseek-7b", RepoID: "mlx-community/DeepSeek-R1-Distill-Qwen-7B-4bit", VLLMRepoID: "deepseek-ai/DeepSeek-R1-Distill-Qwen-7B", MinRAMGB: 16, Description: "Step-by-step reasoning & math (4.5GB)"},
	{Alias: "mistral-7b", RepoID: "mlx-community/Mistral-7B-Instruct-v0.3-4bit", VLLMRepoID: "mistralai/Mistral-7B-Instruct-v0.3", MinRAMGB: 16, Description: "Direct, low-refusal general & tech model (4GB)"},
	{Alias: "qwen-14b", RepoID: "mlx-community/Qwen2.5-Coder-14B-Instruct-4bit", VLLMRepoID: "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ", MinRAMGB: 24, Description: "Heavy 9GB coder (best on 24GB+ RAM)"},
}

var probeClient = &http.Client{
	Timeout: 450 * time.Millisecond,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 400 * time.Millisecond,
			Control: config.SafeDialControl,
		}).DialContext,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ResolvePreset maps a friendly alias (e.g. "qwen-3b") to a full Hugging Face MLX repo ID.
func ResolvePreset(arg string) string {
	a := strings.ToLower(strings.TrimSpace(arg))
	for _, p := range Presets {
		if p.Alias == a {
			return p.RepoID
		}
	}
	return strings.TrimSpace(arg)
}

func resolveVLLMPreset(arg string) string {
	a := strings.ToLower(strings.TrimSpace(arg))
	for _, p := range Presets {
		if p.Alias == a && p.VLLMRepoID != "" {
			return p.VLLMRepoID
		}
	}
	return strings.TrimSpace(arg)
}

// ScanHFCache returns locally cached Hugging Face model repo IDs in ~/.cache/huggingface/hub.
func ScanHFCache() []string {
	out := []string{}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return out
	}
	entries, err := os.ReadDir(filepath.Join(home, ".cache", "huggingface", "hub"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "models--") {
			repo := strings.Replace(strings.TrimPrefix(e.Name(), "models--"), "--", "/", 1)
			out = append(out, repo)
		}
	}
	return out
}

// HasHFCachedModel reports whether repoID exists in the local Hugging Face cache.
func HasHFCachedModel(repoID string) bool {
	target := strings.TrimSpace(repoID)
	if target == "" {
		return false
	}
	for _, c := range ScanHFCache() {
		if strings.EqualFold(c, target) {
			return true
		}
	}
	return false
}

// Scan inspects hardware, local LLM runtimes, cached models, cloud keys, and CLIs.
func Scan(ctx context.Context, cfg config.Config) Report {
	m := sysmon.CollectCached(2 * time.Second)
	chip := m.GPUName
	if chip == "" {
		chip = runtime.GOOS + "/" + runtime.GOARCH
	} else if runtime.GOOS != "darwin" && m.TotalVRAMGB > 0 {
		chip = fmt.Sprintf("%s (%.0fGB VRAM)", m.GPUName, m.TotalVRAMGB)
	}
	tier, rec := describeProfile(m.Profile)
	cached := ScanHFCache()
	engines := scanLocalEngines(ctx, cfg, cached)

	installedSet := map[string]bool{}
	for _, c := range cached {
		installedSet[strings.ToLower(c)] = true
	}
	for _, eng := range engines {
		for _, mdl := range eng.Models {
			installedSet[strings.ToLower(strings.TrimSpace(mdl))] = true
		}
	}

	presets := make([]ModelPreset, len(Presets))
	for i, p := range Presets {
		ollamaTag := strings.ToLower(mapAliasToOllama(p.Alias))
		p.Installed = installedSet[strings.ToLower(p.RepoID)] ||
			installedSet[ollamaTag] ||
			(p.VLLMRepoID != "" && installedSet[strings.ToLower(p.VLLMRepoID)])
		presets[i] = p
	}

	return Report{
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Chip:            chip,
		TotalRAMGB:      m.TotalRAMGB,
		UsedRAMGB:       m.UsedRAMGB,
		RAMTier:         tier,
		RecommendedSpec: rec,
		LocalEngines:    engines,
		Orchestrators:   scanOrchestrators(cfg),
		Presets:         presets,
		CachedMLXModels: cached,
	}
}

func describeProfile(profile string) (string, string) {
	switch profile {
	case "cluster":
		return "CLUSTER (48GB+)", "32B-70B local models (8x batch concurrency)"
	case "workstation":
		return "WORKSTATION (24-47GB)", "14B primary + 7B/3B fast lanes (4x batch concurrency)"
	default:
		return "COMPACT (<=16GB)", "7B 4-bit primary (1x serial wave; avoid 14B under load)"
	}
}

func scanLocalEngines(ctx context.Context, cfg config.Config, cachedMLX []string) []EngineStatus {
	home, _ := os.UserHomeDir()
	isMacARM := runtime.GOOS == "darwin" && runtime.GOARCH == "arm64"

	mlxURL := cfg.LocalBaseURL
	if mlxURL == "" {
		mlxURL = "http://127.0.0.1:8080/v1"
	}
	llamaURL := "http://127.0.0.1:8080/v1"
	if isMacARM {
		llamaURL = "http://127.0.0.1:8081/v1"
	}

	type probeSpec struct {
		name      string
		url       string
		installed bool
		skipProbe bool
		optional  bool
	}

	mlxBin := filepath.Join(home, ".ionmux", "venv", "bin", "mlx_lm.server")
	_, mlxVenvErr := os.Stat(mlxBin)
	_, mlxPathErr := exec.LookPath("mlx_lm.server")
	_, ollamaErr := exec.LookPath("ollama")
	_, lmsErr := exec.LookPath("lms")
	_, lmsAppErr := os.Stat("/Applications/LM Studio.app")
	_, llamaErr := exec.LookPath("llama-server")
	_, vllmErr := exec.LookPath("vllm")

	specs := make([]probeSpec, 0, 6)
	if isMacARM {
		specs = append(specs, probeSpec{name: "Apple MLX", url: mlxURL, installed: mlxVenvErr == nil || mlxPathErr == nil})
	}
	skipLlama := llamaErr != nil && isMacARM && strings.TrimRight(cfg.LocalFastBaseURL, "/") == llamaURL
	specs = append(specs,
		probeSpec{name: "vLLM", url: "http://127.0.0.1:8000/v1", installed: vllmErr == nil},
		probeSpec{name: "Ollama", url: "http://127.0.0.1:11434/v1", installed: ollamaErr == nil},
		probeSpec{name: "llama-server", url: llamaURL, installed: llamaErr == nil, skipProbe: skipLlama},
		probeSpec{name: "LM Studio", url: "http://127.0.0.1:1234/v1", installed: lmsErr == nil || lmsAppErr == nil},
		probeSpec{name: "SGLang", url: "http://127.0.0.1:30000/v1", optional: true},
	)

	results := make([]EngineStatus, len(specs))
	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, s probeSpec) {
			defer wg.Done()
			var models []string
			var live bool
			if !s.skipProbe {
				models, live = probeOpenAIModels(ctx, s.url)
			}
			if s.name == "Apple MLX" && len(models) == 0 {
				models = cachedMLX
			}
			results[idx] = EngineStatus{
				Name:      s.name,
				Installed: s.installed || live,
				Running:   live,
				Endpoint:  s.url,
				Models:    models,
			}
		}(i, sp)
	}
	wg.Wait()

	out := make([]EngineStatus, 0, len(results))
	for i, r := range results {
		if specs[i].optional && !r.Running {
			continue
		}
		out = append(out, r)
	}
	return out
}

func scanOrchestrators(cfg config.Config) []OrchestratorStatus {
	wiredByID := map[string]bool{}
	var anyWiredNames []string
	for _, c := range mcpwire.Clients() {
		if c.Wired {
			wiredByID[c.ID] = true
			anyWiredNames = append(anyWiredNames, c.Name)
		}
	}
	look := func(bin string) string {
		p, err := exec.LookPath(bin)
		if err != nil {
			return ""
		}
		return p
	}
	agyCLI := look("agy")
	geminiCLI := look("gemini")
	claudeCLI := look("claude")
	codexCLI := look("codex")

	mcpSummary := "native subscription via MCP / CLI"
	if len(anyWiredNames) > 0 {
		mcpSummary = "MCP: " + strings.Join(anyWiredNames, ", ")
	}

	return []OrchestratorStatus{
		{
			Name:       "MCP / Antigravity",
			KeySet:     len(anyWiredNames) > 0 || agyCLI != "",
			CLIPath:    agyCLI,
			MCPWired:   len(anyWiredNames) > 0,
			Active:     cfg.OrchestratorProvider == "cli-agy" || wiredByID["antigravity"],
			ActiveName: mcpSummary,
		},
		{
			Name:       "Gemini API / CLI",
			KeySet:     cfg.GeminiAPIKey != "" || (cfg.OrchestratorProvider == "cli-gemini" && geminiCLI != ""),
			CLIPath:    geminiCLI,
			MCPWired:   wiredByID["gemini-cli"],
			Active:     cfg.OrchestratorProvider == "gemini" || cfg.OrchestratorProvider == "cli-gemini",
			ActiveName: cfg.GeminiModel,
		},
		{
			Name:       "Anthropic / Claude",
			KeySet:     cfg.AnthropicAPIKey != "" || (cfg.OrchestratorProvider == "cli-claude" && claudeCLI != ""),
			CLIPath:    claudeCLI,
			MCPWired:   wiredByID["claude-code"] || wiredByID["claude-desktop"],
			Active:     cfg.OrchestratorProvider == "anthropic" || cfg.OrchestratorProvider == "cli-claude",
			ActiveName: cfg.AnthropicModel,
		},
		{
			Name:       "OpenAI / Codex",
			KeySet:     cfg.OpenAIAPIKey != "" || (cfg.OrchestratorProvider == "cli-codex" && codexCLI != ""),
			CLIPath:    codexCLI,
			Active:     cfg.OrchestratorProvider == "openai" || cfg.OrchestratorProvider == "cli-codex",
			ActiveName: cfg.OpenAIModel,
		},
		{
			Name:       "Local GPU (Offline)",
			KeySet:     true,
			Offline:    true,
			Active:     cfg.OrchestratorProvider == "local",
			ActiveName: cfg.LocalOrchestratorModel,
		},
	}
}

func probeOpenAIModels(ctx context.Context, baseURL string) ([]string, bool) {
	cctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, false
	}
	resp, err := probeClient.Do(req)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, false
	}
	defer resp.Body.Close()
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return nil, true
	}
	var out []string
	for _, d := range payload.Data {
		if d.ID != "" {
			out = append(out, d.ID)
		}
	}
	return out, true
}

// PullMLXModel pulls a local model using the native runtime for this OS:
//   - macOS Apple Silicon: bootstraps ~/.ionmux/venv + mlx-lm and downloads from HF
//   - Linux / Windows: uses `ollama pull` when Ollama is installed, or prints vLLM/llama-server command.
func PullMLXModel(repoOrAlias string) error {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		ollamaTag := mapAliasToOllama(repoOrAlias)
		if _, err := exec.LookPath("ollama"); err == nil {
			fmt.Printf("[ionmux] Pulling %s via Ollama (%s/%s)...\n", ollamaTag, runtime.GOOS, runtime.GOARCH)
			return runAttached("ollama", "pull", ollamaTag)
		}
		vllmRepo := resolveVLLMPreset(repoOrAlias)
		fmt.Printf("[ionmux] On %s/%s, point LOCAL_BASE_URL to your vLLM (:8000), llama-server (:8080), or Ollama (:11434) endpoint.\n", runtime.GOOS, runtime.GOARCH)
		fmt.Printf("  Ollama:       ollama pull %s\n", ollamaTag)
		fmt.Printf("  vLLM (CUDA):  vllm serve %s --enable-prefix-caching --port 8000\n", vllmRepo)
		return nil
	}
	repo := ResolvePreset(repoOrAlias)
	if repo == "" {
		return fmt.Errorf("model alias or Hugging Face repo ID required (e.g. qwen-3b, qwen-7b, mistral-7b)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	venvPy := filepath.Join(home, ".ionmux", "venv", "bin", "python3")
	if _, err := os.Stat(venvPy); os.IsNotExist(err) {
		fmt.Println("[ionmux] Bootstrapping Apple Silicon MLX runtime in ~/.ionmux/venv...")
		if err := runAttached("python3", "-m", "venv", filepath.Join(home, ".ionmux", "venv")); err != nil {
			return fmt.Errorf("create venv: %w", err)
		}
		if err := runAttached(filepath.Join(home, ".ionmux", "venv", "bin", "pip"), "install", "--upgrade", "pip", "mlx-lm"); err != nil {
			return fmt.Errorf("install mlx-lm: %w", err)
		}
	}
	fmt.Printf("[ionmux] Pulling %s into local Hugging Face cache...\n", repo)
	code := "import sys; from huggingface_hub import snapshot_download; p = snapshot_download(sys.argv[1]); print('\\n✓ Ready:', p)"
	return runAttached(venvPy, "-c", code, repo)
}

func mapAliasToOllama(alias string) string {
	switch strings.ToLower(strings.TrimSpace(alias)) {
	case "qwen-3b":
		return "qwen2.5-coder:3b"
	case "qwen-7b":
		return "qwen2.5-coder:7b"
	case "qwen-14b":
		return "qwen2.5-coder:14b"
	case "qwen-32b":
		return "qwen2.5-coder:32b"
	case "deepseek-7b":
		return "deepseek-r1:7b"
	case "mistral-7b":
		return "mistral:7b"
	default:
		return strings.TrimSpace(alias)
	}
}

func runAttached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = llm.SanitizedChildEnv()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}
