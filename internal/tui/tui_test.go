package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/updater"
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ionmux-tui-test-*")
	if err != nil {
		_, _ = os.Stderr.WriteString("TestMain MkdirTemp: " + err.Error() + "\n")
		os.Exit(1)
	}
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("APPDATA", tmp)
	_ = os.Setenv("IONMUX_KEYSTORE", "off")
	_ = os.Setenv("IONMUX_EVENT_LOG", filepath.Join(tmp, "events.log"))
	_ = os.Setenv("IONMUX_MODEL_CACHE", filepath.Join(tmp, "model_cache.json"))
	_ = os.Setenv("IONMUX_AGENT_MD", filepath.Join(tmp, "AGENT.md"))
	_ = os.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

func applyCmd(m *model, cmd tea.Cmd) *model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if msg == nil {
		return m
	}
	updated, _ := m.Update(msg)
	return updated.(*model)
}

type stubProv struct {
	name  string
	model string
}

func (s *stubProv) Name() string                   { return s.name }
func (s *stubProv) Model() string                  { return s.model }
func (s *stubProv) Available(context.Context) bool { return true }
func (s *stubProv) StreamChat(_ context.Context, _ string, _ []llm.ChatMessage, _ llm.StreamCallback) (llm.Result, error) {
	return llm.Result{Model: s.model, Content: "ok"}, nil
}

