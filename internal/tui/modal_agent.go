package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/orchestrator"
)

type agentState struct {
	loading   bool
	loadSeq   uint64
	path      string
	scope     string
	inheritWS bool
	wsFile    string
	toggles   map[string]bool
	sel       int
	editing   bool
	dirty     bool
	editor    textarea.Model
	vp        viewport.Model
}

type agentLoadedMsg struct {
	seq       uint64
	raw       string
	path      string
	scope     string
	inheritWS bool
	wsFile    string
	err       error
}

type agentSavedMsg struct {
	path  string
	scope string
	err   error
}

func loadAgentOverlayCmd(orch *orchestrator.Orchestrator, seq uint64) tea.Cmd {
	return func() tea.Msg {
		raw, p, err := orchestrator.ReadAgentMD()
		if err != nil {
			return agentLoadedMsg{seq: seq, err: err}
		}
		cfg := orch.Config()
		_, wsFile := orchestrator.ReadWorkspaceAgentMD("")
		return agentLoadedMsg{
			seq:       seq,
			raw:       raw,
			path:      p,
			scope:     config.NormalizeAgentScope(cfg.AgentMDScope),
			inheritWS: cfg.AgentMDInheritWorkspace,
			wsFile:    wsFile,
		}
	}
}

func saveAgentCmd(orch *orchestrator.Orchestrator, content, scope string, inherit bool) tea.Cmd {
	return func() tea.Msg {
		p, err := orchestrator.WriteAgentMD(content)
		if err != nil {
			return agentSavedMsg{err: fmt.Errorf("Save AGENT.md error: %w", err)}
		}
		normScope := config.NormalizeAgentScope(scope)
		if _, err := orch.UpdateConfig(func(cfg *config.Config) error {
			cfg.AgentMDScope = normScope
			cfg.AgentMDInheritWorkspace = inherit
			return nil
		}); err != nil {
			return agentSavedMsg{err: fmt.Errorf("Save scope error: %w", err)}
		}
		return agentSavedMsg{path: p, scope: normScope}
	}
}

// agentPaneDims guarantees (leftBoxW+2) + 1 + (rightBoxW+2) == innerW so
// neither inner pane's right border is ever clipped at any terminal width.
func (m *model) agentPaneDims() (boxW, innerW, leftBoxW, rightBoxW, leftTextW, rightTextW, vpH int) {
	w := m.width
	if w <= 0 {
		w = 80
	}
	h := m.height
	if h <= 0 {
		h = 24
	}
	boxW = min(110, max(44, w-4))
	innerW = max(24, boxW-6)
	leftBoxW = min(30, max(16, innerW/3))
	rightBoxW = max(16, innerW-leftBoxW-5)
	leftTextW = max(12, leftBoxW-2)
	rightTextW = max(12, rightBoxW-2)
	vpH = max(5, min(18, h-14))
	return boxW, innerW, leftBoxW, rightBoxW, leftTextW, rightTextW, vpH
}

func (m *model) syncAgentLayout() {
	_, _, _, _, _, rightTextW, vpH := m.agentPaneDims()
	m.agent.editor.SetWidth(rightTextW)
	m.agent.editor.SetHeight(vpH)
	m.agent.vp.Width = rightTextW
	m.agent.vp.Height = vpH
}

func (m *model) openAgentOverlay() tea.Cmd {
	cfg := m.orch.Config()
	m.agent.loadSeq++
	seq := m.agent.loadSeq
	m.agent.loading = true
	m.agent.path = orchestrator.AgentMDPath()
	m.agent.scope = config.NormalizeAgentScope(cfg.AgentMDScope)
	m.agent.inheritWS = cfg.AgentMDInheritWorkspace
	m.agent.wsFile = ""
	m.agent.toggles = map[string]bool{}
	m.agent.sel = 0
	m.agent.editing = false
	m.agent.dirty = false

	_, _, _, _, _, rightTextW, vpH := m.agentPaneDims()
	ta := textarea.New()
	ta.SetWidth(rightTextW)
	ta.SetHeight(vpH)
	ta.CharLimit = 32768
	ta.Blur()
	m.agent.editor = ta

	m.agent.vp = viewport.New(rightTextW, vpH)
	m.agent.vp.SetContent("Loading AGENT.md...")

	m.focus = focusAgent
	m.input.Blur()
	return loadAgentOverlayCmd(m.orch, seq)
}

