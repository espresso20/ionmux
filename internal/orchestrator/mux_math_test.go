package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/store"
)

type captureProvider struct {
	mu      sync.Mutex
	model   string
	delay   time.Duration
	prompts []string
}

func (p *captureProvider) Name() string                   { return "mock-local" }
func (p *captureProvider) Model() string                  { return p.model }
func (p *captureProvider) Available(context.Context) bool { return true }

func (p *captureProvider) StreamChat(ctx context.Context, sysPrompt string, messages []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return llm.Result{}, ctx.Err()
		}
	}
	last := ""
	if len(messages) > 0 {
		last = messages[len(messages)-1].Content
	}
	p.mu.Lock()
	p.prompts = append(p.prompts, last)
	p.mu.Unlock()
	if onDelta != nil {
		_ = onDelta("OK")
	}
	return llm.Result{Content: "OK", Model: p.model}, nil
}

func (p *captureProvider) lastPrompt() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.prompts) == 0 {
		return ""
	}
	return p.prompts[len(p.prompts)-1]
}

func (p *captureProvider) allPrompts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.prompts))
	copy(out, p.prompts)
	return out
}

func TestEndToEndTwoZoneCodeFoldingPreservesKVPrefix(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mock := &captureProvider{model: "qwen-7b"}
	orch := New(st, nil, mock)
	defer orch.Close()

	// Create a huge 90 KiB Go source file exceeding compact (32 KiB) & workstation caps.
	tmpDir := t.TempDir()
	bigGo := filepath.Join(tmpDir, "payments.go")
	var src strings.Builder
	src.WriteString("package payments\n\nimport \"errors\"\n\ntype LedgerEntry struct {\n\tID string\n\tAmountCents int64\n}\n\n")
	for i := 0; i < 140; i++ {
		fmt.Fprintf(&src, "func RoutineHandler%03d(id string) int {\n", i)
		for l := 0; l < 12; l++ {
			fmt.Fprintf(&src, "\tv%d := len(id) + %d\n\t_ = v%d\n", l, l+i, l)
		}
		src.WriteString("\treturn 0\n}\n\n")
	}
	src.WriteString("func ReconcileCheckoutBatch(e LedgerEntry) error {\n")
	for l := 0; l < 8; l++ {
		fmt.Fprintf(&src, "\tstep%d := %d\n\t_ = step%d\n", l, l, l)
	}
	src.WriteString("\tif e.AmountCents < 0 {\n\t\treturn errors.New(\"negative amount\")\n\t}\n\treturn nil\n}\n")
	if err := os.WriteFile(bigGo, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Two DIFFERENT queries on the exact same 90 KiB Go file:
	if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:    "Audit reconcile checkout negative ledger validation",
		FilePaths: []string{bigGo},
	}); err != nil {
		t.Fatal(err)
	}
	p1 := mock.lastPrompt()

	if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:    "Inspect RoutineHandler042 return behavior",
		FilePaths: []string{bigGo},
	}); err != nil {
		t.Fatal(err)
	}
	p2 := mock.lastPrompt()

	// Verify Zone 1 prefix before "--- FOCUSED BLOCKS:" is BYTE-IDENTICAL across both queries!
	idx1 := strings.Index(p1, "\n--- FOCUSED BLOCKS:")
	idx2 := strings.Index(p2, "\n--- FOCUSED BLOCKS:")
	if idx1 <= 0 || idx2 <= 0 {
		t.Fatalf("expected two-zone focused blocks in both prompts: idx1=%d idx2=%d", idx1, idx2)
	}
	if p1[:idx1] != p2[:idx2] {
		t.Fatalf("Zone 1 KV prefix diverged between queries!")
	}
	if !strings.Contains(p1[idx1:], "func ReconcileCheckoutBatch") {
		t.Fatalf("prompt 1 missing expanded ReconcileCheckoutBatch in Zone 2")
	}
	if !strings.Contains(p2[idx2:], "func RoutineHandler042") {
		t.Fatalf("prompt 2 missing expanded RoutineHandler042 in Zone 2")
	}
}

