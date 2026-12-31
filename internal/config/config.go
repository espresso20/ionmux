package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var configFileMu sync.Mutex

// LocalWorkerConfig defines an additional OpenAI-compatible local or LAN GPU
// worker pool (e.g. a second MLX server, a LAN RTX 4090 vLLM box, or an Ollama
// host) that joins ionmux's KV-Affinity Load Balancer alongside LocalBaseURL.
type LocalWorkerConfig struct {
	ID           string   `json:"id"`
	BaseURL      string   `json:"base_url"`
	APIKey       string   `json:"api_key,omitempty"`
	Model        string   `json:"model"`
	AllowedTiers []string `json:"allowed_tiers,omitempty"` // e.g. ["code","reason"] or ["fast"]; empty = all tiers
	SpeedTokS    float64  `json:"speed_tok_s,omitempty"`   // optional initial tok/s hint (auto-updated by EWMA)
}

// Config holds runtime settings for ionmux, loaded from ~/.ionmux/config.json +
// the OS-native encrypted keyring, with optional ~/.ionmux/.env and environment
// variable overrides.
type Config struct {
	Addr   string `json:"addr"`
	DBPath string `json:"db_path"`

	// Active orchestrator: "gemini" | "anthropic" | "openai" | "local" | "cli-agy" | "cli-claude" | "cli-codex" | "cli-gemini"
	OrchestratorProvider string `json:"orchestrator_provider"`
	CLIModel             string `json:"cli_model,omitempty"`

	// Gemini
	GeminiAPIKey string `json:"gemini_api_key,omitempty"`
	GeminiModel  string `json:"gemini_model"`

	// Anthropic
	AnthropicAPIKey string `json:"anthropic_api_key,omitempty"`
	AnthropicModel  string `json:"anthropic_model"`

	// OpenAI (or any OpenAI-compatible host: OpenRouter, Fireworks, Together, Groq)
	OpenAIAPIKey  string `json:"openai_api_key,omitempty"`
	OpenAIBaseURL string `json:"openai_base_url"`
	OpenAIModel   string `json:"openai_model"`

	// Local GPU inference engine (MLX / vLLM / SGLang / llama-server / LM Studio / Ollama)
	LocalBaseURL           string `json:"local_base_url"`
	LocalAPIKey            string `json:"local_api_key,omitempty"`
	LocalModel             string `json:"local_model"`
	LocalOrchestratorModel string `json:"local_orchestrator_model"`
	// Optional dual-resident fast worker pool (:8081 3B) + macOS MLX speculative draft model
	LocalFastBaseURL string `json:"local_fast_base_url"`
	LocalFastModel   string `json:"local_fast_model"`
	LocalDraftModel  string `json:"local_draft_model"`
	// Optional additional local / LAN GPU worker pools (multi-GPU swarm routing)
	LocalWorkers []LocalWorkerConfig `json:"local_workers,omitempty"`

	// Optional explicit allowlist of directories that MCP file_paths may read.
	// When empty, reads are guarded by the built-in sensitive-path denylist.
	AllowedRoots []string `json:"allowed_roots,omitempty"`

	// AGENT.md policy injection scope: "local" (default, interactive local lanes only), "all" (interactive cloud + local), or "off"
	AgentMDScope            string `json:"agent_md_scope"`
	AgentMDInheritWorkspace bool   `json:"agent_md_inherit_workspace"`

	// AIMD Swarm Governor safeguards (automated hardware-aware concurrency control)
	SwarmGuardEnabled  bool `json:"swarm_guard_enabled"`
	SwarmMaxConcurrent int  `json:"swarm_max_concurrent"`  // 0 = Auto from hardware math
	SwarmMaxQueue      int  `json:"swarm_max_queue"`       // Max waiting swarm jobs (default 32)
	SwarmRAMCeilingPct int  `json:"swarm_ram_ceiling_pct"` // Live RAM/VRAM % brake (default 85)

	// Unexported provenance tracking so ephemeral env/dotenv API keys are never
	// persisted, and transient keychain read errors never wipe stored secrets.
	envGeminiKey     bool
	envGeminiVal     string
	envAnthropicKey  bool
	envAnthropicVal  string
	envOpenAIKey     bool
	envOpenAIVal     string
	envLocalKey      bool
	envLocalVal      string
	loadedSecrets    map[string]string
	legacySecrets    map[string]string
	keystoreLoadFail bool
}

