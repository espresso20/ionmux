package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
)

func TestAttachLocalFilesSecurityAndLimits(t *testing.T) {
	tmp := t.TempDir()
	okFile := filepath.Join(tmp, "main.go")
	_ = os.WriteFile(okFile, []byte("package main\nfunc main() {}\n"), 0o600)

	envFile := filepath.Join(tmp, ".env")
	_ = os.WriteFile(envFile, []byte("SECRET_KEY=topsecret\n"), 0o600)

	envLocal := filepath.Join(tmp, ".env.local")
	_ = os.WriteFile(envLocal, []byte("TOKEN=abc\n"), 0o600)

	binFile := filepath.Join(tmp, "blob.bin")
	_ = os.WriteFile(binFile, []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02}, 0o600)

	outside := filepath.Join(t.TempDir(), "outside.go")
	_ = os.WriteFile(outside, []byte("package outside\n"), 0o600)

	cfg := config.Config{}
	if _, _, _, err := attachLocalFiles("read", []string{envFile}, cfg); err == nil {
		t.Fatalf("expected .env to be blocked")
	}
	if _, _, _, err := attachLocalFiles("read", []string{envLocal}, cfg); err == nil {
		t.Fatalf("expected .env.local to be blocked")
	}
	if _, _, _, err := attachLocalFiles("read", []string{binFile}, cfg); err == nil {
		t.Fatalf("expected binary file to be rejected")
	}
	// Valid >8 KiB UTF-8 file with a 3-byte rune ('⑂') straddling byte 8192 must NOT be rejected as binary.
	utf8Straddle := strings.Repeat("a", 8191) + "⑂" + " end\n"
	if isBinaryContent([]byte(utf8Straddle)) {
		t.Fatalf("valid UTF-8 file with multibyte rune straddling byte 8192 was falsely rejected as binary")
	}
	if !isBlockedSensitivePath("/proc/self/environ", cfg) {
		t.Fatalf("expected /proc/self/environ to be blocked")
	}
	if !isBlockedSensitivePath("/home/u/.config/gh/hosts.yml", cfg) {
		t.Fatalf("expected gh hosts.yml to be blocked")
	}

	// Enforce explicit AllowedRoots when configured.
	restricted := config.Config{AllowedRoots: []string{tmp}}
	if _, loaded, _, err := attachLocalFiles("read", []string{okFile}, restricted); err != nil || len(loaded) != 1 {
		t.Fatalf("expected allowed file inside root to succeed: err=%v loaded=%v", err, loaded)
	}
	if _, _, _, err := attachLocalFiles("read", []string{outside}, restricted); err == nil {
		t.Fatalf("expected file outside allowed_roots to be denied")
	}

	// Enforce max file count (>16 rejected).
	var many []string
	for i := 0; i < 18; i++ {
		p := filepath.Join(tmp, "f"+string(rune('a'+i))+".go")
		_ = os.WriteFile(p, []byte("package x\n"), 0o600)
		many = append(many, p)
	}
	if _, _, _, err := attachLocalFiles("read", many, cfg); err == nil {
		t.Fatalf("expected >16 attached files to be rejected")
	}
}

func TestDefaultAgentMDToggleDetection(t *testing.T) {
	detected := DetectAgentToggles(DefaultAgentMD)
	for _, want := range []string{"concise", "code_first", "no_hallucinate"} {
		if !detected[want] {
			t.Fatalf("expected DefaultAgentMD toggle %q to be detected, got %+v", want, detected)
		}
	}
}

func TestSwarmKillMonotonicDoesNotSelfAbortNewJobs(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := New(st, &stubProvider{name: "cloud", model: "gemini", available: true}, &slowCountingProv{name: "local", model: "qwen-7b", delay: 350 * time.Millisecond})
	defer orch.Close()

	// Trigger a kill BEFORE starting the job (same millisecond/tick).
	orch.CancelAllLocal()

	// A brand-new job started immediately after CancelAllLocal MUST succeed and NOT self-abort at 300ms.
	res, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "post-kill job"})
	if err != nil {
		t.Fatalf("new job after CancelAllLocal self-aborted: %v", err)
	}
	if res.Content == "" {
		t.Fatalf("expected non-empty output from post-kill job")
	}
}

type prefixOrderProv struct {
	inFileA atomic.Int32
	maxA    atomic.Int32
}

