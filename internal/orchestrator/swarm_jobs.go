package orchestrator

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/sysmon"
)

type activeJobCancel struct {
	cancel  context.CancelFunc
	bornGen int64
}

var globalJobSeq atomic.Uint64

func sampleLiveMemPct() float64 {
	mSnap := sysmon.CollectCached(2 * time.Second)
	if !mSnap.UnifiedMemory && mSnap.VRAMPercent > 0 {
		return mSnap.VRAMPercent
	}
	return mSnap.RAMPercent
}

func newGovernorWithSampler(pol muxalgo.SwarmPolicy) *muxalgo.SwarmGovernor {
	gov := muxalgo.NewSwarmGovernor(pol)
	if !pol.RemoteEndpoint {
		gov.SetMemSampler(sampleLiveMemPct)
	}
	return gov
}

func buildSwarmPolicyForEndpoint(cfg config.Config, baseURL, modelID string) muxalgo.SwarmPolicy {
	profile, _, _ := sysmon.HardwareProfile()
	m := sysmon.CollectCached(2 * time.Second)
	modelGB, kvGB := muxalgo.EstimateModelFootprintGB(modelID)
	remote := isRemoteEndpoint(baseURL)
	if remote {
		profile = "remote"
	}
	return muxalgo.SwarmPolicy{
		Enabled:        cfg.SwarmGuardEnabled,
		MaxConcurrent:  cfg.SwarmMaxConcurrent,
		MaxQueue:       cfg.SwarmMaxQueue,
		RAMCeilingPct:  float64(cfg.SwarmRAMCeilingPct),
		HardwareTier:   profile,
		TotalRAMGB:     m.TotalRAMGB,
		TotalVRAMGB:    m.TotalVRAMGB,
		ModelSizeGB:    modelGB,
		KVPerSlotGB:    kvGB,
		UnifiedMemory:  m.UnifiedMemory,
		RemoteEndpoint: remote,
	}
}

func buildSwarmPolicy(cfg config.Config) muxalgo.SwarmPolicy {
	return buildSwarmPolicyForEndpoint(cfg, cfg.LocalBaseURL, cfg.LocalModel)
}

func isRemoteEndpoint(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" {
		// Fail closed: any malformed non-empty endpoint is treated as non-loopback
		// so secret redaction stays enforced.
		return true
	}
	h := strings.TrimSuffix(strings.Trim(strings.ToLower(u.Hostname()), "[]"), ".")
	if h == "localhost" {
		return false
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return true
	}
	return !ip.Unmap().IsLoopback()
}

// governorForPool returns the per-pool SwarmGovernor for an extra LAN/local
// worker pool, dedicated fast worker pool, or the primary host SwarmGovernor.
func (o *Orchestrator) governorForPool(poolID string) (*muxalgo.SwarmGovernor, bool) {
	o.ensureAlgo()
	o.mu.RLock()
	if poolID == "fast-3b-batch" && o.fastGov != nil {
		gov := o.fastGov
		isRemote := isRemoteEndpoint(o.fastBaseURL)
		o.mu.RUnlock()
		return gov, isRemote
	}
	for _, w := range o.extraWorkers {
		if w.id == poolID && w.gov != nil {
			isRemote := isRemoteEndpoint(w.baseURL)
			gov := w.gov
			o.mu.RUnlock()
			return gov, isRemote
		}
	}
	gov := o.swarm
	isRemote := isRemoteEndpoint(o.cfg.LocalBaseURL)
	o.mu.RUnlock()
	return gov, isRemote
}

// SwarmGovernor returns the active Hardware-Bounded AIMD Concurrency Limiter.
func (o *Orchestrator) SwarmGovernor() *muxalgo.SwarmGovernor {
	o.ensureAlgo()
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.swarm
}

// drainActiveCancels atomically detaches and returns all in-flight cancel
// callbacks and stops the swarm watcher goroutine. If markClosed is true,
// future registerJobCancel calls will cancel immediately.
func (o *Orchestrator) drainActiveCancels(markClosed bool) []context.CancelFunc {
	o.cancelMu.Lock()
	if markClosed {
		o.bgClosed = true
	}
	cancels := make([]context.CancelFunc, 0, len(o.activeCancels))
	for id, entry := range o.activeCancels {
		cancels = append(cancels, entry.cancel)
		delete(o.activeCancels, id)
	}
	if o.watcherRunning && o.watcherStop != nil {
		close(o.watcherStop)
		o.watcherRunning = false
		o.watcherStop = nil
	}
	o.cancelMu.Unlock()
	return cancels
}

