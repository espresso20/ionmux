package muxalgo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var modelParamSizeRe = regexp.MustCompile(`(?i)(?:^|[^0-9])(\d+(?:\.\d+)?)b(?:[^a-z0-9]|$)`)

// ErrSwarmQueueFull is returned when a swarm exceeds the configured maximum
// waiting queue depth, preventing unbounded memory growth.
var ErrSwarmQueueFull = errors.New("ionmux swarm queue saturated")

// SwarmPolicy configures the hardware-bounded AIMD concurrency limiter.
type SwarmPolicy struct {
	Enabled        bool    // Master switch; when false, Acquire passes through immediately.
	MaxConcurrent  int     // 0 = auto-compute from hardware memory math; >0 = explicit cap.
	MaxQueue       int     // Max waiting requests before fast-fail (default 32).
	RAMCeilingPct  float64 // Live RAM/VRAM % that triggers the memory brake (default 85).
	HardwareTier   string  // "compact" | "workstation" | "cluster" | "remote"
	TotalRAMGB     float64
	TotalVRAMGB    float64 // >0 on discrete NVIDIA/AMD GPUs or Apple Silicon unified
	ModelSizeGB    float64 // Estimated active model weights in GB (auto-estimated if <= 0)
	KVPerSlotGB    float64 // Estimated KV + activation overhead per concurrent slot
	UnifiedMemory  bool    // True on Apple Silicon or CPU-only hosts
	RemoteEndpoint bool    // True when LOCAL_BASE_URL points to a non-loopback LAN/server GPU
}

// SwarmSnapshot is a point-in-time telemetry view of the AIMD concurrency limiter.
type SwarmSnapshot struct {
	Enabled               bool    `json:"enabled"`
	HardwareTier          string  `json:"hardware_tier"`
	Active                int     `json:"active"`
	Queued                int     `json:"queued"`
	Window                int     `json:"window"`     // Current dynamic AIMD concurrency limit
	MaxWindow             int     `json:"max_window"` // Hardware/config ceiling
	MaxQueue              int     `json:"max_queue"`
	RAMCeilingPct         float64 `json:"ram_ceiling_pct"`
	LastRAMPct            float64 `json:"last_ram_pct"`
	BrakeReason           string  `json:"brake_reason"`     // "nominal" | "ram-pressure" | "ttft-spike" | "error-brake" | "manual-cap" | "guard-off"
	BaselineTTFTMs        float64 `json:"baseline_ttft_ms"` // EWMA normalized TTFT (ms per 1k prompt tokens)
	TotalAdmitted         int64   `json:"total_admitted"`
	TotalThrottled        int64   `json:"total_throttled"`
	TotalRejected         int64   `json:"total_rejected"`
	TotalAffinityReorders int64   `json:"total_affinity_reorders,omitempty"`
	AvgWaitMs             float64 `json:"avg_wait_ms"`
}

// SwarmLease is a stack-allocated, single-owner (non-copyable) execution lease
// returned by Acquire. Calling Release multiple times on the same owner is a
// safe no-op and allocates zero heap memory on the hot path.
type SwarmLease struct {
	gov       *SwarmGovernor
	applyAIMD bool
	released  bool
}

// Release frees the acquired GPU slot and feeds the turn's TTFT and error back
// into the AIMD window controller. promptTokens normalizes TTFT so large file
// prefills do not trigger false-positive latency spikes.
func (l *SwarmLease) Release(ttftMs int64, promptTokens int, err error) {
	if l == nil || l.gov == nil || l.released {
		return
	}
	l.released = true
	l.gov.release(l.applyAIMD, ttftMs, promptTokens, err)
}

// EstimateModelFootprintGB estimates 4-bit quantized weight memory and per-slot
// KV-cache overhead from a model ID string (e.g. "Qwen2.5-Coder-32B-Instruct-AWQ").
func EstimateModelFootprintGB(modelID string) (weightsGB, kvPerSlotGB float64) {
	m := strings.ToLower(modelID)
	matches := modelParamSizeRe.FindAllStringSubmatch(m, -1)
	var maxB float64
	for _, sub := range matches {
		if len(sub) < 2 {
			continue
		}
		if v, err := strconv.ParseFloat(sub[1], 64); err == nil && v > maxB {
			maxB = v
		}
	}
	switch {
	case maxB >= 65:
		return 40.0, 3.0
	case maxB >= 24:
		return 18.5, 1.8
	case maxB >= 12:
		return 9.5, 1.1
	case maxB > 0 && maxB <= 4.5:
		return 2.0, 0.35
	default:
		// 7B / 8B / 9B default
		return 4.5, 0.65
	}
}