func (m *model) applyAgentLoaded(msg agentLoadedMsg) {
	if msg.seq != m.agent.loadSeq || m.focus != focusAgent {
		return
	}
	m.agent.loading = false
	if msg.err != nil {
		m.setToast("Read AGENT.md error: " + msg.err.Error())
		m.focus = focusComposer
		m.input.Focus()
		return
	}
	m.agent.path = msg.path
	m.agent.scope = msg.scope
	m.agent.inheritWS = msg.inheritWS
	m.agent.wsFile = msg.wsFile
	m.agent.toggles = orchestrator.DetectAgentToggles(msg.raw)
	m.agent.dirty = false

	_, _, _, _, _, rightTextW, vpH := m.agentPaneDims()
	ta := textarea.New()
	ta.SetWidth(rightTextW)
	ta.SetHeight(vpH)
	ta.CharLimit = 32768
	ta.SetValue(msg.raw)
	ta.Blur()
	m.agent.editor = ta

	m.agent.vp = viewport.New(rightTextW, vpH)
	m.agent.vp.SetContent(wrapText(msg.raw, rightTextW))
}

func (m *model) syncAgentPreview(md string) {
	_, _, _, _, _, rightTextW, _ := m.agentPaneDims()
	m.agent.editor.SetValue(md)
	m.agent.vp.SetContent(wrapText(md, rightTextW))
	m.agent.vp.GotoTop()
}

func (m *model) saveAgentOverlay() tea.Cmd {
	m.setToast("Saving AGENT.md...")
	return saveAgentCmd(m.orch, m.agent.editor.Value(), m.agent.scope, m.agent.inheritWS)
}

func (m *model) updateAgentKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.agent.loading {
		switch msg.String() {
		case "esc", "ctrl+a", "q":
			m.agent.loadSeq++
			m.agent.loading = false
			m.focus = focusComposer
			m.input.Focus()
		}
		return m, nil
	}
	if m.agent.editing {
		switch msg.String() {
		case "ctrl+s":
			return m, m.saveAgentOverlay()
		case "esc":
			m.agent.editing = false
			m.agent.editor.Blur()
			raw := m.agent.editor.Value()
			m.agent.toggles = orchestrator.DetectAgentToggles(raw)
			_, _, _, _, _, rightTextW, _ := m.agentPaneDims()
			m.agent.vp.SetContent(wrapText(raw, rightTextW))
			return m, nil
		}
		var cmd tea.Cmd
		m.agent.editor, cmd = m.agent.editor.Update(msg)
		m.agent.dirty = true
		return m, cmd
	}

	switch msg.String() {
	case "esc", "ctrl+a", "q":
		m.agent.loadSeq++
		m.focus = focusComposer
		m.input.Focus()
		return m, nil
	case "up", "k":
		if m.agent.sel > 0 {
			m.agent.sel--
		}
	case "down", "j":
		if m.agent.sel < len(orchestrator.AgentRules)-1 {
			m.agent.sel++
		}
	case " ", "enter":
		if m.agent.sel >= 0 && m.agent.sel < len(orchestrator.AgentRules) {
			key := orchestrator.AgentRules[m.agent.sel].Key
			m.agent.toggles[key] = !m.agent.toggles[key]
			md := orchestrator.GenerateAgentMD(m.agent.toggles, m.agent.editor.Value())
			m.syncAgentPreview(md)
			m.agent.dirty = true
		}
	case "1", "2", "3", "4":
		idx := int(msg.String()[0] - '1')
		if idx >= 0 && idx < len(orchestrator.AgentPresets) {
			p := orchestrator.AgentPresets[idx]
			if md, active, ok := orchestrator.ApplyAgentPreset(p.Key, m.agent.editor.Value()); ok {
				m.agent.toggles = active
				m.syncAgentPreview(md)
				m.agent.dirty = true
				m.setToast("Applied preset: " + p.Label + " (press s or Ctrl+S to save)")
			}
		}
	case "c":
		switch m.agent.scope {
		case "local":
			m.agent.scope = "all"
		case "all":
			m.agent.scope = "off"
		default:
			m.agent.scope = "local"
		}
		m.agent.dirty = true
	case "w":
		m.agent.inheritWS = !m.agent.inheritWS
		m.agent.dirty = true
	case "r":
		md := orchestrator.GenerateAgentMD(m.agent.toggles, m.agent.editor.Value())
		m.syncAgentPreview(md)
		m.agent.dirty = true
	case "e":
		m.agent.editing = true
		m.agent.editor.Focus()
	case "s", "ctrl+s":
		return m, m.saveAgentOverlay()
	case "pgup", "ctrl+u":
		m.agent.vp.HalfPageUp()
	case "pgdown", "ctrl+d":
		m.agent.vp.HalfPageDown()
	}
	return m, nil
}

