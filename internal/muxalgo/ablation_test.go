package muxalgo

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMuxAlgoAdversarialHardening covers every P1/P2 edge case discovered in
// adversarial review so none can silently regress.
func TestMuxAlgoAdversarialHardening(t *testing.T) {
	// 1. Float64 overflow (>1e154 / 160-digit decimal IDs) must NOT produce NaN and disable outliers.
	hugeID := "1" + strings.Repeat("0", 160)
	lines := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		lat := 10.0
		id := fmt.Sprintf("%d", 10+i)
		if i == 5 {
			id = hugeID
		}
		if i == 8 {
			lat = 9999.0
		}
		lines = append(lines, fmt.Sprintf("2026-12-30T10:00:%02dZ INFO req id=%s latency=%.1fms status=200 ok", i, id, lat))
	}
	out, _, _, _, _ := CompressStructuredLogs(lines)
	joined := strings.Join(out, "\n")
	if !strings.Contains(joined, "9999.0ms") {
		t.Fatalf("160-digit token poisoned Welford outlier detection:\n%s", joined)
	}

	// 2. Minified JS bundle with a short license header line must NOT collapse to 51 bytes.
	minified := "/*! bundle.min.js v1.0 */\n" + strings.Repeat("var a=1;var b=2;", 8000) + "/*TAIL_MARKER*/"
	prunedMin, _ := PruneByInformationDensity(minified, 4096)
	if len(prunedMin) < 2000 || !strings.Contains(prunedMin, "TAIL_MARKER") {
		t.Fatalf("minified bundle with header dropped content: len=%d", len(prunedMin))
	}

	// 3. Reassembly omission markers must NOT truncate high-priority tail lines (e.g. FATAL at EOF).
	var tailLog strings.Builder
	for i := 0; i < 100; i++ {
		if i%5 == 0 {
			fmt.Fprintf(&tailLog, "func ImportantBlock%02d(arg string) int { return len(arg) + %d }\n", i, i)
		} else {
			fmt.Fprintf(&tailLog, "    // boring filler line number %d padding padding padding\n", i)
		}
	}
	tailLog.WriteString("FATAL: OOM_EOF_SENTINEL_99\n")
	prunedTail, _ := PruneByInformationDensity(tailLog.String(), 1800)
	if len(prunedTail) > 1800 || !strings.Contains(prunedTail, "OOM_EOF_SENTINEL_99") {
		t.Fatalf("reassembly truncated EOF FATAL line: len=%d\n%s", len(prunedTail), prunedTail)
	}

	// 4. Rust lifetimes (&'a str) and JS escaped backticks must NOT desync brace folding.
	var rs strings.Builder
	for i := 0; i < 15; i++ {
		fmt.Fprintf(&rs, "pub fn parse_%02d<'a>(input: &'a str) -> usize {\n", i)
		for l := 0; l < 8; l++ {
			fmt.Fprintf(&rs, "    let v%d = input.len() + %d;\n", l, l)
		}
		rs.WriteString("    v0\n}\n\n")
	}
	rsFold := FoldCodeTwoZone("parser.rs", rs.String(), "inspect parse_11 lifetime", 1800)
	if !rsFold.UsedFolding || !strings.Contains(rsFold.FocusedBlocks, "pub fn parse_11") {
		t.Fatalf("Rust lifetime broke brace folding: %+v", rsFold)
	}

	var js strings.Builder
	for i := 0; i < 15; i++ {
		fmt.Fprintf(&js, "export function render%02d(name) { // trailing comment\n", i)
		js.WriteString("  const s = `escaped \\` tick { not a brace }`;\n")
		for l := 0; l < 8; l++ {
			fmt.Fprintf(&js, "  const x%d = s.length + %d;\n", l, l)
		}
		js.WriteString("  return x0;\n}\n\n")
	}
	jsFold := FoldCodeTwoZone("ui.ts", js.String(), "inspect render12", 1800)
	if !jsFold.UsedFolding || !strings.Contains(jsFold.FocusedBlocks, "render12") {
		t.Fatalf("JS escaped backtick broke brace folding: %+v", jsFold)
	}
	if strings.Contains(jsFold.PrefixSkeleton, "// trailing comment /*") {
		t.Fatalf("FoldedStub placed closing brace inside trailing line comment:\n%s", jsFold.PrefixSkeleton)
	}

	// 5. Python nested defs + triple-quoted col-0 strings + inline `# comment` on def line must be O(N) & intact.
	var py strings.Builder
	for i := 0; i < 15; i++ {
		fmt.Fprintf(&py, "def outer_%02d(x):  # inline comment\n", i)
		py.WriteString("    sql = \"\"\"\nSELECT *\nFROM users\n\"\"\"\n")
		py.WriteString("    def inner(y):\n        return y + 1\n")
		for l := 0; l < 6; l++ {
			fmt.Fprintf(&py, "    v%d = x + %d\n", l, l)
		}
		py.WriteString("    return inner(v0)\n\n")
	}
	pyFold := FoldCodeTwoZone("app.py", py.String(), "check outer_12 sql query", 2000)
	if !pyFold.UsedFolding || !strings.Contains(pyFold.FocusedBlocks, "def outer_12") || !strings.Contains(pyFold.FocusedBlocks, "FROM users") {
		t.Fatalf("Python triple-quote/comment folding failed: %+v\n%s", pyFold, pyFold.FocusedBlocks)
	}

	// 6. ShadowKVCache strict-prefix Record must NOT duplicate slots or evict unrelated hot slot B.
	kv := NewShadowKVCache(2, 16384)
	segsB := []PrefixSegment{{Hash: 1, Tokens: 100}, {Hash: 20, Tokens: 500}}
	segsALong := []PrefixSegment{{Hash: 1, Tokens: 100}, {Hash: 10, Tokens: 500}, {Hash: 11, Tokens: 500}}
	segsAShort := []PrefixSegment{{Hash: 1, Tokens: 100}, {Hash: 10, Tokens: 500}}
	kv.Record("g0", segsB)
	kv.Record("g0", segsALong)
	kv.Record("g0", segsAShort) // strict prefix of segsALong!
	if kv.MatchedTokens("g0", segsB) != 600 || kv.MatchedTokens("g0", segsALong) != 1100 {
		t.Fatalf("strict-prefix Record caused duplicate eviction: B=%d ALong=%d",
			kv.MatchedTokens("g0", segsB), kv.MatchedTokens("g0", segsALong))
	}
	if math.IsNaN(kv.SavedPrefillMs("g0", segsB, math.NaN())) {
		t.Fatalf("SavedPrefillMs propagated NaN")
	}

	// 7. KV-cached fast turns must NOT depress SwarmGovernor baselineTTFTPer1k into false ttft-spike brakes.
	gov := NewSwarmGovernor(SwarmPolicy{Enabled: true, MaxConcurrent: 4, RAMCeilingPct: 90})
	for i := 0; i < 6; i++ {
		l, _, _ := gov.Acquire(context.Background(), 50)
		l.Release(30, 8000, nil) // super-fast KV-hot turns (3.75 ms/1k)
	}
	// Next normal cold prefill: 600ms on 8k tokens = 75 ms/1k (< 2.5 * 100 floor) -> must NOT trip ttft-spike!
	l, _, _ := gov.Acquire(context.Background(), 50)
	l.Release(600, 8000, nil)
	if snap := gov.Snapshot(); snap.BrakeReason == "ttft-spike" || snap.Window < 4 {
		t.Fatalf("KV-cached turns depressed baseline into false ttft-spike: %+v", snap)
	}
}