// Clone returns a deep copy of Config with independent slices and secret maps
// so concurrent readers never race with normalization or Save().
func (c Config) Clone() Config {
	out := c
	if len(c.AllowedRoots) > 0 {
		out.AllowedRoots = make([]string, len(c.AllowedRoots))
		copy(out.AllowedRoots, c.AllowedRoots)
	} else {
		out.AllowedRoots = nil
	}
	if len(c.LocalWorkers) > 0 {
		out.LocalWorkers = make([]LocalWorkerConfig, len(c.LocalWorkers))
		for i, w := range c.LocalWorkers {
			out.LocalWorkers[i] = w
			if len(w.AllowedTiers) > 0 {
				out.LocalWorkers[i].AllowedTiers = make([]string, len(w.AllowedTiers))
				copy(out.LocalWorkers[i].AllowedTiers, w.AllowedTiers)
			} else {
				out.LocalWorkers[i].AllowedTiers = nil
			}
		}
	} else {
		out.LocalWorkers = nil
	}
	if len(c.loadedSecrets) > 0 {
		out.loadedSecrets = make(map[string]string, len(c.loadedSecrets))
		for k, v := range c.loadedSecrets {
			out.loadedSecrets[k] = v
		}
	} else {
		out.loadedSecrets = nil
	}
	if len(c.legacySecrets) > 0 {
		out.legacySecrets = make(map[string]string, len(c.legacySecrets))
		for k, v := range c.legacySecrets {
			out.legacySecrets[k] = v
		}
	} else {
		out.legacySecrets = nil
	}
	return out
}

func (c *Config) normalize() {
	c.DBPath = ExpandHome(c.DBPath)
	for i := range c.AllowedRoots {
		c.AllowedRoots[i] = ExpandHome(c.AllowedRoots[i])
	}
	c.CLIModel = strings.TrimSpace(c.CLIModel)
	c.GeminiAPIKey = strings.TrimSpace(c.GeminiAPIKey)
	c.GeminiModel = strings.TrimSpace(c.GeminiModel)
	c.AnthropicAPIKey = strings.TrimSpace(c.AnthropicAPIKey)
	c.AnthropicModel = strings.TrimSpace(c.AnthropicModel)
	c.OpenAIAPIKey = strings.TrimSpace(c.OpenAIAPIKey)
	c.OpenAIBaseURL = strings.TrimRight(strings.TrimSpace(c.OpenAIBaseURL), "/")
	c.OpenAIModel = strings.TrimSpace(c.OpenAIModel)
	c.LocalBaseURL = strings.TrimRight(strings.TrimSpace(c.LocalBaseURL), "/")
	c.LocalAPIKey = strings.TrimSpace(c.LocalAPIKey)
	c.LocalModel = strings.TrimSpace(c.LocalModel)
	c.LocalOrchestratorModel = strings.TrimSpace(c.LocalOrchestratorModel)
	c.LocalFastBaseURL = strings.TrimRight(strings.TrimSpace(c.LocalFastBaseURL), "/")
	c.LocalFastModel = strings.TrimSpace(c.LocalFastModel)
	c.LocalDraftModel = strings.TrimSpace(c.LocalDraftModel)
	normalizeLocalWorkers(c.LocalWorkers)
	c.OrchestratorProvider = NormalizeProvider(c.OrchestratorProvider)
	c.AgentMDScope = NormalizeAgentScope(c.AgentMDScope)
}

// ConfigPath returns ~/.ionmux/config.json (overridable via IONMUX_CONFIG_PATH).
func ConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("IONMUX_CONFIG_PATH")); p != "" {
		return ExpandHome(p)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "ionmux.config.json"
	}
	return filepath.Join(home, ".ionmux", "config.json")
}

// Unified swarm policy limits enforced consistently across config, env vars, TUI, and Swarm Monitor HTTP API.
const (
	SwarmMaxConcurrentCap = 32
	SwarmMinRAMCeiling    = 50
	SwarmMaxRAMCeiling    = 98
)

// CheckBlockedIP rejects link-local, unspecified, multicast, and cloud
// instance-metadata IP addresses (0.0.0.0, ::, 169.254.0.0/16, fe80::/10,
// AWS IMDSv2 fd00:ec2::254, Alibaba IMDS 100.100.100.200), while permitting
// loopback, RFC1918 LAN, Tailscale, and public endpoints.
func CheckBlockedIP(addr netip.Addr) error {
	u := addr.Unmap().WithZone("")
	if !u.IsValid() {
		return fmt.Errorf("invalid IP address")
	}
	if u.IsLinkLocalUnicast() || u.IsLinkLocalMulticast() || u.IsUnspecified() || u.IsMulticast() ||
		u.String() == "fd00:ec2::254" || u.String() == "100.100.100.200" {
		return fmt.Errorf("blocked IP address %s is not allowed", u)
	}
	return nil
}

// SafeDialControl is a net.Dialer.Control hook that enforces CheckBlockedIP on
// the resolved kernel socket address at connect time (defeating DNS rebinding).
func SafeDialControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("invalid dial address %q: %w", address, err)
	}
	return CheckBlockedIP(ap.Addr())
}