func TestEndToEndShadowKVRoutingAcrossExtraWorkerPools(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	gpu0 := &captureProvider{model: "qwen-7b"}
	gpu1 := &captureProvider{model: "qwen-7b"}
	orch := New(st, nil, gpu0)
	defer orch.Close()
	orch.AddExtraWorker("gpu-1", gpu1, []string{"code", "reason"}, 56.0)

	tmpDir := t.TempDir()
	sharedFile := filepath.Join(tmpDir, "shared.go")
	if err := os.WriteFile(sharedFile, []byte("package shared\n"+strings.Repeat("func F() int { return 42 }\n", 80)), 0o644); err != nil {
		t.Fatal(err)
	}

	// Warm gpu-1 explicitly with sharedFile so ShadowKVCache records sharedFile hot on gpu-1.
	res1, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:     "Summarize file",
		WorkerPool: "gpu-1",
		FilePaths:  []string{sharedFile},
	})
	if err != nil || res1.WorkerPool != "gpu-1" {
		t.Fatalf("expected gpu-1 warm call, got pool=%q err=%v", res1.WorkerPool, err)
	}

	// Next unpinned call touching the SAME sharedFile should automatically route to KV-hot gpu-1!
	res2, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:    "Find edge cases",
		FilePaths: []string{sharedFile},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.WorkerPool != "gpu-1" {
		t.Fatalf("expected ShadowKVCache to route follow-up to KV-hot gpu-1, got %q", res2.WorkerPool)
	}
}

func TestOrchestratorAuditRegressions(t *testing.T) {
	// 1. Nil store must NOT panic in AskLocal.
	mock := &captureProvider{model: "qwen-7b"}
	stateless := New(nil, nil, mock)
	defer stateless.Close()
	if _, err := stateless.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "ping"}); err != nil {
		t.Fatalf("AskLocal with nil store failed: %v", err)
	}

	// 2. MicroCache MUST hit when pickLocalProviderWithKV switches to an extra pool with a different model.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gpuPrimary := &captureProvider{model: "qwen-7b"}
	gpuExtra := &captureProvider{model: "qwen-14b"}
	orch := New(st, nil, gpuPrimary)
	defer orch.Close()
	orch.AddExtraWorker("gpu-14b", gpuExtra, []string{"code"}, 80.0)

	tmpDir := t.TempDir()
	f := filepath.Join(tmpDir, "mod.go")
	_ = os.WriteFile(f, []byte("package mod\n"+strings.Repeat("func M() int { return 1 }\n", 80)), 0o644)

	temp := 0.0
	// Seed cache via explicit gpu-14b + warm ShadowKVCache for gpu-14b.
	r1, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:      "audit mod",
		WorkerPool:  "gpu-14b",
		FilePaths:   []string{f},
		Temperature: &temp,
	})
	if err != nil || r1.CacheHit {
		t.Fatalf("unexpected first call: r1=%+v err=%v", r1, err)
	}
	// Repeat unpinned: KV routing selects gpu-14b (qwen-14b) and MUST hit MicroCache!
	r2, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:      "audit mod",
		FilePaths:   []string{f},
		Temperature: &temp,
	})
	if err != nil || !r2.CacheHit {
		t.Fatalf("expected MicroCache hit after KV pool model switch, got cache_hit=%v pool=%q err=%v", r2.CacheHit, r2.WorkerPool, err)
	}

	// 3. Multi-file two-zone folding MUST strictly obey maxTotalBytes (never overflow 2x).
	big1 := filepath.Join(tmpDir, "big1.go")
	big2 := filepath.Join(tmpDir, "big2.go")
	var gb strings.Builder
	gb.WriteString("package big\n")
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&gb, "func BigFunc%03d(x int) int {\n\ta := x + %d\n\tb := a * 2\n\tc := b + 3\n\td := c + 4\n\te := d + 5\n\tf := e + 6\n\treturn f\n}\n", i, i)
	}
	_ = os.WriteFile(big1, []byte(gb.String()), 0o644)
	_ = os.WriteFile(big2, []byte(gb.String()), 0o644)
	_, _, totalLoaded, err := attachLocalFiles("check BigFunc050", []string{big1, big2}, orch.Config())
	if err != nil {
		t.Fatal(err)
	}
	if totalLoaded > 256*1024 {
		t.Fatalf("multi-file attach exceeded ceiling: %d bytes", totalLoaded)
	}

	// 4. tier="fast" MUST still consider fast-3b-batch even when extra workers exist.
	fastProv := &captureProvider{model: "qwen-3b"}
	orch.SetLocalFastProvider(fastProv)
	orch.AddExtraWorker("gpu-extra-2", &captureProvider{model: "qwen-7b"}, nil, 50.0)
	// Warm fast-3b-batch on f so ShadowKVCache favors it.
	_, _ = orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:     "fast warm",
		WorkerPool: "fast-3b-batch",
		Tier:       "fast",
		FilePaths:  []string{f},
	})
	rf, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:    "fast check",
		Tier:      "fast",
		FilePaths: []string{f},
	})
	if err != nil || rf.WorkerPool != "fast-3b-batch" {
		t.Fatalf("expected tier=fast to preserve fast-3b-batch, got pool=%q err=%v", rf.WorkerPool, err)
	}
}