// ComputeHardwareCeiling calculates the maximum safe concurrent local LLM slots
// from machine memory geometry (unified RAM vs discrete VRAM), estimated active
// model size, and per-slot KV overhead.
func ComputeHardwareCeiling(p SwarmPolicy) int {
	if p.MaxConcurrent > 0 {
		return p.MaxConcurrent
	}
	// Remote GPU servers (non-loopback LAN/Tailscale) should not be throttled to
	// the client laptop's local RAM tier.
	if p.RemoteEndpoint {
		return 4
	}

	modelGB := p.ModelSizeGB
	if modelGB <= 0 {
		modelGB = 4.5
	}
	kvGB := p.KVPerSlotGB
	if kvGB <= 0 {
		kvGB = 0.65
	}

	var usableGB float64
	if !p.UnifiedMemory && p.TotalVRAMGB > 0 {
		// Discrete GPU: reserve 15% for CUDA/ROCm workspace and activations.
		usableGB = p.TotalVRAMGB * 0.85
	} else if p.TotalRAMGB > 0 {
		// Unified memory (Apple Silicon) or CPU-only: reserve OS floor (at least 4 GB or 25%).
		osFloor := math.Max(4.0, p.TotalRAMGB*0.25)
		usableGB = p.TotalRAMGB - osFloor
	}

	memSlots := 1
	if usableGB > modelGB {
		memSlots = int(math.Floor((usableGB - modelGB) / kvGB))
	}
	if memSlots < 1 {
		memSlots = 1
	}

	tierCap := 1
	switch p.HardwareTier {
	case "cluster":
		tierCap = 8
	case "workstation":
		tierCap = 4
	default:
		// Compact tier (<=16 GiB unified): 1 hot slot prevents SSD swap thrashing.
		tierCap = 1
	}

	autoMax := memSlots
	if autoMax > tierCap {
		autoMax = tierCap
	}
	if autoMax < 1 {
		autoMax = 1
	}
	return autoMax
}

type swarmWaiter struct {
	affinityKey  string
	prefixTokens int
	enqueuedAt   time.Time
	grantCh      chan struct{}
	granted      bool
	applyAIMD    bool
}

// SwarmGovernor implements Hardware-Bounded Additive-Increase /
// Multiplicative-Decrease (AIMD) concurrency control for local LLM swarms,
// with a KV-affinity-ordered wait queue + linear aging to cluster concurrent
// requests around hot VRAM prefixes without starving cold requests.
//
// Hot-path Acquire/Release allocates zero heap objects when a slot is available.
type SwarmGovernor struct {
	mu                    sync.Mutex
	policy                SwarmPolicy
	maxWindow             int
	window                int
	active                int
	queued                int
	healthyStreak         int
	baselineTTFTPer1k     float64 // EWMA ms per 1,000 prompt tokens
	lastRAMPct            float64
	brakeReason           string
	totalAdmitted         int64
	totalThrottled        int64
	totalRejected         int64
	totalAffinityReorders int64
	totalWaitMs           int64
	hotKeys               [4]string // tiny LRU ring of most-recently hot affinity keys (0 alloc)
	hotCount              int
	waiters               []*swarmWaiter
	memSampler            atomic.Pointer[func() float64]
}

// SetMemSampler attaches an optional live memory percentage reader (0..100)
// consulted on Release so AIMD recovery evaluates fresh memory pressure instead
// of being pinned by a stale high-water mark from Acquire.
func (g *SwarmGovernor) SetMemSampler(fn func() float64) {
	if fn == nil {
		g.memSampler.Store(nil)
		return
	}
	g.memSampler.Store(&fn)
}

// NewSwarmGovernor initializes a concurrency limiter from hardware & config policy.
func NewSwarmGovernor(p SwarmPolicy) *SwarmGovernor {
	if p.MaxQueue <= 0 {
		p.MaxQueue = 32
	}
	if p.RAMCeilingPct <= 0 {
		p.RAMCeilingPct = 85
	}
	maxW := ComputeHardwareCeiling(p)
	initW := maxW
	// When auto-tuning, start conservatively at min(2, maxW) and let AIMD probe upward.
	// When the user explicitly sets MaxConcurrent, honor it immediately.
	if p.MaxConcurrent <= 0 && initW > 2 {
		initW = 2
	}
	reason := "nominal"
	if !p.Enabled {
		reason = "guard-off"
	} else if p.MaxConcurrent > 0 {
		reason = "manual-cap"
	}
	return &SwarmGovernor{
		policy:      p,
		maxWindow:   maxW,
		window:      initW,
		brakeReason: reason,
	}
}

