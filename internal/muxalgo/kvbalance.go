package muxalgo

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BatchTask describes one subtask for KV-affinity multi-worker batch placement.
type BatchTask struct {
	Index     int
	FilePaths []string
	FileBytes map[string]float64 // Optional byte weights (falls back to cached os.Stat or 4096 B)
	Prompt    string
	MaxTokens int
	Tier      string // "fast" | "code" | "reason" | ""
	Model     string // Non-empty when caller pins an explicit model
}

// BatchWorker describes one local GPU worker pool.
type BatchWorker struct {
	ID           string
	Model        string   // Default model served by this pool (optional, used for explicit model pins)
	AllowedTiers []string // Empty means generalist; e.g. ["code","reason"] or ["fast"]
	SpeedTokS    float64  // Live EWMA tok/s from AdaptiveRouter (defaults to 40.0)
	QueueLoad    float64  // Existing in-flight token work on this worker
}

// BatchPlan is the worker assignment and per-worker execution order returned by
// PlanKVBalancedBatch.
type BatchPlan struct {
	WorkerQueues           [][]int // Per-worker ordered list of BatchTask.Index
	Assignment             []int   // Parallel to input tasks: task position -> worker index
	Objective              float64 // Final discrete cost objective (lower is better)
	EstimatedKVSavedTokens float64 // Adjacent intra-worker shared-prefix prefill tokens along paths
	EstimatedMakespan      float64 // max_k (QueueLoad_k + sum_{s_i=k} work_i) / speed_k
	SolveTimeUs            int64   // Wall-clock planning duration in microseconds
}