// ValidateHTTPBaseURL validates an optional API base URL (empty string is allowed).
func ValidateHTTPBaseURL(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.ContainsAny(s, "\r\n\t\x00 ") {
		return fmt.Errorf("invalid URL: contains whitespace or control characters")
	}
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid URL scheme %q (must be http or https)", u.Scheme)
	}
	rawHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	host := strings.TrimRight(rawHost, ".")
	if host == "" {
		return fmt.Errorf("invalid URL: missing host")
	}
	if u.User != nil {
		return fmt.Errorf("invalid URL: embedded credentials are not allowed")
	}
	if strings.ContainsAny(s, "?#") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("invalid URL: query parameters and fragments are not allowed")
	}
	if host == "metadata.google.internal" || host == "metadata.goog" || host == "metadata" || host == "fd00:ec2::254" {
		return fmt.Errorf("invalid URL: cloud metadata endpoints are not allowed")
	}
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		if berr := CheckBlockedIP(addr); berr != nil {
			return fmt.Errorf("invalid URL: %w", berr)
		}
		return nil
	}
	// Reject decimal/octal/hex/shorthand numeric IP obfuscations (e.g.
	// 2852039166, 0xa9fea9fe, 0251.0376.0251.0376, 0xa9.0xfe.0xa9.0xfe, 169.254.43518).
	if isSuspiciousNumericHost(host) {
		return fmt.Errorf("invalid URL: non-standard numeric host %q is not allowed", host)
	}
	return nil
}

func isSuspiciousNumericHost(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	for _, part := range parts {
		if part == "" {
			return true
		}
		if _, err := strconv.ParseUint(part, 0, 64); err != nil {
			return false
		}
	}
	return true
}

