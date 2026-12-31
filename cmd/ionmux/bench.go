package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/sysmon"
	"github.com/espresso20/ionmux/internal/updater"
)

type benchSummary struct {
	Version          string  `json:"version"`
	OS               string  `json:"os"`
	Arch             string  `json:"arch"`
	Hardware         string  `json:"hardware"`
	Profile          string  `json:"profile"`
	TotalRAMGB       float64 `json:"total_ram_gb"`
	TotalVRAMGB      float64 `json:"total_vram_gb"`
	UnifiedMemory    bool    `json:"unified_memory"`
	Model            string  `json:"model"`
	SingleTTFTMs     int64   `json:"single_ttft_ms"`
	SingleWallMs     int64   `json:"single_wall_ms"`
	SingleEstTokSec  float64 `json:"single_est_tok_sec"`
	BatchWallMs      int64   `json:"batch_wall_ms"`
	BatchPlanUs      int64   `json:"batch_plan_us"`
	BatchColdTTFTMs  int64   `json:"batch_cold_ttft_ms"`
	BatchHotTTFTMs   int64   `json:"batch_hot_ttft_ms"`
	BatchKVSavedTok  int     `json:"batch_kv_saved_tokens"`
	BatchCloudSaved  int     `json:"batch_cloud_tokens_saved"`
	CacheHit         bool    `json:"cache_hit"`
	CacheLatencyMs   int64   `json:"cache_latency_ms"`
	SwarmN           int     `json:"swarm_n"`
	SwarmSucceeded   int     `json:"swarm_succeeded"`
	SwarmFailed      int     `json:"swarm_failed"`
	SwarmWallMs      int64   `json:"swarm_wall_ms"`
	SwarmWindow      int     `json:"swarm_window"`
	SwarmMaxWindow   int     `json:"swarm_max_window"`
	SwarmThrottled   int64   `json:"swarm_throttled"`
	SwarmAvgWaitMs   float64 `json:"swarm_avg_wait_ms"`
	SwarmBrakeReason string  `json:"swarm_brake_reason"`
}

