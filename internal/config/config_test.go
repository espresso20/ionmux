package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ionmux-config-test-*")
	if err != nil {
		_, _ = os.Stderr.WriteString("TestMain MkdirTemp: " + err.Error() + "\n")
		os.Exit(1)
	}
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("APPDATA", tmp)
	_ = os.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
	_ = os.Setenv("IONMUX_KEYSTORE", "off")
	for _, k := range []string{
		"IONMUX_ADDR", "IONMUX_DB_PATH", "IONMUX_ORCHESTRATOR", "IONMUX_CLI_MODEL",
		"GEMINI_API_KEY", "GEMINI_MODEL", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL",
		"LOCAL_BASE_URL", "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_ORCHESTRATOR_MODEL",
		"LOCAL_FAST_BASE_URL", "LOCAL_FAST_MODEL", "LOCAL_DRAFT_MODEL",
		"IONMUX_ALLOWED_ROOTS", "IONMUX_AGENT_MD_SCOPE", "IONMUX_AGENT_MD_INHERIT_WORKSPACE",
		"IONMUX_SWARM_GUARD", "IONMUX_SWARM_MAX_CONCURRENT", "IONMUX_SWARM_MAX_QUEUE", "IONMUX_SWARM_RAM_CEILING",
	} {
		_ = os.Unsetenv(k)
	}
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

type memKeystore struct {
	mu      sync.Mutex
	data    map[string]string
	failGet error
	unavail bool
}

func (m *memKeystore) Name() string { return "Test Memory Keychain" }
func (m *memKeystore) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.unavail
}
func (m *memKeystore) Get(account string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failGet != nil {
		return "", m.failGet
	}
	return m.data[account], nil
}
func (m *memKeystore) Set(account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string]string{}
	}
	m.data[account] = secret
	return nil
}
func (m *memKeystore) Delete(account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, account)
	return nil
}

func useMemoryKeystore(t *testing.T) *memKeystore {
	t.Helper()
	t.Setenv("IONMUX_KEYSTORE", "")
	mk := &memKeystore{data: map[string]string{}}
	keystoreMu.Lock()
	prev := activeKeystore
	activeKeystore = mk
	keystoreMu.Unlock()
	invalidateAvailCache()
	t.Cleanup(func() {
		keystoreMu.Lock()
		activeKeystore = prev
		keystoreMu.Unlock()
		invalidateAvailCache()
	})
	return mk
}