// Load reads defaults -> ~/.ionmux/config.json -> OS keyring -> ~/.ionmux/.env -> environment variables.
// Note: never auto-loads untrusted ./.env from the current working directory and never mutates os.Environ().
func Load() Config {
	home, _ := os.UserHomeDir()
	dotEnv := map[string]string{}
	if home != "" {
		dotEnv = readDotEnvMap(filepath.Join(home, ".ionmux", ".env"))
	}
	defaultDB := "ionmux.db"
	if home != "" {
		defaultDB = filepath.Join(home, ".ionmux", "ionmux.db")
	}

	defaultDraft := ""
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		defaultDraft = "mlx-community/Qwen2.5-Coder-0.5B-Instruct-4bit"
	}

	cfg := Config{
		Addr:                   "127.0.0.1:7777",
		DBPath:                 defaultDB,
		OrchestratorProvider:   "gemini",
		GeminiModel:            "gemini-2.5-flash",
		AnthropicModel:         "claude-sonnet-4-20250514",
		OpenAIBaseURL:          "https://api.openai.com/v1",
		OpenAIModel:            "gpt-4.1",
		LocalBaseURL:           "http://127.0.0.1:8080/v1",
		LocalAPIKey:            "local",
		LocalModel:             "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit",
		LocalOrchestratorModel: "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit",
		LocalFastBaseURL:       "http://127.0.0.1:8081/v1",
		LocalFastModel:         "mlx-community/Qwen2.5-Coder-3B-Instruct-4bit",
		LocalDraftModel:        defaultDraft,
		AgentMDScope:           "local",
		SwarmGuardEnabled:      true,
		SwarmMaxConcurrent:     0,
		SwarmMaxQueue:          32,
		SwarmRAMCeilingPct:     85,
	}

	// Overlay saved JSON config if present.
	cfgPath := ConfigPath()
	var legacySecrets map[string]string
	configFileMu.Lock()
	rawDisk, readErr := os.ReadFile(cfgPath)
	configFileMu.Unlock()
	if readErr == nil {
		type diskConfig struct {
			Config
			SwarmGuardEnabledPtr *bool `json:"swarm_guard_enabled"`
		}
		var savedDisk diskConfig
		if err := json.Unmarshal(rawDisk, &savedDisk); err != nil {
			fmt.Fprintf(os.Stderr, "ionmux: warning: ignoring corrupt %s: %v\n", cfgPath, err)
		} else {
			normalizeLocalWorkers(savedDisk.LocalWorkers)
			legacySecrets = extractConfigSecrets(savedDisk.Config)
			mergeNonEmpty(&cfg, savedDisk.Config)
			// Preserve default SwarmGuardEnabled=true when upgrading an older config.json
			// that did not yet contain the key; otherwise apply the explicit disk value
			// (since the outer pointer field shadows Config.SwarmGuardEnabled during unmarshal).
			if savedDisk.SwarmGuardEnabledPtr == nil {
				cfg.SwarmGuardEnabled = true
			} else {
				cfg.SwarmGuardEnabled = *savedDisk.SwarmGuardEnabledPtr
			}
		}
	}
	normalizeLocalWorkers(cfg.LocalWorkers)

	// Overlay encrypted per-key secrets from the OS-native keyring and
	// automatically migrate + scrub any legacy plaintext keys in config.json.
	workerAccts := workerSecretAccountsFor(cfg.LocalWorkers, false)
	storedSecrets, ksAvail, ksErr := loadSecretsForConfig(workerAccts)
	if ksErr != nil {
		cfg.keystoreLoadFail = true
		fmt.Fprintf(os.Stderr, "ionmux: warning: %v\n", ksErr)
	} else if ksAvail {
		if len(legacySecrets) > 0 {
			ks, _ := getKeystore()
			migratedAll := true
			for acct, val := range legacySecrets {
				if strings.TrimSpace(storedSecrets[acct]) == "" {
					if err := ks.Set(acct, val); err != nil {
						migratedAll = false
					} else {
						storedSecrets[acct] = val
					}
				}
			}
			if migratedAll {
				configFileMu.Lock()
				_ = scrubLegacyDiskJSON(cfgPath)
				configFileMu.Unlock()
			}
		}
		applySecrets(&cfg, storedSecrets)
		cfg.loadedSecrets = storedSecrets
	} else {
		// Keyring unavailable at Load() time (headless host or transient boot probe
		// failure): mark keystoreLoadFail so a later save after keyring recovery can
		// never wipe pre-existing OS keychain secrets this Config never observed.
		cfg.keystoreLoadFail = true
		if len(legacySecrets) > 0 {
			// Headless host without an OS keyring: track legacy plaintext keys so Save()
			// never silently wipes them without the user relocating them first.
			cfg.legacySecrets = legacySecrets
		}
	}

	// Overlay ~/.ionmux/.env (lower precedence) then process environment variables
	// without ever mutating global os.Environ().
	lookupEnv := func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s, true
			}
			return "", false
		}
		if v, ok := dotEnv[key]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
		return "", false
	}
	applyLookup := func(dst *string, key string) {
		if v, ok := lookupEnv(key); ok {
			*dst = v
		}
	}

	applyLookup(&cfg.Addr, "IONMUX_ADDR")
	applyLookup(&cfg.DBPath, "IONMUX_DB_PATH")
	applyLookup(&cfg.OrchestratorProvider, "IONMUX_ORCHESTRATOR")
	applyLookup(&cfg.CLIModel, "IONMUX_CLI_MODEL")
	if v, ok := lookupEnv("GEMINI_API_KEY"); ok {
		cfg.GeminiAPIKey = v
		cfg.envGeminiKey = true
		cfg.envGeminiVal = v
	}
	applyLookup(&cfg.GeminiModel, "GEMINI_MODEL")
	if v, ok := lookupEnv("ANTHROPIC_API_KEY"); ok {
		cfg.AnthropicAPIKey = v
		cfg.envAnthropicKey = true
		cfg.envAnthropicVal = v
	}
	applyLookup(&cfg.AnthropicModel, "ANTHROPIC_MODEL")
	if v, ok := lookupEnv("OPENAI_API_KEY"); ok {
		cfg.OpenAIAPIKey = v
		cfg.envOpenAIKey = true
		cfg.envOpenAIVal = v
	}
	applyLookup(&cfg.OpenAIBaseURL, "OPENAI_BASE_URL")
	applyLookup(&cfg.OpenAIModel, "OPENAI_MODEL")
	applyLookup(&cfg.LocalBaseURL, "LOCAL_BASE_URL")
	if v, ok := lookupEnv("LOCAL_API_KEY"); ok {
		cfg.LocalAPIKey = v
		cfg.envLocalKey = true
		cfg.envLocalVal = v
	}
	applyLookup(&cfg.LocalModel, "LOCAL_MODEL")
	applyLookup(&cfg.LocalOrchestratorModel, "LOCAL_ORCHESTRATOR_MODEL")
	applyLookup(&cfg.LocalFastBaseURL, "LOCAL_FAST_BASE_URL")
	applyLookup(&cfg.LocalFastModel, "LOCAL_FAST_MODEL")
	applyLookup(&cfg.LocalDraftModel, "LOCAL_DRAFT_MODEL")
	if v, ok := lookupEnv("IONMUX_ALLOWED_ROOTS"); ok {
		var roots []string
		for _, part := range filepath.SplitList(v) {
			if p := ExpandHome(part); p != "" {
				roots = append(roots, p)
			}
		}
		if len(roots) > 0 {
			cfg.AllowedRoots = roots
		}
	}
	applyLookup(&cfg.AgentMDScope, "IONMUX_AGENT_MD_SCOPE")
	if v, ok := lookupEnv("IONMUX_AGENT_MD_INHERIT_WORKSPACE"); ok {
		low := strings.ToLower(v)
		cfg.AgentMDInheritWorkspace = low == "1" || low == "true" || low == "yes" || low == "on"
	}
	if v, ok := lookupEnv("IONMUX_SWARM_GUARD"); ok {
		low := strings.ToLower(v)
		cfg.SwarmGuardEnabled = low == "1" || low == "true" || low == "yes" || low == "on"
	}
	if v, ok := lookupEnv("IONMUX_SWARM_MAX_CONCURRENT"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= SwarmMaxConcurrentCap {
			cfg.SwarmMaxConcurrent = n
		}
	}
	if v, ok := lookupEnv("IONMUX_SWARM_MAX_QUEUE"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 512 {
			cfg.SwarmMaxQueue = n
		}
	}
	if v, ok := lookupEnv("IONMUX_SWARM_RAM_CEILING"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= SwarmMinRAMCeiling && n <= SwarmMaxRAMCeiling {
			cfg.SwarmRAMCeilingPct = n
		}
	}

	cfg.normalize()
	return cfg
}

// Save persists non-secret settings to ~/.ionmux/config.json and changed API keys
// to the OS keyring. Callers needing refreshed in-memory keychain provenance
// should use SaveConfig instead.
func Save(cfg Config) (string, error) {
	_, p, err := SaveConfig(cfg)
	return p, err
}