// UpdatePolicy hot-reloads config toggles (e.g. from Ctrl+X / Ctrl+P) without restarting.
func (g *SwarmGovernor) UpdatePolicy(p SwarmPolicy) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p.MaxQueue <= 0 {
		p.MaxQueue = 32
	}
	if p.RAMCeilingPct <= 0 {
		p.RAMCeilingPct = 85
	}
	g.policy = p
	g.maxWindow = ComputeHardwareCeiling(p)
	if p.MaxConcurrent > 0 {
		g.window = p.MaxConcurrent
	} else if g.window > g.maxWindow {
		g.window = g.maxWindow
	}
	if g.window < 1 {
		g.window = 1
	}
	if !p.Enabled {
		g.brakeReason = "guard-off"
	} else if p.MaxConcurrent > 0 {
		g.brakeReason = "manual-cap"
	} else if g.brakeReason == "guard-off" || g.brakeReason == "manual-cap" {
		g.brakeReason = "nominal"
	}
	g.dispatchNextLocked()
}

// Acquire reserves a local GPU execution slot, blocking cleanly until a slot is
// available or ctx is cancelled. liveMemPct is the current host RAM % (unified
// memory) or GPU VRAM % (discrete GPU), 0..100.
func (g *SwarmGovernor) Acquire(ctx context.Context, liveMemPct float64) (lease SwarmLease, waitMs int64, err error) {
	return g.AcquireWithAffinity(ctx, liveMemPct, "", 0)
}

// AcquireWithAffinity reserves a local GPU execution slot while prioritizing
// queued waiters whose KV-cache affinityKey matches a currently hot VRAM prefix,
// balanced with linear aging (+15 pts/s) to guarantee starvation-free fairness.
// Hot-path uncontended execution remains zero-allocation.
func (g *SwarmGovernor) AcquireWithAffinity(ctx context.Context, liveMemPct float64, affinityKey string, prefixTokens int) (lease SwarmLease, waitMs int64, err error) {
	if cerr := ctx.Err(); cerr != nil {
		return SwarmLease{}, 0, cerr
	}
	start := time.Now()

	g.mu.Lock()
	if g.policy.RemoteEndpoint {
		g.lastRAMPct = 0
	} else if liveMemPct > 0 {
		g.lastRAMPct = liveMemPct
	}

	// Fast path when guard is disabled: pass through immediately while counting active jobs.
	if !g.policy.Enabled {
		g.active++
		g.totalAdmitted++
		g.brakeReason = "guard-off"
		g.recordHotKeyLocked(affinityKey)
		g.mu.Unlock()
		return SwarmLease{gov: g, applyAIMD: false}, 0, nil
	}

	// Live memory pressure brake (fires on BOTH Apple Silicon unified RAM and discrete GPU VRAM).
	if !g.policy.RemoteEndpoint && liveMemPct >= g.policy.RAMCeilingPct {
		g.window = 1
		g.healthyStreak = 0
		g.brakeReason = "ram-pressure"
	}

	// Fast path: slot available immediately (0 heap allocations).
	if g.active < g.window {
		g.active++
		g.totalAdmitted++
		g.recordHotKeyLocked(affinityKey)
		g.mu.Unlock()
		return SwarmLease{gov: g, applyAIMD: true}, 0, nil
	}

	// Backpressure cap: reject runaway swarms cleanly rather than OOMing the process.
	if len(g.waiters) >= g.policy.MaxQueue {
		g.totalRejected++
		maxQ := g.policy.MaxQueue
		g.mu.Unlock()
		return SwarmLease{}, 0, fmt.Errorf("%w (%d/%d waiting)", ErrSwarmQueueFull, maxQ, maxQ)
	}

	w := &swarmWaiter{
		affinityKey:  affinityKey,
		prefixTokens: prefixTokens,
		enqueuedAt:   start,
		grantCh:      make(chan struct{}),
		applyAIMD:    true,
	}
	g.waiters = append(g.waiters, w)
	g.queued = len(g.waiters)
	g.mu.Unlock()

	select {
	case <-w.grantCh:
		waited := time.Since(start).Milliseconds()
		if cerr := ctx.Err(); cerr != nil {
			// Context cancelled right as we were granted: release slot cleanly with no error brake.
			g.release(w.applyAIMD, 0, 0, context.Canceled)
			return SwarmLease{}, waited, cerr
		}
		return SwarmLease{gov: g, applyAIMD: w.applyAIMD}, waited, nil
	case <-ctx.Done():
		waited := time.Since(start).Milliseconds()
		g.mu.Lock()
		if w.granted {
			// Concurrent dispatchNextLocked already transferred a slot to w; hand it to the next waiter.
			if g.active > 0 {
				g.active--
			}
			g.dispatchNextLocked()
			g.mu.Unlock()
			return SwarmLease{}, waited, ctx.Err()
		}
		for i, cand := range g.waiters {
			if cand == w {
				copy(g.waiters[i:], g.waiters[i+1:])
				g.waiters[len(g.waiters)-1] = nil
				g.waiters = g.waiters[:len(g.waiters)-1]
				break
			}
		}
		g.queued = len(g.waiters)
		g.mu.Unlock()
		return SwarmLease{}, waited, ctx.Err()
	}
}