func runBench(st *store.Store, orch *orchestrator.Orchestrator, cfg config.Config, args []string) {
	if err := runBenchErr(st, orch, cfg, args); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

func runBenchErr(st *store.Store, orch *orchestrator.Orchestrator, cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	swarmN := fs.Int("swarm", 4, "Number of concurrent requests for the Swarm Governor load test")
	modelFlag := fs.String("model", "", "Optional local model override")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON summary")
	ablationOnly := fs.Bool("ablation", false, "Run offline A/B ablation proofs comparing muxalgo against naive baselines (no GPU required)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *ablationOnly {
		return runAblationBench(*asJSON)
	}

	if *swarmN < 1 {
		*swarmN = 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	status := orch.Status(ctx)
	if !status.LocalAvailable {
		return fmt.Errorf("ionmux bench: local engine offline at %s\nStart MLX, vLLM, SGLang, llama-server, or Ollama first.", cfg.LocalBaseURL)
	}

	m := sysmon.Collect()
	hwLabel := m.GPUName
	if hwLabel == "" {
		hwLabel = fmt.Sprintf("%s/%s (%.0f GB RAM)", runtime.GOOS, runtime.GOARCH, m.TotalRAMGB)
	}
	modelID := strings.TrimSpace(*modelFlag)
	if modelID == "" {
		modelID = status.LocalModel
	}
	curVer := updater.CurrentVersion()

	if !*asJSON {
		fmt.Printf("⑂ ionmux bench (%s)\n", curVer)
		vramInfo := ""
		if !m.UnifiedMemory && m.TotalVRAMGB > 0 {
			vramInfo = fmt.Sprintf(" | VRAM: %.0f GB", m.TotalVRAMGB)
		}
		fmt.Printf("  Hardware: %s | RAM: %.1f/%.0f GB%s | Profile: %s\n", hwLabel, m.UsedRAMGB, m.TotalRAMGB, vramInfo, m.Profile)
		fmt.Printf("  Engine:   %s | Model: %s\n\n", cfg.LocalBaseURL, modelID)
	}

	tmpDir, err := os.MkdirTemp("", "ionmux-bench-*")
	if err != nil {
		return fmt.Errorf("ionmux bench: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	fileA := filepath.Join(tmpDir, "telemetry.go")
	fileB := filepath.Join(tmpDir, "limiter.go")
	if err := os.WriteFile(fileA, []byte(benchSyntheticGoFile("telemetry", 140)), 0o600); err != nil {
		return fmt.Errorf("ionmux bench: write temp file A: %w", err)
	}
	if err := os.WriteFile(fileB, []byte(benchSyntheticGoFile("limiter", 140)), 0o600); err != nil {
		return fmt.Errorf("ionmux bench: write temp file B: %w", err)
	}

	// If the user configured strict allowed_roots, build an in-memory bench orchestrator
	// that transiently appends tmpDir without modifying config.json on disk.
	benchOrch := orch
	if len(cfg.AllowedRoots) > 0 && st != nil {
		benchCfg := cfg
		benchCfg.AllowedRoots = append(append([]string(nil), cfg.AllowedRoots...), tmpDir)
		benchOrch = orchestrator.NewFromConfig(st, benchCfg)
		benchOrch.SetSource("bench")
		defer benchOrch.Close()
	}

	sum := benchSummary{
		Version:       curVer,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Hardware:      hwLabel,
		Profile:       m.Profile,
		TotalRAMGB:    m.TotalRAMGB,
		TotalVRAMGB:   m.TotalVRAMGB,
		UnifiedMemory: m.UnifiedMemory,
		Model:         modelID,
		SwarmN:        *swarmN,
	}

	if err := benchStageWarmup(ctx, benchOrch, modelID, *asJSON); err != nil {
		return err
	}
	if err := benchStageSingle(ctx, benchOrch, modelID, *asJSON, &sum); err != nil {
		return err
	}
	firstPrompt, err := benchStageKVBatch(ctx, benchOrch, modelID, fileA, fileB, *asJSON, &sum)
	if err != nil {
		return err
	}
	if err := benchStageMicroCache(ctx, benchOrch, modelID, fileA, firstPrompt, *asJSON, &sum); err != nil {
		return err
	}
	benchStageSwarm(ctx, benchOrch, modelID, *swarmN, *asJSON, &sum)

	if *asJSON {
		b, err := json.MarshalIndent(sum, "", "  ")
		if err != nil {
			return fmt.Errorf("ionmux bench: marshal json: %w", err)
		}
		fmt.Println(string(b))
		return nil
	}

	printBenchMarkdownReport(sum)
	return nil
}

func benchStageWarmup(ctx context.Context, orch *orchestrator.Orchestrator, modelID string, quiet bool) error {
	if !quiet {
		fmt.Print("[0/4] Warming up local model... ")
	}
	tWarm0 := 0.2
	if _, err := orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
		Prompt:      "Reply with OK.",
		Tier:        "code",
		Model:       modelID,
		Temperature: &tWarm0,
		MaxTokens:   8,
	}); err != nil {
		return fmt.Errorf("\nionmux bench warmup failed: %w", err)
	}
	if !quiet {
		fmt.Println("ready")
	}
	return nil
}

func benchStageSingle(ctx context.Context, orch *orchestrator.Orchestrator, modelID string, quiet bool, sum *benchSummary) error {
	if !quiet {
		fmt.Print("[1/4] Single-stream code generation (192 max tokens)... ")
	}
	t01 := 0.1
	res1, err := orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
		Prompt:      "Write a concise Go ring buffer struct with Push(float64) and Mean() float64 methods. No extra prose.",
		Tier:        "code",
		Model:       modelID,
		Temperature: &t01,
		MaxTokens:   192,
	})
	if err != nil {
		return fmt.Errorf("\nionmux bench [1/4] failed: %w", err)
	}
	decodeMs := res1.LatencyMs - res1.TTFTMs
	if decodeMs < 50 {
		decodeMs = max(1, res1.LatencyMs)
	}
	estTok := max(1.0, float64(len(res1.Content))/4.0)
	sum.SingleTTFTMs = res1.TTFTMs
	sum.SingleWallMs = res1.LatencyMs
	sum.SingleEstTokSec = estTok / (float64(decodeMs) / 1000.0)
	if !quiet {
		fmt.Printf("TTFT %dms | Wall %.2fs | ~%.1f tok/s (est. chars/4)\n",
			sum.SingleTTFTMs, float64(sum.SingleWallMs)/1000.0, sum.SingleEstTokSec)
	}
	return nil
}

