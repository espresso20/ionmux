package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/sysmon"
)

const (
	maxBatchLocalTasks   = 64
	maxSubtaskPromptHard = 256 * 1024
)

// WorkerPoolStatus describes one configured local or LAN GPU worker pool.
type WorkerPoolStatus struct {
	ID           string   `json:"id"`
	BaseURL      string   `json:"base_url,omitempty"`
	Model        string   `json:"model"`
	AllowedTiers []string `json:"allowed_tiers,omitempty"`
	Available    bool     `json:"available"`
	CircuitState string   `json:"circuit_state,omitempty"`
}

// Status reports live connectivity of both lanes, hardware profile, and live EWMA scheduler telemetry.
type Status struct {
	OrchestratorProvider string                `json:"orchestrator_provider"`
	CloudAvailable       bool                  `json:"cloud_available"`
	CloudModel           string                `json:"cloud_model"`
	LocalAvailable       bool                  `json:"local_available"`
	LocalModel           string                `json:"local_model"`
	LocalFastAvailable   bool                  `json:"local_fast_available"`
	LocalFastModel       string                `json:"local_fast_model,omitempty"`
	LocalDraftModel      string                `json:"local_draft_model,omitempty"`
	LocalWorkers         []WorkerPoolStatus    `json:"local_workers,omitempty"`
	HardwareProfile      string                `json:"hardware_profile,omitempty"`
	WarpMode             bool                  `json:"warp_mode"`
	CacheHits            int64                 `json:"cache_hits,omitempty"`
	WorkerTelemetry      []muxalgo.WorkerStats `json:"worker_telemetry,omitempty"`
	Swarm                muxalgo.SwarmSnapshot `json:"swarm"`
	ActiveJobs           []store.ActiveJob     `json:"active_jobs,omitempty"`
}

// ModelInfo describes a model available on the system or cloud.
type ModelInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Lane  string `json:"lane"` // local | cloud
}

// TurnOutcome summarizes what happened on a user turn.
type TurnOutcome struct {
	Lane          string         `json:"lane"`
	Model         string         `json:"model"`
	TTFTMs        int64          `json:"ttft_ms"`
	LatencyMs     int64          `json:"latency_ms"`
	AssistantMsg  *store.Message `json:"assistant_message,omitempty"`
	HITLTriggered bool           `json:"hitl_triggered"`
	Handoff       *store.Handoff `json:"handoff,omitempty"`
}

// SendRequest configures a conversational turn, including retry without duplicating the user message.
type SendRequest struct {
	ThreadID      string
	LaneOverride  string
	ModelOverride string
	SenderLabel   string
	UserText      string
	Retry         bool // If true and last message is already user, reuse it without duplicating
}

// LocalSubtaskRequest configures a zero-cloud-token local offload call.
type LocalSubtaskRequest struct {
	ThreadID    string
	Prompt      string
	Tier        string // "fast" (3B batched) | "code" (7B speculative, default) | "reason" (DeepSeek-R1)
	Model       string // Optional explicit local model override
	WorkerPool  string // Optional explicit worker pool ID (set by PlanKVBalancedBatch)
	FilePaths   []string
	Temperature *float64
	MaxTokens   int
}

// LocalSubtaskResult includes model output plus live silicon timing, cache, and token-savings metrics.
type LocalSubtaskResult struct {
	Model               string   `json:"model"`
	Tier                string   `json:"tier,omitempty"`
	WorkerPool          string   `json:"worker_pool,omitempty"`
	Content             string   `json:"content"`
	FinishReason        string   `json:"finish_reason,omitempty"`
	Truncated           bool     `json:"truncated,omitempty"`
	CacheHit            bool     `json:"cache_hit,omitempty"`
	FilesLoaded         []string `json:"files_loaded,omitempty"`
	BytesLoaded         int      `json:"bytes_loaded,omitempty"`
	RawBytesRead        int      `json:"raw_bytes_read,omitempty"`
	CompressionMode     string   `json:"compression_mode,omitempty"`
	RedactedSecrets     int      `json:"redacted_secrets,omitempty"`
	EstCloudTokensSaved int      `json:"est_cloud_tokens_saved,omitempty"`
	TTFTMs              int64    `json:"ttft_ms"`
	LatencyMs           int64    `json:"latency_ms"`
}