func (g *SwarmGovernor) recordHotKeyLocked(key string) {
	if key == "" {
		return
	}
	// If already present, promote to index 0 (MRU).
	for i := 0; i < g.hotCount; i++ {
		if g.hotKeys[i] == key {
			for j := i; j > 0; j-- {
				g.hotKeys[j] = g.hotKeys[j-1]
			}
			g.hotKeys[0] = key
			return
		}
	}
	// Shift right and insert at index 0.
	limit := g.hotCount
	if limit >= len(g.hotKeys) {
		limit = len(g.hotKeys) - 1
	} else {
		g.hotCount++
	}
	for j := limit; j > 0; j-- {
		g.hotKeys[j] = g.hotKeys[j-1]
	}
	g.hotKeys[0] = key
}

func (g *SwarmGovernor) release(applyAIMD bool, ttftMs int64, promptTokens int, err error) {
	g.mu.Lock()
	if g.active > 0 {
		g.active--
	}
	if applyAIMD && g.policy.Enabled {
		g.observeLocked(ttftMs, promptTokens, err)
	}
	g.dispatchNextLocked()
	isRemote := g.policy.RemoteEndpoint
	g.mu.Unlock()

	// Sample live RAM/VRAM AFTER freeing the slot and waking the next waiter so
	// OS memory probes (vm_stat / nvidia-smi) never delay slot handoff.
	if !isRemote {
		if fn := g.memSampler.Load(); fn != nil && *fn != nil {
			if liveMem := (*fn)(); liveMem > 0 {
				g.mu.Lock()
				g.lastRAMPct = liveMem
				if g.policy.Enabled && liveMem >= g.policy.RAMCeilingPct {
					g.healthyStreak = 0
					g.window = 1
					g.brakeReason = "ram-pressure"
				}
				g.mu.Unlock()
			}
		}
	}
}

// observeLocked updates the AIMD concurrency window based on observed
// prompt-normalized TTFT, errors, and live RAM/VRAM pressure.
// User-initiated cancellations (Esc / ionmux kill) do not trip error-brake.
func (g *SwarmGovernor) observeLocked(ttftMs int64, promptTokens int, err error) {
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		g.healthyStreak = 0
		if g.window > 1 {
			g.window = max(1, g.window/2)
		}
		g.brakeReason = "error-brake"
		return
	}

	if !g.policy.RemoteEndpoint && g.lastRAMPct >= g.policy.RAMCeilingPct {
		g.healthyStreak = 0
		g.window = 1
		g.brakeReason = "ram-pressure"
		return
	}

	if ttftMs > 0 {
		if promptTokens < 256 {
			promptTokens = 256
		}
		normTTFT := float64(ttftMs) * (1000.0 / float64(promptTokens))
		// Floor baseline at 100 ms/1k tokens so fast KV-cached turns never depress
		// the baseline into triggering false ttft-spike brakes on the next cold prefill.
		const minBaselinePer1k = 100.0
		if g.baselineTTFTPer1k == 0 {
			g.baselineTTFTPer1k = math.Max(minBaselinePer1k, normTTFT)
		} else {
			effectiveBase := math.Max(minBaselinePer1k, g.baselineTTFTPer1k)
			if normTTFT > effectiveBase*2.5 && ttftMs > 500 {
				g.healthyStreak = 0
				if g.window > 1 {
					g.window = max(1, g.window/2)
				}
				g.brakeReason = "ttft-spike"
				g.baselineTTFTPer1k = math.Max(minBaselinePer1k, 0.85*g.baselineTTFTPer1k+0.15*normTTFT)
				return
			}
			g.baselineTTFTPer1k = math.Max(minBaselinePer1k, 0.80*g.baselineTTFTPer1k+0.20*normTTFT)
		}
	}

	// Additive Increase: after 3 consecutive healthy completions, probe +1 up to maxWindow.
	g.healthyStreak++
	if g.healthyStreak >= 3 {
		g.healthyStreak = 0
		if g.window < g.maxWindow {
			g.window++
		}
		if g.policy.MaxConcurrent > 0 {
			g.brakeReason = "manual-cap"
		} else {
			g.brakeReason = "nominal"
		}
	}
}