func (m *model) renderAgentModal() string {
	boxW, innerW, leftBoxW, rightBoxW, leftTextW, rightTextW, _ := m.agentPaneDims()

	var b strings.Builder
	dirtyBadge := stylePillLoc.Render("SAVED")
	if m.agent.dirty {
		dirtyBadge = stylePillWarn.Render("UNSAVED")
	}
	modeBadge := stylePillCld.Render("BUILDER")
	if m.agent.editing {
		modeBadge = stylePillFan.Render("EDIT MODE")
	}
	b.WriteString(fitLine(styleBrand.Render("⚙ AGENT.md Policy Builder")+" "+modeBadge+" "+dirtyBadge+" "+styleMuted.Render(m.agent.path), innerW) + "\n")
	b.WriteString(styleMuted.Render(strings.Repeat("─", innerW)) + "\n")

	scopePills := []struct {
		key, lbl string
	}{
		{"local", "Local Only"},
		{"all", "All Lanes"},
		{"off", "Off"},
	}
	var scopeParts []string
	for _, sp := range scopePills {
		if m.agent.scope == sp.key {
			scopeParts = append(scopeParts, stylePillLoc.Render("["+sp.lbl+"]"))
		} else {
			scopeParts = append(scopeParts, styleMuted.Render(sp.lbl))
		}
	}
	wsChk := "[ ]"
	if m.agent.inheritWS {
		wsChk = stylePillLoc.Render("[x]")
	}
	wsHint := "none in CWD"
	if m.agent.wsFile != "" {
		wsHint = m.agent.wsFile
	}
	b.WriteString(fitLine(styleMuted.Render("SCOPE (c): ")+strings.Join(scopeParts, " ")+"  "+styleMuted.Render("CWD (w): ")+wsChk+" "+styleMuted.Render(wsHint), innerW) + "\n")

	var presets []string
	for i, p := range orchestrator.AgentPresets {
		presets = append(presets, stylePillCld.Render(fmt.Sprintf("[%d]", i+1))+" "+p.Label)
	}
	b.WriteString(fitLine(styleMuted.Render("PRESETS: ")+strings.Join(presets, "  "), innerW) + "\n")

	var left strings.Builder
	left.WriteString(fitLine(styleMuted.Render("DIRECTIVES (Space)"), leftTextW) + "\n")
	for i, r := range orchestrator.AgentRules {
		chk := "[ ]"
		if m.agent.toggles[r.Key] {
			chk = stylePillLoc.Render("[x]")
		}
		if !m.agent.editing && i == m.agent.sel {
			mark := "[ ]"
			if m.agent.toggles[r.Key] {
				mark = "[x]"
			}
			left.WriteString(styleSelected.Width(leftTextW).Render(truncateRunes("▸ "+mark+" "+r.Label, leftTextW)) + "\n")
		} else {
			left.WriteString(fitLine("  "+chk+" "+r.Label, leftTextW) + "\n")
		}
	}

	var right strings.Builder
	if m.agent.editing {
		right.WriteString(stylePillFan.Render(truncateRunes("DIRECT EDITOR (Ctrl+S:Save · Esc:Builder)", rightTextW)) + "\n")
		right.WriteString(m.agent.editor.View())
	} else {
		right.WriteString(styleMuted.Render(truncateRunes("LIVE PREVIEW (e:Edit · PgUp/PgDn:Scroll)", rightTextW)) + "\n")
		right.WriteString(m.agent.vp.View())
	}

	leftPane := stylePane.Width(leftBoxW).Padding(0, 1).Render(strings.TrimRight(left.String(), "\n"))
	rightStyle := stylePane
	if m.agent.editing {
		rightStyle = stylePaneAct
	}
	rightPane := rightStyle.Width(rightBoxW).Padding(0, 1).Render(right.String())
	b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, leftPane, " ", rightPane))

	if toast := m.activeToastLine(innerW); toast != "" {
		b.WriteString("\n" + toast)
	}
	if m.agent.editing {
		b.WriteString("\n" + styleMuted.Render(truncateRunes("Ctrl+S:Save AGENT.md  Esc:Exit Editor -> Builder", innerW)))
	} else {
		b.WriteString("\n" + styleMuted.Render(truncateRunes("↑/↓:Rule  Space:Toggle  1-4:Preset  c:Scope  w:Inherit  e:Edit  r:Regen  s/Ctrl+S:Save  Esc:Close", innerW)))
	}

	body := clampBoxLines(b.String(), max(8, m.height-4), innerW)
	box := stylePaneAct.Padding(1, 2).Width(boxW).Render(body)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}
