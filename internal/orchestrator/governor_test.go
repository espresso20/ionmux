package orchestrator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
)

type slowCountingProv struct {
	name        string
	model       string
	active      atomic.Int32
	maxObserved atomic.Int32
	delay       time.Duration
}

func (p *slowCountingProv) Name() string                   { return p.name }
func (p *slowCountingProv) Model() string                  { return p.model }
func (p *slowCountingProv) Available(context.Context) bool { return true }
func (p *slowCountingProv) StreamChat(_ context.Context, _ string, _ []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	cur := p.active.Add(1)
	for {
		prev := p.maxObserved.Load()
		if cur <= prev || p.maxObserved.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(p.delay)
	if onDelta != nil {
		_ = onDelta("ok")
	}
	p.active.Add(-1)
	return llm.Result{Model: p.model, Content: "ENTITY|K=V"}, nil
}

func TestSwarmGovernorCoversAllLocalPaths(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	local := &slowCountingProv{name: "local", model: "qwen-7b", delay: 30 * time.Millisecond}
	cloud := &slowCountingProv{name: "cloud", model: "gemini", delay: 5 * time.Millisecond}
	orch := New(st, cloud, local)
	defer orch.Close()
	// Force single-slot cap (compact 16GB behavior) so all 4 local entry points must serialize.
	orch.SwarmGovernor().UpdatePolicy(muxalgo.SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 1,
		MaxQueue:      16,
		RAMCeilingPct: 95,
	})

	thr, err := st.CreateThread(context.Background(), "Governor Coverage", store.LaneLocal)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(4)

	// 1. Interactive SendAdvanced (local lane)
	go func() {
		defer wg.Done()
		_, _ = orch.SendAdvanced(context.Background(), SendRequest{
			ThreadID: thr.ID,
			UserText: "hello from chat",
		}, nil)
	}()
	// 2. Headless AskLocal (MCP worker)
	go func() {
		defer wg.Done()
		_, _ = orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "hello from mcp"})
	}()
	// 3. BatchLocal fan-out dispatch
	go func() {
		defer wg.Done()
		_ = orch.BatchLocal(context.Background(), []BatchLocalTask{
			{ID: "b1", Tier: "code", Prompt: "hello from batch"},
		})
	}()
	// 4. Local CompeteLocalStream tournament
	go func() {
		defer wg.Done()
		_, _ = orch.CompeteLocalStream(context.Background(), CompeteRequest{
			Prompt: "hello from arena",
			Models: []string{"qwen-7b"},
		}, nil)
	}()

	wg.Wait()

	if got := local.maxObserved.Load(); got > 1 {
		t.Fatalf("SwarmGovernor cap=1 violated across SendAdvanced/AskLocal/BatchLocal/CompeteLocal: maxObserved=%d", got)
	}
	snap := orch.SwarmGovernor().Snapshot()
	if snap.TotalAdmitted < 4 {
		t.Fatalf("expected >=4 admitted local calls across all entry points, got %d", snap.TotalAdmitted)
	}
	if snap.Active != 0 {
		t.Fatalf("leaked active GPU slot: active=%d", snap.Active)
	}
}