// CanonicalFilePaths cleans, deduplicates, and sorts file paths in a deterministic
// canonical order so both the planner and attachLocalFiles produce matching
// token-0 prefixes for MLX / vLLM / SGLang / llama.cpp prefix KV caches.
func CanonicalFilePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := filepath.Clean(strings.TrimSpace(raw))
		if p == "" || p == "." {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// PlanKVBalancedBatch jointly balances execution time across heterogeneous local
// GPU workers while keeping shared-prefix tasks together on the same worker and
// ordered adjacently to maximize KV-cache prefix reuse.
//
// Algorithm:
//  1. Canonicalize & sort attached file paths so token-0 prefixes align with real
//     prefix KV caches, and measure longest common prefix byte overlap between tasks.
//  2. Construct a deterministic prefix-grouped initial placement (heaviest prefix
//     groups assigned to fastest least-loaded allowed workers) minimizing:
//     Cost(s) = -gamma * sum_{i<j} J_norm[i,j] * 1[s_i == s_j]
//     + lambda * sum_k (L_k^2 / v_k)
//     Speed-weighting by 1/v_k equalizes worker completion times L_k / v_k, and
//     degree-normalizing J_norm bounds KV coupling linearly O(m) so a shared file
//     across all tasks never collapses a multi-GPU cluster onto a single GPU.
//  3. Polish to a strict discrete local minimum via exact 1-task moves and 2-task
//     pairwise swaps with incremental O(1) cost evaluation.
//  4. Order each worker's queue by nearest-neighbor max-prefix-overlap traversal
//     starting from a low-degree chain endpoint.
func PlanKVBalancedBatch(tasks []BatchTask, workers []BatchWorker) BatchPlan {
	start := time.Now()
	n := len(tasks)
	k := len(workers)
	if n == 0 || k == 0 {
		return BatchPlan{
			WorkerQueues: make([][]int, k),
			SolveTimeUs:  time.Since(start).Microseconds(),
		}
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

	if k == 1 {
		assign := make([]int, n)
		return buildFinalPlan(tasks, workers, assign, work, speeds, qLoads, rawKV, normKV, gamma, lambda, start)
	}

	// Phase 1: Seed with prefix-grouped LPT placement (each prefix group tries to
	// stay intact on the worker finishing soonest; ungrouped tasks place individually).
	assign := initPrefixGroupedLPT(n, k, canonPaths, work, speeds, qLoads, allowed)

	// Phase 2: Polish with exact 1-task moves and 2-task swaps until convergence.
	refineLocalSearch(assign, n, k, work, speeds, qLoads, normKV, allowed, gamma, lambda)

	return buildFinalPlan(tasks, workers, assign, work, speeds, qLoads, rawKV, normKV, gamma, lambda, start)
}

func initPrefixGroupedLPT(
	n, k int,
	canonPaths [][]string,
	work, speeds, qLoads []float64,
	allowed []bool,
) []int {
	type taskGroup struct {
		key       string
		indices   []int
		totalWork float64
	}
	groupIdx := make(map[string]int, n)
	groups := make([]taskGroup, 0, n)
	for i := 0; i < n; i++ {
		if len(canonPaths[i]) == 0 {
			groups = append(groups, taskGroup{indices: []int{i}, totalWork: work[i]})
			continue
		}
		key := canonPaths[i][0]
		if idx, ok := groupIdx[key]; ok {
			groups[idx].indices = append(groups[idx].indices, i)
			groups[idx].totalWork += work[i]
		} else {
			groupIdx[key] = len(groups)
			groups = append(groups, taskGroup{key: key, indices: []int{i}, totalWork: work[i]})
		}
	}
	sort.Slice(groups, func(a, b int) bool {
		if groups[a].totalWork != groups[b].totalWork {
			return groups[a].totalWork > groups[b].totalWork
		}
		if groups[a].key != groups[b].key {
			return groups[a].key < groups[b].key
		}
		return groups[a].indices[0] < groups[b].indices[0]
	})

	assign := make([]int, n)
	loads := make([]float64, k)
	copy(loads, qLoads)

	for _, g := range groups {
		// Pick the worker with lowest projected completion time that accepts all
		// tasks in the group; if mixed tiers exist, place each task individually.
		bestW := -1
		bestFinish := math.Inf(1)
		for w := 0; w < k; w++ {
			ok := true
			for _, i := range g.indices {
				if !allowed[i*k+w] {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			finish := (loads[w] + g.totalWork) / speeds[w]
			if bestW == -1 || finish < bestFinish-1e-9 {
				bestFinish = finish
				bestW = w
			}
		}
		if bestW >= 0 {
			for _, i := range g.indices {
				assign[i] = bestW
			}
			loads[bestW] += g.totalWork
			continue
		}
		for _, i := range g.indices {
			wPick := 0
			minFin := math.Inf(1)
			for w := 0; w < k; w++ {
				if !allowed[i*k+w] {
					continue
				}
				fin := (loads[w] + work[i]) / speeds[w]
				if fin < minFin {
					minFin = fin
					wPick = w
				}
			}
			assign[i] = wPick
			loads[wPick] += work[i]
		}
	}
	return assign
}

// refineLocalSearch performs exact 1-task moves and 2-task pairwise swaps using
// incremental kvOn[i*k+w] caches so every candidate move evaluates in O(1).
func refineLocalSearch(
	assign []int,
	n, k int,
	work, speeds, qLoads, normKV []float64,
	allowed []bool,
	gamma, lambda float64,
) {
	loads := make([]float64, k)
	copy(loads, qLoads)
	for i := 0; i < n; i++ {
		loads[assign[i]] += work[i]
	}

	// kvOn[i*k+w] = sum_{j != i, assign[j] == w} normKV[i, j].
	kvOn := make([]float64, n*k)
	for i := 0; i < n; i++ {
		rowJ := normKV[i*n : (i+1)*n]
		for j := 0; j < n; j++ {
			if j != i && rowJ[j] > 0 {
				kvOn[i*k+assign[j]] += rowJ[j]
			}
		}
	}

	moveTask := func(i, fromW, toW int) {
		assign[i] = toW
		loads[fromW] -= work[i]
		loads[toW] += work[i]
		rowJ := normKV[i*n : (i+1)*n]
		for m := 0; m < n; m++ {
			if m != i {
				if v := rowJ[m]; v > 0 {
					kvOn[m*k+fromW] -= v
					kvOn[m*k+toW] += v
				}
			}
		}
	}

	for pass := 0; pass < 64; pass++ {
		improved := false

		// 1-task exact descent.
		for i := 0; i < n; i++ {
			curW := assign[i]
			wi := work[i]
			curKV := kvOn[i*k+curW]
			lCur0 := loads[curW] - wi
			curLoadCost := (lambda / speeds[curW]) * (loads[curW]*loads[curW] - lCur0*lCur0)

			bestW := curW
			bestDelta := -1e-9
			for w := 0; w < k; w++ {
				if w == curW || !allowed[i*k+w] {
					continue
				}
				lNew1 := loads[w] + wi
				newLoadCost := (lambda / speeds[w]) * (lNew1*lNew1 - loads[w]*loads[w])
				delta := -gamma*(kvOn[i*k+w]-curKV) + (newLoadCost - curLoadCost)
				if delta < bestDelta {
					bestDelta = delta
					bestW = w
				}
			}
			if bestW != curW {
				moveTask(i, curW, bestW)
				improved = true
			}
		}

		// 2-task pairwise swaps break symmetry when two clusters are split across workers.
		for i := 0; i < n; i++ {
			wa := assign[i]
			wi := work[i]
			for j := i + 1; j < n; j++ {
				wb := assign[j]
				if wa == wb || !allowed[i*k+wb] || !allowed[j*k+wa] {
					continue
				}
				wj := work[j]
				jij := normKV[i*n+j]
				deltaKV := (kvOn[i*k+wb] - kvOn[i*k+wa]) + (kvOn[j*k+wa] - kvOn[j*k+wb]) - 2.0*jij
				lA0 := loads[wa]
				lA1 := lA0 - wi + wj
				lB0 := loads[wb]
				lB1 := lB0 - wj + wi
				deltaLoad := (lambda/speeds[wa])*(lA1*lA1-lA0*lA0) + (lambda/speeds[wb])*(lB1*lB1-lB0*lB0)
				if -gamma*deltaKV+deltaLoad < -1e-9 {
					moveTask(i, wa, wb)
					moveTask(j, wb, wa)
					wa = wb
					improved = true
				}
			}
		}

		if !improved {
			break
		}
	}
}

func buildFinalPlan(
	tasks []BatchTask,
	workers []BatchWorker,
	assign []int,
	work, speeds, qLoads, rawKV, normKV []float64,
	gamma, lambda float64,
	start time.Time,
) BatchPlan {
	n := len(tasks)
	k := len(workers)

	buckets := make([][]int, k)
	for i := 0; i < n; i++ {
		buckets[assign[i]] = append(buckets[assign[i]], i)
	}

	posQueues := make([][]int, k)
	queues := make([][]int, k)
	for w := 0; w < k; w++ {
		orderedPos := orderMaxPrefixPath(buckets[w], work, rawKV, n)
		posQueues[w] = orderedPos
		q := make([]int, len(orderedPos))
		for idx, pos := range orderedPos {
			q[idx] = tasks[pos].Index
		}
		queues[w] = q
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

// orderMaxPrefixPath orders a worker's assigned task positions via nearest-neighbor
// maximum shared-prefix traversal, starting from a lowest positive-degree endpoint
// (so chain topologies A-B-C traverse end-to-end instead of breaking in the middle),
// tie-breaking by shortest work (SJF).
func orderMaxPrefixPath(posList []int, work, rawKV []float64, n int) []int {
	m := len(posList)
	if m <= 1 {
		return posList
	}

	startIdx := 0
	bestHasEdge := false
	bestDeg := math.Inf(1)
	for a := 0; a < m; a++ {
		pa := posList[a]
		deg := 0.0
		for b := 0; b < m; b++ {
			if a != b {
				deg += rawKV[pa*n+posList[b]]
			}
		}
		hasEdge := deg > 0
		better := false
		if hasEdge && !bestHasEdge {
			better = true
		} else if hasEdge == bestHasEdge {
			if hasEdge {
				if deg < bestDeg-1e-9 || (math.Abs(deg-bestDeg) <= 1e-9 && work[pa] < work[posList[startIdx]]) {
					better = true
				}
			} else if work[pa] < work[posList[startIdx]] {
				better = true
			}
		}
		if better {
			bestHasEdge = hasEdge
			bestDeg = deg
			startIdx = a
		}
	}

	used := make([]bool, m)
	order := make([]int, 0, m)
	cur := posList[startIdx]
	used[startIdx] = true
	order = append(order, cur)

	for len(order) < m {
		nextIdx := -1
		bestJ := -1.0
		for b := 0; b < m; b++ {
			if used[b] {
				continue
			}
			pb := posList[b]
			jv := rawKV[cur*n+pb]
			if nextIdx == -1 || jv > bestJ+1e-9 || (math.Abs(jv-bestJ) <= 1e-9 && work[pb] < work[posList[nextIdx]]) {
				bestJ = jv
				nextIdx = b
			}
		}
		used[nextIdx] = true
		cur = posList[nextIdx]
		order = append(order, cur)
	}
	return order
}

func evaluateBatchPlan(
	assign []int,
	posQueues [][]int,
	work, speeds, qLoads, rawKV, normKV []float64,
	gamma, lambda float64,
) (objective, kvSaved, makespan float64) {
	n := len(assign)
	k := len(speeds)

	kvObj := 0.0
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if assign[i] == assign[j] {
				kvObj -= gamma * normKV[i*n+j]
			}
		}
	}

	loads := make([]float64, k)
	copy(loads, qLoads)
	for i := 0; i < n; i++ {
		loads[assign[i]] += work[i]
	}

	// Credit adjacent prefix KV savings into effective worker makespan too.
	kvCredit := make([]float64, k)
	for w, pq := range posQueues {
		for s := 1; s < len(pq); s++ {
			savedTok := rawKV[pq[s-1]*n+pq[s]]
			kvSaved += savedTok
			kvCredit[w] += savedTok * 0.25 // decode-equivalent prefill time saved
		}
	}

	loadObj := 0.0
	for w := 0; w < k; w++ {
		loadObj += lambda * (loads[w] * loads[w]) / speeds[w]
		effLoad := loads[w] - kvCredit[w]
		if effLoad < 0 {
			effLoad = 0
		}
		t := effLoad / speeds[w]
		if t > makespan {
			makespan = t
		}
	}

	return kvObj + loadObj, kvSaved, makespan
}

func sanitizeWorkers(workers []BatchWorker) (speeds, qLoads []float64) {
	k := len(workers)
	speeds = make([]float64, k)
	qLoads = make([]float64, k)
	maxSpd := 0.0
	for w, wk := range workers {
		s := wk.SpeedTokS
		if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 {
			s = 40.0
		}
		speeds[w] = s
		if s > maxSpd {
			maxSpd = s
		}
		q := wk.QueueLoad
		if !math.IsNaN(q) && !math.IsInf(q, 0) && q > 0 {
			qLoads[w] = q
		}
	}
	if maxSpd <= 0 {
		maxSpd = 1.0
	}
	for w := range speeds {
		speeds[w] /= maxSpd
	}
	return speeds, qLoads
}

func prepareCanonicalFiles(tasks []BatchTask) ([][]string, map[string]float64) {
	n := len(tasks)
	canon := make([][]string, n)
	statCache := make(map[string]float64)

	for i, t := range tasks {
		cp := CanonicalFilePaths(t.FilePaths)
		canon[i] = cp
		for _, p := range cp {
			if _, ok := statCache[p]; ok {
				continue
			}
			if v, ok := lookupFileOverride(p, t.FileBytes); ok {
				statCache[p] = v
				continue
			}
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Size() > 0 {
				// Cap to max pruned attachment size (512 KiB) so huge files do not distort cost math.
				sz := float64(fi.Size())
				if sz > 512*1024 {
					sz = 512 * 1024
				}
				statCache[p] = sz
			} else {
				statCache[p] = 4096.0
			}
		}
	}
	return canon, statCache
}

func lookupFileOverride(cleanPath string, overrides map[string]float64) (float64, bool) {
	if len(overrides) == 0 {
		return 0, false
	}
	if v, ok := overrides[cleanPath]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
		return v, true
	}
	for k, v := range overrides {
		if filepath.Clean(strings.TrimSpace(k)) == cleanPath && !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			return v, true
		}
	}
	return 0, false
}

func computeBatchWork(tasks []BatchTask, canonPaths [][]string, fileWeights map[string]float64) []float64 {
	n := len(tasks)
	work := make([]float64, n)
	for i, t := range tasks {
		fb := 0.0
		for _, p := range canonPaths[i] {
			fb += fileWeights[p]
		}
		pf := fb/4.0 + float64(len(t.Prompt))/4.0
		if pf < 64 {
			pf = 64
		}
		dec := float64(t.MaxTokens)
		if dec <= 0 {
			dec = 256
		}
		work[i] = pf*0.25 + dec
	}
	return work
}

// buildPrefixMatrices computes:
//   - rawKV[i,j]: true common-prefix file tokens shared from index 0 between canonically
//     sorted file lists of tasks i and j (matching real token-0 prefix KV caches).
//   - normKV[i,j]: decode-equivalent (0.25x) degree-normalized coupling weight so m
//     tasks sharing a file yield linear O(m) attraction rather than O(m^2) collapse.
func buildPrefixMatrices(canonPaths [][]string, fileWeights map[string]float64) (rawKV, normKV []float64) {
	n := len(canonPaths)
	rawKV = make([]float64, n*n)
	normKV = make([]float64, n*n)
	degCount := make([]int, n)

	for i := 0; i < n; i++ {
		pi := canonPaths[i]
		if len(pi) == 0 {
			continue
		}
		for j := i + 1; j < n; j++ {
			pj := canonPaths[j]
			if len(pj) == 0 {
				continue
			}
			commonBytes := 0.0
			lim := min(len(pi), len(pj))
			for f := 0; f < lim; f++ {
				if pi[f] != pj[f] {
					break
				}
				commonBytes += fileWeights[pi[f]]
			}
			if commonBytes > 0 {
				tok := commonBytes / 4.0
				rawKV[i*n+j] = tok
				rawKV[j*n+i] = tok
				degCount[i]++
				degCount[j]++
			}
		}
	}

	// Degree-normalize into decode-equivalent units so a task's total attraction across
	// all peers never exceeds its own 0.25x prefill cost (prevents single-GPU collapse).
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			raw := rawKV[i*n+j]
			if raw <= 0 {
				continue
			}
			denom := float64(max(1, max(degCount[i], degCount[j])))
			val := (raw * 0.25) / denom
			normKV[i*n+j] = val
			normKV[j*n+i] = val
		}
	}
	return rawKV, normKV
}

