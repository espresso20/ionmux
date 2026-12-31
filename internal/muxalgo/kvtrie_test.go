package muxalgo

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestShadowKVCachePrefixTrieAndLRUEviction(t *testing.T) {
	kv := NewShadowKVCache(2, 16384)
	sys := "You are a local code assistant."
	fileA := "Attached local files:\n--- FILE: a.go ---\n" + strings.Repeat("func A() { x := 1 }\n", 60)
	fileB := "Attached local files:\n--- FILE: b.go ---\n" + strings.Repeat("func B() { y := 2 }\n", 60)
	fileC := "Attached local files:\n--- FILE: c.go ---\n" + strings.Repeat("func C() { z := 3 }\n", 60)

	segsA1 := BuildPrefixSegments(sys, fileA+"\n--- FOCUSED BLOCKS: a.go ---\nfunc A1(){}\n--- TASK ---\nAudit A1")
	segsA2 := BuildPrefixSegments(sys, fileA+"\n--- FOCUSED BLOCKS: a.go ---\nfunc A2(){}\n--- TASK ---\nAudit A2")
	segsB := BuildPrefixSegments(sys, fileB+"\n--- TASK ---\nAudit B")
	segsC := BuildPrefixSegments(sys, fileC+"\n--- TASK ---\nAudit C")

	// Zone 1 prefixes for A1 and A2 MUST produce identical segments and AffinityKey!
	kA1, tokA1 := BuildAffinityKey(sys, fileA+"\n--- FOCUSED BLOCKS: a.go ---\nfunc A1(){}\n--- TASK ---\nAudit A1")
	kA2, _ := BuildAffinityKey(sys, fileA+"\n--- FOCUSED BLOCKS: a.go ---\nfunc A2(){}\n--- TASK ---\nAudit A2")
	if kA1 == "" || kA1 != kA2 || tokA1 < 200 {
		t.Fatalf("expected identical affinity key for Zone 1 prefix, got %q vs %q (toks=%d)", kA1, kA2, tokA1)
	}

	kv.Record("gpu-0", segsA1)
	matchedA := kv.MatchedTokens("gpu-0", segsA2)
	if matchedA < 250 {
		t.Fatalf("expected hot prefix match for A2 on gpu-0, got %d tokens", matchedA)
	}

	// Recording B keeps both A and B hot (maxSlots=2); recording C evicts LRU (A), keeping B and C!
	kv.Record("gpu-0", segsB)
	kv.Record("gpu-0", segsC)

	// Shared sysPrompt segment still matches (all slots share sys), while fileA body segments were evicted!
	matchedAfterEvict := kv.MatchedTokens("gpu-0", segsA2)
	if matchedAfterEvict >= matchedA {
		t.Fatalf("expected fileA segments evicted after 2 newer slots, before=%d after=%d", matchedA, matchedAfterEvict)
	}
	if kv.MatchedTokens("gpu-0", segsB) < 250 || kv.MatchedTokens("gpu-0", segsC) < 250 {
		t.Fatalf("expected B and C still hot in 2-slot LRU cache")
	}

	// PickBestWithKV prefers gpu-1 when gpu-1 already holds fileA hot in VRAM.
	kv.Record("gpu-1", segsA1)
	router := NewAdaptiveRouter()
	best := kv.PickBestWithKV(router, []string{"gpu-0", "gpu-1"}, 128, segsA2, 400.0)
	if best != "gpu-1" {
		t.Fatalf("expected PickBestWithKV to choose KV-hot gpu-1, got %s", best)
	}
}

func TestSwarmGovernorAffinityWaitQueueClustersHotPrefixes(t *testing.T) {
	gov := NewSwarmGovernor(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 1,
		MaxQueue:      16,
	})

	// Acquire initial slot with affinity key "kv:fileA".
	lease0, _, err := gov.AcquireWithAffinity(context.Background(), 50, "kv:fileA", 3000)
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue interleaved waiters: B1, A1, B2, A2 while slot 0 holds "kv:fileA".
	// Affinity queue MUST wake A1 and A2 BEFORE B1 and B2 to keep fileA hot in VRAM!
	type jobSpec struct {
		label string
		key   string
	}
	specs := []jobSpec{
		{"B1", "kv:fileB"},
		{"A1", "kv:fileA"},
		{"B2", "kv:fileB"},
		{"A2", "kv:fileA"},
	}

	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	for _, sp := range specs {
		wg.Add(1)
		go func(s jobSpec) {
			defer wg.Done()
			l, _, err := gov.AcquireWithAffinity(context.Background(), 50, s.key, 3000)
			if err != nil {
				t.Errorf("AcquireWithAffinity(%s): %v", s.label, err)
				return
			}
			mu.Lock()
			order = append(order, s.label)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			l.Release(120, 1000, nil)
		}(sp)
		// Small stagger so all 4 enqueue in deterministic B1, A1, B2, A2 order before release.
		time.Sleep(8 * time.Millisecond)
	}

	lease0.Release(120, 1000, nil)
	wg.Wait()

	if len(order) != 4 {
		t.Fatalf("expected 4 completions, got %v", order)
	}
	// First two woken MUST be A1 & A2 (clustering around hot kv:fileA), followed by B1 & B2!
	if !strings.HasPrefix(order[0], "A") || !strings.HasPrefix(order[1], "A") {
		t.Fatalf("expected affinity queue to cluster hot A tasks first, got dispatch order %v", order)
	}
	if snap := gov.Snapshot(); snap.TotalAffinityReorders == 0 {
		t.Fatalf("expected TotalAffinityReorders > 0, got %+v", snap)
	}
}

func TestSwarmGovernorAffinityCancelRaceNoSlotLeak(t *testing.T) {
	gov := NewSwarmGovernor(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 1,
		MaxQueue:      16,
	})
	lease, _, err := gov.AcquireWithAffinity(context.Background(), 50, "kv:A", 1000)
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := gov.AcquireWithAffinity(cctx, 50, "kv:B", 1000)
		done <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatalf("expected cancelled waiter error")
	}
	lease.Release(100, 500, nil)
	if snap := gov.Snapshot(); snap.Active != 0 || snap.Queued != 0 {
		t.Fatalf("slot or waiter leaked after cancel: %+v", snap)
	}
}

func BenchmarkShadowKVCacheMatchedTokens(b *testing.B) {
	kv := NewShadowKVCache(4, 32768)
	sys := "You are a local code assistant."
	body := strings.Repeat("func Sample(x int) int { return x + 1 }\n", 200)
	segs := BuildPrefixSegments(sys, body)
	kv.Record("gpu-0", segs)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = kv.MatchedTokens("gpu-0", segs)
	}
}
