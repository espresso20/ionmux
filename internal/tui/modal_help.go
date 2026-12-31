package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/helpdocs"
)

type helpState struct {
	tab int
	vp  viewport.Model
}

func (m *model) openHelpOverlay() {
	vpW, vpH := m.helpVPSize()
	m.help.vp = viewport.New(vpW, vpH)
	m.help.vp.SetContent(wrapText(helpdocs.Topics[m.help.tab].Body, vpW))
	m.focus = focusHelp
	m.input.Blur()
}

func (m *model) helpVPSize() (int, int) {
	boxW := min(88, max(40, m.width-4))
	vpW := max(24, boxW-6)
	vpH := max(5, min(22, m.height-11))
	return vpW, vpH
}

func (m *model) updateHelpKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "f1", "ctrl+k", "q":
		m.focus = focusComposer
		m.input.Focus()
	case "left", "shift+tab":
		m.help.tab = (m.help.tab - 1 + len(helpdocs.Topics)) % len(helpdocs.Topics)
		m.help.vp.SetContent(wrapText(helpdocs.Topics[m.help.tab].Body, m.help.vp.Width))
		m.help.vp.GotoTop()
	case "right", "tab":
		m.help.tab = (m.help.tab + 1) % len(helpdocs.Topics)
		m.help.vp.SetContent(wrapText(helpdocs.Topics[m.help.tab].Body, m.help.vp.Width))
		m.help.vp.GotoTop()
	case "1", "2", "3", "4", "5", "6", "7", "8":
		idx := int(msg.String()[0] - '1')
		if idx < len(helpdocs.Topics) {
			m.help.tab = idx
			m.help.vp.SetContent(wrapText(helpdocs.Topics[m.help.tab].Body, m.help.vp.Width))
			m.help.vp.GotoTop()
		}
	case "up", "k":
		m.help.vp.LineUp(1)
	case "down", "j":
		m.help.vp.LineDown(1)
	case "pgup", "ctrl+u":
		m.help.vp.HalfPageUp()
	case "pgdown", "ctrl+d":
		m.help.vp.HalfPageDown()
	}
	return m, nil
}

func (m *model) renderHelpModal() string {
	boxW := min(88, max(40, m.width-4))
	innerW := max(24, boxW-6)

	var b strings.Builder
	b.WriteString(styleBrand.Render("⑂ IONMUX MANUAL") + "  " + styleMuted.Render("ionmux help <topic>") + "\n")
	var tabs []string
	for i, t := range helpdocs.Topics {
		lbl := fmt.Sprintf(" %d:%s ", i+1, t.Slug)
		if i == m.help.tab {
			tabs = append(tabs, styleSelected.Render(lbl))
		} else {
			tabs = append(tabs, styleMuted.Render(lbl))
		}
	}
	b.WriteString(fitLine(strings.Join(tabs, " "), innerW) + "\n")
	b.WriteString(styleMuted.Render(strings.Repeat("─", innerW)) + "\n")
	b.WriteString(m.help.vp.View() + "\n")
	if toast := m.activeToastLine(innerW); toast != "" {
		b.WriteString(toast + "\n")
	}
	b.WriteString(styleMuted.Render(truncateRunes("1-8 / ←/→:Topic  ↑/↓ / PgUp/PgDn:Scroll  Esc / Ctrl+K:Close", innerW)))

	body := clampBoxLines(b.String(), max(6, m.height-4), innerW)
	box := stylePaneAct.Padding(1, 2).Width(boxW).Render(body)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}