// dispatchNextLocked transfers available slots directly to the highest-priority
// waiting jobs, preferring jobs whose affinityKey matches the hottest recent KV
// cache slots while adding linear aging (+15 pts/s) so cold jobs cannot starve.
func (g *SwarmGovernor) dispatchNextLocked() {
	if len(g.waiters) == 0 {
		return
	}
	now := time.Now()
	for len(g.waiters) > 0 && (!g.policy.Enabled || g.active < g.window) {
		bestIdx := 0
		if g.policy.Enabled && g.hotCount > 0 && len(g.waiters) > 1 {
			bestScore := -1.0
			for i, w := range g.waiters {
				waitSec := now.Sub(w.enqueuedAt).Seconds()
				if waitSec < 0 {
					waitSec = 0
				}
				// Linear aging (+15 pts/s) strictly bounds starvation against max affinity bonus (120 pts).
				score := 15.0 * waitSec
				if w.affinityKey != "" {
					for rank := 0; rank < g.hotCount; rank++ {
						if g.hotKeys[rank] != w.affinityKey {
							continue
						}
						// Decaying affinity weight across LRU hot slots 0..3.
						div := 40.0 + float64(rank)*25.0
						floorB := math.Max(8.0, 20.0-float64(rank)*5.0)
						capB := math.Max(30.0, 120.0-float64(rank)*30.0)
						bonus := float64(w.prefixTokens) / div
						if bonus < floorB {
							bonus = floorB
						} else if bonus > capB {
							bonus = capB
						}
						score += bonus
						break
					}
				}
				if score > bestScore+1e-9 {
					bestScore = score
					bestIdx = i
				}
			}
			if bestIdx > 0 {
				g.totalAffinityReorders++
			}
		}

		winner := g.waiters[bestIdx]
		copy(g.waiters[bestIdx:], g.waiters[bestIdx+1:])
		g.waiters[len(g.waiters)-1] = nil
		g.waiters = g.waiters[:len(g.waiters)-1]
		g.queued = len(g.waiters)

		winner.granted = true
		winner.applyAIMD = g.policy.Enabled
		g.active++
		g.totalAdmitted++
		g.totalThrottled++
		g.totalWaitMs += now.Sub(winner.enqueuedAt).Milliseconds()
		g.recordHotKeyLocked(winner.affinityKey)
		close(winner.grantCh)
	}
}

// Snapshot returns a point-in-time telemetry view of the governor.
func (g *SwarmGovernor) Snapshot() SwarmSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	avgWait := 0.0
	if g.totalThrottled > 0 {
		avgWait = float64(g.totalWaitMs) / float64(g.totalThrottled)
	}
	return SwarmSnapshot{
		Enabled:               g.policy.Enabled,
		HardwareTier:          g.policy.HardwareTier,
		Active:                g.active,
		Queued:                g.queued,
		Window:                g.window,
		MaxWindow:             g.maxWindow,
		MaxQueue:              g.policy.MaxQueue,
		RAMCeilingPct:         g.policy.RAMCeilingPct,
		LastRAMPct:            g.lastRAMPct,
		BrakeReason:           g.brakeReason,
		BaselineTTFTMs:        math.Round(g.baselineTTFTPer1k*10) / 10,
		TotalAdmitted:         g.totalAdmitted,
		TotalThrottled:        g.totalThrottled,
		TotalRejected:         g.totalRejected,
		TotalAffinityReorders: g.totalAffinityReorders,
		AvgWaitMs:             math.Round(avgWait*10) / 10,
	}
}