// BatchLocalTask is one targeted subtask in a parallel ionmux_batch_local dispatch.
type BatchLocalTask struct {
	ID          string   `json:"id"`
	Tier        string   `json:"tier,omitempty"` // "fast" | "code" | "reason"
	Model       string   `json:"model,omitempty"`
	Prompt      string   `json:"prompt"`
	FilePaths   []string `json:"file_paths,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	MaxTokens   int      `json:"max_tokens,omitempty"`
}

// BatchLocalItem is one completed subtask inside BatchLocalReport.
type BatchLocalItem struct {
	ID                  string   `json:"id"`
	Tier                string   `json:"tier"`
	WorkerPool          string   `json:"worker_pool,omitempty"`
	Model               string   `json:"model,omitempty"`
	Content             string   `json:"content,omitempty"`
	Truncated           bool     `json:"truncated,omitempty"`
	CacheHit            bool     `json:"cache_hit,omitempty"`
	FilesLoaded         []string `json:"files_loaded,omitempty"`
	EstCloudTokensSaved int      `json:"est_cloud_tokens_saved,omitempty"`
	TTFTMs              int64    `json:"ttft_ms"`
	LatencyMs           int64    `json:"latency_ms"`
	Error               string   `json:"error,omitempty"`
}

// BatchLocalReport summarizes a concurrent multi-worker batch dispatch.
type BatchLocalReport struct {
	Tasks                    []BatchLocalItem `json:"tasks"`
	WallMs                   int64            `json:"wall_ms"`
	TotalEstCloudTokensSaved int              `json:"total_est_cloud_tokens_saved"`
	PlanSolveUs              int64            `json:"plan_solve_us,omitempty"`
	EstKVSavedTokens         int              `json:"est_kv_saved_tokens,omitempty"`
	Succeeded                int              `json:"succeeded"`
	Failed                   int              `json:"failed"`
}

// Orchestrator multiplexes between the active Orchestrator provider
// (Gemini, Anthropic, OpenAI, CLI bridge, or Local GPU) and one or more local/LAN
// GPU worker pools over a shared SQLite WAL store with explicit HITL handoffs.
type Orchestrator struct {
	mu             sync.RWMutex
	cfgMu          sync.Mutex // serializes read-modify-write config updates
	cfg            config.Config
	store          *store.Store
	source         string // "tui" | "web" | "mcp" | "bench" | "cli"
	cloud          llm.Provider
	local          llm.Provider
	localFast      llm.Provider
	fastBaseURL    string
	fastGov        *muxalgo.SwarmGovernor
	primaryAlive   bool
	primaryChecked time.Time
	primaryFlight  *probeFlight
	fastAlive      bool
	fastChecked    time.Time
	fastFlight     *probeFlight
	extraWorkers   []*workerPool
	circuits       map[string]*poolCircuit
	algoOnce       sync.Once
	router         *muxalgo.AdaptiveRouter
	cache          *muxalgo.MicroCache
	swarm          *muxalgo.SwarmGovernor
	kvCache        *muxalgo.ShadowKVCache
	cancelMu       sync.Mutex
	activeCancels  map[string]activeJobCancel
	lastCancelGen  atomic.Int64
	watcherRunning bool
	watcherStop    chan struct{}
	bgClosed       bool
	bgCtx          context.Context
	bgCancel       context.CancelFunc
	bgWG           sync.WaitGroup
	testBurstBusy  atomic.Bool
}

func New(st *store.Store, cloud, local llm.Provider) *Orchestrator {
	cfg := config.Config{
		SwarmGuardEnabled:  true,
		SwarmMaxQueue:      32,
		SwarmRAMCeilingPct: 85,
	}
	o := &Orchestrator{
		store: st,
		cloud: cloud,
		local: local,
		cfg:   cfg,
	}
	o.initAlgo()
	return o
}

// NewFromConfig builds an Orchestrator wired from cfg with live hot-reload support.
func NewFromConfig(st *store.Store, cfg config.Config) *Orchestrator {
	cloned := cfg.Clone()
	o := &Orchestrator{
		store: st,
		cfg:   cloned,
	}
	o.initAlgo()
	o.setProviders(cloned)
	return o
}

func (o *Orchestrator) initAlgo() {
	o.algoOnce.Do(func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.router == nil {
			o.router = muxalgo.NewAdaptiveRouter()
		}
		if o.cache == nil {
			o.cache = muxalgo.NewMicroCache(128, 10*time.Minute)
		}
		if o.swarm == nil {
			o.swarm = newGovernorWithSampler(buildSwarmPolicy(o.cfg))
		}
		if o.kvCache == nil {
			slots, maxToks := 2, 16384
			profile, _, _ := sysmon.HardwareProfile()
			switch profile {
			case "cluster":
				slots, maxToks = 8, 262144
			case "workstation":
				slots, maxToks = 4, 65536
			}
			o.kvCache = muxalgo.NewShadowKVCache(slots, maxToks)
		}
		if o.bgCtx == nil {
			o.bgCtx, o.bgCancel = context.WithCancel(context.Background())
		}
	})
}

func (o *Orchestrator) ensureAlgo() (*muxalgo.AdaptiveRouter, *muxalgo.MicroCache) {
	o.initAlgo()
	return o.router, o.cache
}

// Close cancels background test bursts and the swarm watcher, waiting for
// background workers to exit before the SQLite store closes.
func (o *Orchestrator) Close() {
	if o.bgCancel != nil {
		o.bgCancel()
	}
	for _, fn := range o.drainActiveCancels(true) {
		fn()
	}
	o.bgWG.Wait()
	if o.store != nil {
		_ = o.store.ClearActiveJobsByPID(context.Background(), os.Getpid())
	}
}

// SetSource tags active SQLite WAL jobs with the running surface ("tui", "web", "mcp", "bench").
func (o *Orchestrator) SetSource(src string) {
	o.mu.Lock()
	o.source = strings.TrimSpace(src)
	o.mu.Unlock()
}

// Config returns an isolated deep copy of the active runtime config.
func (o *Orchestrator) Config() config.Config {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cfg.Clone()
}

// UpdateConfig atomically reads the current config, invokes fn to mutate it,
// persists it, and hot-swaps providers under a mutex so concurrent writers
// never clobber each other's changes.
func (o *Orchestrator) UpdateConfig(fn func(cfg *config.Config) error) (string, error) {
	o.cfgMu.Lock()
	defer o.cfgMu.Unlock()
	cfg := o.Config()
	if err := fn(&cfg); err != nil {
		return "", err
	}
	return o.applyConfigLocked(cfg)
}

// UpdateSwarmPolicy atomically updates only the three live SwarmGovernor knobs
// (guard switch, max concurrent cap, RAM ceiling %) and refreshes all governors
// in place WITHOUT tearing down providers, HTTP transports, or circuit breakers.
func (o *Orchestrator) UpdateSwarmPolicy(guard *bool, maxConcurrent *int, ramCeilingPct *int) (config.Config, error) {
	o.cfgMu.Lock()
	defer o.cfgMu.Unlock()
	cfg := o.Config()
	if guard != nil {
		cfg.SwarmGuardEnabled = *guard
	}
	if maxConcurrent != nil {
		cfg.SwarmMaxConcurrent = *maxConcurrent
	}
	if ramCeilingPct != nil {
		cfg.SwarmRAMCeilingPct = *ramCeilingPct
	}
	savedCfg, _, err := config.SaveConfig(cfg)
	if err != nil {
		return cfg, err
	}
	o.mu.Lock()
	o.cfg.SwarmGuardEnabled = savedCfg.SwarmGuardEnabled
	o.cfg.SwarmMaxConcurrent = savedCfg.SwarmMaxConcurrent
	o.cfg.SwarmMaxQueue = savedCfg.SwarmMaxQueue
	o.cfg.SwarmRAMCeilingPct = savedCfg.SwarmRAMCeilingPct
	fastGov := o.fastGov
	fastURL := o.fastBaseURL
	fastModel := savedCfg.LocalFastModel
	extras := append([]*workerPool(nil), o.extraWorkers...)
	o.mu.Unlock()

	applyGov := func(gov *muxalgo.SwarmGovernor, baseURL, model string) {
		if gov == nil {
			return
		}
		pol := buildSwarmPolicyForEndpoint(savedCfg, baseURL, model)
		gov.UpdatePolicy(pol)
		if pol.RemoteEndpoint {
			gov.SetMemSampler(nil)
		} else {
			gov.SetMemSampler(sampleLiveMemPct)
		}
	}
	applyGov(o.SwarmGovernor(), savedCfg.LocalBaseURL, savedCfg.LocalModel)
	applyGov(fastGov, fastURL, fastModel)
	for _, ew := range extras {
		if ew != nil && ew.provider != nil {
			applyGov(ew.gov, ew.baseURL, ew.provider.Model())
		}
	}
	return savedCfg, nil
}

func (o *Orchestrator) applyConfigLocked(cfg config.Config) (string, error) {
	savedCfg, path, err := config.SaveConfig(cfg)
	if err != nil {
		return path, err
	}
	o.setProviders(savedCfg)
	pol := buildSwarmPolicy(savedCfg)
	gov := o.SwarmGovernor()
	gov.UpdatePolicy(pol)
	if pol.RemoteEndpoint {
		gov.SetMemSampler(nil)
	} else {
		gov.SetMemSampler(sampleLiveMemPct)
	}
	return path, nil
}

func (o *Orchestrator) Store() *store.Store {
	return o.store
}

func (o *Orchestrator) Status(ctx context.Context) Status {
	return o.statusWithTTL(ctx, 0, 5*time.Second)
}

// StatusCached returns live swarm telemetry while caching HTTP /models liveness
// probes for up to probeTTL so 500ms dashboard polling never floods local GPUs.
func (o *Orchestrator) StatusCached(ctx context.Context, probeTTL time.Duration) Status {
	if probeTTL <= 0 {
		probeTTL = 5 * time.Second
	}
	return o.statusWithTTL(ctx, probeTTL, probeTTL)
}

func (o *Orchestrator) statusWithTTL(ctx context.Context, primaryTTL, poolTTL time.Duration) Status {
	cloud, local, orchName := o.providers()
	if orchName == "" {
		orchName = "gemini"
	}
	var (
		fastAlive  bool
		fastModel  string
		localAvail bool
		extraSnaps []workerPoolSnapshot
		probeWG    sync.WaitGroup
	)
	probeWG.Add(3)
	go func() {
		defer probeWG.Done()
		fastAlive, fastModel = o.fastWorkerStatusTTL(ctx, poolTTL)
	}()
	go func() {
		defer probeWG.Done()
		localAvail = local != nil && o.primaryWorkerAliveTTL(ctx, primaryTTL)
	}()
	go func() {
		defer probeWG.Done()
		extraSnaps = o.probeExtraWorkersTTL(ctx, poolTTL)
	}()
	probeWG.Wait()

	cfg := o.Config()
	router, cache := o.ensureAlgo()
	hits, _, _ := cache.Stats()
	profile, _, _ := sysmon.HardwareProfile()
	var activeJobs []store.ActiveJob
	if o.store != nil {
		activeJobs, _ = o.store.ListActiveJobs(ctx)
	}

	workerStatuses := []WorkerPoolStatus{}
	if local != nil {
		workerStatuses = append(workerStatuses, WorkerPoolStatus{
			ID:           "code-7b-spec",
			BaseURL:      cfg.LocalBaseURL,
			Model:        local.Model(),
			AllowedTiers: []string{"code", "reason"},
			Available:    localAvail,
			CircuitState: o.poolCircuitState("code-7b-spec"),
		})
	}
	if fastModel != "" {
		workerStatuses = append(workerStatuses, WorkerPoolStatus{
			ID:           "fast-3b-batch",
			BaseURL:      cfg.LocalFastBaseURL,
			Model:        fastModel,
			AllowedTiers: []string{"fast"},
			Available:    fastAlive,
			CircuitState: o.poolCircuitState("fast-3b-batch"),
		})
	}
	anyExtraAlive := false
	for _, ew := range extraSnaps {
		if ew.alive {
			anyExtraAlive = true
		}
		workerStatuses = append(workerStatuses, WorkerPoolStatus{
			ID:           ew.id,
			BaseURL:      ew.baseURL,
			Model:        ew.provider.Model(),
			AllowedTiers: ew.allowedTiers,
			Available:    ew.alive,
			CircuitState: o.poolCircuitState(ew.id),
		})
	}

	warpActive := fastAlive || (runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && strings.TrimSpace(cfg.LocalDraftModel) != "")
	st := Status{
		OrchestratorProvider: orchName,
		CloudAvailable:       cloud != nil && cloud.Available(ctx),
		LocalAvailable:       localAvail || anyExtraAlive,
		LocalFastAvailable:   fastAlive,
		LocalFastModel:       fastModel,
		LocalDraftModel:      cfg.LocalDraftModel,
		LocalWorkers:         workerStatuses,
		HardwareProfile:      profile,
		WarpMode:             warpActive,
		CacheHits:            hits,
		WorkerTelemetry:      router.Snapshot(),
		Swarm:                o.SwarmGovernor().Snapshot(),
		ActiveJobs:           activeJobs,
	}
	if cloud != nil {
		st.CloudModel = cloud.Model()
	}
	if local != nil {
		st.LocalModel = local.Model()
	}
	return st
}

type localTurnParams struct {
	poolID        string
	provider      llm.Provider
	sysPrompt     string
	messages      []llm.ChatMessage
	opts          llm.ChatOptions
	promptPreview string
	useOpts       bool
	trackRouter   bool
	onDelta       llm.StreamCallback
}

// runLocalTurn centralizes circuit-breaker gating, remote egress redaction,
// SwarmGovernor admission, full-prompt token sizing, active_jobs registration,
// post-admission TTFT/latency timing, optional AdaptiveRouter telemetry, and
// panic-safe slot release across every local GPU entry point.
func (o *Orchestrator) runLocalTurn(ctx context.Context, p localTurnParams) (res llm.Result, ttftMs int64, latencyMs int64, err error) {
	if p.provider == nil {
		return llm.Result{}, 0, 0, fmt.Errorf("local provider not configured")
	}
	allowed, isProbe := o.allowPoolCircuit(p.poolID)
	if !allowed {
		return llm.Result{}, 0, 0, &llm.ProviderError{
			Provider: p.poolID,
			Kind:     llm.ErrKindTransport,
			Message:  "circuit breaker open after repeated backend failures",
		}
	}

	// Scrub high-confidence secrets on any turn leaving loopback (LAN/remote GPU pool)
	// without altering whitespace so ShadowKVCache and prefix KV caches remain byte-exact.
	_, destRemote := o.governorForPool(p.poolID)
	sysPrompt := p.sysPrompt
	messages := p.messages
	if destRemote {
		sysPrompt, _ = scrubSecretsWithCount(sysPrompt)
		scrubbedMsgs := make([]llm.ChatMessage, len(messages))
		for i, m := range messages {
			m.Content, _ = scrubSecretsWithCount(m.Content)
			scrubbedMsgs[i] = m
		}
		messages = scrubbedMsgs
	}

	jobModel := strings.TrimSpace(p.opts.Model)
	if jobModel == "" {
		jobModel = p.provider.Model()
	}
	lastUserIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			lastUserIdx = i
			break
		}
	}
	var priorMsgs []string
	lastUser := ""
	if lastUserIdx >= 0 {
		lastUser = messages[lastUserIdx].Content
		if lastUserIdx > 0 {
			priorMsgs = make([]string, lastUserIdx)
			for i := 0; i < lastUserIdx; i++ {
				priorMsgs[i] = messages[i].Role + ":" + messages[i].Content
			}
		}
	}
	affinityKey, prefixTokens := muxalgo.BuildTurnAffinityKey(jobModel, sysPrompt, priorMsgs, lastUser)
	prefixSegs := muxalgo.BuildTurnPrefixSegments(jobModel, sysPrompt, priorMsgs, lastUser)

	jobCtx, lease, cleanupJob, _, swarmErr := o.acquireLocalSlot(ctx, p.poolID, jobModel, p.promptPreview, affinityKey, prefixTokens)
	if swarmErr != nil {
		if isProbe {
			o.recordPoolOutcome(p.poolID, true, context.Canceled)
		}
		return llm.Result{}, 0, 0, swarmErr
	}

	promptBytes := len(sysPrompt)
	for _, m := range messages {
		promptBytes += len(m.Content)
	}
	promptTokens := promptBytes / 4

	var finishTrack func(ttftMs, totalMs int64, outputChars int, hadErr bool)
	if p.trackRouter {
		router, _ := o.ensureAlgo()
		finishTrack = router.Begin(p.poolID)
	}

	// Start timing AFTER admission so queue wait never pollutes TTFT or triggers false AIMD spikes.
	start := time.Now()
	gotFirst := false
	defer func() {
		latencyMs = time.Since(start).Milliseconds()
		// Client 4xx errors and caller cancellations must NEVER trip AIMD error-brake
		// or penalize the worker pool in AdaptiveRouter.
		releaseErr := err
		if llm.IsClientError(releaseErr) {
			releaseErr = nil
		}
		lease.Release(ttftMs, promptTokens, releaseErr)
		cleanupJob()
		o.recordPoolOutcome(p.poolID, isProbe, err)
		if finishTrack != nil {
			hadBackendErr := err != nil && !errors.Is(err, context.Canceled) && !llm.IsClientError(err)
			finishTrack(ttftMs, latencyMs, len(res.Content), hadBackendErr)
		}
	}()

	wrappedDelta := func(delta string) error {
		if !gotFirst && delta != "" {
			gotFirst = true
			ttftMs = time.Since(start).Milliseconds()
			// Record prefix in ShadowKVCache at exact TTFT moment (prefill just materialized in VRAM).
			if o.kvCache != nil && len(prefixSegs) > 0 {
				o.kvCache.Record(p.poolID, prefixSegs)
			}
		}
		if p.onDelta != nil {
			return p.onDelta(delta)
		}
		return nil
	}

	if cp, ok := p.provider.(llm.ConfigurableProvider); ok && p.useOpts {
		res, err = cp.StreamChatWithOptions(jobCtx, sysPrompt, messages, p.opts, wrappedDelta)
	} else {
		res, err = p.provider.StreamChat(jobCtx, sysPrompt, messages, wrappedDelta)
	}
	if err == nil && !gotFirst && o.kvCache != nil && len(prefixSegs) > 0 && strings.TrimSpace(res.Content) != "" {
		o.kvCache.Record(p.poolID, prefixSegs)
	}
	err = scrubProviderError(err)
	return res, ttftMs, time.Since(start).Milliseconds(), err
}

// Send executes one conversational turn on the requested lane (or thread's active lane).
// If the cloud lane is blocked, unconfigured, or errors out, it records a pending HITL
// handoff so the human can take over locally in one click without losing thread context.
func (o *Orchestrator) Send(ctx context.Context, threadID, laneOverride, userText string, onDelta llm.StreamCallback) (TurnOutcome, error) {
	return o.SendWithOptions(ctx, threadID, laneOverride, "", "", userText, onDelta)
}

// SendWithOptions executes one conversational turn with optional lane, model, and sender label overrides.
func (o *Orchestrator) SendWithOptions(ctx context.Context, threadID, laneOverride, modelOverride, senderLabel, userText string, onDelta llm.StreamCallback) (TurnOutcome, error) {
	return o.SendAdvanced(ctx, SendRequest{
		ThreadID:      threadID,
		LaneOverride:  laneOverride,
		ModelOverride: modelOverride,
		SenderLabel:   senderLabel,
		UserText:      userText,
	}, onDelta)
}

func (o *Orchestrator) SendAdvanced(ctx context.Context, req SendRequest, onDelta llm.StreamCallback) (TurnOutcome, error) {
	thread, err := o.store.GetThread(ctx, req.ThreadID)
	if err != nil {
		return TurnOutcome{}, err
	}

	lane := thread.ActiveLane
	if req.LaneOverride == store.LaneCloud || req.LaneOverride == store.LaneLocal {
		lane = req.LaneOverride
		if lane != thread.ActiveLane {
			_ = o.store.SetThreadLane(ctx, thread.ID, lane)
		}
	}

	userText, history, err := o.resolveTurnMessages(ctx, thread, lane, req)
	if err != nil {
		return TurnOutcome{}, err
	}

	sysPrompt := buildStaticSystemPrompt(lane, o.Config(), false, "")
	chatMsgs := toChatMessages(history)

	cloudProv, _, orchProviderName := o.providers()
	modelOverride := req.ModelOverride
	provider := cloudProv
	workerPool := "code-7b-spec"
	if lane == store.LaneLocal {
		provider, modelOverride, workerPool = o.pickLocalProvider(ctx, "", modelOverride, 256)
	}
	if provider == nil {
		return TurnOutcome{}, fmt.Errorf("no %s provider configured", lane)
	}

	var (
		res       llm.Result
		ttftMs    int64
		latencyMs int64
		callErr   error
	)
	usesLocalGPU := lane == store.LaneLocal || (lane == store.LaneCloud && orchProviderName == "local")
	if usesLocalGPU {
		res, ttftMs, latencyMs, callErr = o.runLocalTurn(ctx, localTurnParams{
			poolID:        workerPool,
			provider:      provider,
			sysPrompt:     sysPrompt,
			messages:      chatMsgs,
			opts:          llm.ChatOptions{Model: modelOverride},
			promptPreview: userText,
			useOpts:       modelOverride != "",
			trackRouter:   true,
			onDelta:       onDelta,
		})
	} else {
		res, ttftMs, latencyMs, callErr = o.runCloudTurn(ctx, provider, orchProviderName, lane, sysPrompt, chatMsgs, onDelta)
	}

	logProvider := orchProviderName
	if usesLocalGPU && lane == store.LaneLocal {
		logProvider = workerPool
	}
	logEvent(lane, logProvider, res.Model, ttftMs, latencyMs, false, callErr)

	if lane == store.LaneCloud && !usesLocalGPU && (callErr != nil || res.Blocked) {
		return o.recordCloudHITL(ctx, thread.ID, lane, res, ttftMs, latencyMs, callErr)
	}
	if callErr != nil {
		return TurnOutcome{}, callErr
	}

	if lane == store.LaneLocal {
		_ = o.store.ResolveHandoffs(ctx, thread.ID, store.HandoffTakenOver)
	}

	saved, err := o.store.AddMessage(ctx, store.Message{
		ThreadID:  thread.ID,
		Role:      "assistant",
		Lane:      lane,
		Model:     res.Model,
		Content:   strings.TrimSpace(res.Content),
		TTFTMs:    ttftMs,
		LatencyMs: latencyMs,
	})
	if err != nil {
		return TurnOutcome{}, err
	}

	return TurnOutcome{
		Lane:         lane,
		Model:        res.Model,
		TTFTMs:       ttftMs,
		LatencyMs:    latencyMs,
		AssistantMsg: &saved,
	}, nil
}

func (o *Orchestrator) resolveTurnMessages(ctx context.Context, thread store.Thread, lane string, req SendRequest) (string, []store.Message, error) {
	history, err := o.store.ListMessages(ctx, thread.ID, 100)
	if err != nil {
		return "", nil, err
	}

	userText := strings.TrimSpace(req.UserText)
	senderOverride := strings.TrimSpace(req.SenderLabel)
	skipInsert := false
	if req.Retry {
		lastNonSys := len(history) - 1
		for lastNonSys >= 0 && history[lastNonSys].Role == "system" {
			lastNonSys--
		}
		var ownLastUser *store.Message
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == "user" {
				m := history[i]
				ownLastUser = &m
				if userText == "" {
					userText = m.Content
				}
				if i == lastNonSys {
					skipInsert = true
				}
				break
			}
		}

		// Peer-aware recovery for interrupted Fan-Out broadcast lanes.
		if thread.PeerThreadID != "" {
			if peerHist, perr := o.store.ListMessages(ctx, thread.PeerThreadID, 100); perr == nil {
				for i := len(peerHist) - 1; i >= 0; i-- {
					pm := peerHist[i]
					if pm.Role != "user" {
						continue
					}
					peerIsNewer := ownLastUser == nil || pm.CreatedAt.After(ownLastUser.CreatedAt)
					if ownLastUser == nil || (peerIsNewer && pm.Lane == "orchestrator") {
						userText = pm.Content
						if senderOverride == "" {
							senderOverride = pm.Model
						}
						skipInsert = false
					}
					break
				}
			}
		}
	}
	if userText == "" {
		return "", nil, fmt.Errorf("no prompt to run")
	}

	if !skipInsert {
		msgLane := lane
		msgSender := "You"
		if senderOverride != "" {
			msgSender = senderOverride
			if strings.Contains(strings.ToLower(msgSender), "broadcast") || strings.Contains(strings.ToLower(msgSender), "orchestrator") {
				msgLane = "orchestrator"
			}
		}
		if _, err := o.store.AddMessage(ctx, store.Message{
			ThreadID: thread.ID,
			Role:     "user",
			Lane:     msgLane,
			Model:    msgSender,
			Content:  userText,
		}); err != nil {
			return "", nil, err
		}
		history, err = o.store.ListMessages(ctx, thread.ID, 100)
		if err != nil {
			return "", nil, err
		}
	}
	return userText, history, nil
}

func toChatMessages(history []store.Message) []llm.ChatMessage {
	var out []llm.ChatMessage
	for _, m := range history {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		out = append(out, llm.ChatMessage{
			Role:    m.Role,
			Content: m.Content,
		})
	}
	return out
}

func (o *Orchestrator) runCloudTurn(ctx context.Context, provider llm.Provider, orchProviderName, lane, sysPrompt string, chatMsgs []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, int64, int64, error) {
	start := time.Now()
	var ttftMs int64
	gotFirst := false
	wrappedDelta := func(delta string) error {
		if !gotFirst && delta != "" {
			gotFirst = true
			ttftMs = time.Since(start).Milliseconds()
		}
		if onDelta != nil {
			return onDelta(delta)
		}
		return nil
	}
	res, callErr := provider.StreamChat(ctx, sysPrompt, chatMsgs, wrappedDelta)
	// Self-healing: if a cloud REST model returns 404/deprecated, refresh live catalog, migrate, and retry once.
	if lane == store.LaneCloud && isDeprecatedModelError(callErr) {
		if healed := o.selfHealModel(ctx, orchProviderName, provider.Model()); healed != "" {
			if newCloud, _, _ := o.providers(); newCloud != nil {
				res, callErr = newCloud.StreamChat(ctx, sysPrompt, chatMsgs, wrappedDelta)
			}
		}
	}
	return res, ttftMs, time.Since(start).Milliseconds(), scrubProviderError(callErr)
}

func (o *Orchestrator) recordCloudHITL(ctx context.Context, threadID, lane string, res llm.Result, ttftMs, latencyMs int64, callErr error) (TurnOutcome, error) {
	reason := res.BlockReason
	if reason == "" && callErr != nil {
		reason = callErr.Error()
	}
	reason = scrubSecretText(reason)
	handoff, herr := o.store.CreateHandoff(ctx, threadID, store.LaneCloud, store.LaneLocal, reason)
	if herr != nil {
		return TurnOutcome{}, herr
	}
	notice := fmt.Sprintf("[HITL Handoff Requested -> Local]\nReason: %s\n\nSwitch to the Local lane to continue this exact thread directly on your local GPU.", reason)
	msg, _ := o.store.AddMessage(ctx, store.Message{
		ThreadID:   threadID,
		Role:       "system",
		Lane:       "system",
		Model:      res.Model,
		Content:    notice,
		HITLReason: reason,
		LatencyMs:  latencyMs,
	})
	return TurnOutcome{
		Lane:          lane,
		Model:         res.Model,
		TTFTMs:        ttftMs,
		LatencyMs:     latencyMs,
		AssistantMsg:  &msg,
		HITLTriggered: true,
		Handoff:       &handoff,
	}, nil
}

// validateTemperature rejects NaN, Inf, and out-of-range temperatures and
// normalizes IEEE -0.0 to 0.0 so MicroCache keys never diverge.
func validateTemperature(temp *float64) (*float64, error) {
	if temp == nil {
		return nil, nil
	}
	v := *temp
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
		return nil, fmt.Errorf("temperature must be a finite number between 0 and 2")
	}
	if v == 0 {
		v = 0.0
	}
	return &v, nil
}

// clampMaxTokensForProfile validates maxTokens >= 0 and clamps positive values
// to the destination pool's hardware profile so runaway requests cannot stall
// a compact laptop GPU.
func clampMaxTokensForProfile(maxTokens int, profile, tier string) (int, error) {
	if maxTokens < 0 {
		return 0, fmt.Errorf("max_tokens must be >= 0 (got %d)", maxTokens)
	}
	if maxTokens == 0 {
		return 0, nil
	}
	capTok := 4096
	switch profile {
	case "remote", "cluster":
		capTok = 16384
	case "workstation":
		capTok = 8192
	default:
		if strings.EqualFold(strings.TrimSpace(tier), "fast") {
			capTok = 2048
		}
	}
	if maxTokens > capTok {
		return capTok, nil
	}
	return maxTokens, nil
}

// validatePromptBudget rejects empty or oversized inline prompts (never
// silently pruning caller instructions) and directs callers to file_paths.
func validatePromptBudget(prompt, profile string) error {
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("prompt is required")
	}
	if len(prompt) > maxSubtaskPromptHard {
		return fmt.Errorf("prompt exceeds hard limit (%d bytes > %d bytes); pass large inputs via file_paths instead", len(prompt), maxSubtaskPromptHard)
	}
	limit := 24 * 1024
	switch profile {
	case "remote", "cluster":
		limit = 128 * 1024
	case "workstation":
		limit = 64 * 1024
	}
	if len(prompt) > limit {
		return fmt.Errorf("prompt exceeds %s profile budget (%d bytes > %d bytes); pass large files/logs via file_paths so ionmux can fold or compress them off disk", profile, len(prompt), limit)
	}
	return nil
}

func (o *Orchestrator) poolHardwareProfile(poolID string) string {
	gov, isRemote := o.governorForPool(poolID)
	if isRemote {
		return "remote"
	}
	if gov != nil {
		if tier := gov.Snapshot().HardwareTier; tier != "" {
			return tier
		}
	}
	profile, _, _ := sysmon.HardwareProfile()
	return profile
}

// AskLocalDirect runs a direct local-model prompt with thread history.
func (o *Orchestrator) AskLocalDirect(ctx context.Context, threadID, prompt string) (LocalSubtaskResult, error) {
	return o.AskLocal(ctx, LocalSubtaskRequest{ThreadID: threadID, Prompt: prompt})
}

// AskLocal runs a local GPU subtask with optional local file injection (read off disk
// with 0 cloud tokens), smart tier routing, MicroCache, and SwarmGovernor admission.
func (o *Orchestrator) AskLocal(ctx context.Context, req LocalSubtaskRequest) (LocalSubtaskResult, error) {
	reqStart := time.Now()
	cleanTemp, err := validateTemperature(req.Temperature)
	if err != nil {
		return LocalSubtaskResult{}, err
	}
	if req.MaxTokens < 0 {
		return LocalSubtaskResult{}, fmt.Errorf("max_tokens must be >= 0 (got %d)", req.MaxTokens)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return LocalSubtaskResult{}, fmt.Errorf("prompt is required")
	}
	if len(req.Prompt) > maxSubtaskPromptHard {
		return LocalSubtaskResult{}, fmt.Errorf("prompt exceeds hard limit (%d bytes > %d bytes); pass large inputs via file_paths instead", len(req.Prompt), maxSubtaskPromptHard)
	}

	cfg := o.Config()
	canonPaths := muxalgo.CanonicalFilePaths(req.FilePaths)
	if len(canonPaths) > maxAttachedFiles {
		return LocalSubtaskResult{}, fmt.Errorf("too many attached files (max %d)", maxAttachedFiles)
	}
	// Pre-validate every requested file path BEFORE MicroCache os.Stat probing so
	// blocked/sensitive paths can never leak file metadata or hit cache.
	for _, clean := range canonPaths {
		if _, err := validateLocalFilePath(clean, cfg); err != nil {
			return LocalSubtaskResult{}, err
		}
	}
	sysPrompt := buildStaticSystemPrompt(store.LaneLocal, cfg, true, "")

	provider, modelOverride, workerPool := o.pickLocalProviderByID(ctx, req.WorkerPool, req.Tier, req.Model, req.MaxTokens)
	if provider == nil {
		return LocalSubtaskResult{}, fmt.Errorf("local provider not configured")
	}

	destProfile := o.poolHardwareProfile(workerPool)
	if err := validatePromptBudget(req.Prompt, destProfile); err != nil {
		return LocalSubtaskResult{}, err
	}
	effectiveMaxTokens, err := clampMaxTokensForProfile(req.MaxTokens, destProfile, req.Tier)
	if err != nil {
		return LocalSubtaskResult{}, err
	}
	_, destRemote := o.governorForPool(workerPool)
	_, cache := o.ensureAlgo()

	returnCacheHit := func(hit muxalgo.CacheEntry) LocalSubtaskResult {
		hitMs := time.Since(reqStart).Milliseconds()
		estSaved := estimateOffloadedCloudTokens(hit.BytesLoaded, len(hit.Content))
		logEvent(store.LaneLocal, hit.WorkerPool, hit.Model, hitMs, hitMs, true, nil)
		return LocalSubtaskResult{
			Model:               hit.Model,
			Tier:                req.Tier,
			WorkerPool:          hit.WorkerPool,
			Content:             hit.Content,
			FinishReason:        hit.FinishReason,
			Truncated:           hit.Truncated,
			CacheHit:            true,
			FilesLoaded:         hit.FilesLoaded,
			BytesLoaded:         hit.BytesLoaded,
			RawBytesRead:        hit.RawBytesRead,
			CompressionMode:     hit.CompressionMode,
			RedactedSecrets:     hit.RedactedSecrets,
			EstCloudTokensSaved: estSaved,
			TTFTMs:              hitMs,
			LatencyMs:           hitMs,
		}
	}

	// Capture file stat fingerprint ONCE before disk read so post-read TOCTOU edits
	// cannot poison MicroCache, and check MicroCache BEFORE reading files off disk.
	cacheable := req.ThreadID == "" && cleanTemp != nil && *cleanTemp <= 0.15
	var cacheKey, filesFP string
	if cacheable {
		effectiveModel := modelOverride
		if effectiveModel == "" {
			effectiveModel = provider.Model()
		}
		filesFP = muxalgo.FingerprintFiles(canonPaths)
		cacheKey = muxalgo.BuildKeyForPool(effectiveModel, req.Tier, req.Prompt, effectiveMaxTokens, *cleanTemp, filesFP, destRemote)
		if hit, ok := cache.Get(cacheKey); ok {
			return returnCacheHit(hit), nil
		}
	}

	var chatMsgs []llm.ChatMessage
	if req.ThreadID != "" && o.store != nil {
		if history, err := o.store.ListMessages(ctx, req.ThreadID, 100); err == nil {
			chatMsgs = toChatMessages(history)
		}
	}

	att, err := attachLocalFilesBudgeted(req.Prompt, canonPaths, cfg, 0, destRemote)
	if err != nil {
		return LocalSubtaskResult{}, err
	}
	userPrompt := att.UserPrompt
	// When multiple local/LAN GPU pools exist, caller did not pin a pool/model, and
	// this is a stateless token-0 file prompt, refine selection using ShadowKVCache.
	if req.WorkerPool == "" && req.Model == "" && len(canonPaths) > 0 && len(chatMsgs) == 0 {
		o.mu.RLock()
		hasExtras := len(o.extraWorkers) > 0
		o.mu.RUnlock()
		if hasExtras {
			effModel := modelOverride
			if effModel == "" {
				effModel = provider.Model()
			}
			if p2, m2, id2 := o.pickLocalProviderWithKV(ctx, req.Tier, effectiveMaxTokens, sysPrompt, userPrompt); p2 != nil {
				prevModel := effModel
				prevRemote := destRemote
				prevMaxTokens := effectiveMaxTokens
				provider, modelOverride, workerPool = p2, m2, id2
				destProfile = o.poolHardwareProfile(workerPool)
				if err := validatePromptBudget(req.Prompt, destProfile); err != nil {
					return LocalSubtaskResult{WorkerPool: workerPool}, err
				}
				effectiveMaxTokens, err = clampMaxTokensForProfile(req.MaxTokens, destProfile, req.Tier)
				if err != nil {
					return LocalSubtaskResult{WorkerPool: workerPool}, err
				}
				_, destRemote = o.governorForPool(workerPool)
				if destRemote != prevRemote {
					att, err = attachLocalFilesBudgeted(req.Prompt, canonPaths, cfg, 0, destRemote)
					if err != nil {
						return LocalSubtaskResult{WorkerPool: workerPool}, err
					}
					userPrompt = att.UserPrompt
				}
				newModel := modelOverride
				if newModel == "" {
					newModel = provider.Model()
				}
				if cacheable && (newModel != prevModel || destRemote != prevRemote || effectiveMaxTokens != prevMaxTokens) {
					cacheKey = muxalgo.BuildKeyForPool(newModel, req.Tier, req.Prompt, effectiveMaxTokens, *cleanTemp, filesFP, destRemote)
					if hit, ok := cache.Get(cacheKey); ok {
						return returnCacheHit(hit), nil
					}
				}
			}
		}
	}
	chatMsgs = append(chatMsgs, llm.ChatMessage{Role: "user", Content: userPrompt})

	res, ttftMs, latencyMs, err := o.runLocalTurn(ctx, localTurnParams{
		poolID:    workerPool,
		provider:  provider,
		sysPrompt: sysPrompt,
		messages:  chatMsgs,
		opts: llm.ChatOptions{
			Model:       modelOverride,
			Temperature: cleanTemp,
			MaxTokens:   effectiveMaxTokens,
		},
		promptPreview: req.Prompt,
		useOpts:       modelOverride != "" || cleanTemp != nil || effectiveMaxTokens > 0,
		trackRouter:   true,
	})
	logModel := res.Model
	if logModel == "" {
		logModel = modelOverride
	}
	logEvent(store.LaneLocal, workerPool, logModel, ttftMs, latencyMs, false, err)
	if err != nil {
		return LocalSubtaskResult{WorkerPool: workerPool}, err
	}
	// Verify files were not concurrently edited between pre-read fingerprint and completion.
	if cacheable && cacheKey != "" && !res.Truncated && strings.TrimSpace(res.Content) != "" &&
		(len(canonPaths) == 0 || muxalgo.FingerprintFiles(canonPaths) == filesFP) {
		cache.Put(cacheKey, muxalgo.CacheEntry{
			Model:           res.Model,
			WorkerPool:      workerPool,
			Content:         res.Content,
			FinishReason:    res.FinishReason,
			Truncated:       res.Truncated,
			FilesLoaded:     att.FilesLoaded,
			BytesLoaded:     att.BytesLoaded,
			RawBytesRead:    att.RawBytesRead,
			CompressionMode: att.CompressionMode,
			RedactedSecrets: att.RedactedSecrets,
		})
	}
	if req.ThreadID != "" && o.store != nil {
		_, _ = o.store.AddMessage(ctx, store.Message{
			ThreadID: req.ThreadID,
			Role:     "user",
			Lane:     "orchestrator",
			Model:    "Orchestrator",
			Content:  req.Prompt,
		})
		_, _ = o.store.AddMessage(ctx, store.Message{
			ThreadID:  req.ThreadID,
			Role:      "assistant",
			Lane:      store.LaneLocal,
			Model:     res.Model,
			Content:   res.Content,
			TTFTMs:    ttftMs,
			LatencyMs: latencyMs,
		})
	}
	estSaved := estimateOffloadedCloudTokens(att.BytesLoaded, len(res.Content))
	return LocalSubtaskResult{
		Model:               res.Model,
		Tier:                req.Tier,
		WorkerPool:          workerPool,
		Content:             res.Content,
		FinishReason:        res.FinishReason,
		Truncated:           res.Truncated,
		FilesLoaded:         att.FilesLoaded,
		BytesLoaded:         att.BytesLoaded,
		RawBytesRead:        att.RawBytesRead,
		CompressionMode:     att.CompressionMode,
		RedactedSecrets:     att.RedactedSecrets,
		EstCloudTokensSaved: estSaved,
		TTFTMs:              ttftMs,
		LatencyMs:           latencyMs,
	}, nil
}

// estimateOffloadedCloudTokens estimates cloud tokens avoided by running locally:
// for file-backed subtasks, only disk bytes read locally (not the cloud prompt or returned summary);
// for pure generation subtasks, the locally generated output tokens.
func estimateOffloadedCloudTokens(diskBytesLoaded, outputChars int) int {
	if diskBytesLoaded > 0 {
		return diskBytesLoaded / 4
	}
	if outputChars > 0 {
		return max(1, outputChars/4)
	}
	return 0
}

// BatchLocal schedules targeted subtasks across live local GPU worker pools
// using PlanKVBalancedBatch for shared-prefix reuse and speed-weighted load
// balance, with concurrency governed directly by SwarmGovernor.
func (o *Orchestrator) BatchLocal(ctx context.Context, tasks []BatchLocalTask) BatchLocalReport {
	start := time.Now()
	items := make([]BatchLocalItem, len(tasks))
	if len(tasks) > maxBatchLocalTasks {
		for i := maxBatchLocalTasks; i < len(tasks); i++ {
			id := strings.TrimSpace(tasks[i].ID)
			if id == "" {
				id = fmt.Sprintf("task-%d", i+1)
			}
			items[i] = BatchLocalItem{
				ID:    id,
				Tier:  strings.ToLower(strings.TrimSpace(tasks[i].Tier)),
				Error: fmt.Sprintf("batch exceeds maximum of %d tasks", maxBatchLocalTasks),
			}
		}
		tasks = tasks[:maxBatchLocalTasks]
	}

	batchWorkers := o.buildBatchWorkers(ctx)
	if len(batchWorkers) == 0 {
		for i, t := range tasks {
			id := strings.TrimSpace(t.ID)
			if id == "" {
				id = fmt.Sprintf("task-%d", i+1)
			}
			tier := strings.ToLower(strings.TrimSpace(t.Tier))
			if tier == "" {
				tier = "code"
			}
			items[i] = BatchLocalItem{
				ID:    id,
				Tier:  tier,
				Error: "no healthy local GPU worker pools available (all pools offline or circuit breaker open)",
			}
		}
		return BatchLocalReport{
			Tasks:  items,
			WallMs: time.Since(start).Milliseconds(),
			Failed: len(items),
		}
	}

	batchTasks := buildBatchTasks(tasks, o.Config())
	plan := muxalgo.PlanKVBalancedBatch(batchTasks, batchWorkers)

	runOne := func(idx int, assignedPool string) {
		items[idx] = o.runBatchItem(ctx, idx, tasks[idx], assignedPool)
	}

	// Dispatch all K live worker pools concurrently. Within each pool, group tasks
	// sharing the same leading file prefix so distinct prefix groups run in parallel
	// up to the pool's MaxWindow (allowing AIMD to widen mid-batch while SwarmGovernor
	// enforces the live Window) and same-prefix tasks run sequentially for KV reuse.
	var poolWG sync.WaitGroup
	for wIdx, queue := range plan.WorkerQueues {
		if len(queue) == 0 {
			continue
		}
		poolID := batchWorkers[wIdx].ID
		poolGov, _ := o.governorForPool(poolID)
		pSnap := poolGov.Snapshot()
		poolConc := pSnap.MaxWindow
		if !pSnap.Enabled {
			poolConc = 4
		}
		if poolConc > 8 {
			poolConc = 8
		}
		if poolConc < 1 {
			poolConc = 1
		}
		poolWG.Add(1)
		go func(q []int, pID string, conc int) {
			defer poolWG.Done()
			dispatchBatchPool(tasks, q, pID, conc, runOne)
		}(queue, poolID, poolConc)
	}
	poolWG.Wait()

	rep := BatchLocalReport{
		Tasks:            items,
		WallMs:           time.Since(start).Milliseconds(),
		PlanSolveUs:      plan.SolveTimeUs,
		EstKVSavedTokens: int(plan.EstimatedKVSavedTokens),
	}
	for _, it := range items {
		if it.Error != "" {
			rep.Failed++
		} else {
			rep.Succeeded++
			rep.TotalEstCloudTokensSaved += it.EstCloudTokensSaved
		}
	}
	return rep
}

func (o *Orchestrator) buildBatchWorkers(ctx context.Context) []muxalgo.BatchWorker {
	fastAlive, _ := o.fastWorkerStatus(ctx)
	router, _ := o.ensureAlgo()
	snap := router.Snapshot()
	workerMetrics := func(id string, fallbackSpd float64) (spd float64, qLoad float64) {
		spd = fallbackSpd
		for _, ws := range snap {
			if ws.ID == id {
				if ws.EWMATokSec > 1 {
					spd = ws.EWMATokSec
				}
				if ws.InFlight > 0 {
					qLoad = float64(ws.InFlight) * 256.0
				}
				break
			}
		}
		return spd, qLoad
	}

	_, primaryLocal, _ := o.providers()
	extras := o.probeExtraWorkers(ctx)
	primaryHealthy := primaryLocal != nil && !o.isPoolCircuitBlocked("code-7b-spec") && o.primaryWorkerAlive(ctx)

	var batchWorkers []muxalgo.BatchWorker
	if primaryHealthy {
		spdCode, qCode := workerMetrics("code-7b-spec", 56.0)
		batchWorkers = append(batchWorkers, muxalgo.BatchWorker{
			ID: "code-7b-spec", Model: primaryLocal.Model(), AllowedTiers: []string{"code", "reason"}, SpeedTokS: spdCode, QueueLoad: qCode,
		})
	}
	if fastAlive && !o.isPoolCircuitBlocked("fast-3b-batch") {
		o.mu.RLock()
		fm := ""
		if o.localFast != nil {
			fm = o.localFast.Model()
		}
		o.mu.RUnlock()
		spdFast, qFast := workerMetrics("fast-3b-batch", 95.0)
		batchWorkers = append(batchWorkers, muxalgo.BatchWorker{
			ID: "fast-3b-batch", Model: fm, AllowedTiers: []string{"fast"}, SpeedTokS: spdFast, QueueLoad: qFast,
		})
	}
	for _, ew := range extras {
		if !ew.alive || ew.provider == nil || o.isPoolCircuitBlocked(ew.id) {
			continue
		}
		spdE, qE := workerMetrics(ew.id, ew.speedHint)
		batchWorkers = append(batchWorkers, muxalgo.BatchWorker{
			ID:           ew.id,
			Model:        ew.provider.Model(),
			AllowedTiers: ew.allowedTiers,
			SpeedTokS:    spdE,
			QueueLoad:    qE,
		})
	}
	return batchWorkers
}

func buildBatchTasks(tasks []BatchLocalTask, cfg config.Config) []muxalgo.BatchTask {
	profile, _, _ := sysmon.HardwareProfile()
	batchTasks := make([]muxalgo.BatchTask, len(tasks))
	for i, t := range tasks {
		tier := strings.ToLower(strings.TrimSpace(t.Tier))
		if tier == "" {
			tier = "code"
		}
		clampedToks, _ := clampMaxTokensForProfile(max(0, t.MaxTokens), profile, tier)
		var safePaths []string
		for _, clean := range muxalgo.CanonicalFilePaths(t.FilePaths) {
			if _, err := validateLocalFilePath(clean, cfg); err == nil {
				safePaths = append(safePaths, clean)
			}
		}
		batchTasks[i] = muxalgo.BatchTask{
			Index:     i,
			FilePaths: safePaths,
			Prompt:    t.Prompt,
			MaxTokens: clampedToks,
			Tier:      tier,
			Model:     t.Model,
		}
	}
	return batchTasks
}

func (o *Orchestrator) runBatchItem(ctx context.Context, idx int, task BatchLocalTask, assignedPool string) BatchLocalItem {
	id := strings.TrimSpace(task.ID)
	if id == "" {
		id = fmt.Sprintf("task-%d", idx+1)
	}
	tier := strings.ToLower(strings.TrimSpace(task.Tier))
	if tier == "" {
		tier = "code"
	}
	if cerr := ctx.Err(); cerr != nil {
		return BatchLocalItem{ID: id, Tier: tier, Error: cerr.Error()}
	}
	res, err := o.AskLocal(ctx, LocalSubtaskRequest{
		Prompt:      task.Prompt,
		Tier:        tier,
		Model:       task.Model,
		WorkerPool:  assignedPool,
		FilePaths:   task.FilePaths,
		Temperature: task.Temperature,
		MaxTokens:   task.MaxTokens,
	})
	// Single stateless failover retry onto a healthy alternate pool on backend
	// failures (Transport/Timeout/Server 5xx) when the caller did not pin a model.
	// Exclude BOTH assignedPool and the actual pool that executed (if fallback shifted).
	if err != nil && ctx.Err() == nil && strings.TrimSpace(task.Model) == "" && llm.IsBackendFailure(err) {
		exclude := []string{assignedPool}
		if res.WorkerPool != "" && res.WorkerPool != assignedPool {
			exclude = append(exclude, res.WorkerPool)
		}
		if altPool := o.pickFailoverPool(ctx, exclude, tier, task.MaxTokens); altPool != "" {
			res, err = o.AskLocal(ctx, LocalSubtaskRequest{
				Prompt:      task.Prompt,
				Tier:        tier,
				WorkerPool:  altPool,
				FilePaths:   task.FilePaths,
				Temperature: task.Temperature,
				MaxTokens:   task.MaxTokens,
			})
		}
	}
	if err != nil {
		return BatchLocalItem{ID: id, Tier: tier, Error: scrubSecretText(err.Error())}
	}
	return BatchLocalItem{
		ID:                  id,
		Tier:                tier,
		WorkerPool:          res.WorkerPool,
		Model:               res.Model,
		Content:             res.Content,
		Truncated:           res.Truncated,
		CacheHit:            res.CacheHit,
		FilesLoaded:         res.FilesLoaded,
		EstCloudTokensSaved: res.EstCloudTokensSaved,
		TTFTMs:              res.TTFTMs,
		LatencyMs:           res.LatencyMs,
	}
}

func dispatchBatchPool(tasks []BatchLocalTask, queue []int, poolID string, conc int, runOne func(int, string)) {
	if conc == 1 || len(queue) == 1 {
		for _, idx := range queue {
			runOne(idx, poolID)
		}
		return
	}
	var groups [][]int
	groupByPrefix := make(map[string]int)
	for _, idx := range queue {
		cp := muxalgo.CanonicalFilePaths(tasks[idx].FilePaths)
		if len(cp) == 0 {
			groups = append(groups, []int{idx})
			continue
		}
		key := cp[0]
		if gIdx, ok := groupByPrefix[key]; ok {
			groups[gIdx] = append(groups[gIdx], idx)
		} else {
			groupByPrefix[key] = len(groups)
			groups = append(groups, []int{idx})
		}
	}
	ch := make(chan []int, len(groups))
	for _, grp := range groups {
		ch <- grp
	}
	close(ch)
	workers := min(conc, len(groups))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for grp := range ch {
				for _, idx := range grp {
					runOne(idx, poolID)
				}
			}
		}()
	}
	wg.Wait()
}

// RequestHITL explicitly pauses orchestration and queues a Human-in-the-Loop takeover.
func (o *Orchestrator) RequestHITL(ctx context.Context, threadID, reason string) (store.Handoff, error) {
	reason = scrubSecretText(reason)
	h, err := o.store.CreateHandoff(ctx, threadID, store.LaneCloud, store.LaneLocal, reason)
	if err != nil {
		return h, err
	}
	_, _ = o.store.AddMessage(ctx, store.Message{
		ThreadID:   threadID,
		Role:       "system",
		Lane:       "system",
		Content:    fmt.Sprintf("[HITL Handoff Queued -> Local]\nReason: %s", reason),
		HITLReason: reason,
	})
	return h, nil
}

// TakeOverLocal flips the thread to the local GPU lane and marks pending handoffs taken over.
func (o *Orchestrator) TakeOverLocal(ctx context.Context, threadID string) error {
	if err := o.store.SetThreadLane(ctx, threadID, store.LaneLocal); err != nil {
		return err
	}
	return o.store.ResolveHandoffs(ctx, threadID, store.HandoffTakenOver)
}
