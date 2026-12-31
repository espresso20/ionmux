package orchestrator

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/discovery"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/store"
)

const (
	defaultMacReasonModel   = "mlx-community/DeepSeek-R1-Distill-Qwen-7B-4bit"
	defaultLocalFastBaseURL = "http://127.0.0.1:8081/v1"
	circuitFailureThreshold = 3
)

var (
	fast3BRe          = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])3b(?:[^a-z0-9]|$)`)
	circuitBackoffs   = [...]time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second}
	macReasonCacheMu  sync.Mutex
	macReasonCacheVal bool
	macReasonCacheAt  time.Time
)

type probeFlight struct {
	done chan struct{}
	ok   bool
}

type cbState int

const (
	cbClosed cbState = iota
	cbOpen
	cbHalfOpen
)

// poolCircuit is a per-pool 3-state circuit breaker (Closed -> Open after 3
// consecutive transport/timeout/5xx backend failures -> HalfOpen after
// 5s->15s->30s backoff with a single atomic probe guard). Client 4xx errors
// and context cancellations never trip it.
type poolCircuit struct {
	state            cbState
	consecutiveFails int
	backoffStep      int
	openUntil        time.Time
	halfOpenInFlight bool
	baseURL          string
}

func (c *poolCircuit) stateName(now time.Time) string {
	switch c.state {
	case cbOpen:
		if now.Before(c.openUntil) {
			return "open"
		}
		return "half_open"
	case cbHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

func (c *poolCircuit) isBlocked(now time.Time) bool {
	switch c.state {
	case cbOpen:
		return now.Before(c.openUntil)
	case cbHalfOpen:
		return c.halfOpenInFlight
	default:
		return false
	}
}

func (c *poolCircuit) allow(now time.Time) (allowed bool, isProbe bool) {
	switch c.state {
	case cbClosed:
		return true, false
	case cbOpen:
		if now.Before(c.openUntil) {
			return false, false
		}
		c.state = cbHalfOpen
		c.halfOpenInFlight = true
		return true, true
	case cbHalfOpen:
		if c.halfOpenInFlight {
			return false, false
		}
		c.halfOpenInFlight = true
		return true, true
	default:
		return true, false
	}
}

func (c *poolCircuit) recordSuccess() {
	c.state = cbClosed
	c.consecutiveFails = 0
	c.backoffStep = 0
	c.openUntil = time.Time{}
	c.halfOpenInFlight = false
}

func (c *poolCircuit) recordFailure(now time.Time, isProbe bool, err error) {
	if !llm.IsBackendFailure(err) {
		if isProbe && c.state == cbHalfOpen {
			c.halfOpenInFlight = false
		}
		return
	}
	switch c.state {
	case cbOpen:
		// Ignore late-arriving failures from requests admitted before the circuit
		// opened so a single burst cannot escalate backoff 5s -> 15s -> 30s at once.
		return
	case cbHalfOpen:
		// Only the designated half-open probe may re-open the circuit; stale
		// pre-open failures must never abort an in-flight recovery probe.
		if !isProbe {
			return
		}
		step := min(c.backoffStep, len(circuitBackoffs)-1)
		c.state = cbOpen
		c.openUntil = now.Add(circuitBackoffs[step])
		if c.backoffStep < len(circuitBackoffs)-1 {
			c.backoffStep++
		}
		c.halfOpenInFlight = false
		return
	default: // cbClosed
		c.consecutiveFails++
		if c.consecutiveFails >= circuitFailureThreshold {
			step := min(c.backoffStep, len(circuitBackoffs)-1)
			c.state = cbOpen
			c.openUntil = now.Add(circuitBackoffs[step])
			if c.backoffStep < len(circuitBackoffs)-1 {
				c.backoffStep++
			}
		}
	}
}

func (c *poolCircuit) releaseProbe() {
	if c.state == cbHalfOpen {
		c.halfOpenInFlight = false
	}
}

func (o *Orchestrator) circuitForPoolLocked(poolID string) *poolCircuit {
	if o.circuits == nil {
		o.circuits = make(map[string]*poolCircuit)
	}
	c, ok := o.circuits[poolID]
	if !ok {
		c = &poolCircuit{}
		o.circuits[poolID] = c
	}
	return c
}

func (o *Orchestrator) isPoolCircuitBlocked(poolID string) bool {
	o.mu.RLock()
	c := o.circuits[poolID]
	if c == nil {
		o.mu.RUnlock()
		return false
	}
	blocked := c.isBlocked(time.Now())
	o.mu.RUnlock()
	return blocked
}

func (o *Orchestrator) poolCircuitState(poolID string) string {
	o.mu.RLock()
	c := o.circuits[poolID]
	if c == nil {
		o.mu.RUnlock()
		return "closed"
	}
	name := c.stateName(time.Now())
	o.mu.RUnlock()
	return name
}

func (o *Orchestrator) allowPoolCircuit(poolID string) (bool, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.circuitForPoolLocked(poolID).allow(time.Now())
}

func (o *Orchestrator) recordPoolOutcome(poolID string, isProbe bool, err error) {
	o.mu.Lock()
	c := o.circuitForPoolLocked(poolID)
	if err == nil {
		if isProbe || c.state != cbHalfOpen {
			c.recordSuccess()
		}
		o.mu.Unlock()
		return
	}
	if llm.IsBackendFailure(err) {
		c.recordFailure(time.Now(), isProbe, err)
		// Invalidate cached liveness so routing immediately sees the unhealthy pool.
		switch poolID {
		case "code-7b-spec":
			o.primaryChecked = time.Time{}
		case "fast-3b-batch":
			o.fastChecked = time.Time{}
		default:
			for _, ew := range o.extraWorkers {
				if ew.id == poolID {
					ew.checked = time.Time{}
					break
				}
			}
		}
	} else if isProbe {
		c.releaseProbe()
	}
	o.mu.Unlock()
}

func (o *Orchestrator) resetCircuitOnURLChangeLocked(poolID, baseURL string) {
	c := o.circuitForPoolLocked(poolID)
	if c.baseURL != "" && c.baseURL != baseURL {
		c.recordSuccess()
	}
	c.baseURL = baseURL
}

func sameURLOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Hostname() == "" || ub.Hostname() == "" {
		return false
	}
	effPort := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Hostname(), ub.Hostname()) &&
		effPort(ua) == effPort(ub)
}

type workerPool struct {
	id           string
	baseURL      string
	allowedTiers []string
	speedHint    float64
	provider     llm.Provider
	gov          *muxalgo.SwarmGovernor
	alive        bool
	checked      time.Time
	flight       *probeFlight
}

// workerPoolSnapshot is an immutable value copy returned by probeExtraWorkers
// so concurrent callers never race on mutable *workerPool fields.
type workerPoolSnapshot struct {
	id           string
	baseURL      string
	allowedTiers []string
	speedHint    float64
	provider     llm.Provider
	gov          *muxalgo.SwarmGovernor
	alive        bool
}

func (o *Orchestrator) setProviders(cfg config.Config) {
	cfg.OrchestratorProvider = config.NormalizeProvider(cfg.OrchestratorProvider)

	var localProv llm.Provider
	localURL := strings.TrimRight(strings.TrimSpace(cfg.LocalBaseURL), "/")
	if localURL != "" {
		if err := config.ValidateHTTPBaseURL(localURL); err != nil {
			log.Printf("ionmux: ignoring invalid local_base_url: %v", err)
			localURL = ""
		} else {
			localProv = llm.NewLocalProvider(localURL, cfg.LocalAPIKey, cfg.LocalModel)
		}
	}

	var localFastProv llm.Provider
	var fastGov *muxalgo.SwarmGovernor
	fastURL := strings.TrimRight(strings.TrimSpace(cfg.LocalFastBaseURL), "/")
	if fastURL != "" && fastURL != localURL {
		if err := config.ValidateHTTPBaseURL(fastURL); err != nil {
			log.Printf("ionmux: ignoring invalid local_fast_base_url: %v", err)
			fastURL = ""
		} else if !(isRemoteEndpoint(localURL) && fastURL == defaultLocalFastBaseURL) {
			// Skip probing the default localhost:8081 fast worker when primary LocalBaseURL is remote.
			fastKey := ""
			// Never forward primary cfg.LocalAPIKey to a distinct host/origin.
			if sameURLOrigin(fastURL, localURL) || cfg.LocalAPIKey == "local" {
				fastKey = cfg.LocalAPIKey
			}
			fastModel := cfg.LocalFastModel
			if strings.TrimSpace(fastModel) == "" {
				fastModel = "mlx-community/Qwen2.5-Coder-3B-Instruct-4bit"
			}
			localFastProv = llm.NewLocalProvider(fastURL, fastKey, fastModel)

			o.mu.RLock()
			prevFastGov := o.fastGov
			o.mu.RUnlock()
			fpol := buildSwarmPolicyForEndpoint(cfg, fastURL, fastModel)
			if prevFastGov != nil {
				prevFastGov.UpdatePolicy(fpol)
				if fpol.RemoteEndpoint {
					prevFastGov.SetMemSampler(nil)
				} else {
					prevFastGov.SetMemSampler(sampleLiveMemPct)
				}
				fastGov = prevFastGov
			} else {
				fastGov = newGovernorWithSampler(fpol)
			}
		} else {
			fastURL = ""
		}
	} else {
		fastURL = ""
	}

	var orchProv llm.Provider
	switch cfg.OrchestratorProvider {
	case "anthropic":
		orchProv = llm.NewAnthropicProvider(cfg.AnthropicAPIKey, cfg.AnthropicModel)
	case "openai":
		oaiURL := strings.TrimSpace(cfg.OpenAIBaseURL)
		if oaiURL != "" {
			if err := config.ValidateHTTPBaseURL(oaiURL); err != nil {
				log.Printf("ionmux: ignoring invalid openai_base_url: %v", err)
				oaiURL = ""
			}
		}
		orchProv = llm.NewOpenAIProvider(oaiURL, cfg.OpenAIAPIKey, cfg.OpenAIModel)
	case "local":
		orchModel := cfg.LocalOrchestratorModel
		if strings.TrimSpace(orchModel) == "" {
			orchModel = cfg.LocalModel
		}
		if localURL != "" {
			orchProv = llm.NewLocalProvider(localURL, cfg.LocalAPIKey, orchModel)
		}
	case "cli-agy", "cli-claude", "cli-codex", "cli-gemini":
		orchProv = llm.NewCLIProvider(cfg.OrchestratorProvider, cfg.CLIModel)
	default:
		orchProv = llm.NewGeminiProvider(cfg.GeminiAPIKey, cfg.GeminiModel)
	}

	prevGovs := make(map[string]*muxalgo.SwarmGovernor)
	o.mu.RLock()
	for _, ew := range o.extraWorkers {
		if ew != nil && ew.gov != nil {
			prevGovs[ew.id] = ew.gov
		}
	}
	o.mu.RUnlock()

	var extras []*workerPool
	for i, wc := range cfg.LocalWorkers {
		wURL := strings.TrimRight(strings.TrimSpace(wc.BaseURL), "/")
		if wURL == "" {
			continue
		}
		if err := config.ValidateHTTPBaseURL(wURL); err != nil {
			log.Printf("ionmux: ignoring invalid local_workers[%d].base_url: %v", i, err)
			continue
		}
		id := strings.TrimSpace(wc.ID)
		if id == "" {
			id = fmt.Sprintf("worker-%d", i+1)
		}
		model := wc.Model
		if model == "" {
			model = cfg.LocalModel
		}
		spd := wc.SpeedTokS
		if spd <= 0 {
			spd = 50.0
		}
		pol := buildSwarmPolicyForEndpoint(cfg, wURL, model)
		gov := prevGovs[id]
		if gov != nil {
			gov.UpdatePolicy(pol)
			if pol.RemoteEndpoint {
				gov.SetMemSampler(nil)
			} else {
				gov.SetMemSampler(sampleLiveMemPct)
			}
		} else {
			gov = newGovernorWithSampler(pol)
		}
		// Never forward primary cfg.LocalAPIKey to a distinct extra worker endpoint.
		extras = append(extras, &workerPool{
			id:           id,
			baseURL:      wURL,
			allowedTiers: append([]string(nil), wc.AllowedTiers...),
			speedHint:    spd,
			provider:     llm.NewLocalProvider(wURL, wc.APIKey, model),
			gov:          gov,
		})
	}

	o.mu.Lock()
	o.cfg = cfg.Clone()
	o.cloud = orchProv
	o.local = localProv
	o.localFast = localFastProv
	o.fastBaseURL = fastURL
	o.fastGov = fastGov
	o.primaryChecked = time.Time{}
	o.primaryFlight = nil
	o.fastChecked = time.Time{}
	o.fastFlight = nil
	o.extraWorkers = extras
	o.resetCircuitOnURLChangeLocked("code-7b-spec", localURL)
	o.resetCircuitOnURLChangeLocked("fast-3b-batch", fastURL)
	for _, ew := range extras {
		o.resetCircuitOnURLChangeLocked(ew.id, ew.baseURL)
	}
	o.mu.Unlock()
}

// AddExtraWorker registers an additional local/LAN GPU worker pool at runtime
// (used for multi-GPU setups and tests).
func (o *Orchestrator) AddExtraWorker(id string, p llm.Provider, allowedTiers []string, speedTokS float64) {
	if p == nil || strings.TrimSpace(id) == "" {
		return
	}
	if speedTokS <= 0 {
		speedTokS = 50.0
	}
	cfg := o.Config()
	pol := buildSwarmPolicyForEndpoint(cfg, "http://remote-worker.local/v1", p.Model())
	o.mu.Lock()
	o.extraWorkers = append(o.extraWorkers, &workerPool{
		id:           strings.TrimSpace(id),
		baseURL:      "http://remote-worker.local/v1",
		allowedTiers: append([]string(nil), allowedTiers...),
		speedHint:    speedTokS,
		provider:     p,
		gov:          newGovernorWithSampler(pol),
	})
	o.mu.Unlock()
}

// SetLocalFastProvider injects a dedicated fast-tier local worker (used by tests or custom wiring).
func (o *Orchestrator) SetLocalFastProvider(p llm.Provider) {
	cfg := o.Config()
	var fgov *muxalgo.SwarmGovernor
	if p != nil {
		fgov = newGovernorWithSampler(buildSwarmPolicyForEndpoint(cfg, defaultLocalFastBaseURL, p.Model()))
	}
	o.mu.Lock()
	o.localFast = p
	o.fastBaseURL = defaultLocalFastBaseURL
	o.fastGov = fgov
	o.fastChecked = time.Time{}
	o.fastFlight = nil
	o.mu.Unlock()
}

func (o *Orchestrator) newDetachedProbeCtx() (context.Context, context.CancelFunc) {
	base := o.bgCtx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, 1200*time.Millisecond)
}

func (o *Orchestrator) providers() (llm.Provider, llm.Provider, string) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.cloud, o.local, o.cfg.OrchestratorProvider
}

func (o *Orchestrator) probeExtraWorkers(ctx context.Context) []workerPoolSnapshot {
	return o.probeExtraWorkersTTL(ctx, 5*time.Second)
}

func (o *Orchestrator) probeExtraWorkersTTL(ctx context.Context, ttl time.Duration) []workerPoolSnapshot {
	o.mu.RLock()
	list := append([]*workerPool(nil), o.extraWorkers...)
	o.mu.RUnlock()

	snaps := make([]workerPoolSnapshot, len(list))
	var wg sync.WaitGroup
	for i, w := range list {
		o.mu.Lock()
		fresh := ttl > 0 && time.Since(w.checked) < ttl
		alive := w.alive
		var waitFlight *probeFlight
		var runFlight *probeFlight
		if !fresh && ctx.Err() == nil && w.provider != nil {
			if w.flight != nil {
				waitFlight = w.flight
			} else {
				runFlight = &probeFlight{done: make(chan struct{})}
				w.flight = runFlight
			}
		}
		o.mu.Unlock()

		snaps[i] = workerPoolSnapshot{
			id:           w.id,
			baseURL:      w.baseURL,
			allowedTiers: append([]string(nil), w.allowedTiers...),
			speedHint:    w.speedHint,
			provider:     w.provider,
			gov:          w.gov,
			alive:        alive,
		}
		if waitFlight != nil {
			wg.Add(1)
			go func(idx int, fl *probeFlight) {
				defer wg.Done()
				select {
				case <-fl.done:
					snaps[idx].alive = fl.ok
				case <-ctx.Done():
				}
			}(i, waitFlight)
		} else if runFlight != nil {
			wg.Add(1)
			go func(idx int, wp *workerPool, fl *probeFlight) {
				defer wg.Done()
				var ok bool
				defer func() {
					fl.ok = ok
					o.mu.Lock()
					wp.alive = ok
					wp.checked = time.Now()
					if wp.flight == fl {
						wp.flight = nil
					}
					o.mu.Unlock()
					close(fl.done)
				}()
				pctx, pcancel := o.newDetachedProbeCtx()
				defer pcancel()
				ok = wp.provider.Available(pctx)
				snaps[idx].alive = ok
			}(i, w, runFlight)
		}
	}
	wg.Wait()
	return snaps
}

func workerAllowsTier(allowed []string, tier string) bool {
	if len(allowed) == 0 || tier == "" {
		return true
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), tier) {
			return true
		}
	}
	return false
}

func hasCachedMacReasonModel() bool {
	macReasonCacheMu.Lock()
	defer macReasonCacheMu.Unlock()
	if time.Since(macReasonCacheAt) < 30*time.Second {
		return macReasonCacheVal
	}
	macReasonCacheVal = discovery.HasHFCachedModel(defaultMacReasonModel)
	macReasonCacheAt = time.Now()
	return macReasonCacheVal
}

func (o *Orchestrator) shouldUseMacReasonOverride(tier, modelOverride string) bool {
	if modelOverride != "" || runtime.GOOS != "darwin" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(tier), "reason") {
		return false
	}
	o.mu.RLock()
	baseURL := o.cfg.LocalBaseURL
	o.mu.RUnlock()
	if isRemoteEndpoint(baseURL) {
		return false
	}
	return hasCachedMacReasonModel()
}

func (o *Orchestrator) pickLocalProviderByID(ctx context.Context, poolID, tier, modelOverride string, expectedOutTokens int) (llm.Provider, string, string) {
	pid := strings.TrimSpace(poolID)
	if pid == "" {
		return o.pickLocalProvider(ctx, tier, modelOverride, expectedOutTokens)
	}
	o.mu.RLock()
	primary := o.local
	fast := o.localFast
	hasExtras := len(o.extraWorkers) > 0
	o.mu.RUnlock()

	if pid == "code-7b-spec" && primary != nil {
		if !o.isPoolCircuitBlocked("code-7b-spec") && (!hasExtras || o.primaryWorkerAlive(ctx)) {
			mo := strings.TrimSpace(modelOverride)
			if o.shouldUseMacReasonOverride(tier, mo) {
				mo = defaultMacReasonModel
			}
			return primary, mo, "code-7b-spec"
		}
	}
	if pid == "fast-3b-batch" && fast != nil && !o.isPoolCircuitBlocked("fast-3b-batch") {
		if alive, _ := o.fastWorkerStatus(ctx); alive {
			mo := strings.TrimSpace(modelOverride)
			if strings.EqualFold(mo, fast.Model()) {
				mo = ""
			}
			return fast, mo, "fast-3b-batch"
		}
	}
	for _, ew := range o.probeExtraWorkers(ctx) {
		if ew.id == pid && ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) {
			mo := strings.TrimSpace(modelOverride)
			if strings.EqualFold(mo, ew.provider.Model()) {
				mo = ""
			}
			return ew.provider, mo, ew.id
		}
	}
	return o.pickLocalProvider(ctx, tier, modelOverride, expectedOutTokens)
}

func (o *Orchestrator) primaryWorkerAlive(ctx context.Context) bool {
	return o.primaryWorkerAliveTTL(ctx, 5*time.Second)
}

func (o *Orchestrator) primaryWorkerAliveTTL(ctx context.Context, ttl time.Duration) bool {
	o.mu.Lock()
	primary := o.local
	if primary == nil {
		o.mu.Unlock()
		return false
	}
	if (ttl > 0 && time.Since(o.primaryChecked) < ttl) || ctx.Err() != nil {
		alive := o.primaryAlive
		o.mu.Unlock()
		return alive
	}
	if o.primaryFlight != nil {
		fl := o.primaryFlight
		o.mu.Unlock()
		select {
		case <-fl.done:
			return fl.ok
		case <-ctx.Done():
			o.mu.RLock()
			alive := o.primaryAlive
			o.mu.RUnlock()
			return alive
		}
	}
	fl := &probeFlight{done: make(chan struct{})}
	o.primaryFlight = fl
	o.mu.Unlock()

	var ok bool
	func() {
		defer func() {
			fl.ok = ok
			o.mu.Lock()
			if o.local == primary {
				o.primaryAlive = ok
				o.primaryChecked = time.Now()
			}
			if o.primaryFlight == fl {
				o.primaryFlight = nil
			}
			o.mu.Unlock()
			close(fl.done)
		}()
		pctx, pcancel := o.newDetachedProbeCtx()
		defer pcancel()
		ok = primary.Available(pctx)
	}()
	return ok
}

func (o *Orchestrator) fastWorkerStatus(ctx context.Context) (bool, string) {
	return o.fastWorkerStatusTTL(ctx, 5*time.Second)
}

func (o *Orchestrator) fastWorkerStatusTTL(ctx context.Context, ttl time.Duration) (bool, string) {
	o.mu.Lock()
	fp := o.localFast
	if fp == nil {
		o.mu.Unlock()
		return false, ""
	}
	if (ttl > 0 && time.Since(o.fastChecked) < ttl) || ctx.Err() != nil {
		alive := o.fastAlive
		o.mu.Unlock()
		return alive, fp.Model()
	}
	if o.fastFlight != nil {
		fl := o.fastFlight
		o.mu.Unlock()
		select {
		case <-fl.done:
			return fl.ok, fp.Model()
		case <-ctx.Done():
			o.mu.RLock()
			alive := o.fastAlive
			o.mu.RUnlock()
			return alive, fp.Model()
		}
	}
	fl := &probeFlight{done: make(chan struct{})}
	o.fastFlight = fl
	o.mu.Unlock()

	var ok bool
	func() {
		defer func() {
			fl.ok = ok
			o.mu.Lock()
			if o.localFast == fp {
				o.fastAlive = ok
				o.fastChecked = time.Now()
			}
			if o.fastFlight == fl {
				o.fastFlight = nil
			}
			o.mu.Unlock()
			close(fl.done)
		}()
		pctx, pcancel := o.newDetachedProbeCtx()
		defer pcancel()
		ok = fp.Available(pctx)
	}()
	return ok, fp.Model()
}

// pickLocalProvider routes across primary, fast, and extra local_workers pools
// using explicit model match, tier matching, circuit breaker health, and AdaptiveRouter.PickBest.
func (o *Orchestrator) pickLocalProvider(ctx context.Context, tier, modelOverride string, expectedOutTokens int) (llm.Provider, string, string) {
	o.mu.RLock()
	primary := o.local
	fast := o.localFast
	o.mu.RUnlock()

	t := strings.ToLower(strings.TrimSpace(tier))
	mo := strings.TrimSpace(modelOverride)

	// 1. Check extra LAN/local worker pools for explicit model match first.
	extras := o.probeExtraWorkers(ctx)
	if mo != "" {
		for _, ew := range extras {
			if ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) && strings.EqualFold(ew.provider.Model(), mo) {
				return ew.provider, "", ew.id
			}
		}
	}

	// 2. Dedicated fast worker pool when tier=fast (no explicit model override) or fast 3B model requested.
	if fast != nil && !o.isPoolCircuitBlocked("fast-3b-batch") {
		fastModel := fast.Model()
		wantsFast := (t == "fast" && mo == "") || (mo != "" && (strings.EqualFold(mo, fastModel) || fast3BRe.MatchString(mo)))
		if wantsFast {
			if alive, _ := o.fastWorkerStatus(ctx); alive {
				effectiveOverride := mo
				if strings.EqualFold(mo, fastModel) {
					effectiveOverride = ""
				}
				return fast, effectiveOverride, "fast-3b-batch"
			}
		}
	}

	// 3 & 4. Check primary liveness + circuit breaker when extra worker pools exist
	// to fail over to or load-balance across; single-GPU setups pay zero probe overhead.
	if len(extras) > 0 {
		primaryHealthy := primary != nil && !o.isPoolCircuitBlocked("code-7b-spec") && o.primaryWorkerAlive(ctx)
		if !primaryHealthy {
			var liveExtras []string
			extraByID := make(map[string]llm.Provider, len(extras))
			for _, ew := range extras {
				if ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) && workerAllowsTier(ew.allowedTiers, t) {
					liveExtras = append(liveExtras, ew.id)
					extraByID[ew.id] = ew.provider
				}
			}
			if len(liveExtras) == 1 {
				return extraByID[liveExtras[0]], mo, liveExtras[0]
			}
			if len(liveExtras) > 1 {
				router, _ := o.ensureAlgo()
				best := router.PickBest(liveExtras, expectedOutTokens)
				if p := extraByID[best]; p != nil {
					return p, mo, best
				}
			}
		}

		// When no tier/model is pinned and multiple capable pools are alive, pick lowest predicted latency.
		if t == "" && mo == "" && primaryHealthy {
			candidates := []string{"code-7b-spec"}
			provByID := map[string]llm.Provider{"code-7b-spec": primary}
			for _, ew := range extras {
				if ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) && workerAllowsTier(ew.allowedTiers, t) {
					candidates = append(candidates, ew.id)
					provByID[ew.id] = ew.provider
				}
			}
			if len(candidates) > 1 {
				router, _ := o.ensureAlgo()
				best := router.PickBest(candidates, expectedOutTokens)
				if p := provByID[best]; p != nil {
					return p, "", best
				}
			}
		}
	}

	if o.shouldUseMacReasonOverride(t, mo) {
		mo = defaultMacReasonModel
	}
	return primary, mo, "code-7b-spec"
}

// pickFailoverPool selects one healthy alternate pool matching tier after a
// backend failure on excluded pools (only used for stateless retries with no explicit model pin).
func (o *Orchestrator) pickFailoverPool(ctx context.Context, exclude []string, tier string, expectedOutTokens int) string {
	o.mu.RLock()
	primary := o.local
	fast := o.localFast
	o.mu.RUnlock()

	excluded := make(map[string]bool, len(exclude))
	for _, id := range exclude {
		if id != "" {
			excluded[id] = true
		}
	}
	t := strings.ToLower(strings.TrimSpace(tier))
	var candidates []string

	if !excluded["code-7b-spec"] && primary != nil && !o.isPoolCircuitBlocked("code-7b-spec") &&
		(t == "" || t == "code" || t == "reason" || t == "fast") && o.primaryWorkerAlive(ctx) {
		candidates = append(candidates, "code-7b-spec")
	}
	if !excluded["fast-3b-batch"] && fast != nil && t == "fast" && !o.isPoolCircuitBlocked("fast-3b-batch") {
		if alive, _ := o.fastWorkerStatus(ctx); alive {
			candidates = append(candidates, "fast-3b-batch")
		}
	}
	for _, ew := range o.probeExtraWorkers(ctx) {
		if !excluded[ew.id] && ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) && workerAllowsTier(ew.allowedTiers, t) {
			candidates = append(candidates, ew.id)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	router, _ := o.ensureAlgo()
	return router.PickBest(candidates, expectedOutTokens)
}

// pickLocalProviderWithKV chooses among live tier-compatible local/LAN GPU
// pools using AdaptiveRouter predicted latency discounted by each candidate
// pool's own model-tagged ShadowKVCache prefill savings.
func (o *Orchestrator) pickLocalProviderWithKV(ctx context.Context, tier string, expectedOutTokens int, sysPrompt, userPrompt string) (llm.Provider, string, string) {
	o.mu.RLock()
	primary := o.local
	fast := o.localFast
	o.mu.RUnlock()

	t := strings.ToLower(strings.TrimSpace(tier))
	extras := o.probeExtraWorkers(ctx)
	if len(extras) == 0 {
		return o.pickLocalProvider(ctx, tier, "", expectedOutTokens)
	}

	candidates := make([]string, 0, len(extras)+2)
	provByID := make(map[string]llm.Provider, len(extras)+2)
	modelByID := make(map[string]string, len(extras)+2)
	if fast != nil && t == "fast" && !o.isPoolCircuitBlocked("fast-3b-batch") {
		if alive, _ := o.fastWorkerStatus(ctx); alive {
			candidates = append(candidates, "fast-3b-batch")
			provByID["fast-3b-batch"] = fast
			modelByID["fast-3b-batch"] = fast.Model()
		}
	}
	if primary != nil && !o.isPoolCircuitBlocked("code-7b-spec") && o.primaryWorkerAlive(ctx) && (t == "" || t == "code" || t == "reason") {
		candidates = append(candidates, "code-7b-spec")
		provByID["code-7b-spec"] = primary
		m := primary.Model()
		if o.shouldUseMacReasonOverride(t, "") {
			m = defaultMacReasonModel
		}
		modelByID["code-7b-spec"] = m
	}
	for _, ew := range extras {
		if ew.alive && ew.provider != nil && !o.isPoolCircuitBlocked(ew.id) && workerAllowsTier(ew.allowedTiers, t) {
			candidates = append(candidates, ew.id)
			provByID[ew.id] = ew.provider
			modelByID[ew.id] = ew.provider.Model()
		}
	}
	if len(candidates) <= 1 {
		return o.pickLocalProvider(ctx, tier, "", expectedOutTokens)
	}
	router, _ := o.ensureAlgo()
	best := candidates[0]
	bestScore := 1e18
	for _, id := range candidates {
		baseMs := router.PredictMs(id, expectedOutTokens)
		savedMs := 0.0
		if o.kvCache != nil && userPrompt != "" {
			segs := muxalgo.BuildTurnPrefixSegments(modelByID[id], sysPrompt, nil, userPrompt)
			savedMs = o.kvCache.SavedPrefillMs(id, segs, 400.0)
			if savedMs > 4000.0 {
				savedMs = 4000.0
			}
		}
		if eff := baseMs - savedMs; eff < bestScore {
			bestScore = eff
			best = id
		}
	}
	if p := provByID[best]; p != nil {
		mo := ""
		if best == "code-7b-spec" && o.shouldUseMacReasonOverride(t, "") {
			mo = defaultMacReasonModel
		}
		return p, mo, best
	}
	return o.pickLocalProvider(ctx, tier, "", expectedOutTokens)
}

// AvailableModels returns all local models discovered on the connected engine or
// local HF cache plus the configured cloud model if available.
func (o *Orchestrator) AvailableModels(ctx context.Context) []ModelInfo {
	seen := map[string]bool{}
	out := []ModelInfo{}

	add := func(id, lane string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		label := id
		if idx := strings.LastIndex(id, "/"); idx >= 0 && idx+1 < len(id) {
			label = id[idx+1:]
		}
		out = append(out, ModelInfo{ID: id, Label: label, Lane: lane})
	}

	cloudProv, localProv, _ := o.providers()
	type modelLister interface {
		ListModels(context.Context) ([]string, error)
	}
	if ml, ok := localProv.(modelLister); ok {
		if ids, err := ml.ListModels(ctx); err == nil {
			for _, id := range ids {
				add(id, store.LaneLocal)
			}
		}
	}
	for _, repo := range discovery.ScanHFCache() {
		add(repo, store.LaneLocal)
	}
	if localProv != nil {
		add(localProv.Model(), store.LaneLocal)
	}
	for _, ew := range o.probeExtraWorkers(ctx) {
		if ew.alive && ew.provider != nil {
			add(ew.provider.Model(), store.LaneLocal)
		}
	}
	if cloudProv != nil && cloudProv.Available(ctx) {
		add(cloudProv.Model(), store.LaneCloud)
	}

	modelFitScore := func(m ModelInfo) int {
		if m.Lane != store.LaneLocal {
			return 100
		}
		l := strings.ToLower(m.ID)
		switch {
		case strings.Contains(l, "qwen") && strings.Contains(l, "7b"):
			return 0
		case strings.Contains(l, "3b") || strings.Contains(l, "4b"):
			return 1
		case strings.Contains(l, "7b") || strings.Contains(l, "8b"):
			return 2
		case strings.Contains(l, "14b"):
			return 10
		default:
			return 5
		}
	}
	slices.SortStableFunc(out, func(a, b ModelInfo) int {
		return cmp.Compare(modelFitScore(a), modelFitScore(b))
	})
	return out
}
