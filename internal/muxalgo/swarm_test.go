package muxalgo

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestComputeHardwareCeiling(t *testing.T) {
	// 16GB Apple Silicon compact laptop: must cap at 1.
	c16 := ComputeHardwareCeiling(SwarmPolicy{
		Enabled:       true,
		HardwareTier:  "compact",
		TotalRAMGB:    16,
		TotalVRAMGB:   16,
		UnifiedMemory: true,
	})
	if c16 != 1 {
		t.Fatalf("expected 16GB unified compact ceiling=1, got %d", c16)
	}

	// 24GB RTX 4090 running 32B AWQ (~18.5 GB weights, 1.8 GB/slot): usable=20.4 -> 1 slot!
	w32, kv32 := EstimateModelFootprintGB("Qwen/Qwen2.5-Coder-32B-Instruct-AWQ")
	c32B := ComputeHardwareCeiling(SwarmPolicy{
		Enabled:       true,
		HardwareTier:  "workstation",
		TotalVRAMGB:   24,
		ModelSizeGB:   w32,
		KVPerSlotGB:   kv32,
		UnifiedMemory: false,
	})
	if c32B != 1 {
		t.Fatalf("expected 24GB VRAM with 32B AWQ model ceiling=1, got %d", c32B)
	}

	// 48GB discrete NVIDIA GPU running 7B model: capped at cluster tier (8).
	cCluster := ComputeHardwareCeiling(SwarmPolicy{
		Enabled:       true,
		HardwareTier:  "cluster",
		TotalVRAMGB:   48,
		UnifiedMemory: false,
	})
	if cCluster != 8 {
		t.Fatalf("expected 48GB discrete cluster ceiling=8, got %d", cCluster)
	}

	// Remote LAN GPU server from a 16GB laptop must not be locked to compact=1.
	cRemote := ComputeHardwareCeiling(SwarmPolicy{
		Enabled:        true,
		HardwareTier:   "compact",
		TotalRAMGB:     16,
		UnifiedMemory:  true,
		RemoteEndpoint: true,
	})
	if cRemote != 4 {
		t.Fatalf("expected remote GPU ceiling=4, got %d", cRemote)
	}

	// Explicit manual override wins immediately.
	cManual := ComputeHardwareCeiling(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 6,
		HardwareTier:  "compact",
		TotalRAMGB:    16,
		UnifiedMemory: true,
	})
	if cManual != 6 {
		t.Fatalf("expected manual override=6, got %d", cManual)
	}

	// Model size regex must use numeric word boundaries (13b != 3b, 24b != 4b, 33b != 3b).
	for _, tc := range []struct {
		id     string
		wantGB float64
	}{
		{"llama-13b-instruct", 9.5},
		{"mistral-24b-instruct", 18.5},
		{"deepseek-coder-33b-q4", 18.5},
		{"qwen2.5-coder-3b-4bit", 2.0},
	} {
		gotGB, _ := EstimateModelFootprintGB(tc.id)
		if gotGB != tc.wantGB {
			t.Fatalf("EstimateModelFootprintGB(%q) = %.1f, want %.1f", tc.id, gotGB, tc.wantGB)
		}
	}
}

