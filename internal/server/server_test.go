package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
)

func TestMain(m *testing.M) {
	tmpRoot, err := os.MkdirTemp("", "ionmux-server-test-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("HOME", tmpRoot)
	_ = os.Setenv("USERPROFILE", tmpRoot)
	_ = os.Setenv("APPDATA", tmpRoot)
	_ = os.Setenv("IONMUX_KEYSTORE", "off")
	_ = os.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmpRoot, "config.json"))
	_ = os.Setenv("IONMUX_EVENT_LOG", filepath.Join(tmpRoot, "events.log"))
	_ = os.Setenv("IONMUX_MODEL_CACHE", filepath.Join(tmpRoot, "model_cache.json"))
	_ = os.Setenv("IONMUX_AGENT_MD", filepath.Join(tmpRoot, "AGENT.md"))
	code := m.Run()
	_ = os.RemoveAll(tmpRoot)
	os.Exit(code)
}

func newTestServer(t *testing.T) (*Server, *orchestrator.Orchestrator) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.Load()
	cfg.DBPath = ":memory:"
	orch := orchestrator.NewFromConfig(st, cfg)
	t.Cleanup(orch.Close)
	return New(orch), orch
}

func newLoopbackReq(method, target, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.RemoteAddr = "127.0.0.1:54321"
	return r
}

func TestSecurityMiddlewareLoopbackOriginSecFetchAndCSRF(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()

	// 0. Non-loopback RemoteAddr MUST be rejected even with spoofed loopback Host.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777/api/swarm/telemetry", nil)
	req.Host = "127.0.0.1:7777"
	req.RemoteAddr = "192.0.2.55:44321"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback RemoteAddr, got %d", rec.Code)
	}

	// 1. Non-loopback Host header (DNS rebinding) MUST be rejected.
	req = newLoopbackReq(http.MethodGet, "http://evil.com/api/swarm/telemetry", "")
	req.Host = "evil.com:7777"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host, got %d", rec.Code)
	}

	// 2. Cross-port Origin header MUST be rejected.
	req = newLoopbackReq(http.MethodPost, "http://127.0.0.1:7777/api/swarm/kill", "")
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-port Origin, got %d", rec.Code)
	}

	// 3. Cross-site Sec-Fetch-Site on API MUST be rejected, while top-level GET / navigation succeeds.
	req = newLoopbackReq(http.MethodGet, "http://127.0.0.1:7777/api/swarm/telemetry", "")
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site API fetch, got %d", rec.Code)
	}

	req = newLoopbackReq(http.MethodGet, "http://127.0.0.1:7777/", "")
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "SWARM MISSION CONTROL") {
		t.Fatalf("expected 200 Swarm Monitor HTML on top-level navigation, got %d", rec.Code)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("CSP must not contain unsafe-inline, got %q", csp)
	}

	// 4. CSRF simple-request without JSON Content-Type or X-Ionmux-Request MUST return 415.
	req = newLoopbackReq(http.MethodPost, "http://127.0.0.1:7777/api/swarm/kill", "x=1")
	req.Host = "127.0.0.1:7777"
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for CSRF simple request, got %d", rec.Code)
	}

	// 5. Deleted web chat / config / notes endpoints MUST NOT exist (404/405).
	for _, removed := range []string{"/api/config", "/api/threads", "/api/notes", "/api/agent-md"} {
		req = newLoopbackReq(http.MethodGet, "http://127.0.0.1:7777"+removed, "")
		req.Host = "127.0.0.1:7777"
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected removed endpoint %s to return 404, got %d", removed, rec.Code)
		}
	}
}

