package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/sysmon"
)

func (s *Server) handleSwarmTelemetry(w http.ResponseWriter, r *http.Request) {
	st := s.orch.StatusCached(r.Context(), 5*time.Second)
	m := sysmon.CollectCached(2 * time.Second)
	cfg := s.orch.Config()
	recs := orchestrator.ReadRecentEventRecords(40)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  st,
		"metrics": m,
		"config": map[string]any{
			"swarm_guard_enabled":   cfg.SwarmGuardEnabled,
			"swarm_max_concurrent":  cfg.SwarmMaxConcurrent,
			"swarm_max_queue":       cfg.SwarmMaxQueue,
			"swarm_ram_ceiling_pct": cfg.SwarmRAMCeilingPct,
		},
		"event_records": recs,
	})
}

type swarmPolicyPatch struct {
	SwarmGuardEnabled  *bool `json:"swarm_guard_enabled"`
	SwarmMaxConcurrent *int  `json:"swarm_max_concurrent"`
	SwarmRAMCeilingPct *int  `json:"swarm_ram_ceiling_pct"`
}

// handleSwarmPolicy updates ONLY the three live SwarmGovernor policy knobs
// (guard switch, manual slot cap, and RAM pressure brake %) without tearing
// down providers or exposing any credentials, API keys, or endpoints.
func (s *Server) handleSwarmPolicy(w http.ResponseWriter, r *http.Request) {
	var patch swarmPolicyPatch
	if err := decodeJSON(r, &patch); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if patch.SwarmGuardEnabled == nil && patch.SwarmMaxConcurrent == nil && patch.SwarmRAMCeilingPct == nil {
		http.Error(w, "at least one swarm policy field must be provided", http.StatusBadRequest)
		return
	}
	if patch.SwarmMaxConcurrent != nil && (*patch.SwarmMaxConcurrent < 0 || *patch.SwarmMaxConcurrent > config.SwarmMaxConcurrentCap) {
		http.Error(w, fmt.Sprintf("swarm_max_concurrent must be between 0 and %d", config.SwarmMaxConcurrentCap), http.StatusBadRequest)
		return
	}
	if patch.SwarmRAMCeilingPct != nil && (*patch.SwarmRAMCeilingPct < config.SwarmMinRAMCeiling || *patch.SwarmRAMCeilingPct > config.SwarmMaxRAMCeiling) {
		http.Error(w, fmt.Sprintf("swarm_ram_ceiling_pct must be between %d and %d", config.SwarmMinRAMCeiling, config.SwarmMaxRAMCeiling), http.StatusBadRequest)
		return
	}
	cfg, err := s.orch.UpdateSwarmPolicy(patch.SwarmGuardEnabled, patch.SwarmMaxConcurrent, patch.SwarmRAMCeilingPct)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"swarm_guard_enabled":   cfg.SwarmGuardEnabled,
		"swarm_max_concurrent":  cfg.SwarmMaxConcurrent,
		"swarm_max_queue":       cfg.SwarmMaxQueue,
		"swarm_ram_ceiling_pct": cfg.SwarmRAMCeilingPct,
	})
}

func (s *Server) handleSwarmTest(w http.ResponseWriter, r *http.Request) {
	n := 4
	if raw := strings.TrimSpace(r.URL.Query().Get("n")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 2 || parsed > 12 {
			http.Error(w, "n must be an integer between 2 and 12", http.StatusBadRequest)
			return
		}
		n = parsed
	}
	if !s.orch.StatusCached(r.Context(), 2*time.Second).LocalAvailable {
		http.Error(w, "local GPU engine offline: start MLX/vLLM/Ollama first", http.StatusServiceUnavailable)
		return
	}
	startedCount, ok := s.orch.StartTestBurst("Swarm", n, nil)
	if !ok {
		http.Error(w, "a swarm test burst is already running", http.StatusTooManyRequests)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "tasks": startedCount})
}

func (s *Server) handleSwarmKill(w http.ResponseWriter, _ *http.Request) {
	n := s.orch.CancelAllLocal()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canceled_local": n})
}