func TestLoad(t *testing.T) {
	t.Run("defaults and tilde expansion", func(t *testing.T) {
		useMemoryKeystore(t)
		tmp := t.TempDir()
		origWD, _ := os.Getwd()
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		_ = os.Chdir(tmp)

		t.Setenv("HOME", tmp)
		t.Setenv("USERPROFILE", tmp)
		t.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
		for _, k := range []string{"IONMUX_ADDR", "IONMUX_DB_PATH", "IONMUX_ORCHESTRATOR", "GEMINI_API_KEY", "GEMINI_MODEL", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "LOCAL_BASE_URL", "LOCAL_API_KEY", "LOCAL_MODEL"} {
			t.Setenv(k, "")
		}

		cfg := Load()
		if cfg.Addr != "127.0.0.1:7777" {
			t.Errorf("expected Addr 127.0.0.1:7777, got %s", cfg.Addr)
		}
		wantDB := filepath.Join(tmp, ".ionmux", "ionmux.db")
		if cfg.DBPath != wantDB {
			t.Errorf("expected DBPath %s, got %s", wantDB, cfg.DBPath)
		}
		if cfg.GeminiModel != "gemini-2.5-flash" {
			t.Errorf("expected GeminiModel gemini-2.5-flash, got %s", cfg.GeminiModel)
		}
		// Tilde path expansion on IONMUX_DB_PATH must resolve under HOME, not literal "./~".
		t.Setenv("IONMUX_DB_PATH", "~/.ionmux/custom.db")
		cfg2 := Load()
		if cfg2.DBPath != filepath.Join(tmp, ".ionmux", "custom.db") {
			t.Fatalf("expected expanded DBPath, got %q", cfg2.DBPath)
		}
	})

	t.Run("env var overrides and trailing slash trim", func(t *testing.T) {
		useMemoryKeystore(t)
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		t.Setenv("USERPROFILE", tmp)
		t.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
		t.Setenv("IONMUX_ADDR", "1.2.3.4:8080")
		t.Setenv("IONMUX_DB_PATH", "/tmp/ionmux.db")
		t.Setenv("GEMINI_API_KEY", "api_key")
		t.Setenv("GEMINI_MODEL", "model_name")
		t.Setenv("LOCAL_BASE_URL", "http://localhost:9090/v1/")
		t.Setenv("LOCAL_API_KEY", "secret")
		t.Setenv("LOCAL_MODEL", "custom-model")

		cfg := Load()
		if cfg.Addr != "1.2.3.4:8080" || cfg.DBPath != "/tmp/ionmux.db" || cfg.GeminiAPIKey != "api_key" ||
			cfg.GeminiModel != "model_name" || cfg.LocalBaseURL != "http://localhost:9090/v1" ||
			cfg.LocalAPIKey != "secret" || cfg.LocalModel != "custom-model" {
			t.Fatalf("unexpected overridden config: %+v", cfg)
		}
	})

	t.Run("readDotEnvMap handles comments, matching quotes, and never mutates os.Environ", func(t *testing.T) {
		dir := t.TempDir()
		dotEnvPath := filepath.Join(dir, ".env")
		content := "# comment line\nIONMUX_ADDR=\"0.0.0.0:9999\"\nLOCAL_MODEL='qwen-14b'\nGEMINI_API_KEY=\"key-ending-in-quote'\"\n"
		if err := os.WriteFile(dotEnvPath, []byte(content), 0o644); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		t.Setenv("IONMUX_ADDR", "")
		m := readDotEnvMap(dotEnvPath)
		if m["IONMUX_ADDR"] != "0.0.0.0:9999" || m["LOCAL_MODEL"] != "qwen-14b" || m["GEMINI_API_KEY"] != "key-ending-in-quote'" {
			t.Fatalf("unexpected dotenv map: %+v", m)
		}
		if os.Getenv("IONMUX_ADDR") != "" {
			t.Fatalf("readDotEnvMap mutated global os.Environ")
		}
	})

	t.Run("Save and Load stores per-key secrets in keychain and never plaintext config.json", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("IONMUX_ORCHESTRATOR", "")
		t.Setenv("ANTHROPIC_API_KEY", "")

		savedPath, err := Save(Config{
			OrchestratorProvider: "anthropic",
			AnthropicAPIKey:      "sk-ant-1234567890abcd",
			AnthropicModel:       "claude-sonnet-4-20250514",
			LocalWorkers: []LocalWorkerConfig{
				{BaseURL: "http://192.168.1.50:8000/v1", APIKey: "wk-secret-1", Model: "qwen-32b"},
			},
		})
		if err != nil || savedPath != cfgPath {
			t.Fatalf("Save failed: path=%s err=%v", savedPath, err)
		}
		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat config.json: %v", err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 permissions on config.json, got %v", info.Mode().Perm())
		}
		rawDisk, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(rawDisk), "sk-ant-1234567890abcd") || strings.Contains(string(rawDisk), "wk-secret-1") {
			t.Fatalf("plaintext API key leaked into config.json: %s", string(rawDisk))
		}
		if got, _ := mk.Get(acctAnthropicKey); got != "sk-ant-1234567890abcd" {
			t.Fatalf("expected per-key anthropic secret in keychain, got %q", got)
		}
		if got, _ := mk.Get(workerSecretAccount("worker-1", "http://192.168.1.50:8000/v1")); got != "wk-secret-1" {
			t.Fatalf("expected nameless worker normalized to worker-1 and stored in keychain, got %q", got)
		}

		loaded := Load()
		if loaded.OrchestratorProvider != "anthropic" || loaded.AnthropicAPIKey != "sk-ant-1234567890abcd" {
			t.Fatalf("unexpected loaded config: %+v", loaded)
		}
		if len(loaded.LocalWorkers) != 1 || loaded.LocalWorkers[0].APIKey != "wk-secret-1" {
			t.Fatalf("expected worker API key loaded from keychain, got %+v", loaded.LocalWorkers)
		}
		if mask := MaskSecret(loaded.AnthropicAPIKey); mask != "sk-a••••abcd" {
			t.Fatalf("unexpected mask: %q", mask)
		}
	})

	t.Run("Load legacy plaintext migration preserves omitted SwarmGuardEnabled=true across reload", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("OPENAI_API_KEY", "")

		// Legacy v0.6 config with plaintext keys and NO swarm_guard_enabled field.
		legacyJSON := `{"orchestrator_provider":"gemini","gemini_api_key":"AIzaLegacyPlaintextKey12345","openai_api_key":"sk-legacy-openai-999"}`
		if err := os.WriteFile(cfgPath, []byte(legacyJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		first := Load()
		if !first.SwarmGuardEnabled || first.GeminiAPIKey != "AIzaLegacyPlaintextKey12345" {
			t.Fatalf("first Load mismatch: %+v", first)
		}
		afterDisk, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(afterDisk), "AIzaLegacyPlaintextKey12345") || strings.Contains(string(afterDisk), "sk-legacy-openai-999") {
			t.Fatalf("legacy plaintext keys not scrubbed: %s", string(afterDisk))
		}
		// Second Load MUST still have SwarmGuardEnabled == true (not overwritten to false!).
		second := Load()
		if !second.SwarmGuardEnabled {
			t.Fatalf("legacy migration silently disabled SwarmGuardEnabled on reload! disk=%s", string(afterDisk))
		}
		// Explicit true and false round-trips through Save -> Load.
		second.SwarmGuardEnabled = true
		if _, err := Save(second); err != nil {
			t.Fatal(err)
		}
		if got := Load(); !got.SwarmGuardEnabled {
			t.Fatalf("explicit SwarmGuardEnabled=true was lost on reload")
		}
		second.SwarmGuardEnabled = false
		if _, err := Save(second); err != nil {
			t.Fatal(err)
		}
		if got := Load(); got.SwarmGuardEnabled {
			t.Fatalf("explicit SwarmGuardEnabled=false was lost on reload")
		}
		if got, _ := mk.Get(acctGeminiKey); got != "AIzaLegacyPlaintextKey12345" {
			t.Fatalf("legacy key missing from per-key keychain: %q", got)
		}
	})

	t.Run("Transient keychain read failure never wipes existing stored keys on unrelated Save", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("GEMINI_API_KEY", "")

		_ = mk.Set(acctGeminiKey, "AIzaPreciousKey99999")
		mk.failGet = errors.New("keychain locked")
		cfg := Load()
		if !cfg.keystoreLoadFail || cfg.GeminiAPIKey != "" {
			t.Fatalf("expected keystoreLoadFail=true on locked keychain")
		}
		// Keychain unlocks later; unrelated non-secret Save must NOT wipe AIzaPreciousKey99999!
		mk.failGet = nil
		cfg.AgentMDScope = "all"
		if _, err := Save(cfg); err != nil {
			t.Fatalf("unrelated non-secret Save failed: %v", err)
		}
		if got, _ := mk.Get(acctGeminiKey); got != "AIzaPreciousKey99999" {
			t.Fatalf("transient keychain read error wiped stored key! got %q", got)
		}
	})

	t.Run("SaveConfig recovers from boot keystoreLoadFail so subsequent key clear deletes keychain entry", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("GEMINI_API_KEY", "")

		_ = mk.Set(acctGeminiKey, "AIzaBootKey11111")
		mk.failGet = errors.New("keychain locked")
		cfg := Load()
		if !cfg.keystoreLoadFail {
			t.Fatalf("expected keystoreLoadFail=true")
		}
		// Unlock keychain -> unrelated Save preserves key AND refreshes provenance.
		mk.failGet = nil
		cfg.AgentMDScope = "all"
		saved1, _, err := SaveConfig(cfg)
		if err != nil {
			t.Fatalf("first SaveConfig: %v", err)
		}
		if saved1.keystoreLoadFail || saved1.GeminiAPIKey != "AIzaBootKey11111" {
			t.Fatalf("expected keystoreLoadFail cleared and unlocked key restored, got %+v", saved1)
		}
		// Now explicitly clearing the key must delete it from keychain without restart.
		saved1.GeminiAPIKey = ""
		if _, _, err := SaveConfig(saved1); err != nil {
			t.Fatalf("second SaveConfig (clear): %v", err)
		}
		if got, _ := mk.Get(acctGeminiKey); got != "" {
			t.Fatalf("expected key deleted after recovery, still got %q", got)
		}
	})

	t.Run("Headless Save refuses to silently wipe unmigrated legacy plaintext keys", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("IONMUX_KEYSTORE", "off")
		t.Setenv("GEMINI_API_KEY", "")
		invalidateAvailCache()

		legacyJSON := `{"orchestrator_provider":"gemini","gemini_api_key":"AIzaHeadlessLegacy999"}`
		if err := os.WriteFile(cfgPath, []byte(legacyJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := Load()
		cfg.AgentMDScope = "all"
		if _, err := Save(cfg); !errors.Is(err, ErrKeyringUnavailable) {
			t.Fatalf("expected ErrKeyringUnavailable protecting unmigrated legacy keys, got %v", err)
		}
		// Legacy config.json must remain intact (not silently wiped!).
		raw, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(raw), "AIzaHeadlessLegacy999") {
			t.Fatalf("headless legacy key was destroyed despite refused Save!")
		}
	})

	t.Run("Worker removal and retargeting deletes old keychain key and never leaks across hosts", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)

		cfg1, _, err := SaveConfig(Config{
			LocalWorkers: []LocalWorkerConfig{
				{BaseURL: "http://192.168.1.50:8000/v1", APIKey: "secret-host-a", Model: "m1"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		acctA := workerSecretAccount("worker-1", "http://192.168.1.50:8000/v1")
		if got, _ := mk.Get(acctA); got != "secret-host-a" {
			t.Fatalf("expected host A secret stored, got %q", got)
		}

		// Retarget worker-1 to host B without an API key -> old key deleted, never loaded for host B.
		cfg1.LocalWorkers = []LocalWorkerConfig{
			{BaseURL: "http://192.168.1.60:8000/v1", Model: "m2"},
		}
		if _, _, err := SaveConfig(cfg1); err != nil {
			t.Fatal(err)
		}
		if got, _ := mk.Get(acctA); got != "" {
			t.Fatalf("old worker keychain entry was orphaned: %q", got)
		}
		reloaded := Load()
		if len(reloaded.LocalWorkers) != 1 || reloaded.LocalWorkers[0].APIKey != "" {
			t.Fatalf("host A secret leaked to host B: %+v", reloaded.LocalWorkers)
		}
	})

	t.Run("Clone isolates slices and maps from concurrent Save mutation", func(t *testing.T) {
		orig := Config{
			AllowedRoots: []string{"~/proj"},
			LocalWorkers: []LocalWorkerConfig{{ID: "w1", BaseURL: "http://127.0.0.1:9000/v1/", AllowedTiers: []string{"code"}}},
		}
		cp := orig.Clone()
		cp.AllowedRoots[0] = "/mutated"
		cp.LocalWorkers[0].BaseURL = "http://other"
		cp.LocalWorkers[0].AllowedTiers[0] = "fast"
		if orig.AllowedRoots[0] != "~/proj" || orig.LocalWorkers[0].BaseURL != "http://127.0.0.1:9000/v1/" || orig.LocalWorkers[0].AllowedTiers[0] != "code" {
			t.Fatalf("Clone shared backing arrays with original: %+v", orig)
		}
	})

	t.Run("Save refuses new plaintext keys when OS keyring is unavailable", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("IONMUX_KEYSTORE", "off")
		invalidateAvailCache()

		if _, err := Save(Config{OrchestratorProvider: "local", LocalModel: "qwen-7b"}); err != nil {
			t.Fatalf("expected non-secret Save to succeed without keyring: %v", err)
		}
		if _, err := Save(Config{OrchestratorProvider: "openai", OpenAIAPIKey: "sk-must-not-hit-disk"}); !errors.Is(err, ErrKeyringUnavailable) {
			t.Fatalf("expected ErrKeyringUnavailable, got %v", err)
		}
		raw, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(raw), "sk-must-not-hit-disk") {
			t.Fatalf("secret leaked to config.json despite refused save: %s", string(raw))
		}
	})

	t.Run("Save never persists ephemeral env-var API keys to keychain or disk", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		t.Setenv("GEMINI_API_KEY", "ephemeral-secret-env-key")
		t.Setenv("OPENAI_API_KEY", "ephemeral-openai-env-key")

		cfg := Load()
		cfg.AgentMDScope = "all"
		if _, err := Save(cfg); err != nil {
			t.Fatalf("Save: %v", err)
		}
		raw, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(raw), "ephemeral-secret-env-key") || strings.Contains(string(raw), "ephemeral-openai-env-key") {
			t.Fatalf("ephemeral env API keys leaked to disk config.json: %s", string(raw))
		}
		if got, _ := mk.Get(acctGeminiKey); got != "" {
			t.Fatalf("ephemeral env API key leaked into keychain: %q", got)
		}
	})

	t.Run("encodeCLISecret and decodeCLISecret round-trip and reject corrupt base64", func(t *testing.T) {
		secret := "sk-weird \"quotes\" \\backslash\nnewline"
		enc := encodeCLISecret(secret)
		dec, err := decodeCLISecret(enc)
		if err != nil || dec != secret {
			t.Fatalf("round-trip failed: dec=%q err=%v", dec, err)
		}
		if _, err := decodeCLISecret("b64v1:!!!not-valid-base64!!!"); err == nil {
			t.Fatalf("expected error on corrupt b64v1 payload")
		}
	})

	t.Run("ValidateHTTPBaseURL rejects SSRF metadata IPs, numeric IPs, query/fragment, and userinfo", func(t *testing.T) {
		for _, okURL := range []string{"", "http://127.0.0.1:8080/v1", "https://api.openai.com/v1", "http://192.168.1.50:8000/v1"} {
			if err := ValidateHTTPBaseURL(okURL); err != nil {
				t.Fatalf("valid URL %q rejected: %v", okURL, err)
			}
		}
		for _, bad := range []string{
			"file:///etc/passwd",
			"javascript:alert(1)",
			"http://user:pass@evil.com/v1",
			"http://",
			"http://host\r\nX-Hdr: 1",
			"http://127.0.0.1:8080/v1?x=1",
			"http://127.0.0.1:8080/v1?",
			"http://127.0.0.1:8080/v1#frag",
			"http://127.0.0.1:8080/v1#",
			"http://169.254.169.254/latest/meta-data",
			"http://169.254.170.2/v2/credentials",
			"http://[::ffff:169.254.169.254]/v1",
			"http://[fe80::1]/v1",
			"http://[fd00:ec2::254]/v1",
			"http://[fd00:ec2::254%25en0]/v1",
			"http://metadata.goog/v1",
			"http://metadata.goog./v1",
			"http://metadata.google.internal./v1",
			"http://2852039166/v1",
			"http://0xa9fea9fe/v1",
			"http://0251.0376.0251.0376/v1",
			"http://0xa9.0xfe.0xa9.0xfe/v1",
			"http://169.254.43518/v1",
		} {
			if err := ValidateHTTPBaseURL(bad); err == nil {
				t.Fatalf("expected %q to be rejected", bad)
			}
		}
		// Dial-time IP enforcement blocks metadata/link-local even after DNS resolution.
		for _, blocked := range []string{"169.254.169.254:80", "[fe80::1]:80", "[fd00:ec2::254]:80", "[::ffff:169.254.169.254]:80"} {
			if err := SafeDialControl("tcp", blocked, nil); err == nil {
				t.Fatalf("SafeDialControl should block %s", blocked)
			}
		}
		for _, allowed := range []string{"127.0.0.1:8080", "192.168.1.50:8000", "8.8.8.8:443"} {
			if err := SafeDialControl("tcp", allowed, nil); err != nil {
				t.Fatalf("SafeDialControl rejected valid %s: %v", allowed, err)
			}
		}
	})

	t.Run("transient keyring unavailability at boot never wipes secrets on later save", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		mk.data[acctGeminiKey] = "sk-preexisting-gemini"
		mk.data[acctOpenAIKey] = "sk-preexisting-openai"
		mk.unavail = true
		invalidateAvailCache()

		cfgPath := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)
		bootCfg := Load()
		if bootCfg.GeminiAPIKey != "" {
			t.Fatalf("expected empty key while keyring unavailable at boot")
		}

		// Keyring becomes available later; unrelated non-secret save must preserve all keys!
		mk.mu.Lock()
		mk.unavail = false
		mk.mu.Unlock()
		invalidateAvailCache()

		bootCfg.AgentMDScope = "all"
		saved, _, err := SaveConfig(bootCfg)
		if err != nil {
			t.Fatalf("SaveConfig after recovery: %v", err)
		}
		if got, _ := mk.Get(acctGeminiKey); got != "sk-preexisting-gemini" {
			t.Fatalf("Gemini key wiped after boot-time keyring recovery: got %q", got)
		}
		if got, _ := mk.Get(acctOpenAIKey); got != "sk-preexisting-openai" {
			t.Fatalf("OpenAI key wiped after boot-time keyring recovery: got %q", got)
		}
		if saved.GeminiAPIKey != "sk-preexisting-gemini" || saved.OpenAIAPIKey != "sk-preexisting-openai" {
			t.Fatalf("expected restored in-memory keys after keyring recovery, got %+v", saved)
		}
	})

	t.Run("cross-process non-secret save never wipes API key saved by another process", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)

		// Process A boots before any API key is saved.
		procA := Load()

		// Process B saves a Gemini API key to the OS keychain.
		procB := Load()
		procB.GeminiAPIKey = "sk-saved-by-process-b"
		if _, _, err := SaveConfig(procB); err != nil {
			t.Fatalf("procB SaveConfig: %v", err)
		}

		// Process A performs an unrelated non-secret save (e.g. toggling Swarm Guard).
		procA.SwarmGuardEnabled = false
		updatedA, _, err := SaveConfig(procA)
		if err != nil {
			t.Fatalf("procA SaveConfig: %v", err)
		}
		if got, _ := mk.Get(acctGeminiKey); got != "sk-saved-by-process-b" {
			t.Fatalf("Process A non-secret save wiped Process B's keychain secret: got %q", got)
		}
		if updatedA.GeminiAPIKey != "sk-saved-by-process-b" {
			t.Fatalf("expected Process A to hydrate preserved secret, got %q", updatedA.GeminiAPIKey)
		}

		// Explicit clear by a process that observed the key MUST still delete it.
		updatedA.GeminiAPIKey = ""
		if _, _, err := SaveConfig(updatedA); err != nil {
			t.Fatalf("explicit clear SaveConfig: %v", err)
		}
		if got, _ := mk.Get(acctGeminiKey); got != "" {
			t.Fatalf("explicit clear failed to delete key: got %q", got)
		}
	})

	t.Run("normalizeLocalWorkers guarantees unique IDs for 3+ duplicates and colliding suffixes", func(t *testing.T) {
		ws := []LocalWorkerConfig{
			{ID: "gpu", BaseURL: "http://10.0.0.1:8000/v1"},
			{ID: "gpu-2", BaseURL: "http://10.0.0.2:8000/v1"},
			{ID: "gpu", BaseURL: "http://10.0.0.3:8000/v1"},
			{ID: "gpu", BaseURL: "http://10.0.0.4:8000/v1"},
		}
		normalizeLocalWorkers(ws)
		seen := map[string]bool{}
		for _, w := range ws {
			if seen[w.ID] {
				t.Fatalf("duplicate normalized worker ID %q in %+v", w.ID, ws)
			}
			seen[w.ID] = true
		}
	})

	t.Run("explicit clear fails closed when keyring read errors or disappears mid-session", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)

		cfg := Load()
		cfg.OpenAIAPIKey = "sk-openai-original"
		cfg, _, err := SaveConfig(cfg)
		if err != nil {
			t.Fatalf("initial SaveConfig: %v", err)
		}

		// Simulate keychain lock (ksErr != nil) when user clears key / retargets base URL.
		mk.mu.Lock()
		mk.failGet = errors.New("keychain locked")
		mk.mu.Unlock()

		retarget := cfg.Clone()
		retarget.OpenAIBaseURL = "https://other.example/v1"
		retarget.OpenAIAPIKey = ""
		if _, _, err := SaveConfig(retarget); err == nil {
			t.Fatalf("expected SaveConfig to fail closed when clearing key during ksErr")
		}
		raw, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(raw), "other.example") {
			t.Fatalf("config.json persisted retargeted URL despite failed keychain delete")
		}

		// Simulate keyring becoming unavailable mid-session (!ksAvail).
		mk.mu.Lock()
		mk.failGet = nil
		mk.unavail = true
		mk.mu.Unlock()
		invalidateAvailCache()
		if _, _, err := SaveConfig(retarget); !errors.Is(err, ErrKeyringUnavailable) {
			t.Fatalf("expected ErrKeyringUnavailable on mid-session clear, got %v", err)
		}
	})

	t.Run("cross-process base-URL retarget deletes old host key and never re-attaches it", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)

		// Process A boots before Process B saves OpenAIAPIKey for api.openai.com.
		procA := Load()
		procB := Load()
		procB.OpenAIAPIKey = "sk-openai-secret"
		if _, _, err := SaveConfig(procB); err != nil {
			t.Fatalf("procB SaveConfig: %v", err)
		}

		// Process A changes OpenAIBaseURL to a different host with blank key.
		procA.OpenAIBaseURL = "https://custom-host.example/v1"
		procA.OpenAIAPIKey = ""
		updatedA, _, err := SaveConfig(procA)
		if err != nil {
			t.Fatalf("procA retarget SaveConfig: %v", err)
		}
		if got, _ := mk.Get(acctOpenAIKey); got != "" {
			t.Fatalf("old host OpenAI key survived base-URL retarget: got %q", got)
		}
		if updatedA.OpenAIAPIKey != "" {
			t.Fatalf("old host OpenAI key re-attached in memory after retarget: got %q", updatedA.OpenAIAPIKey)
		}
	})

	t.Run("boot-locked or partial-provenance retarget and worker removal fail closed on ksErr", func(t *testing.T) {
		mk := useMemoryKeystore(t)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		t.Setenv("IONMUX_CONFIG_PATH", cfgPath)

		// Seed config.json + keychain with OpenAI key, Local key, and a keyed worker.
		seed := Load()
		seed.OpenAIAPIKey = "sk-openai-host-a"
		seed.LocalAPIKey = "sk-local-host-a"
		seed.LocalWorkers = []LocalWorkerConfig{
			{ID: "lan-gpu", BaseURL: "http://10.0.0.9:8000/v1", APIKey: "sk-worker-a", Model: "qwen-14b"},
		}
		if _, _, err := SaveConfig(seed); err != nil {
			t.Fatalf("seed SaveConfig: %v", err)
		}

		// Simulate process booting while keychain is locked (loadedSecrets == nil, keystoreLoadFail == true).
		mk.mu.Lock()
		mk.failGet = errors.New("keychain locked")
		mk.mu.Unlock()
		lockedBoot := Load()

		// Unrelated non-secret edit MUST still succeed while locked.
		nonSecret := lockedBoot.Clone()
		nonSecret.SwarmGuardEnabled = false
		if _, _, err := SaveConfig(nonSecret); err != nil {
			t.Fatalf("unrelated non-secret save failed under ksErr: %v", err)
		}

		// Retargeting OpenAIBaseURL while locked MUST fail closed without modifying config.json.
		retargetOAI := lockedBoot.Clone()
		retargetOAI.OpenAIBaseURL = "https://host-b.example/v1"
		retargetOAI.OpenAIAPIKey = ""
		if _, _, err := SaveConfig(retargetOAI); err == nil {
			t.Fatalf("expected OpenAIBaseURL retarget under boot-locked ksErr to fail closed")
		}

		// Retargeting LocalBaseURL while locked MUST fail closed.
		retargetLoc := lockedBoot.Clone()
		retargetLoc.LocalBaseURL = "http://127.0.0.1:9090/v1"
		retargetLoc.LocalAPIKey = "local"
		if _, _, err := SaveConfig(retargetLoc); err == nil {
			t.Fatalf("expected LocalBaseURL retarget under boot-locked ksErr to fail closed")
		}

		// Removing a worker while locked MUST fail closed so its keychain secret isn't orphaned.
		dropWorker := lockedBoot.Clone()
		dropWorker.LocalWorkers = nil
		if _, _, err := SaveConfig(dropWorker); err == nil {
			t.Fatalf("expected worker removal under boot-locked ksErr to fail closed")
		}

		// Confirm disk config still points to original URLs and still lists lan-gpu.
		raw, _ := os.ReadFile(cfgPath)
		if strings.Contains(string(raw), "host-b.example") || strings.Contains(string(raw), "9090") || !strings.Contains(string(raw), "lan-gpu") {
			t.Fatalf("config.json mutated despite fail-closed ksErr: %s", string(raw))
		}
	})
}
