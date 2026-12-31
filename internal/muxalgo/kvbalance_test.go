package muxalgo

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// greedyBaselineBatch assigns each task to the least-loaded allowed worker in
// arrival order (no KV-affinity clustering or reordering) for test comparison.
func greedyBaselineBatch(tasks []BatchTask, workers []BatchWorker) BatchPlan {
	start := time.Now()
	n := len(tasks)
	k := len(workers)
	if n == 0 || k == 0 {
		return BatchPlan{WorkerQueues: make([][]int, k)}
	}
	speeds, qLoads := sanitizeWorkers(workers)
	canonPaths, fileWeights := prepareCanonicalFiles(tasks)
	work := computeBatchWork(tasks, canonPaths, fileWeights)
	rawKV, normKV := buildPrefixMatrices(canonPaths, fileWeights)
	allowed := buildTierConstraints(tasks, workers)

	totalWork := 0.0
	for _, w := range work {
		totalWork += w
	}
	avgWork := totalWork / float64(n)
	if avgWork <= 0 {
		avgWork = 256
	}
	const gamma = 1.0
	lambda := 0.65 / math.Max(1.0, avgWork)

	loads := make([]float64, k)
	copy(loads, qLoads)
	assign := make([]int, n)
	for i := 0; i < n; i++ {
		bestW := -1
		bestFinish := math.Inf(1)
		for w := 0; w < k; w++ {
			if !allowed[i*k+w] {
				continue
			}
			finish := (loads[w] + work[i]) / speeds[w]
			if bestW == -1 || finish < bestFinish {
				bestFinish = finish
				bestW = w
			}
		}
		if bestW < 0 {
			bestW = 0
		}
		assign[i] = bestW
		loads[bestW] += work[i]
	}

	posQueues := make([][]int, k)
	queues := make([][]int, k)
	for i := 0; i < n; i++ {
		w := assign[i]
		posQueues[w] = append(posQueues[w], i)
		queues[w] = append(queues[w], tasks[i].Index)
	}
	obj, kvSaved, makespan := evaluateBatchPlan(assign, posQueues, work, speeds, qLoads, rawKV, normKV, gamma, lambda)
	return BatchPlan{
		WorkerQueues:           queues,
		Assignment:             assign,
		Objective:              obj,
		EstimatedKVSavedTokens: kvSaved,
		EstimatedMakespan:      makespan,
		SolveTimeUs:            time.Since(start).Microseconds(),
	}
}

