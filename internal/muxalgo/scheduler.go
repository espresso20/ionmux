package muxalgo

import (
	"math"
	"sort"
	"sync"
)

const (
	maxEWMATTFTMs = 30000.0 // cap error penalty so recovered workers are never permanently blacklisted
	minOutTokens  = 16
)

// WorkerStats tracks live EWMA latency and throughput telemetry for one local inference worker.
type WorkerStats struct {
	ID         string  `json:"id"`
	EWMATTFTMs float64 `json:"ewma_ttft_ms"`
	EWMATokSec float64 `json:"ewma_tok_sec"`
	InFlight   int     `json:"in_flight"`
	Samples    int64   `json:"samples"`
	Errors     int64   `json:"errors"`
}

// AdaptiveRouter tracks live EWMA TTFT, tok/s, and in-flight load per worker,
// using a linear in-flight queue penalty and a decaying UCB1 exploration bonus
// so faster or newly recovered workers are probed automatically.
type AdaptiveRouter struct {
	mu      sync.RWMutex
	alpha   float64 // EWMA smoothing factor (default 0.30)
	beta    float64 // UCB exploration bonus in ms (default 150ms)
	totalN  int64
	workers map[string]*WorkerStats
}

func NewAdaptiveRouter() *AdaptiveRouter {
	return &AdaptiveRouter{
		alpha:   0.30,
		beta:    150.0,
		workers: make(map[string]*WorkerStats),
	}
}

func (r *AdaptiveRouter) ensureLocked(id string) *WorkerStats {
	w, ok := r.workers[id]
	if !ok {
		w = &WorkerStats{
			ID:         id,
			EWMATTFTMs: 350.0,
			EWMATokSec: 45.0,
		}
		r.workers[id] = w
	}
	return w
}

// PredictMs estimates total wall-clock completion time (ms) for expectedOutTokens on worker id.
func (r *AdaptiveRouter) PredictMs(id string, expectedOutTokens int) float64 {
	r.mu.RLock()
	defer r.mu.RUnlock()

	ttft := 350.0
	tps := 45.0
	inFlight := 0
	var samples int64
	if w, ok := r.workers[id]; ok {
		ttft = w.EWMATTFTMs
		tps = math.Max(5.0, w.EWMATokSec)
		inFlight = w.InFlight
		samples = w.Samples
	}
	decodeMs := (float64(max(minOutTokens, expectedOutTokens)) / tps) * 1000.0
	// Linear in-flight queue penalty over total service time (prefill + decode).
	queueFactor := 1.0 + 0.65*float64(inFlight)
	// Decaying UCB exploration bonus encourages probing under-sampled/recovered workers.
	ucbBonus := r.beta * math.Sqrt(math.Log(float64(r.totalN+2))/float64(samples+1))
	score := (ttft+decodeMs)*queueFactor - ucbBonus
	if score < 1.0 {
		return 1.0
	}
	return score
}

// PickBest returns the candidate worker ID with the lowest predicted wall-clock latency.
func (r *AdaptiveRouter) PickBest(candidates []string, expectedOutTokens int) string {
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	bestID := candidates[0]
	bestScore := r.PredictMs(bestID, expectedOutTokens)
	for _, id := range candidates[1:] {
		if sc := r.PredictMs(id, expectedOutTokens); sc < bestScore {
			bestScore = sc
			bestID = id
		}
	}
	return bestID
}

// Begin marks a request as in-flight on worker id and returns an idempotent release closure.
func (r *AdaptiveRouter) Begin(id string) func(ttftMs, totalMs int64, outputChars int, hadErr bool) {
	r.mu.Lock()
	w := r.ensureLocked(id)
	w.InFlight++
	r.mu.Unlock()

	var once sync.Once
	return func(ttftMs, totalMs int64, outputChars int, hadErr bool) {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			w := r.ensureLocked(id)
			if w.InFlight > 0 {
				w.InFlight--
			}
			if hadErr {
				w.Errors++
				w.EWMATTFTMs = math.Min(maxEWMATTFTMs, w.EWMATTFTMs*1.5+500.0)
				return
			}
			r.totalN++
			w.Samples++
			if ttftMs > 0 {
				if w.Samples == 1 {
					w.EWMATTFTMs = float64(ttftMs)
				} else {
					w.EWMATTFTMs = r.alpha*float64(ttftMs) + (1-r.alpha)*w.EWMATTFTMs
				}
			}
			decodeMs := totalMs - ttftMs
			if decodeMs < 10 {
				decodeMs = totalMs
			}
			if decodeMs > 0 && outputChars > 0 {
				estToks := float64(outputChars) / 4.0
				tps := estToks / (float64(decodeMs) / 1000.0)
				if tps > 1.0 && tps < 2000.0 {
					if w.Samples == 1 {
						w.EWMATokSec = tps
					} else {
						w.EWMATokSec = r.alpha*tps + (1-r.alpha)*w.EWMATokSec
					}
				}
			}
		})
	}
}

// Snapshot returns a deterministically sorted copy of all tracked worker telemetry.
func (r *AdaptiveRouter) Snapshot() []WorkerStats {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]WorkerStats, 0, len(r.workers))
	for _, w := range r.workers {
		out = append(out, *w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