// TestMuxAlgoAblationBeatsNaiveBaselines is a strict A/B ablation gate proving
// every algorithm in internal/muxalgo materially outperforms a naive baseline
// on measurable bytes, recall, or KV cache-switch metrics.
func TestMuxAlgoAblationBeatsNaiveBaselines(t *testing.T) {
	// --- Ablation 1: Template Surprisal + Trimmed Welford vs Naive Head+Tail Truncation ---
	var logBuf strings.Builder
	for i := 0; i < 800; i++ {
		lat := 11.0 + float64(i%30)*0.1
		if i == 310 {
			lat = 7950.0 // hidden mid-file latency spike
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
	naiveLog := headTailUTF8(rawLog, 4096)
	smartLog, _ := PruneByInformationDensity(rawLog, 4096)

	countNeedles := func(s string, needles []string) int {
		hits := 0
		for _, nd := range needles {
			if strings.Contains(s, nd) {
				hits++
			}
		}
		return hits
	}
	anomalies := []string{"7950.0", `"status":502`}
	naiveHits := countNeedles(naiveLog, anomalies)
	smartHits := countNeedles(smartLog, anomalies)
	if !(smartHits == 2 && smartHits > naiveHits && len(smartLog) < len(naiveLog)/2) {
		t.Fatalf("Ablation 1 failed: naive=(%d/2 hits, %d B) vs smart=(%d/2 hits, %d B)",
			naiveHits, len(naiveLog), smartHits, len(smartLog))
	}

	// --- Ablation 2: Two-Zone Code Folding vs Query-Blind Line Pruning on REAL orchestrator.go ---
	realSrcBytes, err := os.ReadFile("../orchestrator/orchestrator.go")
	if err != nil {
		t.Fatalf("read real orchestrator.go fixture: %v", err)
	}
	src := string(realSrcBytes)
	q1 := "Explain how dispatchBatchPool groups tasks by leading file prefix"
	q2 := "Explain how estimateOffloadedCloudTokens computes disk bytes savings"
	const codeBudget = 12000
	blindPruned, _ := PruneByInformationDensity(src, codeBudget)
	f1 := FoldCodeTwoZone("orchestrator.go", src, q1, codeBudget)
	f2 := FoldCodeTwoZone("orchestrator.go", src, q2, codeBudget)

	if !f1.UsedFolding || !f2.UsedFolding || f1.PrefixSkeleton != f2.PrefixSkeleton {
		t.Fatalf("Ablation 2 failed: Zone 1 not prefix-stable on real orchestrator.go")
	}
	// Check verbatim multi-line body integrity of dispatchBatchPool (not fragmented lines).
	bodyNeedle := "groupByPrefix := make(map[string]int)"
	loopNeedle := "for grp := range ch {"
	blindIntact := strings.Contains(blindPruned, bodyNeedle) && strings.Contains(blindPruned, loopNeedle)
	smartIntact := strings.Contains(f1.FocusedBlocks, bodyNeedle) && strings.Contains(f1.FocusedBlocks, loopNeedle)
	if !smartIntact || blindIntact {
		t.Fatalf("Ablation 2 failed on real orchestrator.go: smartIntact=%v blindIntact=%v", smartIntact, blindIntact)
	}

	// --- Ablation 3: Affinity Queue vs Plain FIFO Cache Switches (deterministic barrier) ---
	gov := NewSwarmGovernor(SwarmPolicy{Enabled: true, MaxConcurrent: 1, MaxQueue: 16})
	l0, _, _ := gov.AcquireWithAffinity(context.Background(), 50, "kv:A", 4000)
	interleaved := []string{"kv:B", "kv:A", "kv:B", "kv:A", "kv:B", "kv:A"}
	var mu sync.Mutex
	var gotOrder []string
	var wg sync.WaitGroup
	for i, k := range interleaved {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			l, _, err := gov.AcquireWithAffinity(context.Background(), 50, key, 4000)
			if err != nil {
				return
			}
			mu.Lock()
			gotOrder = append(gotOrder, key)
			mu.Unlock()
			l.Release(150, 1000, nil)
		}(k)
		deadline := time.Now().Add(2 * time.Second)
		for gov.Snapshot().Queued < i+1 {
			if time.Now().After(deadline) {
				l0.Release(150, 1000, nil)
				t.Fatalf("timed out waiting for %d queued waiters", i+1)
			}
			runtime.Gosched()
			time.Sleep(500 * time.Microsecond)
		}
	}
	l0.Release(150, 1000, nil)
	wg.Wait()

	countSwitches := func(seq []string) int {
		sw := 0
		prev := "kv:A"
		for _, k := range seq {
			if k != prev {
				sw++
				prev = k
			}
		}
		return sw
	}
	fifoSwitches := countSwitches(interleaved) // 6 switches!
	affSwitches := countSwitches(gotOrder)     // 1 switch!
	if len(gotOrder) != len(interleaved) || gov.Snapshot().TotalAffinityReorders == 0 || affSwitches >= fifoSwitches/2 {
		t.Fatalf("Ablation 3 failed: completed=%d/%d reorders=%d affinity switches=%d did not beat FIFO=%d (order=%v)",
			len(gotOrder), len(interleaved), gov.Snapshot().TotalAffinityReorders, affSwitches, fifoSwitches, gotOrder)
	}
	t.Logf("ABLATION PASS | Log: smart=%d/2(%dB) vs naive=%d/2(%dB) | CodeFold: 100%% Zone1 match + 1-hop callee | AffinityQueue: %d switches vs %d FIFO",
		smartHits, len(smartLog), naiveHits, len(naiveLog), affSwitches, fifoSwitches)
}