func TestTUIRenderAndFanOutCycle(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	orch := orchestrator.New(st, &stubProv{"cloud", "gemini"}, &stubProv{"local", "qwen-7b"})
	defer orch.Close()
	m := newModel(orch, false)

	// Resize window and verify borderless single-lane view renders cleanly (sidebar closed by default).
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = updated.(*model)
	view := m.View()
	if !strings.Contains(view, "IONMUX") || !strings.Contains(view, "LOCAL") {
		t.Fatalf("expected ionmux TUI layout, got:\n%s", view)
	}

	// Ctrl+B opens the Threads sidebar drawer; Ctrl+B again closes it back to borderless view.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	m = updated.(*model)
	if !strings.Contains(m.View(), "THREADS") {
		t.Fatalf("expected THREADS sidebar after Ctrl+B")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	m = updated.(*model)
	if m.showSidebar {
		t.Fatalf("expected sidebar closed after second Ctrl+B")
	}

	// Create a Fan-Out pair via Ctrl+F (async DB command) and verify dual-lane view + Ctrl+V stacked toggle + Tab cycle.
	updated, fanCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	m = applyCmd(updated.(*model), fanCmd)
	if !m.isFanOut() {
		t.Fatalf("expected active Fan-Out thread after Ctrl+F")
	}
	fanView := m.View()
	if !strings.Contains(fanView, "LANE A") || !strings.Contains(fanView, "LANE B") {
		t.Fatalf("expected LANE A and LANE B in Fan-Out view, got:\n%s", fanView)
	}

	if !m.stackedFanOut {
		t.Fatalf("expected stackedFanOut=true by default for clean native drag-copy")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m = updated.(*model)
	if m.stackedFanOut {
		t.Fatalf("expected stackedFanOut=false after Ctrl+V")
	}

	// Cycle Tab (sidebar closed): targetBoth -> targetA -> targetB -> targetBoth.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*model)
	if m.target != targetA {
		t.Fatalf("expected targetA, got %v", m.target)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*model)
	if m.target != targetB {
		t.Fatalf("expected targetB, got %v", m.target)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*model)
	if m.target != targetBoth {
		t.Fatalf("expected targetBoth when sidebar is closed, got %v", m.target)
	}
}

func TestTUI80x24NarrowLayoutAndModals(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	orch := orchestrator.New(st, &stubProv{"cloud", "gemini-2.5-pro-long-name"}, &stubProv{"local", "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit"})
	defer orch.Close()
	m := newModel(orch, false)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(*model)

	// Narrow terminal (<90 cols) must NOT trap focus in an invisible sidebar on Ctrl+B or Tab.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlB})
	m = updated.(*model)
	if m.focus == focusSidebar {
		t.Fatalf("Ctrl+B entered invisible focusSidebar at width 80")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(*model)
	if m.focus == focusSidebar {
		t.Fatalf("Tab entered invisible focusSidebar at width 80")
	}

	assertFits80x24 := func(name, out string) {
		t.Helper()
		if strings.TrimSpace(out) == "" {
			t.Fatalf("empty render for %s at 80x24", name)
		}
		if h := lipgloss.Height(out); h > 24 {
			t.Fatalf("%s height overflow at 80x24: got %d > 24", name, h)
		}
		for idx, line := range strings.Split(out, "\n") {
			if w := lipgloss.Width(line); w > 80 {
				t.Fatalf("%s line %d width overflow at 80x24: got %d > 80 (%q)", name, idx+1, w, line)
			}
		}
	}

	v := m.View()
	if !strings.Contains(v, "IONMUX") {
		t.Fatalf("80x24 main view missing header")
	}
	assertFits80x24("main", v)

	// Side-by-Side Fan-Out with long model names must fit strictly within 80x24.
	updated, fanCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	m = applyCmd(updated.(*model), fanCmd)
	assertFits80x24("fanout-stacked", m.View())
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlV})
	m = updated.(*model)
	assertFits80x24("fanout-sidebyside", m.View())

	for _, tc := range []struct {
		name      string
		key       tea.KeyType
		execAsync bool
	}{
		{"help", tea.KeyCtrlK, false},
		{"agent", tea.KeyCtrlA, true},
		{"config", tea.KeyCtrlP, false},
		{"swarm", tea.KeyCtrlX, false},
		{"doctor", tea.KeyCtrlG, false},
	} {
		updated, openCmd := m.Update(tea.KeyMsg{Type: tc.key})
		m = updated.(*model)
		out := m.View()
		assertFits80x24(tc.name+"-loading", out)
		if tc.execAsync {
			if openCmd == nil {
				t.Fatalf("expected %s modal to return an async load tea.Cmd", tc.name)
			}
			m = applyCmd(m, openCmd)
			out = m.View()
			assertFits80x24(tc.name+"-loaded", out)
		}
		// AGENT.md modal must render BOTH inner pane right borders intact (not clipped).
		if tc.name == "agent" {
			if strings.Count(out, "╮") < 3 {
				t.Fatalf("AGENT.md modal clipped inner pane right border at 80x24 (expected >=3 '╮', got %d)", strings.Count(out, "╮"))
			}
		}
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
		m = updated.(*model)
	}

	// Swarm Dashboard: lowercase 'k' scrolls without killing, and scrolled-up position survives 250ms ticks.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlX})
	m = updated.(*model)
	var fakeLines []string
	for i := 0; i < 30; i++ {
		fakeLines = append(fakeLines, "event line")
	}
	m.applySwarmDashData(swarmDashDataMsg{ev: dashEventSummary{Total: 30, ColorLines: fakeLines}})
	if !m.swarm.vp.AtBottom() {
		t.Fatalf("expected initial Swarm feed to start at bottom")
	}
	m.toast = ""
	for i := 0; i < 5; i++ {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
		m = updated.(*model)
	}
	if strings.Contains(m.toast, "Killed swarm") {
		t.Fatalf("lowercase 'k' accidentally killed swarm instead of scrolling")
	}
	offsetBeforeTick := m.swarm.vp.YOffset
	m.applySwarmDashData(swarmDashDataMsg{ev: dashEventSummary{Total: 30, ColorLines: fakeLines}})
	if m.swarm.vp.YOffset != offsetBeforeTick {
		t.Fatalf("Swarm feed scroll snapped back on refresh: before=%d after=%d", offsetBeforeTick, m.swarm.vp.YOffset)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(*model)

	// syncDataMsg must update live telemetry even on stale dbSeq while ignoring
	// stale dbSeq snapshots so in-flight DB mutations are never reverted.
	m.threads = []store.Thread{{ID: "thr-fresh", Title: "Fresh"}}
	m.status.ActiveJobs = []store.ActiveJob{{ID: "j1", State: "running"}}
	m.applySyncData(syncDataMsg{dbSeq: m.dbOpSeq - 1, threads: []store.Thread{{ID: "thr-stale", Title: "Stale"}}, threadsOK: true, activeJobs: nil, activeJobsOK: true})
	if len(m.threads) != 1 || m.threads[0].ID != "thr-fresh" {
		t.Fatalf("stale syncDataMsg overwrote threads despite dbSeq mismatch: %+v", m.threads)
	}
	if len(m.status.ActiveJobs) != 0 {
		t.Fatalf("expected live telemetry activeJobs to still update on stale dbSeq")
	}
	m.applySyncData(syncDataMsg{dbSeq: m.dbOpSeq, threads: []store.Thread{{ID: "thr-new", Title: "New"}}, threadsOK: true, activeJobs: nil, activeJobsOK: true})
	if len(m.threads) != 1 || m.threads[0].ID != "thr-new" {
		t.Fatalf("current-seq syncDataMsg failed to update threads: %+v", m.threads)
	}

	// Config modal opens async cmds, handles 'u' update check, and stays <= 80x24.
	updated, cfgCmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	m = updated.(*model)
	if cfgCmd == nil {
		t.Fatalf("expected Ctrl+P to return async catalog + meta tea.Cmd")
	}
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'u'}})
	m = updated.(*model)
	if cmd == nil || !m.cfg.updateBusy {
		t.Fatalf("expected pressing 'u' in Config modal to launch async update check")
	}
	updated, _ = m.Update(updateCheckMsg{res: updater.CheckResult{
		CurrentVersion:  "v0.7.0",
		LatestVersion:   "v0.8.0",
		UpdateAvailable: true,
		ReleaseURL:      "https://github.com/espresso20/ionmux/releases/tag/v0.8.0",
		Summary:         "Update available: v0.7.0 -> v0.8.0",
		UpgradeCommand:  "go install github.com/espresso20/ionmux/cmd/ionmux@latest",
	}})
	m = updated.(*model)
	cfgOut := m.View()
	if !strings.Contains(cfgOut, "Update available") {
		t.Fatalf("expected Config modal to render update available banner, got:\n%s", cfgOut)
	}
	assertFits80x24("config-with-update", cfgOut)
}

func TestStandaloneDashboardDoesNotMutateEmptyDB(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := orchestrator.New(st, &stubProv{"cloud", "gemini"}, &stubProv{"local", "qwen-7b"})
	defer orch.Close()

	m := newModel(orch, true)
	if m.focus != focusSwarm || !m.swarm.standalone {
		t.Fatalf("expected standalone dashboard focus")
	}
	threads, err := st.ListThreads(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 0 {
		t.Fatalf("standalone dashboard mutated empty SQLite DB by inserting %d thread(s)", len(threads))
	}
}