// SaveConfig writes non-secret settings to ~/.ionmux/config.json (0600 inside a
// 0700 directory), persists changed API keys exclusively as per-key entries in
// the OS-native encrypted keyring, cleans up deleted/retargeted worker secrets,
// and returns the normalized Config with refreshed keychain provenance.
func SaveConfig(cfg Config) (Config, string, error) {
	configFileMu.Lock()
	defer configFileMu.Unlock()

	cfg = cfg.Clone()
	cfg.normalize()

	// Enforce SSRF / URL validation on every configured endpoint before persisting.
	for _, pair := range []struct{ label, raw string }{
		{"openai_base_url", cfg.OpenAIBaseURL},
		{"local_base_url", cfg.LocalBaseURL},
		{"local_fast_base_url", cfg.LocalFastBaseURL},
	} {
		if err := ValidateHTTPBaseURL(pair.raw); err != nil {
			return cfg, ConfigPath(), fmt.Errorf("%s: %w", pair.label, err)
		}
	}
	for i, wc := range cfg.LocalWorkers {
		if err := ValidateHTTPBaseURL(wc.BaseURL); err != nil {
			return cfg, ConfigPath(), fmt.Errorf("local_workers[%d].base_url: %w", i, err)
		}
	}

	p := ConfigPath()
	// Union worker keychain accounts from the new config, previously loaded secrets,
	// and the existing config.json on disk so removed or retargeted workers always
	// have their old keychain entries deleted instead of orphaned.
	acctSet := map[string]bool{}
	curWorkerAccts := map[string]bool{}
	prevDiskWorkerAccts := map[string]bool{}
	prevDiskCurrentAccts := map[string]bool{}
	for _, acct := range workerSecretAccountsFor(cfg.LocalWorkers, false) {
		acctSet[acct] = true
		curWorkerAccts[acct] = true
	}
	for k := range cfg.loadedSecrets {
		if strings.HasPrefix(k, "worker_") {
			acctSet[k] = true
		}
	}
	prevOpenAIURL := "https://api.openai.com/v1"
	prevLocalURL := "http://127.0.0.1:8080/v1"
	if rawPrev, err := os.ReadFile(p); err == nil {
		var prevDisk Config
		if json.Unmarshal(rawPrev, &prevDisk) == nil {
			if u := strings.TrimRight(strings.TrimSpace(prevDisk.OpenAIBaseURL), "/"); u != "" {
				prevOpenAIURL = u
			}
			if u := strings.TrimRight(strings.TrimSpace(prevDisk.LocalBaseURL), "/"); u != "" {
				prevLocalURL = u
			}
			normalizeLocalWorkers(prevDisk.LocalWorkers)
			for _, acct := range workerSecretAccountsFor(prevDisk.LocalWorkers, false) {
				prevDiskCurrentAccts[acct] = true
			}
			for _, acct := range workerSecretAccountsFor(prevDisk.LocalWorkers, true) {
				acctSet[acct] = true
				prevDiskWorkerAccts[acct] = true
			}
		}
	}
	curOpenAIURL := cfg.OpenAIBaseURL
	if curOpenAIURL == "" {
		curOpenAIURL = "https://api.openai.com/v1"
	}
	curLocalURL := cfg.LocalBaseURL
	if curLocalURL == "" {
		curLocalURL = "http://127.0.0.1:8080/v1"
	}
	openAIRetargeted := !strings.EqualFold(curOpenAIURL, prevOpenAIURL)
	localRetargeted := !strings.EqualFold(curLocalURL, prevLocalURL)
	hasRemovedWorker := false
	for acct := range prevDiskCurrentAccts {
		if !curWorkerAccts[acct] {
			hasRemovedWorker = true
			break
		}
	}

	workerAccts := make([]string, 0, len(acctSet))
	for acct := range acctSet {
		workerAccts = append(workerAccts, acct)
	}

	prevSecrets, ksAvail, ksErr := loadSecretsForConfig(workerAccts)
	if ksErr != nil || (!ksAvail && len(cfg.loadedSecrets) > 0) {
		// Never overwrite/delete OS keychain entries when a read failed transiently
		// or the keyring became unavailable mid-session; still diff against loaded
		// provenance so explicit clears or base-URL retargets fail closed.
		prevSecrets = cfg.loadedSecrets
	}
	if prevSecrets == nil {
		prevSecrets = map[string]string{}
	}

	desired := map[string]string{}
	resolveKey := func(acct, curVal string, fromEnv bool, envVal string) string {
		cur := strings.TrimSpace(curVal)
		if fromEnv && cur == envVal {
			if (acct == acctOpenAIKey && openAIRetargeted) || (acct == acctLocalKey && localRetargeted) {
				return ""
			}
			return strings.TrimSpace(prevSecrets[acct])
		}
		if acct == acctLocalKey && cur == "local" {
			return ""
		}
		return cur
	}
	if v := resolveKey(acctGeminiKey, cfg.GeminiAPIKey, cfg.envGeminiKey, cfg.envGeminiVal); v != "" {
		desired[acctGeminiKey] = v
	}
	if v := resolveKey(acctAnthropicKey, cfg.AnthropicAPIKey, cfg.envAnthropicKey, cfg.envAnthropicVal); v != "" {
		desired[acctAnthropicKey] = v
	}
	if v := resolveKey(acctOpenAIKey, cfg.OpenAIAPIKey, cfg.envOpenAIKey, cfg.envOpenAIVal); v != "" {
		desired[acctOpenAIKey] = v
	}
	if v := resolveKey(acctLocalKey, cfg.LocalAPIKey, cfg.envLocalKey, cfg.envLocalVal); v != "" {
		desired[acctLocalKey] = v
	}
	for _, w := range cfg.LocalWorkers {
		if w.ID != "" && strings.TrimSpace(w.APIKey) != "" {
			desired[workerSecretAccount(w.ID, w.BaseURL)] = strings.TrimSpace(w.APIKey)
		}
	}

	// On headless hosts with legacy plaintext keys still in config.json, refuse
	// Save() rather than silently wiping unmigrated user keys on an unrelated edit.
	if !ksAvail && len(cfg.legacySecrets) > 0 {
		envShadowed := map[string]bool{
			acctGeminiKey:    cfg.envGeminiKey && cfg.GeminiAPIKey == cfg.envGeminiVal,
			acctAnthropicKey: cfg.envAnthropicKey && cfg.AnthropicAPIKey == cfg.envAnthropicVal,
			acctOpenAIKey:    cfg.envOpenAIKey && cfg.OpenAIAPIKey == cfg.envOpenAIVal,
			acctLocalKey:     cfg.envLocalKey && cfg.LocalAPIKey == cfg.envLocalVal,
		}
		for acct := range cfg.legacySecrets {
			if desired[acct] != "" || envShadowed[acct] {
				return cfg, p, fmt.Errorf("%w: %s still contains unmigrated plaintext API keys; move them to environment variables or ~/.ionmux/.env before saving settings", ErrKeyringUnavailable, p)
			}
		}
	}

	// When the keyring exists but reading it errored (e.g., locked macOS Keychain)
	// or became unavailable mid-session after Load() populated secrets, fail closed
	// on any host retarget or worker removal even if loadedSecrets was empty/partial
	// so we never write a new URL or drop a worker while leaving old secrets behind.
	if ksErr != nil || (!ksAvail && len(cfg.loadedSecrets) > 0) {
		if (openAIRetargeted && desired[acctOpenAIKey] == "") || (localRetargeted && desired[acctLocalKey] == "") || hasRemovedWorker {
			if ksErr != nil {
				return cfg, p, fmt.Errorf("cannot retarget endpoint or remove worker while keyring read failed: %w", ksErr)
			}
			return cfg, p, ErrKeyringUnavailable
		}
	}

	// Determine exact per-key delta so unchanged keys are never needlessly rewritten
	// and transient read errors cannot wipe existing keys.
	allAccts := map[string]bool{}
	for k := range prevSecrets {
		allAccts[k] = true
	}
	for k := range desired {
		allAccts[k] = true
	}
	toSet := map[string]string{}
	toDelete := []string{}
	for acct := range allAccts {
		oldVal := prevSecrets[acct]
		newVal := desired[acct]
		if oldVal == newVal {
			continue
		}
		if newVal != "" {
			toSet[acct] = newVal
		} else {
			// Only delete a keychain secret when:
			//  1. This Config cleanly loaded that secret (explicit user clear), OR
			//  2. It belonged to a LocalWorker removed/retargeted from config.json, OR
			//  3. The user retargeted OpenAIBaseURL/LocalBaseURL without a new key
			//     (never re-attach an old host's API key to a different endpoint).
			// Never wipe unrelated secrets saved by another process or hidden at boot.
			hadProvenance := !cfg.keystoreLoadFail && cfg.loadedSecrets[acct] != ""
			removedWorker := strings.HasPrefix(acct, "worker_") && prevDiskWorkerAccts[acct] && !curWorkerAccts[acct]
			retargetedHost := (acct == acctOpenAIKey && openAIRetargeted) || (acct == acctLocalKey && localRetargeted)
			if hadProvenance || removedWorker || retargetedHost {
				toDelete = append(toDelete, acct)
			}
		}
	}

	if len(toSet) > 0 || len(toDelete) > 0 {
		if ksErr != nil {
			return cfg, p, fmt.Errorf("cannot update API keys while keyring read failed: %w", ksErr)
		}
		if !ksAvail {
			return cfg, p, ErrKeyringUnavailable
		}
		ks, _ := getKeystore()
		for acct, val := range toSet {
			if err := ks.Set(acct, val); err != nil {
				return cfg, p, err
			}
		}
		for _, acct := range toDelete {
			if err := ks.Delete(acct); err != nil {
				return cfg, p, err
			}
		}
	}

	toWrite := cfg.Clone()
	scrubConfigSecrets(&toWrite)
	b, err := json.MarshalIndent(toWrite, "", "  ")
	if err != nil {
		return cfg, p, err
	}
	if err := AtomicWriteFile(p, append(b, '\n'), 0o600); err != nil {
		return cfg, p, err
	}

	// Refresh in-memory keychain provenance so recovering from a boot-time locked
	// keychain allows subsequent key edits/deletions without restarting ionmux.
	if ksAvail && ksErr == nil {
		updated := make(map[string]string, len(prevSecrets)+len(toSet))
		for k, v := range prevSecrets {
			updated[k] = v
		}
		for k, v := range toSet {
			updated[k] = v
		}
		for _, k := range toDelete {
			delete(updated, k)
		}
		cfg.loadedSecrets = updated
		cfg.legacySecrets = nil
		cfg.keystoreLoadFail = false
		restoreUnlockedSecrets(&cfg, updated)
	} else if !ksAvail {
		cfg.legacySecrets = nil
	}

	return cfg, p, nil
}