func TestSwarmTelemetryPolicyAndKillEndpoints(t *testing.T) {
	srv, orch := newTestServer(t)
	h := srv.Handler()

	// 1. Telemetry returns live status, metrics, and swarm policy without any secret fields.
	req := newLoopbackReq(http.MethodGet, "http://127.0.0.1:7777/api/swarm/telemetry", "")
	req.Host = "127.0.0.1:7777"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("telemetry failed: %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, secretField := range []string{"api_key", "gemini_api_key", "anthropic_api_key", "openai_api_key"} {
		if strings.Contains(raw, secretField) {
			t.Fatalf("telemetry response unexpectedly exposed field %q", secretField)
		}
	}

	// 2. Policy endpoint updates only safe swarm knobs, rejects out-of-range and unknown fields.
	for _, badBody := range []string{
		`{"swarm_max_concurrent":999}`,
		`{"unknown_field":true}`,
		`{}`,
	} {
		bad := newLoopbackReq(http.MethodPut, "http://127.0.0.1:7777/api/swarm/policy", badBody)
		bad.Host = "127.0.0.1:7777"
		bad.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for body %s, got %d", badBody, rec.Code)
		}
	}

	okReq := newLoopbackReq(http.MethodPut, "http://127.0.0.1:7777/api/swarm/policy",
		`{"swarm_guard_enabled":false,"swarm_max_concurrent":4,"swarm_ram_ceiling_pct":78}`)
	okReq.Host = "127.0.0.1:7777"
	okReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, okReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("policy update failed: %d %s", rec.Code, rec.Body.String())
	}
	cfg := orch.Config()
	if cfg.SwarmGuardEnabled || cfg.SwarmMaxConcurrent != 4 || cfg.SwarmRAMCeilingPct != 78 {
		t.Fatalf("policy not applied: %+v", cfg)
	}

	// 2b. /api/swarm/test rejects bad ?n= with 400 and offline local GPU with 503.
	badTest := newLoopbackReq(http.MethodPost, "http://127.0.0.1:7777/api/swarm/test?n=99", "")
	badTest.Host = "127.0.0.1:7777"
	badTest.Header.Set("X-Ionmux-Request", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, badTest)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ?n=99, got %d", rec.Code)
	}

	// 3. Kill endpoint bumps SQLite WAL cancel generation cleanly.
	genBefore, err := orch.Store().SwarmCancelEpoch(context.Background())
	if err != nil {
		t.Fatalf("SwarmCancelEpoch before: %v", err)
	}
	killReq := newLoopbackReq(http.MethodPost, "http://127.0.0.1:7777/api/swarm/kill", "")
	killReq.Host = "127.0.0.1:7777"
	killReq.Header.Set("X-Ionmux-Request", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, killReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("kill failed: %d %s", rec.Code, rec.Body.String())
	}
	var killBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &killBody); err != nil || killBody["ok"] != true {
		t.Fatalf("unexpected kill body: %s", rec.Body.String())
	}
	genAfter, err := orch.Store().SwarmCancelEpoch(context.Background())
	if err != nil || genAfter <= genBefore {
		t.Fatalf("expected kill to bump WAL cancel epoch (%d -> %d, err=%v)", genBefore, genAfter, err)
	}
}

func TestProbeLoopbackTelemetryAndOfflineTestBurst(t *testing.T) {
	srv, _ := newTestServer(t)

	// Real ionmux monitor must return true from ProbeLoopbackTelemetry.
	realTS := httptest.NewServer(srv.Handler())
	defer realTS.Close()
	if !ProbeLoopbackTelemetry(context.Background(), realTS.Listener.Addr().String()) {
		t.Fatalf("expected ProbeLoopbackTelemetry=true for live ionmux monitor")
	}

	// Unrelated local HTTP server returning 200 without status.swarm MUST return false.
	foreignTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer foreignTS.Close()
	if ProbeLoopbackTelemetry(context.Background(), foreignTS.Listener.Addr().String()) {
		t.Fatalf("expected ProbeLoopbackTelemetry=false for unrelated 200 HTTP server")
	}

	// /api/swarm/test with offline local GPU MUST return 503.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Load()
	cfg.DBPath = ":memory:"
	cfg.LocalBaseURL = "http://127.0.0.1:1/v1"
	offlineOrch := orchestrator.NewFromConfig(st, cfg)
	defer offlineOrch.Close()
	offlineSrv := New(offlineOrch)

	req := newLoopbackReq(http.MethodPost, "http://127.0.0.1:7777/api/swarm/test?n=4", "")
	req.Host = "127.0.0.1:7777"
	req.Header.Set("X-Ionmux-Request", "1")
	rec := httptest.NewRecorder()
	offlineSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when local GPU is offline, got %d (%s)", rec.Code, rec.Body.String())
	}
}
