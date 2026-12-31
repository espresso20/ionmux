package tui

import (
	"context"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/discovery"
	"github.com/espresso20/ionmux/internal/orchestrator"
)

type doctorState struct {
	rep     discovery.Report
	loading bool
}

type doctorScanMsg struct {
	rep discovery.Report
}

func scanDoctorCmd(orch *orchestrator.Orchestrator) tea.Cmd {
	return func() tea.Msg {
		return doctorScanMsg{rep: discovery.Scan(context.Background(), orch.Config())}
	}
}

func (m *model) openDoctorOverlay() tea.Cmd {
	m.doctor.loading = true
	m.focus = focusDoctor
	m.input.Blur()
	return scanDoctorCmd(m.orch)
}

func (m *model) updateDoctorKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+g", "q":
		m.focus = focusComposer
		m.input.Focus()
	case "r":
		m.doctor.loading = true
		m.setToast("Rescanning hardware & AI stack...")
		return m, scanDoctorCmd(m.orch)
	}
	return m, nil
}

func (m *model) renderDoctorModal() string {
	boxW := min(88, max(44, m.width-4))
	innerW := max(24, boxW-6)

	var b strings.Builder
	b.WriteString(styleBrand.Render("⑂ IONMUX // SYSTEM SETUP & AI STACK") + "\n")
	b.WriteString(styleMuted.Render(strings.Repeat("─", innerW)) + "\n")

	if m.doctor.loading && m.doctor.rep.Chip == "" {
		b.WriteString(stylePillWarn.Render("Scanning hardware, local engines, and orchestrators...") + "\n\n")
		b.WriteString(styleMuted.Render("Esc / Ctrl+G:Close"))
		box := stylePaneAct.Padding(1, 2).Width(boxW).Render(clampBoxLines(b.String(), max(6, m.height-4), innerW))
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	}

	r := m.doctor.rep
	b.WriteString(fitLine(stylePillCld.Render("HARDWARE: ")+fmt.Sprintf("%s · %.1f/%.0f GB [%s]", r.Chip, r.UsedRAMGB, r.TotalRAMGB, r.RAMTier), innerW) + "\n")
	b.WriteString(styleMuted.Render(truncateRunes("Recommended: "+r.RecommendedSpec, innerW)) + "\n\n")

	b.WriteString(stylePillCld.Render("LOCAL ENGINES") + "\n")
	for _, e := range r.LocalEngines {
		st := styleMuted.Render("○ not installed")
		if e.Running {
			st = stylePillLoc.Render("● LIVE") + styleMuted.Render(fmt.Sprintf(" (%s · %d models)", e.Endpoint, len(e.Models)))
		} else if e.Installed {
			st = stylePillWarn.Render("○ installed (stopped)")
		}
		b.WriteString(fitLine(fmt.Sprintf("  %-14s %s", e.Name, st), innerW) + "\n")
	}

	b.WriteString("\n" + stylePillCld.Render("ORCHESTRATORS") + "\n")
	for _, o := range r.Orchestrators {
		st := styleMuted.Render("○ no key")
		if o.MCPWired {
			st = stylePillLoc.Render("● MCP WIRED")
		} else if o.KeySet {
			st = stylePillLoc.Render("● READY")
		}
		cli := ""
		if o.CLIPath != "" {
			cli = styleMuted.Render(" [CLI]")
		}
		act := ""
		if o.Active {
			act = styleBrand.Render(" ★")
		}
		b.WriteString(fitLine(fmt.Sprintf("  %-18s %s  %s%s%s", o.Name, st, styleMuted.Render(shortModel(o.ActiveName)), cli, act), innerW) + "\n")
	}

	if m.height >= 28 {
		b.WriteString("\n" + stylePillCld.Render("LOCAL MODEL PRESETS (ionmux pull <alias>)") + "\n")
		for _, p := range r.Presets {
			tag := styleMuted.Render("○ ionmux pull " + p.Alias)
			if p.Installed {
				tag = stylePillLoc.Render("✓ installed")
			}
			b.WriteString(fitLine(fmt.Sprintf("  %-12s %-22s %s", p.Alias, tag, styleMuted.Render(p.Description)), innerW) + "\n")
		}
	}

	if toast := m.activeToastLine(innerW); toast != "" {
		b.WriteString("\n" + toast)
	}
	b.WriteString("\n" + styleMuted.Render(truncateRunes("r:Rescan  Esc / Ctrl+G:Close", innerW)))

	body := clampBoxLines(b.String(), max(8, m.height-4), innerW)
	box := stylePaneAct.Padding(1, 2).Width(boxW).Render(body)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}