func restoreUnlockedSecrets(dst *Config, secrets map[string]string) {
	if !dst.envGeminiKey && dst.GeminiAPIKey == "" {
		setIf(&dst.GeminiAPIKey, secrets[acctGeminiKey])
	}
	if !dst.envAnthropicKey && dst.AnthropicAPIKey == "" {
		setIf(&dst.AnthropicAPIKey, secrets[acctAnthropicKey])
	}
	if !dst.envOpenAIKey && dst.OpenAIAPIKey == "" {
		setIf(&dst.OpenAIAPIKey, secrets[acctOpenAIKey])
	}
	if !dst.envLocalKey && (dst.LocalAPIKey == "" || dst.LocalAPIKey == "local") {
		setIf(&dst.LocalAPIKey, secrets[acctLocalKey])
	}
	for i := range dst.LocalWorkers {
		if dst.LocalWorkers[i].APIKey == "" && dst.LocalWorkers[i].ID != "" {
			setIf(&dst.LocalWorkers[i].APIKey, secrets[workerSecretAccount(dst.LocalWorkers[i].ID, dst.LocalWorkers[i].BaseURL)])
		}
	}
}

func workerSecretAccountsFor(workers []LocalWorkerConfig, includeLegacy bool) []string {
	out := make([]string, 0, len(workers)*2)
	for _, w := range workers {
		id := strings.TrimSpace(w.ID)
		if id == "" {
			continue
		}
		out = append(out, workerSecretAccount(id, w.BaseURL))
		if includeLegacy {
			out = append(out, legacyWorkerSecretAccount(id))
		}
	}
	return out
}