func buildTierConstraints(tasks []BatchTask, workers []BatchWorker) []bool {
	n := len(tasks)
	k := len(workers)
	allowed := make([]bool, n*k)

	workerAllows := func(wk BatchWorker, tier string) bool {
		if len(wk.AllowedTiers) == 0 || tier == "" {
			return true
		}
		for _, a := range wk.AllowedTiers {
			if strings.EqualFold(strings.TrimSpace(a), tier) {
				return true
			}
		}
		return false
	}

	for i, t := range tasks {
		tier := strings.ToLower(strings.TrimSpace(t.Tier))
		// Explicit model pin routes to the matching worker pool when one declares that model,
		// falling back to worker 0 (primary model-swapping pool).
		if wantModel := strings.TrimSpace(t.Model); wantModel != "" {
			matched := false
			for w, wk := range workers {
				if wk.Model != "" && strings.EqualFold(strings.TrimSpace(wk.Model), wantModel) {
					allowed[i*k+w] = true
					matched = true
				}
			}
			if !matched {
				allowed[i*k] = true
			}
			continue
		}
		anyAllowed := false
		for w, wk := range workers {
			if workerAllows(wk, tier) {
				allowed[i*k+w] = true
				anyAllowed = true
			}
		}
		if !anyAllowed {
			// Fallback to worker 0 (primary capable pool) so no task is ever orphaned.
			allowed[i*k] = true
		}
	}
	return allowed
}