func benchStageKVBatch(ctx context.Context, orch *orchestrator.Orchestrator, modelID, fileA, fileB string, quiet bool, sum *benchSummary) (string, error) {
	if !quiet {
		fmt.Print("[2/4] KV-Affinity 4-task interleaved batch (A, B, A, B)... ")
	}
	tDet := 0.1
	batchTasks := []orchestrator.BatchLocalTask{
		{ID: "A1", Tier: "code", Model: modelID, MaxTokens: 128, Temperature: &tDet, FilePaths: []string{fileA}, Prompt: "In 1 short bullet, list the exported struct names in telemetry.go."},
		{ID: "B1", Tier: "code", Model: modelID, MaxTokens: 128, Temperature: &tDet, FilePaths: []string{fileB}, Prompt: "In 1 short bullet, list the exported struct names in limiter.go."},
		{ID: "A2", Tier: "code", Model: modelID, MaxTokens: 128, Temperature: &tDet, FilePaths: []string{fileA}, Prompt: "In 1 short bullet, identify the concurrency primitive used in telemetry.go."},
		{ID: "B2", Tier: "code", Model: modelID, MaxTokens: 128, Temperature: &tDet, FilePaths: []string{fileB}, Prompt: "In 1 short bullet, identify the concurrency primitive used in limiter.go."},
	}
	rep := orch.BatchLocal(ctx, batchTasks)
	if rep.Succeeded == 0 {
		return "", fmt.Errorf("\nionmux bench [2/4] failed: all %d batch tasks errored", len(rep.Tasks))
	}
	sum.BatchWallMs = rep.WallMs
	sum.BatchPlanUs = rep.PlanSolveUs
	sum.BatchKVSavedTok = rep.EstKVSavedTokens
	sum.BatchCloudSaved = rep.TotalEstCloudTokensSaved

	ttftByID := map[string]int64{}
	for _, it := range rep.Tasks {
		if it.Error == "" {
			ttftByID[it.ID] = it.TTFTMs
		}
	}
	sum.BatchColdTTFTMs = meanNonZeroInt64(ttftByID["A1"], ttftByID["B1"])
	sum.BatchHotTTFTMs = meanNonZeroInt64(ttftByID["A2"], ttftByID["B2"])
	if !quiet {
		speedup := 1.0
		if sum.BatchHotTTFTMs > 0 {
			speedup = float64(sum.BatchColdTTFTMs) / float64(sum.BatchHotTTFTMs)
		}
		fmt.Printf("Plan %dµs | 1st-pass mean %dms -> 2nd-pass mean %dms (%.1fx) | Wall %.2fs | %d/%d OK\n",
			sum.BatchPlanUs, sum.BatchColdTTFTMs, sum.BatchHotTTFTMs, speedup,
			float64(sum.BatchWallMs)/1000.0, rep.Succeeded, len(rep.Tasks))
	}
	return batchTasks[0].Prompt, nil
}