// scrubLegacyDiskJSON re-reads p under configFileMu and removes ONLY secret
// keys so concurrent non-secret edits are never clobbered.
func scrubLegacyDiskJSON(p string) error {
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return err
	}
	delete(doc, "gemini_api_key")
	delete(doc, "anthropic_api_key")
	delete(doc, "openai_api_key")
	if locKey, ok := doc["local_api_key"].(string); ok && strings.TrimSpace(locKey) != "local" {
		delete(doc, "local_api_key")
	}
	if workers, ok := doc["local_workers"].([]any); ok {
		for _, item := range workers {
			if wm, ok := item.(map[string]any); ok {
				delete(wm, "api_key")
			}
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWriteFile(p, append(b, '\n'), 0o600)
}

func extractConfigSecrets(c Config) map[string]string {
	out := map[string]string{}
	if v := strings.TrimSpace(c.GeminiAPIKey); v != "" {
		out[acctGeminiKey] = v
	}
	if v := strings.TrimSpace(c.AnthropicAPIKey); v != "" {
		out[acctAnthropicKey] = v
	}
	if v := strings.TrimSpace(c.OpenAIAPIKey); v != "" {
		out[acctOpenAIKey] = v
	}
	if v := strings.TrimSpace(c.LocalAPIKey); v != "" && v != "local" {
		out[acctLocalKey] = v
	}
	for _, w := range c.LocalWorkers {
		if strings.TrimSpace(w.ID) != "" && strings.TrimSpace(w.APIKey) != "" {
			out[workerSecretAccount(w.ID, w.BaseURL)] = strings.TrimSpace(w.APIKey)
		}
	}
	return out
}

func applySecrets(dst *Config, secrets map[string]string) {
	setIf(&dst.GeminiAPIKey, secrets[acctGeminiKey])
	setIf(&dst.AnthropicAPIKey, secrets[acctAnthropicKey])
	setIf(&dst.OpenAIAPIKey, secrets[acctOpenAIKey])
	setIf(&dst.LocalAPIKey, secrets[acctLocalKey])
	for i := range dst.LocalWorkers {
		if id := strings.TrimSpace(dst.LocalWorkers[i].ID); id != "" {
			setIf(&dst.LocalWorkers[i].APIKey, secrets[workerSecretAccount(id, dst.LocalWorkers[i].BaseURL)])
		}
	}
}

func scrubConfigSecrets(c *Config) {
	c.GeminiAPIKey = ""
	c.AnthropicAPIKey = ""
	c.OpenAIAPIKey = ""
	c.LocalAPIKey = ""
	if len(c.LocalWorkers) > 0 {
		clean := make([]LocalWorkerConfig, len(c.LocalWorkers))
		copy(clean, c.LocalWorkers)
		for i := range clean {
			clean[i].APIKey = ""
		}
		c.LocalWorkers = clean
	}
}

// NormalizeProvider ensures OrchestratorProvider is one of the supported REST, local, or official CLI bridge providers.
func NormalizeProvider(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "anthropic", "claude":
		return "anthropic"
	case "openai", "gpt":
		return "openai"
	case "local", "mlx", "ollama":
		return "local"
	case "cli-agy", "agy":
		return "cli-agy"
	case "cli-claude", "claude-cli":
		return "cli-claude"
	case "cli-codex", "codex", "codex-cli":
		return "cli-codex"
	case "cli-gemini", "gemini-cli":
		return "cli-gemini"
	default:
		return "gemini"
	}
}