func (p *prefixOrderProv) Name() string                   { return "local" }
func (p *prefixOrderProv) Model() string                  { return "qwen-7b" }
func (p *prefixOrderProv) Available(context.Context) bool { return true }
func (p *prefixOrderProv) StreamChat(_ context.Context, _ string, msgs []llm.ChatMessage, _ llm.StreamCallback) (llm.Result, error) {
	isA := len(msgs) > 0 && strings.Contains(msgs[len(msgs)-1].Content, "shared_a.go")
	if isA {
		cur := p.inFileA.Add(1)
		for {
			prev := p.maxA.Load()
			if cur <= prev || p.maxA.CompareAndSwap(prev, cur) {
				break
			}
		}
	}
	time.Sleep(35 * time.Millisecond)
	if isA {
		p.inFileA.Add(-1)
	}
	return llm.Result{Model: "qwen-7b", Content: "ok"}, nil
}

func TestBatchLocalChainsSamePrefixTasksWhenPoolConcGT1(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tmp := t.TempDir()
	fA := filepath.Join(tmp, "shared_a.go")
	fB := filepath.Join(tmp, "shared_b.go")
	_ = os.WriteFile(fA, []byte("package a\nfunc Alpha() {}\n"), 0o600)
	_ = os.WriteFile(fB, []byte("package b\nfunc Beta() {}\n"), 0o600)

	prov := &prefixOrderProv{}
	orch := New(st, &stubProvider{name: "cloud", model: "gemini", available: true}, prov)
	defer orch.Close()
	// Allow 4 concurrent slots; A1 and A2 share shared_a.go so they MUST still run sequentially!
	orch.SwarmGovernor().UpdatePolicy(muxalgo.SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 4,
		MaxQueue:      16,
		RAMCeilingPct: 95,
	})

	rep := orch.BatchLocal(context.Background(), []BatchLocalTask{
		{ID: "A1", Tier: "code", FilePaths: []string{fA}, Prompt: "first A"},
		{ID: "B1", Tier: "code", FilePaths: []string{fB}, Prompt: "first B"},
		{ID: "A2", Tier: "code", FilePaths: []string{fA}, Prompt: "second A"},
		{ID: "B2", Tier: "code", FilePaths: []string{fB}, Prompt: "second B"},
	})
	if rep.Succeeded != 4 || rep.Failed != 0 {
		t.Fatalf("expected 4/4 ok, got %+v", rep)
	}
	if prov.maxA.Load() > 1 {
		t.Fatalf("same-prefix tasks A1 and A2 raced concurrently (maxA=%d); KV prefix reuse broken!", prov.maxA.Load())
	}
}

func TestOfflineLocalProviderModelsSkipsNetworkAndRaceSafeProbing(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t.Setenv("IONMUX_MODEL_CACHE", filepath.Join(t.TempDir(), "model_cache.json"))

	cfg := config.Config{
		OrchestratorProvider: "local",
		LocalBaseURL:         "http://127.0.0.1:1",
		LocalModel:           "qwen-7b",
		SwarmGuardEnabled:    true,
		SwarmMaxQueue:        16,
		SwarmRAMCeilingPct:   95,
	}
	orch := NewFromConfig(st, cfg)
	defer orch.Close()
	orch.AddExtraWorker("lan-1", &slowCountingProv{name: "local", model: "qwen-32b", delay: 5 * time.Millisecond}, nil, 120)

	cat := orch.ProviderModels(context.Background())
	if cat.Source != "seed" {
		t.Fatalf("expected offline local mode to return seed catalog without network call, got source=%q", cat.Source)
	}

	// Hammer Status() concurrently with probeExtraWorkers to confirm zero data races under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = orch.Status(context.Background())
		}()
	}
	wg.Wait()
}

func TestAttachLocalFilesBlocksRelativeSensitivePaths(t *testing.T) {
	tmp := t.TempDir()
	ionmuxDir := filepath.Join(tmp, ".ionmux")
	awsDir := filepath.Join(tmp, ".aws")
	_ = os.MkdirAll(ionmuxDir, 0o700)
	_ = os.MkdirAll(awsDir, 0o700)
	_ = os.WriteFile(filepath.Join(ionmuxDir, "config.json"), []byte(`{"gemini_api_key":"secret"}`), 0o600)
	_ = os.WriteFile(filepath.Join(awsDir, "credentials"), []byte("[default]\naws_secret_access_key=abc\n"), 0o600)

	origWD, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{}
	for _, rel := range []string{filepath.Join(".ionmux", "config.json"), filepath.Join(".aws", "credentials")} {
		if _, _, _, err := attachLocalFiles("read", []string{rel}, cfg); err == nil {
			t.Fatalf("expected relative sensitive path %q to be blocked", rel)
		}
	}
}

