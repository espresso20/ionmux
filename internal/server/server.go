package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/espresso20/ionmux/internal/browser"
	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/ui"
)

// Server serves the optional, loopback-only Swarm Mission Control monitor
// (`ionmux dash --web`). It exposes only live swarm telemetry, AIMD guard
// tuning, stress-burst triggers, and the global Kill Switch — never API keys,
// provider credentials, threads, notes, or chat endpoints.
type Server struct {
	orch *orchestrator.Orchestrator
	mux  *http.ServeMux
}

func New(orch *orchestrator.Orchestrator) *Server {
	s := &Server{
		orch: orch,
		mux:  http.NewServeMux(),
	}
	s.routes()
	return s
}

// NewHTTPServer builds a hardened *http.Server with bounded header, read,
// write, and idle timeouts shared across `ionmux dash --web` and TUI Ctrl+W / `w`.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

var loopbackProbeClient = &http.Client{
	Timeout: 1500 * time.Millisecond,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: 350 * time.Millisecond,
			Control: config.SafeDialControl,
		}).DialContext,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// ProbeLoopbackTelemetry verifies that an existing listener at addr is actually
// a ionmux Swarm Monitor serving valid JSON telemetry (with status.swarm), not
// an unrelated local dev server occupying the port.
func ProbeLoopbackTelemetry(ctx context.Context, addr string) bool {
	telemetryURL, err := browser.LoopbackURL(addr, "/api/swarm/telemetry")
	if err != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, telemetryURL, nil)
	if err != nil {
		return false
	}
	resp, err := loopbackProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		Status *struct {
			Swarm map[string]any `json:"swarm"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return false
	}
	return payload.Status != nil && payload.Status.Swarm != nil
}

func (s *Server) Handler() http.Handler {
	return s.securityMiddleware(s.mux)
}

func isLoopbackHost(hostport string) bool {
	if strings.TrimSpace(hostport) == "" {
		return false
	}
	h := hostport
	if parsed, _, err := net.SplitHostPort(hostport); err == nil {
		h = parsed
	}
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return false
	}
	if ap, err := netip.ParseAddrPort(raw); err == nil {
		return ap.Addr().Unmap().IsLoopback()
	}
	ip, err := netip.ParseAddr(strings.Trim(raw, "[]"))
	return err == nil && ip.Unmap().IsLoopback()
}

// securityMiddleware defends against non-loopback peers, DNS rebinding,
// cross-port localhost CSRF, clickjacking, script injection, and oversized
// request bodies on the loopback monitor.
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'")

		if !isLoopbackRemoteAddr(r.RemoteAddr) {
			http.Error(w, "forbidden remote address", http.StatusForbidden)
			return
		}
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		// Reject cross-site and cross-port same-site browser fetches while
		// permitting top-level browser GET/HEAD navigations to the monitor root.
		if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
			isTopLevelNav := !strings.HasPrefix(r.URL.Path, "/api/") &&
				(r.Method == http.MethodGet || r.Method == http.MethodHead) &&
				strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate") &&
				strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")), "document")
			if !isTopLevelNav {
				http.Error(w, "cross-origin request blocked", http.StatusForbidden)
				return
			}
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Scheme, "http") || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		// Block CORS simple-request CSRF on all /api/ mutations.
		if strings.HasPrefix(r.URL.Path, "/api/") && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
			hasJSON := strings.HasPrefix(ct, "application/json")
			hasCustomHdr := strings.TrimSpace(r.Header.Get("X-Ionmux-Request")) == "1"
			if !hasJSON && !hasCustomHdr {
				http.Error(w, "Content-Type: application/json or X-Ionmux-Request header required", http.StatusUnsupportedMediaType)
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/swarm/telemetry", s.handleSwarmTelemetry)
	s.mux.HandleFunc("PUT /api/swarm/policy", s.handleSwarmPolicy)
	s.mux.HandleFunc("POST /api/swarm/test", s.handleSwarmTest)
	s.mux.HandleFunc("POST /api/swarm/kill", s.handleSwarmKill)

	sub, _ := fs.Sub(ui.FS, ".")
	s.mux.Handle("GET /", http.FileServer(http.FS(sub)))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty request body")
		}
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after json body")
	}
	return nil
}