func benchStageMicroCache(ctx context.Context, orch *orchestrator.Orchestrator, modelID, fileA, prompt string, quiet bool, sum *benchSummary) error {
	if !quiet {
		fmt.Print("[3/4] MicroCache unchanged-file repeat hit... ")
	}
	tDet := 0.1
	res3, err := orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
		Prompt:      prompt,
		Tier:        "code",
		Model:       modelID,
		FilePaths:   []string{fileA},
		Temperature: &tDet,
		MaxTokens:   128,
	})
	if err != nil {
		return fmt.Errorf("\nionmux bench [3/4] failed: %w", err)
	}
	sum.CacheHit = res3.CacheHit
	sum.CacheLatencyMs = res3.LatencyMs
	if !quiet {
		fmt.Printf("cache_hit=%v | Latency %dms\n", sum.CacheHit, sum.CacheLatencyMs)
	}
	return nil
}

func benchStageSwarm(ctx context.Context, orch *orchestrator.Orchestrator, modelID string, swarmN int, quiet bool, sum *benchSummary) {
	if !quiet {
		fmt.Printf("[4/4] Swarm load test (%d concurrent requests through AIMD Governor)... ", swarmN)
	}
	beforeSnap := orch.SwarmGovernor().Snapshot()
	tWarm := 0.25 // > 0.15 so MicroCache does not short-circuit real GPU load
	swStart := time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := 0; i < swarmN; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
				Prompt:      fmt.Sprintf("Reply with a 1-line Go comment explaining why mutexes prevent data races (worker #%d).", idx+1),
				Tier:        "code",
				Model:       modelID,
				Temperature: &tWarm,
				MaxTokens:   48,
			})
			mu.Lock()
			if err != nil {
				sum.SwarmFailed++
			} else {
				sum.SwarmSucceeded++
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	sum.SwarmWallMs = time.Since(swStart).Milliseconds()
	gSnap := orch.SwarmGovernor().Snapshot()
	sum.SwarmWindow = gSnap.Window
	sum.SwarmMaxWindow = gSnap.MaxWindow
	sum.SwarmThrottled = max(int64(0), gSnap.TotalThrottled-beforeSnap.TotalThrottled)
	if sum.SwarmThrottled > 0 {
		beforeWait := beforeSnap.AvgWaitMs * float64(beforeSnap.TotalThrottled)
		afterWait := gSnap.AvgWaitMs * float64(gSnap.TotalThrottled)
		deltaWait := max(0.0, afterWait-beforeWait)
		sum.SwarmAvgWaitMs = deltaWait / float64(sum.SwarmThrottled)
	}
	sum.SwarmBrakeReason = gSnap.BrakeReason

	if !quiet {
		fmt.Printf("%d/%d OK | Wall %.2fs | Window %d/%d | Throttled %d (avg %.0fms) | Brake: %s\n",
			sum.SwarmSucceeded, swarmN, float64(sum.SwarmWallMs)/1000.0,
			sum.SwarmWindow, sum.SwarmMaxWindow, sum.SwarmThrottled, sum.SwarmAvgWaitMs, sum.SwarmBrakeReason)
	}
}

