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
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
)

// TestLiveMuxMathAB exercises all three muxalgo engines end-to-end against a live
// local OpenAI-compatible engine (default http://127.0.0.1:8080/v1).
// Opt-in only: set IONMUX_LIVE_BENCH=1 to execute.
func TestLiveMuxMathAB(t *testing.T) {
	if os.Getenv("IONMUX_LIVE_BENCH") != "1" {
		t.Skip("set IONMUX_LIVE_BENCH=1 to run live local GPU A/B benchmarks")
	}

	baseURL := os.Getenv("IONMUX_LOCAL_URL")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8080/v1"
	}
	model := os.Getenv("IONMUX_LOCAL_MODEL")
	if model == "" {
		model = "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"
	}

	localProv := llm.NewLocalProvider(baseURL, "local", model)
	ctx := context.Background()
	if !localProv.Available(ctx) {
		t.Skipf("live local engine not reachable at %s", baseURL)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := New(st, nil, localProv)
	defer orch.Close()

	tmpDir := t.TempDir()
	temp := 0.0

	// -----------------------------------------------------------------------
	// 1. Structural Log Compression (Template Surprisal + Trimmed Welford)
	// -----------------------------------------------------------------------
	logPath := filepath.Join(tmpDir, "prod_service.log")
	var logBuf strings.Builder
	for i := 0; i < 600; i++ {
		lat := 11.0 + float64(i%35)*0.1
		if i == 237 {
			lat = 8420.5
		}
		if i == 410 {
			fmt.Fprintf(&logBuf, "2026-12-30T10:%02d:%02d.%03dZ ERROR req_id=%08x src=10.0.1.%d latency=19.2ms status=500 GET /health\n",
				(i/60)%60, i%60, (i*17)%1000, 0x9f81a200+i, (i%200)+1)
			continue
		}
		fmt.Fprintf(&logBuf, "2026-12-30T10:%02d:%02d.%03dZ INFO req_id=%08x src=10.0.1.%d latency=%.1fms status=200 GET /health\n",
			(i/60)%60, i%60, (i*17)%1000, 0x9f81a200+i, (i%200)+1, lat)
	}
	logBuf.WriteString("OOMKilled exit=137\n")
	rawLog := logBuf.String()
	if err := os.WriteFile(logPath, []byte(rawLog), 0o644); err != nil {
		t.Fatal(err)
	}

	resLog, err := orch.AskLocal(ctx, LocalSubtaskRequest{
		Prompt:      "List every anomaly in this log (latency spikes, HTTP 5xx errors, crashes) with exact numbers in 3 short bullets.",
		FilePaths:   []string{logPath},
		Temperature: &temp,
		MaxTokens:   220,
	})
	if err != nil {
		t.Fatalf("live log test failed: %v", err)
	}
	t.Logf("[1/3 LOG SURPRISAL] raw=%d B -> sent=%d B (%.1fx compression) | TTFT=%dms | Wall=%dms | hits: 8420=%v 500=%v OOM=%v",
		len(rawLog), resLog.BytesLoaded, float64(len(rawLog))/float64(max(1, resLog.BytesLoaded)),
		resLog.TTFTMs, resLog.LatencyMs,
		strings.Contains(resLog.Content, "8420"),
		strings.Contains(resLog.Content, "500"),
		strings.Contains(strings.ToLower(resLog.Content), "oom"))
	if !strings.Contains(resLog.Content, "8420") || !strings.Contains(resLog.Content, "500") || !strings.Contains(strings.ToLower(resLog.Content), "oom") {
		t.Fatalf("7B missed an anomaly in compressed log:\n%s", resLog.Content)
	}

	// -----------------------------------------------------------------------
	// 2. Two-Zone Prefix-Stable Code Folding + Submodular Selection (100 KiB Go)
	// -----------------------------------------------------------------------
	bigGoPath := filepath.Join(tmpDir, "payments.go")
	var goBuf strings.Builder
	goBuf.WriteString("package payments\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"fmt\"\n)\n\n")
	goBuf.WriteString("type LedgerEntry struct {\n\tID string\n\tAmountCents int64\n}\n\n")
	for i := 0; i < 160; i++ {
		fmt.Fprintf(&goBuf, "func RoutineHandler%03d(ctx context.Context, id string) (int, error) {\n", i)
		for l := 0; l < 12; l++ {
			fmt.Fprintf(&goBuf, "\tv%d := len(id) + %d\n\t_ = v%d\n", l, l+i, l)
		}
		goBuf.WriteString("\treturn 0, nil\n}\n\n")
	}
	goBuf.WriteString("func ValidateLedgerSignature(entry LedgerEntry, secret string) error {\n")
	for l := 0; l < 8; l++ {
		fmt.Fprintf(&goBuf, "\tchk%d := len(secret) + %d\n\t_ = chk%d\n", l, l, l)
	}
	goBuf.WriteString("\tif entry.AmountCents < 0 {\n\t\treturn errors.New(\"ERR_NEG_LEDGER_42\")\n\t}\n\treturn nil\n}\n\n")
	goBuf.WriteString("func ReconcileCheckoutBatch(ctx context.Context, entries []LedgerEntry, secret string) error {\n")
	for l := 0; l < 8; l++ {
		fmt.Fprintf(&goBuf, "\tstp%d := %d\n\t_ = stp%d\n", l, l, l)
	}
	goBuf.WriteString("\tfor _, e := range entries {\n\t\tif err := ValidateLedgerSignature(e, secret); err != nil {\n\t\t\treturn fmt.Errorf(\"sig fail: %w\", err)\n\t\t}\n\t}\n\treturn nil\n}\n")
	rawGo := goBuf.String()
	if err := os.WriteFile(bigGoPath, []byte(rawGo), 0o644); err != nil {
		t.Fatal(err)
	}

	rFold1, err := orch.AskLocal(ctx, LocalSubtaskRequest{
		Prompt:      "What exact error string does ReconcileCheckoutBatch trigger when AmountCents < 0? Reply in 1 line.",
		FilePaths:   []string{bigGoPath},
		Temperature: &temp,
		MaxTokens:   64,
	})
	if err != nil {
		t.Fatalf("live codefold task 1 failed: %v", err)
	}
	rFold2, err := orch.AskLocal(ctx, LocalSubtaskRequest{
		Prompt:      "What does RoutineHandler042 return? Reply in 1 line.",
		FilePaths:   []string{bigGoPath},
		Temperature: &temp,
		MaxTokens:   64,
	})
	if err != nil {
		t.Fatalf("live codefold task 2 failed: %v", err)
	}
	rFold3, err := orch.AskLocal(ctx, LocalSubtaskRequest{
		Prompt:      "What does RoutineHandler115 return? Reply in 1 line.",
		FilePaths:   []string{bigGoPath},
		Temperature: &temp,
		MaxTokens:   64,
	})
	if err != nil {
		t.Fatalf("live codefold task 3 failed: %v", err)
	}
	t.Logf("[2/3 TWO-ZONE CODEFOLD] raw=%d B | T1(cold) TTFT=%dms (found ERR_NEG_LEDGER_42=%v) | T2(KV-hot) TTFT=%dms (%.1fx faster) | T3(KV-hot) TTFT=%dms (%.1fx faster)",
		len(rawGo),
		rFold1.TTFTMs, strings.Contains(rFold1.Content, "ERR_NEG_LEDGER_42"),
		rFold2.TTFTMs, float64(max(1, rFold1.TTFTMs))/float64(max(1, rFold2.TTFTMs)),
		rFold3.TTFTMs, float64(max(1, rFold1.TTFTMs))/float64(max(1, rFold3.TTFTMs)))
	if !strings.Contains(rFold1.Content, "ERR_NEG_LEDGER_42") {
		t.Fatalf("7B missed 1-hop callee error string ERR_NEG_LEDGER_42:\n%s", rFold1.Content)
	}

	// -----------------------------------------------------------------------
	// 3. SwarmGovernor Affinity Wait Queue on Interleaved Unbatched Calls
	// -----------------------------------------------------------------------
	fileA := filepath.Join(tmpDir, "alpha.go")
	fileB := filepath.Join(tmpDir, "beta.go")
	var bufA, bufB strings.Builder
	bufA.WriteString("package alpha\n")
	bufB.WriteString("package beta\n")
	for i := 0; i < 320; i++ {
		fmt.Fprintf(&bufA, "func AlphaHelper%03d(x int) int { return x*%d + 1 }\n", i, i+1)
		fmt.Fprintf(&bufB, "func BetaHelper%03d(y int) int { return y*%d + 2 }\n", i, i+1)
	}
	_ = os.WriteFile(fileA, []byte(bufA.String()), 0o644)
	_ = os.WriteFile(fileB, []byte(bufB.String()), 0o644)

	// Force compact-like concurrency=1 so waiters queue inside SwarmGovernor.
	orch.SwarmGovernor().UpdatePolicy(muxalgo.SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 1,
		MaxQueue:      16,
		RAMCeilingPct: 95,
		HardwareTier:  "compact",
	})

	type job struct {
		label string
		path  string
		q     string
	}
	// Arrive strictly interleaved: A1, B1, A2, B2, A3, B3!
	jobs := []job{
		{"A1", fileA, "What does AlphaHelper001 return? 1 line."},
		{"B1", fileB, "What does BetaHelper001 return? 1 line."},
		{"A2", fileA, "What does AlphaHelper010 return? 1 line."},
		{"B2", fileB, "What does BetaHelper010 return? 1 line."},
		{"A3", fileA, "What does AlphaHelper020 return? 1 line."},
		{"B3", fileB, "What does BetaHelper020 return? 1 line."},
	}

	var mu sync.Mutex
	var execOrder []string
	var ttfts []string
	var wg sync.WaitGroup
	tSwarmStart := time.Now()
	for _, jb := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			t2 := 0.2 // avoid MicroCache so every call hits real MLX
			r, err := orch.AskLocal(ctx, LocalSubtaskRequest{
				Prompt:      j.q,
				FilePaths:   []string{j.path},
				Temperature: &t2,
				MaxTokens:   28,
			})
			mu.Lock()
			if err != nil {
				execOrder = append(execOrder, j.label+"(ERR)")
			} else {
				execOrder = append(execOrder, j.label)
				ttfts = append(ttfts, fmt.Sprintf("%s:%dms", j.label, r.TTFTMs))
			}
			mu.Unlock()
		}(jb)
		time.Sleep(40 * time.Millisecond)
	}
	wg.Wait()
	snap := orch.SwarmGovernor().Snapshot()
	t.Logf("[3/3 AFFINITY QUEUE LIVE] wall=%dms | reorders=%d | completion_order=%v | TTFTs=%v",
		time.Since(tSwarmStart).Milliseconds(), snap.TotalAffinityReorders, execOrder, ttfts)
}