// NormalizeAgentScope canonicalizes AGENT.md injection scope ("local" | "all" | "off").
func NormalizeAgentScope(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "all", "both", "global":
		return "all"
	case "off", "none", "disabled":
		return "off"
	default:
		return "local"
	}
}

// MaskSecret redacts an API key for safe display without leaking most characters.
func MaskSecret(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 8 {
		return "••••"
	}
	if len(r) <= 12 {
		return string(r[:2]) + "••••" + string(r[len(r)-2:])
	}
	return string(r[:4]) + "••••" + string(r[len(r)-4:])
}

func mergeNonEmpty(dst *Config, src Config) {
	setIf(&dst.Addr, src.Addr)
	setIf(&dst.DBPath, src.DBPath)
	setIf(&dst.OrchestratorProvider, src.OrchestratorProvider)
	setIf(&dst.CLIModel, src.CLIModel)
	setIf(&dst.GeminiAPIKey, src.GeminiAPIKey)
	setIf(&dst.GeminiModel, src.GeminiModel)
	setIf(&dst.AnthropicAPIKey, src.AnthropicAPIKey)
	setIf(&dst.AnthropicModel, src.AnthropicModel)
	setIf(&dst.OpenAIAPIKey, src.OpenAIAPIKey)
	setIf(&dst.OpenAIBaseURL, src.OpenAIBaseURL)
	setIf(&dst.OpenAIModel, src.OpenAIModel)
	setIf(&dst.LocalBaseURL, src.LocalBaseURL)
	setIf(&dst.LocalAPIKey, src.LocalAPIKey)
	setIf(&dst.LocalModel, src.LocalModel)
	setIf(&dst.LocalOrchestratorModel, src.LocalOrchestratorModel)
	setIf(&dst.LocalFastBaseURL, src.LocalFastBaseURL)
	setIf(&dst.LocalFastModel, src.LocalFastModel)
	setIf(&dst.LocalDraftModel, src.LocalDraftModel)
	setIf(&dst.AgentMDScope, src.AgentMDScope)
	dst.AgentMDInheritWorkspace = src.AgentMDInheritWorkspace
	dst.SwarmGuardEnabled = src.SwarmGuardEnabled
	if src.SwarmMaxConcurrent >= 0 {
		dst.SwarmMaxConcurrent = src.SwarmMaxConcurrent
	}
	if src.SwarmMaxQueue > 0 {
		dst.SwarmMaxQueue = src.SwarmMaxQueue
	}
	if src.SwarmRAMCeilingPct >= 50 && src.SwarmRAMCeilingPct <= 99 {
		dst.SwarmRAMCeilingPct = src.SwarmRAMCeilingPct
	}
	if len(src.LocalWorkers) > 0 {
		dst.LocalWorkers = make([]LocalWorkerConfig, len(src.LocalWorkers))
		for i, w := range src.LocalWorkers {
			dst.LocalWorkers[i] = w
			if len(w.AllowedTiers) > 0 {
				dst.LocalWorkers[i].AllowedTiers = make([]string, len(w.AllowedTiers))
				copy(dst.LocalWorkers[i].AllowedTiers, w.AllowedTiers)
			}
		}
	}
	if len(src.AllowedRoots) > 0 {
		dst.AllowedRoots = make([]string, len(src.AllowedRoots))
		copy(dst.AllowedRoots, src.AllowedRoots)
	}
}

func normalizeLocalWorkers(ws []LocalWorkerConfig) {
	seen := make(map[string]int, len(ws))
	for i := range ws {
		id := strings.TrimSpace(ws[i].ID)
		if id == "" {
			id = fmt.Sprintf("worker-%d", i+1)
		}
		base := id
		for n := 2; seen[id] > 0; n++ {
			id = fmt.Sprintf("%s-%d", base, n)
		}
		seen[id] = 1
		ws[i].ID = id
		ws[i].BaseURL = strings.TrimRight(strings.TrimSpace(ws[i].BaseURL), "/")
		ws[i].APIKey = strings.TrimSpace(ws[i].APIKey)
		ws[i].Model = strings.TrimSpace(ws[i].Model)
	}
}

func setIf(dst *string, val string) {
	if v := strings.TrimSpace(val); v != "" {
		*dst = v
	}
}

// readDotEnvMap parses an optional ~/.ionmux/.env file into a local map without
// ever mutating global os.Environ() (so child CLI processes never inherit keys).
func readDotEnvMap(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = stripMatchingQuotes(strings.TrimSpace(v))
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func stripMatchingQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