func printBenchMarkdownReport(sum benchSummary) {
	kvSpeedup := 1.0
	if sum.BatchHotTTFTMs > 0 {
		kvSpeedup = float64(sum.BatchColdTTFTMs) / float64(sum.BatchHotTTFTMs)
	}
	vramPart := ""
	if !sum.UnifiedMemory && sum.TotalVRAMGB > 0 {
		vramPart = fmt.Sprintf(", `%.0f GB` VRAM", sum.TotalVRAMGB)
	}
	fmt.Println("\n--- Copy-pasteable Markdown table (for GitHub PRs / Issues) ---")
	fmt.Printf("| Field | Measured Value |\n")
	fmt.Printf("| :--- | :--- |\n")
	fmt.Printf("| **Machine** | %s (`%s/%s`, `%.0f GB` RAM%s, profile `%s`) |\n",
		sum.Hardware, sum.OS, sum.Arch, sum.TotalRAMGB, vramPart, sum.Profile)
	fmt.Printf("| **Local Model** | `%s` |\n", sum.Model)
	fmt.Printf("| **Single-stream (192 tok)** | `~%.1f tok/s` (est. chars/4, `%d ms` TTFT, `%.2fs` wall) |\n",
		sum.SingleEstTokSec, sum.SingleTTFTMs, float64(sum.SingleWallMs)/1000.0)
	fmt.Printf("| **4-task KV batch (`PlanKVBalancedBatch`)** | `%d ms` 1st-pass mean -> **`%d ms` 2nd-pass mean (%.1fx)** (`~%d` disk tok offloaded) |\n",
		sum.BatchColdTTFTMs, sum.BatchHotTTFTMs, kvSpeedup, sum.BatchCloudSaved)
	fmt.Printf("| **`MicroCache` repeat hit** | `cache_hit=%v`, **`%d ms`** |\n", sum.CacheHit, sum.CacheLatencyMs)
	fmt.Printf("| **Swarm load (`%d` concurrent)** | `%d/%d` OK in `%.2fs` (AIMD window `%d/%d`, throttled `%d`, brake `%s`) |\n",
		sum.SwarmN, sum.SwarmSucceeded, sum.SwarmN, float64(sum.SwarmWallMs)/1000.0,
		sum.SwarmWindow, sum.SwarmMaxWindow, sum.SwarmThrottled, sum.SwarmBrakeReason)
}

func meanNonZeroInt64(vals ...int64) int64 {
	var s, n int64
	for _, v := range vals {
		if v > 0 {
			s += v
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return s / n
}

type ablationReport struct {
	Version             string  `json:"version"`
	LogRawBytes         int     `json:"log_raw_bytes"`
	LogSmartBytes       int     `json:"log_smart_bytes"`
	LogNaiveBytes       int     `json:"log_naive_bytes"`
	LogSmartHits        int     `json:"log_smart_hits"`
	LogNaiveHits        int     `json:"log_naive_hits"`
	LogElapsedUs        int64   `json:"log_elapsed_us"`
	CodeRawBytes        int     `json:"code_raw_bytes"`
	CodeOutputBytes     int     `json:"code_output_bytes"`
	CodeZone1Identical  bool    `json:"code_zone1_identical"`
	CodeSmartIntact     bool    `json:"code_smart_intact"`
	CodeQuery2Intact    bool    `json:"code_query2_intact"`
	CodeBlindIntact     bool    `json:"code_blind_intact"`
	CodeElapsedUs       int64   `json:"code_elapsed_us"`
	QueueAffinitySwitch int     `json:"queue_affinity_switches"`
	QueueFIFOSwitch     int     `json:"queue_fifo_switches"`
	QueueCompleted      int     `json:"queue_completed"`
	QueueReorders       int64   `json:"queue_reorders"`
	AllPassed           bool    `json:"all_passed"`
	LogCompressionRatio float64 `json:"log_compression_ratio"`
}

func naiveHeadTailBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const sep = "\n... [pruned] ...\n"
	if maxBytes <= len(sep)+2 {
		return s[:maxBytes]
	}
	half := (maxBytes - len(sep)) / 2
	tail := maxBytes - len(sep) - half
	return s[:half] + sep + s[len(s)-tail:]
}

func waitForQueuedAtLeast(gov *muxalgo.SwarmGovernor, target int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if gov.Snapshot().Queued >= target {
			return true
		}
		runtime.Gosched()
		time.Sleep(500 * time.Microsecond)
	}
	return gov.Snapshot().Queued >= target
}