func TestReadWorkspaceAgentMDRejectsSymlinks(t *testing.T) {
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "id_rsa")
	_ = os.WriteFile(secretFile, []byte("PRIVATE KEY MATERIAL"), 0o600)

	repoDir := t.TempDir()
	if err := os.Symlink(secretFile, filepath.Join(repoDir, "AGENTS.md")); err != nil {
		t.Skipf("symlink unsupported on this OS/env: %v", err)
	}

	if got, _ := ReadWorkspaceAgentMD(repoDir); got != "" {
		t.Fatalf("ReadWorkspaceAgentMD followed symlink and leaked content: %q", got)
	}
}

func TestSecurityUNCPathsExpandedDenylistAndEventParsing(t *testing.T) {
	cfg := config.Config{}
	// Windows UNC / network paths must be rejected before any filesystem lookup.
	for _, unc := range []string{`\\evil-smb\share\secret.txt`, `//evil-smb/share/secret.txt`, `\\.\PhysicalDrive0`} {
		if _, err := validateLocalFilePath(unc, cfg); err == nil {
			t.Fatalf("expected UNC/device path %q to be rejected", unc)
		}
	}
	// Expanded sensitive denylist blocks credentials even when nonexistent (no existence oracle).
	for _, sensitive := range []string{
		"/home/u/Library/Application Support/Claude/claude_desktop_config.json",
		"/home/u/.cursor/mcp.json",
		"/home/u/.pgpass",
		"/home/u/terraform.tfstate",
		"/home/u/application_default_credentials.json",
	} {
		if _, err := validateLocalFilePath(sensitive, cfg); err == nil || !strings.Contains(err.Error(), "access denied") {
			t.Fatalf("expected sensitive path %q denied before stat, got err=%v", sensitive, err)
		}
	}

	// ParseEventLine parses standard events.log lines accurately.
	rec := ParseEventLine(`2026-12-30T05:24:17Z lane=local provider=code-7b-spec model="Qwen2.5-Coder-7B" ttft=80ms total=1467ms cache_hit=false err="none"`)
	if rec.TimeShort != "05:24:17" || rec.Lane != "local" || rec.Provider != "code-7b-spec" || rec.Model != "Qwen2.5-Coder-7B" || rec.TTFTMs != 80 || rec.TotalMs != 1467 || rec.Error != "" {
		t.Fatalf("unexpected ParseEventLine result: %+v", rec)
	}
}

func TestFastWorkerRoutingDoesNotHijackLargeModelsOrExplicitOverrides(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	primary := &stubProvider{name: "local", model: "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit", available: true}
	fast := &stubProvider{name: "local", model: "mlx-community/Qwen2.5-Coder-3B-Instruct-4bit", available: true}
	orch := New(st, &stubProvider{name: "cloud", model: "gemini", available: true}, primary)
	defer orch.Close()
	orch.SetLocalFastProvider(fast)

	ctx := context.Background()
	// 13B, 33B, 123B, Qwen3-30B-A3B, and explicit non-fast overrides on tier="fast" must stay on primary!
	for _, tc := range []struct {
		tier, model, wantPool string
	}{
		{"fast", "", "fast-3b-batch"},
		{"code", "mlx-community/Qwen2.5-Coder-3B-Instruct-4bit", "fast-3b-batch"},
		{"code", "qwen-3b-instruct", "fast-3b-batch"},
		{"fast", "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit", "code-7b-spec"},
		{"code", "codellama-13b-instruct", "code-7b-spec"},
		{"code", "deepseek-coder-33b", "code-7b-spec"},
		{"code", "mistral-large-123b", "code-7b-spec"},
		{"code", "Qwen3-30B-A3B", "code-7b-spec"},
	} {
		_, _, poolID := orch.pickLocalProvider(ctx, tc.tier, tc.model, 128)
		if poolID != tc.wantPool {
			t.Errorf("pickLocalProvider(tier=%q, model=%q) routed to %q, want %q", tc.tier, tc.model, poolID, tc.wantPool)
		}
	}
}