func (o *Orchestrator) recordCancelGen(gen int64) {
	for {
		cur := o.lastCancelGen.Load()
		if gen <= cur {
			return
		}
		if o.lastCancelGen.CompareAndSwap(cur, gen) {
			return
		}
	}
}

// CancelAllLocal immediately aborts all queued and running local GPU jobs in
// this process AND increments a monotonic cancel generation in SQLite WAL so
// external ionmux processes (bench, mcp, tui, web) abort their in-flight swarms too.
func (o *Orchestrator) CancelAllLocal() int {
	cancels := o.drainActiveCancels(false)
	for _, fn := range cancels {
		fn()
	}
	if o.store != nil {
		if gen, err := o.store.SignalSwarmCancel(context.Background()); err == nil {
			o.recordCancelGen(gen)
		}
		_ = o.store.ClearActiveJobsByPID(context.Background(), os.Getpid())
	}
	return len(cancels)
}

func (o *Orchestrator) registerJobCancel(id string, fn context.CancelFunc, bornGen int64) {
	o.cancelMu.Lock()
	if o.bgClosed {
		o.cancelMu.Unlock()
		fn()
		return
	}
	if o.activeCancels == nil {
		o.activeCancels = make(map[string]activeJobCancel)
	}
	o.activeCancels[id] = activeJobCancel{cancel: fn, bornGen: bornGen}
	if o.store != nil && !o.watcherRunning {
		stopCh := make(chan struct{})
		o.watcherRunning = true
		o.watcherStop = stopCh
		o.bgWG.Add(1)
		go o.runSwarmWatcher(stopCh)
	}
	o.cancelMu.Unlock()
}

func (o *Orchestrator) unregisterJobCancel(id string) {
	o.cancelMu.Lock()
	delete(o.activeCancels, id)
	if len(o.activeCancels) == 0 && o.watcherRunning && o.watcherStop != nil {
		close(o.watcherStop)
		o.watcherRunning = false
		o.watcherStop = nil
	}
	o.cancelMu.Unlock()
}

// runSwarmWatcher runs a single shared SQLite poll loop per Orchestrator only
// while active jobs exist: watches the monotonic swarm_cancel_gen counter and
// heartbeats active_jobs every 30s so legitimate long-running turns never expire.
func (o *Orchestrator) runSwarmWatcher(stopCh <-chan struct{}) {
	defer o.bgWG.Done()
	pollTick := time.NewTicker(300 * time.Millisecond)
	hbTick := time.NewTicker(30 * time.Second)
	defer pollTick.Stop()
	defer hbTick.Stop()

	pid := os.Getpid()
	for {
		select {
		case <-stopCh:
			return
		case <-hbTick.C:
			if o.store != nil {
				hbCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = o.store.HeartbeatActiveJobs(hbCtx, pid)
				cancel()
			}
		case <-pollTick.C:
			if o.store == nil {
				return
			}
			qCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
			curGen, genErr := o.store.SwarmCancelEpoch(qCtx)
			cancel()
			if genErr != nil {
				continue
			}
			o.recordCancelGen(curGen)

			o.cancelMu.Lock()
			var toCancel []context.CancelFunc
			for id, entry := range o.activeCancels {
				if curGen > entry.bornGen {
					toCancel = append(toCancel, entry.cancel)
					delete(o.activeCancels, id)
				}
			}
			shouldExit := false
			if len(o.activeCancels) == 0 && o.watcherStop == stopCh {
				o.watcherRunning = false
				o.watcherStop = nil
				shouldExit = true
			}
			o.cancelMu.Unlock()

			for _, fn := range toCancel {
				fn()
			}
			if shouldExit {
				return
			}
		}
	}
}