func TestSwarmGovernorAIMDRampAndBrakes(t *testing.T) {
	gov := NewSwarmGovernor(SwarmPolicy{
		Enabled:       true,
		HardwareTier:  "workstation",
		TotalRAMGB:    32,
		TotalVRAMGB:   32,
		UnifiedMemory: true,
		RAMCeilingPct: 85,
	})
	if snap := gov.Snapshot(); snap.Window != 2 || snap.MaxWindow != 4 {
		t.Fatalf("expected initial window 2/4, got %d/%d", snap.Window, snap.MaxWindow)
	}

	// 3 consecutive healthy completions -> additive increase to 3.
	for i := 0; i < 3; i++ {
		lease, _, err := gov.Acquire(context.Background(), 60)
		if err != nil {
			t.Fatal(err)
		}
		lease.Release(250, 1000, nil)
	}
	if snap := gov.Snapshot(); snap.Window != 3 {
		t.Fatalf("expected AIMD ramp to window=3 after 3 healthy turns, got %d", snap.Window)
	}

	// Large prompt (16k tokens, 3000ms TTFT -> 187 ms/1k tok) must NOT trip false-positive spike!
	lease, _, err := gov.Acquire(context.Background(), 60)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(3000, 16000, nil)
	if snap := gov.Snapshot(); snap.Window != 3 || snap.BrakeReason == "ttft-spike" {
		t.Fatalf("large prompt triggered false-positive ttft-spike: window=%d reason=%q", snap.Window, snap.BrakeReason)
	}

	// Genuine TTFT spike (1000ms for 1k tok vs ~240ms/1k baseline) -> multiplicative decrease to 1.
	lease, _, err = gov.Acquire(context.Background(), 60)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(1000, 1000, nil)
	if snap := gov.Snapshot(); snap.Window != 1 || snap.BrakeReason != "ttft-spike" {
		t.Fatalf("expected multiplicative decrease to 1 on ttft-spike, got window=%d reason=%q", snap.Window, snap.BrakeReason)
	}

	// Live RAM/VRAM pressure >= 85% fires even on discrete GPUs (UnifiedMemory=false) AND Apple Silicon.
	gov.UpdatePolicy(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 4,
		RAMCeilingPct: 85,
		UnifiedMemory: false,
	})
	if snap := gov.Snapshot(); snap.Window != 4 {
		t.Fatalf("expected UpdatePolicy manual cap to raise window immediately to 4, got %d", snap.Window)
	}
	lease, _, err = gov.Acquire(context.Background(), 88)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release(200, 1000, nil)
	if snap := gov.Snapshot(); snap.Window != 1 || snap.BrakeReason != "ram-pressure" {
		t.Fatalf("expected ram-pressure brake, got window=%d reason=%q", snap.Window, snap.BrakeReason)
	}

	// Live memSampler returning recovered memory (55%) allows AIMD to ramp back up on Release.
	liveMem := 55.0
	gov.SetMemSampler(func() float64 { return liveMem })
	for i := 0; i < 3; i++ {
		lease, _, err = gov.Acquire(context.Background(), 55)
		if err != nil {
			t.Fatal(err)
		}
		lease.Release(200, 1000, nil)
	}
	if snap := gov.Snapshot(); snap.Window != 2 || snap.BrakeReason == "ram-pressure" {
		t.Fatalf("expected recovery after RAM dropped to 55%%, got window=%d reason=%q", snap.Window, snap.BrakeReason)
	}
}

func TestSwarmGovernorConcurrencyCapAndQueueLimit(t *testing.T) {
	gov := NewSwarmGovernor(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 2,
		MaxQueue:      2,
	})

	var active int32
	var maxObserved int32
	var rejected int32
	var wg sync.WaitGroup

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, _, err := gov.Acquire(context.Background(), 50)
			if err != nil {
				if errors.Is(err, ErrSwarmQueueFull) {
					atomic.AddInt32(&rejected, 1)
				}
				return
			}
			cur := atomic.AddInt32(&active, 1)
			for {
				prev := atomic.LoadInt32(&maxObserved)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxObserved, prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			lease.Release(120, 500, nil)
		}()
	}
	wg.Wait()

	if maxObserved > 2 {
		t.Fatalf("concurrency cap violated: maxObserved=%d > 2", maxObserved)
	}
	if rejected == 0 {
		t.Fatalf("expected runaway swarm excess to trigger ErrSwarmQueueFull")
	}

	// Already-cancelled context must fail fast.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := gov.Acquire(cctx, 50); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-cancelled ctx, got %v", err)
	}

	// Disabling guard allows immediate pass-through.
	gov.UpdatePolicy(SwarmPolicy{Enabled: false})
	lease, waitMs, err := gov.Acquire(context.Background(), 99)
	if err != nil || waitMs != 0 {
		t.Fatalf("expected guard-off pass-through, got wait=%d err=%v", waitMs, err)
	}
	lease.Release(100, 500, nil)
	// Double release must be a safe no-op.
	lease.Release(100, 500, nil)
	if snap := gov.Snapshot(); snap.Active != 0 {
		t.Fatalf("expected active=0 after double release, got %d", snap.Active)
	}
}

func BenchmarkSwarmGovernorAcquireRelease(b *testing.B) {
	gov := NewSwarmGovernor(SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 4,
	})
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lease, _, err := gov.Acquire(ctx, 50)
		if err != nil {
			b.Fatal(err)
		}
		lease.Release(150, 1000, nil)
	}
}