func TestMultiWorkerPoolBatchRoutingAndActiveJobs(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	primary := &slowCountingProv{name: "local", model: "qwen-7b", delay: 40 * time.Millisecond}
	lan4090 := &slowCountingProv{name: "local", model: "qwen-32b-awq", delay: 30 * time.Millisecond}
	lanROCm := &slowCountingProv{name: "local", model: "qwen-14b", delay: 35 * time.Millisecond}
	cloud := &slowCountingProv{name: "cloud", model: "gemini", delay: 5 * time.Millisecond}

	orch := New(st, cloud, primary)
	defer orch.Close()
	orch.SetSource("mcp")
	orch.AddExtraWorker("lan-4090", lan4090, []string{"code", "reason"}, 140.0)
	orch.AddExtraWorker("lan-rocm", lanROCm, []string{"code", "reason"}, 80.0)
	orch.SwarmGovernor().UpdatePolicy(muxalgo.SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 6,
		MaxQueue:      32,
		RAMCeilingPct: 95,
	})

	// Confirm Status reports all 3 live worker pools.
	stSnap := orch.Status(context.Background())
	if len(stSnap.LocalWorkers) != 3 {
		t.Fatalf("expected 3 LocalWorkers in Status, got %d", len(stSnap.LocalWorkers))
	}

	tasks := make([]BatchLocalTask, 9)
	for i := range tasks {
		tasks[i] = BatchLocalTask{
			ID:        "t-" + string(rune('a'+i)),
			Tier:      "code",
			Prompt:    "write helper function",
			MaxTokens: 128,
		}
	}

	// Poll active_jobs concurrently while BatchLocal executes to verify cross-process visibility.
	var sawActiveJob atomic.Bool
	batchDone := make(chan struct{})
	donePoll := make(chan struct{})
	go func() {
		defer close(donePoll)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			jobs, _ := st.ListActiveJobs(context.Background())
			for _, j := range jobs {
				if j.Source == "mcp" && (j.State == "running" || j.State == "queued") {
					sawActiveJob.Store(true)
					return
				}
			}
			select {
			case <-batchDone:
				return
			case <-ticker.C:
			}
		}
	}()

	rep := orch.BatchLocal(context.Background(), tasks)
	close(batchDone)
	<-donePoll

	if rep.Succeeded != 9 || rep.Failed != 0 {
		t.Fatalf("expected 9/9 succeeded, got %d ok / %d failed", rep.Succeeded, rep.Failed)
	}
	if !sawActiveJob.Load() {
		t.Fatalf("expected live cross-process active_jobs row with source=mcp during BatchLocal")
	}

	// Verify PlanKVBalancedBatch distributed load across all 3 worker pools.
	poolsHit := map[string]int{}
	for _, it := range rep.Tasks {
		poolsHit[it.WorkerPool]++
	}
	if len(poolsHit) < 3 {
		t.Fatalf("expected tasks balanced across all 3 worker pools, got %v", poolsHit)
	}

	// Verify zero leaked rows in SQLite active_jobs after completion.
	remaining, err := st.ListActiveJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 remaining active_jobs after BatchLocal, got %d", len(remaining))
	}
}

type blockingProv struct {
	model string
}

func (b *blockingProv) Name() string                   { return "local" }
func (b *blockingProv) Model() string                  { return b.model }
func (b *blockingProv) Available(context.Context) bool { return true }
func (b *blockingProv) StreamChat(ctx context.Context, _ string, _ []llm.ChatMessage, _ llm.StreamCallback) (llm.Result, error) {
	<-ctx.Done()
	return llm.Result{}, ctx.Err()
}

func TestSwarmKillCancelsActiveAndQueuedJobs(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := New(st, &blockingProv{"gemini"}, &blockingProv{"qwen-7b"})
	defer orch.Close()
	orch.SetSource("web")
	orch.SwarmGovernor().UpdatePolicy(muxalgo.SwarmPolicy{
		Enabled:       true,
		MaxConcurrent: 1,
		MaxQueue:      16,
		RAMCeilingPct: 95,
	})

	jobCtx, cancelJobs := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelJobs()

	var wg sync.WaitGroup
	var canceled atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := orch.AskLocal(jobCtx, LocalSubtaskRequest{Prompt: "hang until killed"}); err != nil {
				canceled.Add(1)
			}
		}()
	}

	// Poll deterministically until all 5 jobs are registered (1 active, 4 queued) before killing.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := orch.SwarmGovernor().Snapshot()
		if snap.Active == 1 && snap.Queued == 4 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	killed := orch.CancelAllLocal()
	wg.Wait()

	if killed < 5 || canceled.Load() != 5 {
		t.Fatalf("expected all 5 jobs killed and errored, got killed=%d canceled=%d", killed, canceled.Load())
	}
	if snap := orch.SwarmGovernor().Snapshot(); snap.Active != 0 || snap.Queued != 0 {
		t.Fatalf("expected 0 active & 0 queued after CancelAllLocal, got active=%d queued=%d", snap.Active, snap.Queued)
	}
	if jobs, _ := st.ListActiveJobs(context.Background()); len(jobs) != 0 {
		t.Fatalf("expected 0 active_jobs after CancelAllLocal, got %d", len(jobs))
	}
}