func TestKVBalancedBatchBeatsGreedyAndAvoidsCollapse(t *testing.T) {
	fileSizes := map[string]float64{
		"internal/auth/oauth.go":    18000,
		"internal/auth/jwt.go":      14000,
		"internal/store/sqlite.go":  22000,
		"internal/store/fts5.go":    16000,
		"internal/server/http.go":   20000,
		"internal/server/sse.go":    15000,
		"internal/config/config.go": 8000,
	}

	// Interleaved 12-task swarm across 3 modules with mixed file order (canonicalized internally).
	tasks := []BatchTask{
		{Index: 0, FilePaths: []string{"internal/auth/oauth.go", "internal/auth/jwt.go"}, FileBytes: fileSizes, MaxTokens: 320},
		{Index: 1, FilePaths: []string{"internal/store/sqlite.go", "internal/store/fts5.go"}, FileBytes: fileSizes, MaxTokens: 350},
		{Index: 2, FilePaths: []string{"internal/auth/jwt.go", "internal/auth/oauth.go"}, FileBytes: fileSizes, MaxTokens: 280},
		{Index: 3, FilePaths: []string{"internal/store/fts5.go", "internal/store/sqlite.go"}, FileBytes: fileSizes, MaxTokens: 300},
		{Index: 4, FilePaths: []string{"internal/server/http.go", "internal/server/sse.go"}, FileBytes: fileSizes, MaxTokens: 340},
		{Index: 5, FilePaths: []string{"internal/auth/jwt.go"}, FileBytes: fileSizes, MaxTokens: 290},
		{Index: 6, FilePaths: []string{"internal/store/fts5.go"}, FileBytes: fileSizes, MaxTokens: 310},
		{Index: 7, FilePaths: []string{"internal/server/http.go"}, FileBytes: fileSizes, MaxTokens: 260},
		{Index: 8, FilePaths: []string{"internal/auth/jwt.go", "internal/auth/oauth.go"}, FileBytes: fileSizes, MaxTokens: 240},
		{Index: 9, FilePaths: []string{"internal/server/sse.go", "internal/server/http.go"}, FileBytes: fileSizes, MaxTokens: 300},
		{Index: 10, FilePaths: []string{"internal/store/fts5.go", "internal/store/sqlite.go"}, FileBytes: fileSizes, MaxTokens: 270},
		{Index: 11, FilePaths: []string{"internal/server/http.go", "internal/server/sse.go"}, FileBytes: fileSizes, MaxTokens: 250},
	}

	workers := []BatchWorker{
		{ID: "gpu-0", SpeedTokS: 56.0},
		{ID: "gpu-1", SpeedTokS: 42.0},
	}

	plan := PlanKVBalancedBatch(tasks, workers)
	greedy := greedyBaselineBatch(tasks, workers)

	t.Logf("KVBalance: obj=%.1f kv_saved=%.0f tok makespan=%.1f solve=%dµs queues=%v",
		plan.Objective, plan.EstimatedKVSavedTokens, plan.EstimatedMakespan, plan.SolveTimeUs, plan.WorkerQueues)
	t.Logf("Greedy:    obj=%.1f kv_saved=%.0f tok makespan=%.1f solve=%dµs queues=%v",
		greedy.Objective, greedy.EstimatedKVSavedTokens, greedy.EstimatedMakespan, greedy.SolveTimeUs, greedy.WorkerQueues)

	seen := map[int]bool{}
	for _, q := range plan.WorkerQueues {
		for _, idx := range q {
			if seen[idx] {
				t.Fatalf("duplicate task index %d", idx)
			}
			seen[idx] = true
		}
	}
	if len(seen) != len(tasks) {
		t.Fatalf("expected %d unique tasks, got %d", len(tasks), len(seen))
	}
	if plan.Objective >= greedy.Objective {
		t.Fatalf("expected KVBalance objective (%.1f) < greedy (%.1f)", plan.Objective, greedy.Objective)
	}
	if plan.EstimatedKVSavedTokens <= greedy.EstimatedKVSavedTokens {
		t.Fatalf("expected KVBalance KV saved (%.0f) > greedy (%.0f)", plan.EstimatedKVSavedTokens, greedy.EstimatedKVSavedTokens)
	}
	// Determinism check.
	plan2 := PlanKVBalancedBatch(tasks, workers)
	if fmt.Sprint(plan.WorkerQueues) != fmt.Sprint(plan2.WorkerQueues) {
		t.Fatalf("non-deterministic queues: %v vs %v", plan.WorkerQueues, plan2.WorkerQueues)
	}
}

func TestKVBalancedBatchNoSingleGPUCollapseOnSharedFile(t *testing.T) {
	// Auditor M2 counterexample: 16 tasks all reading one huge 20KB shared file across 4 identical GPUs.
	// Must spread across all 4 GPUs instead of collapsing onto 1 GPU.
	fileSizes := map[string]float64{"shared.go": 20000}
	tasks := make([]BatchTask, 16)
	for i := range tasks {
		tasks[i] = BatchTask{
			Index:     i,
			FilePaths: []string{"shared.go"},
			FileBytes: fileSizes,
			MaxTokens: 256,
		}
	}
	workers := []BatchWorker{
		{ID: "gpu-0", SpeedTokS: 60},
		{ID: "gpu-1", SpeedTokS: 60},
		{ID: "gpu-2", SpeedTokS: 60},
		{ID: "gpu-3", SpeedTokS: 60},
	}
	plan := PlanKVBalancedBatch(tasks, workers)
	for w, q := range plan.WorkerQueues {
		if len(q) < 2 {
			t.Fatalf("single-GPU collapse detected: worker %d only got %d tasks (queues=%v)", w, len(q), plan.WorkerQueues)
		}
	}
}