func runAblationBench(asJSON bool) error {
	rep := ablationReport{Version: updater.CurrentVersion()}

	// 1. Log Surprisal + Two-Pass Trimmed Welford vs Naive Head+Tail Truncation (strict 4096 B cap)
	var logBuf strings.Builder
	for i := 0; i < 800; i++ {
		lat := 11.0 + float64(i%30)*0.1
		if i == 310 {
			lat = 7950.0
		}
		if i == 450 {
			fmt.Fprintf(&logBuf, `{"ts":"2026-12-30T10:%02d:%02dZ","level":"error","req":"%08x","ids":["%08x","%08x"],"latency_ms":14.0,"status":502}`+"\n",
				(i/60)%60, i%60, 0xaa000000+i, 0xbb000000+i, 0xcc000000+i)
			continue
		}
		fmt.Fprintf(&logBuf, `{"ts":"2026-12-30T10:%02d:%02dZ","level":"info","req":"%08x","ids":["%08x","%08x"],"latency_ms":%.1f,"status":200}`+"\n",
			(i/60)%60, i%60, 0xaa000000+i, 0xbb000000+i, 0xcc000000+i, lat)
	}
	rawLog := logBuf.String()
	naiveLog := naiveHeadTailBytes(rawLog, 4096)
	t0 := time.Now()
	smartLog, _ := muxalgo.PruneByInformationDensity(rawLog, 4096)
	rep.LogElapsedUs = time.Since(t0).Microseconds()
	rep.LogRawBytes = len(rawLog)
	rep.LogSmartBytes = len(smartLog)
	rep.LogNaiveBytes = len(naiveLog)
	rep.LogCompressionRatio = float64(len(rawLog)) / float64(max(1, len(smartLog)))
	for _, needle := range []string{"7950.0", `"status":502`} {
		if strings.Contains(smartLog, needle) {
			rep.LogSmartHits++
		}
		if strings.Contains(naiveLog, needle) {
			rep.LogNaiveHits++
		}
	}

	// 2. Two-Zone Code Folding + Submodular Selection vs Query-Blind Pruning
	// Generate 90 genuinely distinct business-logic functions with the target +
	// 1-hop callee in the middle of the file, verifying both queries stay within
	// the 8000 B cap while sharing a byte-identical Zone 1 prefix.
	domains := []string{"Ledger", "Session", "Webhook", "Quota", "Audit", "Export", "Metric", "Router", "Shard", "Lease", "Token", "Queue", "Cache", "Index", "Policy", "Digest", "Bucket", "Stream"}
	verbs := []string{"Compute", "Reconcile", "Verify", "Dispatch", "Compact"}
	var codeBuf strings.Builder
	codeBuf.WriteString("package billing\n\nimport \"fmt\"\n\ntype Invoice struct {\n\tID string\n\tCents int64\n}\n\n")
	writeDistinctFunc := func(idx int) {
		dom := domains[idx%len(domains)]
		verb := verbs[(idx/len(domains))%len(verbs)]
		fn := fmt.Sprintf("%s%s%02d", verb, dom, idx)
		fmt.Fprintf(&codeBuf, "func %s(inv Invoice, factor%d int64) (string, int64) {\n", fn, idx)
		fmt.Fprintf(&codeBuf, "\tbase%s := inv.Cents + factor%d*%d\n", dom, idx, idx+3)
		fmt.Fprintf(&codeBuf, "\tscaled%s := (base%s * %d) / %d\n", fn, dom, (idx%13)+2, (idx%7)+2)
		fmt.Fprintf(&codeBuf, "\toffset%s := int64(len(inv.ID)) + scaled%s + %d\n", dom, fn, idx*19)
		fmt.Fprintf(&codeBuf, "\tguard%s := offset%s ^ int64(%d)\n", fn, dom, idx*31+7)
		fmt.Fprintf(&codeBuf, "\tif guard%s < %d {\n\t\tguard%s += %d\n\t}\n", fn, idx*5, fn, idx*11+1)
		fmt.Fprintf(&codeBuf, "\ttag%s := fmt.Sprintf(\"%s-%%s-%%d\", inv.ID, guard%s)\n", dom, strings.ToLower(fn), fn)
		fmt.Fprintf(&codeBuf, "\treturn tag%s, guard%s\n}\n\n", dom, fn)
	}
	for i := 0; i < 45; i++ {
		writeDistinctFunc(i)
	}
	codeBuf.WriteString("func ApplyDiscountRate(inv Invoice, bps int64) int64 {\n\tif bps <= 0 {\n\t\treturn inv.Cents\n\t}\n\tdelta := (inv.Cents * bps) / 10000\n\tnet := inv.Cents - delta\n\tif net < 0 {\n\t\treturn 0\n\t}\n\treturn net\n}\n\n")
	codeBuf.WriteString("func SettleBatchInvoices(items []Invoice, bps int64) int64 {\n\tvar sum int64\n\tfor _, it := range items {\n\t\tif it.ID == \"\" {\n\t\t\tcontinue\n\t\t}\n\t\tsum += ApplyDiscountRate(it, bps)\n\t}\n\treturn sum\n}\n\n")
	for i := 45; i < 90; i++ {
		writeDistinctFunc(i)
	}
	rawCode := codeBuf.String()
	rep.CodeRawBytes = len(rawCode)
	blindCode, _ := muxalgo.PruneByInformationDensity(rawCode, 8000)
	t1 := time.Now()
	f1 := muxalgo.FoldCodeTwoZone("billing.go", rawCode, "Explain how SettleBatchInvoices applies discount rate", 8000)
	f2 := muxalgo.FoldCodeTwoZone("billing.go", rawCode, "Inspect CompactLedger72 return value", 8000)
	rep.CodeElapsedUs = time.Since(t1).Microseconds()
	rep.CodeOutputBytes = max(f1.OutputBytes, f2.OutputBytes)
	rep.CodeZone1Identical = f1.UsedFolding && f2.UsedFolding && f1.PrefixSkeleton == f2.PrefixSkeleton
	rep.CodeSmartIntact = strings.Contains(f1.FocusedBlocks, "sum += ApplyDiscountRate(it, bps)") && strings.Contains(f1.FocusedBlocks, "delta := (inv.Cents * bps) / 10000")
	rep.CodeQuery2Intact = strings.Contains(f2.FocusedBlocks, "func CompactLedger72(")
	rep.CodeBlindIntact = strings.Contains(blindCode, "sum += ApplyDiscountRate(it, bps)") && strings.Contains(blindCode, "delta := (inv.Cents * bps) / 10000")

	// 3. SwarmGovernor KV-Affinity Queue vs Plain FIFO (deterministic queue barrier)
	ctx := context.Background()
	gov := muxalgo.NewSwarmGovernor(muxalgo.SwarmPolicy{Enabled: true, MaxConcurrent: 1, MaxQueue: 16})
	l0, _, _ := gov.AcquireWithAffinity(ctx, 50, "kv:A", 4000)
	interleaved := []string{"kv:B", "kv:A", "kv:B", "kv:A", "kv:B", "kv:A"}
	var mu sync.Mutex
	var gotOrder []string
	var wg sync.WaitGroup
	for i, k := range interleaved {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			l, _, err := gov.AcquireWithAffinity(ctx, 50, key, 4000)
			if err != nil {
				return
			}
			mu.Lock()
			gotOrder = append(gotOrder, key)
			mu.Unlock()
			l.Release(150, 1000, nil)
		}(k)
		if !waitForQueuedAtLeast(gov, i+1, 2*time.Second) {
			l0.Release(150, 1000, nil)
			return fmt.Errorf("ablation queue barrier timed out waiting for %d queued items", i+1)
		}
	}
	l0.Release(150, 1000, nil)
	wg.Wait()

	countSw := func(seq []string) int {
		sw, prev := 0, "kv:A"
		for _, k := range seq {
			if k != prev {
				sw++
				prev = k
			}
		}
		return sw
	}
	rep.QueueCompleted = len(gotOrder)
	rep.QueueFIFOSwitch = countSw(interleaved)
	rep.QueueAffinitySwitch = countSw(gotOrder)
	rep.QueueReorders = gov.Snapshot().TotalAffinityReorders

	logPass := rep.LogSmartHits == 2 && rep.LogSmartHits > rep.LogNaiveHits && rep.LogSmartBytes <= 4096 && rep.LogNaiveBytes <= 4096
	codePass := rep.CodeZone1Identical && rep.CodeSmartIntact && rep.CodeQuery2Intact && !rep.CodeBlindIntact && rep.CodeOutputBytes <= 8000
	queuePass := rep.QueueCompleted == len(interleaved) && rep.QueueReorders > 0 && rep.QueueAffinitySwitch < rep.QueueFIFOSwitch/2
	rep.AllPassed = logPass && codePass && queuePass

	if asJSON {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		if !rep.AllPassed {
			return fmt.Errorf("ablation gate failed")
		}
		return nil
	}

	fmt.Printf("⑂ ionmux bench --ablation (%s, offline A/B proof across 3 core muxalgo engines)\n\n", rep.Version)
	fmt.Println("| Algorithm | Naive Baseline | ionmux (`internal/muxalgo`) | Verdict |")
	fmt.Println("| :--- | :--- | :--- | :--- |")
	fmt.Printf("| **Log Surprisal + Trimmed Welford** | %d/2 anomalies (`%d B` head+tail) | **%d/2 anomalies (`%d B`, %.1fx shrink, `%d µs`)** | %s |\n",
		rep.LogNaiveHits, rep.LogNaiveBytes, rep.LogSmartHits, rep.LogSmartBytes, rep.LogCompressionRatio, rep.LogElapsedUs, passWord(logPass))
	fmt.Printf("| **Two-Zone Code Folding + Submodular** | Target+callee intact: `%v` (query-blind) | **Q1+Q2 intact: `%v/%v`, Zone 1 identical: `%v` (`%d B` <= 8 KiB, `%d µs`)** | %s |\n",
		rep.CodeBlindIntact, rep.CodeSmartIntact, rep.CodeQuery2Intact, rep.CodeZone1Identical, rep.CodeOutputBytes, rep.CodeElapsedUs, passWord(codePass))
	fmt.Printf("| **SwarmGovernor KV-Affinity Queue** | `%d` KV cache switches (FIFO) | **`%d` KV cache switch (`%d/%d` done, `%d` reorders)** | %s |\n",
		rep.QueueFIFOSwitch, rep.QueueAffinitySwitch, rep.QueueCompleted, len(interleaved), rep.QueueReorders, passWord(queuePass))
	if !rep.AllPassed {
		return fmt.Errorf("one or more ablation gates failed")
	}
	return nil
}

func passWord(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func benchSyntheticGoFile(pkg string, funcs int) string {
	pkg = strings.TrimSpace(pkg)
	if pkg == "" {
		pkg = "bench"
	}
	title := strings.ToUpper(pkg[:1]) + pkg[1:]
	var b strings.Builder
	fmt.Fprintf(&b, "package %s\n\nimport \"sync\"\n\n", pkg)
	fmt.Fprintf(&b, "// %sEngine maintains thread-safe rolling metrics for benchmark verification.\n", title)
	fmt.Fprintf(&b, "type %sEngine struct {\n\tmu     sync.Mutex\n\tvalues []float64\n}\n\n", title)
	for i := 0; i < funcs; i++ {
		fmt.Fprintf(&b, "// Step%03d records a deterministic sample into the %s buffer.\n", i, pkg)
		fmt.Fprintf(&b, "func (e *%sEngine) Step%03d(v float64) float64 {\n\te.mu.Lock()\n\tdefer e.mu.Unlock()\n\te.values = append(e.values, v+%d)\n\treturn v + %d\n}\n\n",
			title, i, i, i)
	}
	return b.String()
}