// acquireLocalSlot reserves a GPU execution slot from the pool's SwarmGovernor
// using KV-affinity queue ordering + a 2s-cached host RAM/VRAM sample (skipped
// for remote LAN pools), registers the queued/running job in SQLite WAL, and
// wires CancelAllLocal.
func (o *Orchestrator) acquireLocalSlot(ctx context.Context, workerPool, model, promptPreview, affinityKey string, prefixTokens int) (context.Context, muxalgo.SwarmLease, func(), int64, error) {
	gov, isRemote := o.governorForPool(workerPool)
	liveMemPct := 0.0
	if !isRemote {
		liveMemPct = sampleLiveMemPct()
	}

	o.mu.RLock()
	src := o.source
	o.mu.RUnlock()
	if src == "" {
		src = "cli"
	}
	preview := scrubSecretText(strings.Join(strings.Fields(strings.TrimSpace(promptPreview)), " "))
	if len([]rune(preview)) > 100 {
		preview = string([]rune(preview)[:97]) + "..."
	}
	now := time.Now().UTC()
	bornGen := o.lastCancelGen.Load()
	if o.store != nil {
		if g, gerr := o.store.SwarmCancelEpoch(ctx); gerr == nil {
			o.recordCancelGen(g)
			if g > bornGen {
				bornGen = g
			}
		}
	}
	jobID := fmt.Sprintf("job-%d-%d", os.Getpid(), globalJobSeq.Add(1))
	jobCtx, cancel := context.WithCancel(ctx)
	o.registerJobCancel(jobID, cancel, bornGen)

	job := store.ActiveJob{
		ID:            jobID,
		PID:           os.Getpid(),
		Source:        src,
		State:         "queued",
		WorkerPool:    workerPool,
		Model:         model,
		PromptPreview: preview,
		StartedAt:     now,
	}
	if o.store != nil {
		_ = o.store.UpsertActiveJob(context.Background(), job)
	}

	lease, waitMs, err := gov.AcquireWithAffinity(jobCtx, liveMemPct, affinityKey, prefixTokens)
	if err != nil {
		cancel()
		o.unregisterJobCancel(jobID)
		if o.store != nil {
			_ = o.store.RemoveActiveJob(context.Background(), jobID)
		}
		return jobCtx, muxalgo.SwarmLease{}, func() {}, waitMs, err
	}

	if o.store != nil {
		job.State = "running"
		_ = o.store.UpsertActiveJob(context.Background(), job)
	}
	var cleanOnce sync.Once
	cleanup := func() {
		cleanOnce.Do(func() {
			cancel()
			o.unregisterJobCancel(jobID)
			if o.store != nil {
				_ = o.store.RemoveActiveJob(context.Background(), jobID)
			}
		})
	}
	return jobCtx, lease, cleanup, waitMs, nil
}

// RunTestBurst executes n concurrent tiny local prompts and waits until all
// complete or ctx is cancelled. Clamps n to [2, 12].
func (o *Orchestrator) RunTestBurst(ctx context.Context, label string, count int) int {
	if count < 2 {
		count = 2
	}
	if count > 12 {
		count = 12
	}
	if strings.TrimSpace(label) == "" {
		label = "Swarm"
	}
	prompts := []string{
		"Write a 1-line Go comment explaining what a ring buffer is.",
		"Write a 1-line Go comment explaining why WAL mode speeds up SQLite.",
		"Write a 1-line Go comment explaining AIMD congestion control.",
		"Write a 1-line Go comment explaining KV-cache prefix reuse.",
		"Write a 1-line Go comment explaining speculative decoding.",
		"Write a 1-line Go comment explaining zero-allocation leases.",
		"Write a 1-line Go comment explaining FTS5 BM25 ranking.",
		"Write a 1-line Go comment explaining mutex vs RWMutex.",
	}

	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			temp := 0.2
			_, _ = o.AskLocal(tctx, LocalSubtaskRequest{
				Prompt:      fmt.Sprintf("[%s #%d/%d] %s", label, idx+1, count, prompts[idx%len(prompts)]),
				Tier:        "code",
				Temperature: &temp,
				MaxTokens:   48,
			})
		}(i)
	}
	wg.Wait()
	return count
}

// StartTestBurst fires n concurrent tiny local prompts in the background so users
// can watch the AIMD Swarm Governor & Live Mission Control dashboard in real time.
// Returns (clampedCount, started). Returns (0, false) if a test burst is already
// active or the orchestrator is shutting down.
func (o *Orchestrator) StartTestBurst(label string, count int, onDone func()) (int, bool) {
	if count < 2 {
		count = 2
	}
	if count > 12 {
		count = 12
	}
	if !o.testBurstBusy.CompareAndSwap(false, true) {
		return 0, false
	}
	o.ensureAlgo()
	o.cancelMu.Lock()
	if o.bgClosed {
		o.cancelMu.Unlock()
		o.testBurstBusy.Store(false)
		return 0, false
	}
	o.bgWG.Add(1)
	o.cancelMu.Unlock()

	go func() {
		defer o.bgWG.Done()
		defer o.testBurstBusy.Store(false)
		defer func() {
			if onDone != nil {
				onDone()
			}
		}()
		o.RunTestBurst(o.bgCtx, label, count)
	}()
	return count, true
}