func TestKVBalancedBatchSpeedWeightedBalance(t *testing.T) {
	// Auditor M1 check: v0=100, v1=50 with 12 identical tasks (no KV coupling).
	// Speed-weighted penalty L^2/v must split 8:4 (equal finish times), NOT 10:2 (4:1 overload).
	tasks := make([]BatchTask, 12)
	for i := range tasks {
		tasks[i] = BatchTask{Index: i, MaxTokens: 300}
	}
	workers := []BatchWorker{
		{ID: "fast", SpeedTokS: 100},
		{ID: "slow", SpeedTokS: 50},
	}
	plan := PlanKVBalancedBatch(tasks, workers)
	c0, c1 := len(plan.WorkerQueues[0]), len(plan.WorkerQueues[1])
	if c0 != 8 || c1 != 4 {
		t.Fatalf("expected 8:4 proportional split for 2:1 speeds, got %d:%d", c0, c1)
	}
}

func TestKVBalancedBatchTierIsolationAndReasonSafety(t *testing.T) {
	// Auditor C2 check: "reason" (DeepSeek-R1) and "code" tasks must NEVER be hijacked onto the 3B "fast" worker.
	tasks := []BatchTask{
		{Index: 0, Tier: "fast", MaxTokens: 128},
		{Index: 1, Tier: "reason", MaxTokens: 512},
		{Index: 2, Tier: "code", MaxTokens: 512},
		{Index: 3, Tier: "fast", MaxTokens: 128, Model: "custom-7b"},
	}
	workers := []BatchWorker{
		{ID: "code-7b-spec", AllowedTiers: []string{"code", "reason"}, SpeedTokS: 56},
		{ID: "fast-3b-batch", AllowedTiers: []string{"fast"}, SpeedTokS: 95},
	}
	plan := PlanKVBalancedBatch(tasks, workers)
	if plan.Assignment[0] != 1 {
		t.Fatalf("expected fast task on worker 1, got %d", plan.Assignment[0])
	}
	if plan.Assignment[1] != 0 || plan.Assignment[2] != 0 {
		t.Fatalf("expected reason and code tasks on worker 0, got %v", plan.Assignment)
	}
	if plan.Assignment[3] != 0 {
		t.Fatalf("expected model-pinned task on primary worker 0, got %d", plan.Assignment[3])
	}
}

func TestKVBalancedBatchChainStartAndNaNSafety(t *testing.T) {
	// Auditor M5: chain A([a,b]) - B([a]) - C([a,b,c]) must traverse cleanly without zero-edge jump.
	fileSizes := map[string]float64{"a.go": 8000, "b.go": 8000, "c.go": 8000}
	tasks := []BatchTask{
		{Index: 0, FilePaths: []string{"a.go"}, FileBytes: fileSizes, MaxTokens: 200},
		{Index: 1, FilePaths: []string{"a.go", "b.go"}, FileBytes: fileSizes, MaxTokens: 200},
		{Index: 2, FilePaths: []string{"a.go", "b.go", "c.go"}, FileBytes: fileSizes, MaxTokens: 200},
	}
	// Auditor M6: NaN / +Inf speeds and queue loads must never produce NaN objective or panics.
	workers := []BatchWorker{
		{ID: "w0", SpeedTokS: math.NaN(), QueueLoad: math.Inf(1)},
	}
	plan := PlanKVBalancedBatch(tasks, workers)
	if math.IsNaN(plan.Objective) || math.IsInf(plan.Objective, 0) {
		t.Fatalf("expected finite objective with NaN/Inf worker inputs, got %v", plan.Objective)
	}
	if plan.EstimatedKVSavedTokens <= 0 {
		t.Fatalf("expected positive prefix KV savings along chain, got %.0f", plan.EstimatedKVSavedTokens)
	}
}

func BenchmarkPlanKVBalancedBatch16x4(b *testing.B) {
	fileSizes := map[string]float64{
		"a.go": 16000, "b.go": 12000, "c.go": 20000, "d.go": 14000,
	}
	tasks := make([]BatchTask, 16)
	files := []string{"a.go", "b.go", "c.go", "d.go"}
	for i := range tasks {
		tasks[i] = BatchTask{
			Index:     i,
			FilePaths: []string{files[i%4], files[(i+1)%4]},
			FileBytes: fileSizes,
			MaxTokens: 256 + (i%4)*64,
		}
	}
	workers := []BatchWorker{
		{ID: "w0", SpeedTokS: 56},
		{ID: "w1", SpeedTokS: 95},
		{ID: "w2", SpeedTokS: 120},
		{ID: "w3", SpeedTokS: 42},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = PlanKVBalancedBatch(tasks, workers)
	}
}
