package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/store"
)

var (
	styleBar      = lipgloss.NewStyle().Background(lipgloss.Color("#121720")).Foreground(lipgloss.Color("#e6edf3")).Padding(0, 1)
	styleHeader   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#2e3c54")).Background(lipgloss.Color("#0f141d")).Padding(0, 1)
	styleBrand    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#c084fc"))
	styleSubBrand = lipgloss.NewStyle().Foreground(lipgloss.Color("#64748b"))
	stylePillHot  = lipgloss.NewStyle().Foreground(lipgloss.Color("#f87171")).Bold(true)
	stylePillLoc  = lipgloss.NewStyle().Foreground(lipgloss.Color("#34d399")).Bold(true)
	stylePillCld  = lipgloss.NewStyle().Foreground(lipgloss.Color("#4f9cff")).Bold(true)
	stylePillFan  = lipgloss.NewStyle().Foreground(lipgloss.Color("#c084fc")).Bold(true)
	stylePillWarn = lipgloss.NewStyle().Foreground(lipgloss.Color("#f59e0b")).Bold(true)
	styleMuted    = lipgloss.NewStyle().Foreground(lipgloss.Color("#8b9ab0"))
	stylePane     = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#243042"))
	stylePaneAct  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#c084fc"))
	styleSelected = lipgloss.NewStyle().Background(lipgloss.Color("#1e293b")).Foreground(lipgloss.Color("#ffffff")).Bold(true)
	styleFooter   = lipgloss.NewStyle().Foreground(lipgloss.Color("#8b9ab0")).Padding(0, 1)
	styleCodeHead = lipgloss.NewStyle().Foreground(lipgloss.Color("#93c5fd")).Background(lipgloss.Color("#162032")).Padding(0, 1).Bold(true)
	styleCodeBox  = lipgloss.NewStyle().Foreground(lipgloss.Color("#dbeafe")).Background(lipgloss.Color("#090d14")).PaddingLeft(2)
)

func shortModel(id string) string {
	if idx := strings.LastIndex(id, "/"); idx >= 0 && idx+1 < len(id) {
		return id[idx+1:]
	}
	return id
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

func fitLine(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	return lipgloss.NewStyle().MaxWidth(maxW).Render(s)
}

func (m *model) activeToastLine(maxW int) string {
	if m.toast == "" || time.Now().After(m.toastUntil) {
		return ""
	}
	st := stylePillWarn
	low := strings.ToLower(m.toast)
	if strings.Contains(low, "error") || strings.Contains(low, "failed") || strings.Contains(low, "invalid") {
		st = stylePillHot
	}
	return st.Render(truncateRunes("⚡ "+m.toast, maxW))
}

func clampBoxLines(content string, maxLines, maxLineW int) string {
	lines := strings.Split(content, "\n")
	for i := range lines {
		if lipgloss.Width(lines[i]) > maxLineW {
			lines[i] = fitLine(lines[i], maxLineW)
		}
	}
	if maxLines > 0 && len(lines) > maxLines {
		// Preserve the final hint/footer line when truncating vertically.
		if maxLines >= 2 {
			last := lines[len(lines)-1]
			lines = append(lines[:maxLines-1], last)
		} else {
			lines = lines[:maxLines]
		}
	}
	return strings.Join(lines, "\n")
}

func renderMessagesText(msgs []store.Message, streamingBuf string, width int) string {
	if width < 20 {
		width = 60
	}
	var b strings.Builder
	for _, msg := range msgs {
		isOrch := msg.Lane == "orchestrator" || strings.HasPrefix(msg.Content, "[Orchestrated Local Subtask]")
		var pill string
		switch {
		case isOrch:
			pill = stylePillFan.Render("[ORCH]")
		case msg.Lane == store.LaneCloud:
			pill = stylePillCld.Render("[CLOUD]")
		case msg.Lane == "system":
			pill = stylePillWarn.Render("[HITL]")
		default:
			pill = stylePillLoc.Render("[LOCAL]")
		}
		sender := msg.Model
		if isOrch && sender == "" {
			sender = "Orchestrator"
		} else if sender == "" {
			sender = msg.Role
		} else {
			sender = shortModel(sender)
		}
		timing := ""
		if msg.LatencyMs > 0 {
			sec := float64(msg.LatencyMs) / 1000.0
			approxToks := float64(len(msg.Content)) / 4.0
			tps := ""
			if sec > 0.05 && approxToks >= 4 {
				tps = fmt.Sprintf(" · ~%.0f tok/s", approxToks/sec)
			}
			timing = styleMuted.Render(fmt.Sprintf(" · TTFT %dms · %.2fs%s", msg.TTFTMs, sec, tps))
		}
		content := msg.Content
		if isOrch {
			content = strings.TrimPrefix(content, "[Orchestrated Local Subtask]\n")
			content = strings.TrimPrefix(content, "[Orchestrated Local Subtask]")
		}
		b.WriteString(fmt.Sprintf("%s %s%s\n", pill, styleMuted.Render(sender), timing))
		b.WriteString(renderRichText(content, width-2))
		b.WriteString("\n\n")
	}
	if streamingBuf != "" {
		b.WriteString(stylePillLoc.Render("[STREAMING]") + "\n")
		b.WriteString(renderRichText(streamingBuf, width-2))
		b.WriteString("▌\n")
	}
	if b.Len() == 0 {
		return styleMuted.Render("No messages yet. Type a prompt below and press Enter.")
	}
	return b.String()
}

// renderRichText renders fenced ```lang code blocks as styled terminal panels and wraps prose cleanly.
func renderRichText(s string, width int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	var out []string
	var codeLines []string
	inCode := false
	codeLang := ""

	flushCode := func() {
		if len(codeLines) == 0 {
			return
		}
		lbl := codeLang
		if lbl == "" {
			lbl = "code"
		}
		out = append(out, styleCodeHead.Render(" "+lbl+" "))
		wrapped := make([]string, 0, len(codeLines))
		for _, cl := range codeLines {
			wrapped = append(wrapped, wrapText(cl, max(12, width-4)))
		}
		out = append(out, styleCodeBox.Render(strings.Join(wrapped, "\n")))
		codeLines = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !inCode {
				inCode = true
				codeLang = strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				codeLines = nil
			} else {
				flushCode()
				inCode = false
				codeLang = ""
			}
			continue
		}
		if inCode {
			codeLines = append(codeLines, line)
		} else {
			out = append(out, wrapText(line, width))
		}
	}
	if inCode {
		flushCode()
	}
	return strings.Join(out, "\n")
}

func wrapText(s string, width int) string {
	if width <= 10 {
		return s
	}
	var out []string
	for _, rawLine := range strings.Split(s, "\n") {
		runes := []rune(rawLine)
		if len(runes) <= width {
			out = append(out, rawLine)
			continue
		}
		for len(runes) > width {
			cut := -1
			for i := width; i > width/3; i-- {
				if runes[i-1] == ' ' {
					cut = i - 1
					break
				}
			}
			if cut <= width/3 {
				cut = width
			}
			out = append(out, string(runes[:cut]))
			rest := runes[cut:]
			for len(rest) > 0 && rest[0] == ' ' {
				rest = rest[1:]
			}
			runes = rest
		}
		if len(runes) > 0 {
			out = append(out, string(runes))
		}
	}
	return strings.Join(out, "\n")
}

func renderLaneBanner(slot, laneKind, localModel, cloudModel string, width int, active bool) string {
	bg := lipgloss.Color("#141b29")
	ruleColor := lipgloss.Color("#2e3c54")
	statusPill := lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#64748b")).Render(" IDLE ")
	if active {
		bg = lipgloss.Color("#1c2438")
		ruleColor = lipgloss.Color("#c084fc")
		statusPill = lipgloss.NewStyle().Background(lipgloss.Color("#c084fc")).Foreground(lipgloss.Color("#0b0f17")).Bold(true).Render(" ACTIVE ")
	}
	var lanePill string
	modelName := localModel
	if laneKind == store.LaneCloud {
		lanePill = lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#4f9cff")).Bold(true).Render("● " + slot + " · CLOUD")
		modelName = cloudModel
	} else {
		lanePill = lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#34d399")).Bold(true).Render("● " + slot + " · LOCAL")
	}
	maxMod := max(8, width-lipgloss.Width(lanePill)-lipgloss.Width(statusPill)-12)
	modTxt := lipgloss.NewStyle().Background(bg).Foreground(lipgloss.Color("#cbd5e1")).Render(" " + truncateRunes(modelName, maxMod) + " ")
	left := lipgloss.NewStyle().Background(bg).Foreground(ruleColor).Render("━━ ") + lanePill + modTxt
	right := " " + statusPill + lipgloss.NewStyle().Background(bg).Foreground(ruleColor).Render(" ━━")
	rem := max(1, width-lipgloss.Width(left)-lipgloss.Width(right))
	mid := lipgloss.NewStyle().Background(bg).Foreground(ruleColor).Render(strings.Repeat("━", rem))
	return fitLine(left+mid+right, width)
}

func renderBottomCordon(width int) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color("#334155")).Render(strings.Repeat("━", max(10, width)))
}

func trimViewportLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return strings.Join(lines, "\n")
}

func (m *model) renderHeaderDeck() string {
	locLED := styleMuted.Render("○ LOCAL GPU: offline")
	if m.status.LocalAvailable {
		locLED = stylePillLoc.Render("● LOCAL GPU: ") + shortModel(m.laneModel(0))
	}
	orchLabel := strings.ToUpper(m.status.OrchestratorProvider)
	if orchLabel == "" {
		orchLabel = "GEMINI"
	}
	orchModel := shortModel(m.status.CloudModel)
	cldLED := styleMuted.Render(fmt.Sprintf("○ ORCH: %s (%s)", orchLabel, orchModel))
	if m.status.CloudAvailable {
		cldLED = stylePillCld.Render(fmt.Sprintf("● ORCH: %s", orchLabel)) + styleMuted.Render(" ("+orchModel+")")
	}

	modeBadge := stylePillLoc.Render("SINGLE")
	title := "ionmux"
	if m.activeThread != nil {
		title = m.activeThread.Title
		if m.isFanOut() {
			modeBadge = stylePillFan.Render("⑂ FAN-OUT")
		}
	}

	ramStyle := stylePillLoc
	if m.metrics.RAMPercent > 88 {
		ramStyle = stylePillHot
	} else if m.metrics.RAMPercent > 75 {
		ramStyle = stylePillWarn
	}
	ramStr := styleMuted.Render("RAM ") + ramStyle.Render(fmt.Sprintf("%.1f/%.0fG", m.metrics.UsedRAMGB, m.metrics.TotalRAMGB))
	loadStr := styleMuted.Render("LOAD ") + lipgloss.NewStyle().Foreground(lipgloss.Color("#e6edf3")).Render(m.metrics.Load1m)
	rssStr := styleMuted.Render(fmt.Sprintf("ionmux %.0fMB", m.metrics.IonmuxRAMMB))

	sep := styleMuted.Render(" │ ")
	row1 := fmt.Sprintf("%s %s%s%s %s%s%s %s %s",
		styleBrand.Render("⑂ IONMUX"),
		styleSubBrand.Render("// GPU MUX"),
		sep,
		modeBadge,
		lipgloss.NewStyle().Bold(true).Render(title),
		sep,
		ramStr,
		loadStr,
		rssStr,
	)

	turnsStr := styleMuted.Render("TURNS ") + stylePillLoc.Render(fmt.Sprintf("%d", m.stats.LocalTurns)) + styleMuted.Render(" ($0 local)")
	swarmStr := ""
	liveRun, liveQueue := 0, 0
	liveSrc := ""
	for _, j := range m.status.ActiveJobs {
		if j.State == "running" {
			liveRun++
		} else {
			liveQueue++
		}
		if liveSrc == "" {
			liveSrc = j.Source
		}
	}
	if liveRun > 0 || liveQueue > 0 {
		swarmStr = sep + stylePillWarn.Render(fmt.Sprintf("⚡ LIVE %d run · %d q (%s)", liveRun, liveQueue, liveSrc))
	} else if m.status.Swarm.Active > 0 || m.status.Swarm.Queued > 0 {
		swarmStr = sep + stylePillWarn.Render(fmt.Sprintf("⚡ SWARM %d/%d · Q:%d", m.status.Swarm.Active, m.status.Swarm.Window, m.status.Swarm.Queued))
	}
	toastStr := ""
	if t := m.activeToastLine(max(14, m.width/2)); t != "" {
		toastStr = sep + t
	}
	row2 := fmt.Sprintf("%s%s%s%s%s%s%s", locLED, sep, cldLED, sep, turnsStr, swarmStr, toastStr)

	hdrLineW := max(20, m.width-6)
	return styleHeader.Width(max(20, m.width-2)).Render(fitLine(row1, hdrLineW) + "\n" + fitLine(row2, hdrLineW))
}

func (m *model) renderSidebarPane(bodyH int) string {
	sbStyle := stylePane
	if m.focus == focusSidebar {
		sbStyle = stylePaneAct
	}
	var sb strings.Builder
	sb.WriteString(styleMuted.Render("THREADS") + "\n")
	vis := m.sidebarMaxVisibleThreads()
	end := min(len(m.threads), m.sidebarOffset+vis)
	for i := m.sidebarOffset; i < end; i++ {
		t := m.threads[i]
		tag := "L"
		if t.PeerThreadID != "" {
			tag = "⑂"
		} else if t.ActiveLane == store.LaneCloud {
			tag = "C"
		}
		line := truncateRunes(fmt.Sprintf("%s %s", tag, t.Title), 24)
		if i == m.selThread {
			sb.WriteString(styleSelected.Width(24).Render(line) + "\n")
		} else {
			sb.WriteString(line + "\n")
		}
	}
	sb.WriteString("\n" + styleMuted.Render("Enter:Open  d/Del:Delete") + "\n" + styleMuted.Render("Esc/Ctrl+B:Close"))
	return sbStyle.Width(26).Height(bodyH - 2).Render(sb.String())
}

func (m *model) renderMainBody() string {
	bodyH := m.bodyHeight()
	sidebarOpen := m.sidebarWidth() > 0
	var panes []string
	if sidebarOpen {
		panes = append(panes, m.renderSidebarPane(bodyH))
	}

	if m.isFanOut() {
		headA := fmt.Sprintf("%s %s", stylePillLoc.Render("LANE A · LOCAL"), styleMuted.Render(shortModel(m.laneModel(0))))
		if m.fanOutLane(0) == store.LaneCloud {
			headA = fmt.Sprintf("%s %s", stylePillCld.Render("LANE A · CLOUD"), styleMuted.Render(shortModel(m.status.CloudModel)))
		}
		headB := fmt.Sprintf("%s %s", stylePillLoc.Render("LANE B · LOCAL"), styleMuted.Render(shortModel(m.laneModel(1))))
		if m.fanOutLane(1) == store.LaneCloud {
			headB = fmt.Sprintf("%s %s", stylePillCld.Render("LANE B · CLOUD"), styleMuted.Render(shortModel(m.status.CloudModel)))
		}
		headA = fitLine(headA, m.vpA.Width)
		headB = fitLine(headB, m.vpB.Width)

		if m.effectiveStacked() && !sidebarOpen {
			ruleW := max(10, m.width)
			actA := m.focus == focusComposer && (m.target == targetA || m.target == targetBoth)
			actB := m.focus == focusComposer && (m.target == targetB || m.target == targetBoth)
			divA := renderLaneBanner("LANE A", m.fanOutLane(0), shortModel(m.laneModel(0)), shortModel(m.status.CloudModel), ruleW, actA)
			divB := renderLaneBanner("LANE B", m.fanOutLane(1), shortModel(m.laneModel(1)), shortModel(m.status.CloudModel), ruleW, actB)
			botRule := renderBottomCordon(ruleW)
			panes = append(panes, divA+"\n"+trimViewportLines(m.vpA.View())+"\n"+divB+"\n"+trimViewportLines(m.vpB.View())+"\n"+botRule)
		} else {
			stA, stB := stylePane, stylePane
			if m.focus == focusComposer && (m.target == targetA || m.target == targetBoth) {
				stA = stylePaneAct
			}
			if m.focus == focusComposer && (m.target == targetB || m.target == targetBoth) {
				stB = stylePaneAct
			}
			if m.effectiveStacked() {
				topBox := stA.Width(m.vpA.Width + 2).Height(m.vpA.Height + 1).Render(headA + "\n" + m.vpA.View())
				botBox := stB.Width(m.vpB.Width + 2).Height(m.vpB.Height + 1).Render(headB + "\n" + m.vpB.View())
				panes = append(panes, lipgloss.JoinVertical(lipgloss.Left, topBox, botBox))
			} else {
				colA := stA.Width(m.vpA.Width + 2).Height(bodyH - 2).Render(headA + "\n" + m.vpA.View())
				colB := stB.Width(m.vpB.Width + 2).Height(bodyH - 2).Render(headB + "\n" + m.vpB.View())
				panes = append(panes, colA, colB)
			}
		}
	} else {
		laneTag := stylePillLoc.Render("LOCAL · " + shortModel(m.laneModel(0)))
		if m.activeThread != nil && m.activeThread.ActiveLane == store.LaneCloud {
			laneTag = stylePillCld.Render("CLOUD · " + shortModel(m.status.CloudModel))
		}
		laneTag = fitLine(laneTag, m.vpA.Width)
		if !sidebarOpen {
			ruleW := max(10, m.width)
			laneKind := store.LaneLocal
			if m.activeThread != nil && m.activeThread.ActiveLane == store.LaneCloud {
				laneKind = store.LaneCloud
			}
			topRule := renderLaneBanner("SINGLE", laneKind, shortModel(m.laneModel(0)), shortModel(m.status.CloudModel), ruleW, m.focus == focusComposer)
			botRule := renderBottomCordon(ruleW)
			panes = append(panes, topRule+"\n"+trimViewportLines(m.vpA.View())+"\n"+botRule)
		} else {
			stMain := stylePane
			if m.focus == focusComposer {
				stMain = stylePaneAct
			}
			panes = append(panes, stMain.Width(m.vpA.Width+2).Height(bodyH-2).Render(laneTag+"\n"+m.vpA.View()))
		}
	}

	if len(panes) == 1 {
		return panes[0]
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, panes...)
}

func (m *model) renderComposerBar() string {
	targetBadge := stylePillLoc.Render("LOCAL")
	if m.isFanOut() {
		switch m.target {
		case targetA:
			targetBadge = stylePillLoc.Render("LANE A")
		case targetB:
			targetBadge = stylePillLoc.Render("LANE B")
		default:
			targetBadge = stylePillFan.Render("⑂ A+B")
		}
	} else if m.activeThread != nil && m.activeThread.ActiveLane == store.LaneCloud {
		targetBadge = stylePillCld.Render("CLOUD")
	}
	if m.streaming {
		laneLbl := "LOCAL"
		if m.streamLane == "a" {
			laneLbl = "LANE A"
		} else if m.streamLane == "b" {
			laneLbl = "LANE B"
		}
		tpsStr := ""
		if elapsed := time.Since(m.streamStart).Seconds(); elapsed > 0.3 && m.streamChars > 8 {
			tpsStr = fmt.Sprintf(" · ~%.0f tok/s", (float64(m.streamChars)/4.0)/elapsed)
		}
		targetBadge = stylePillWarn.Render("● STREAM " + laneLbl + tpsStr + " · Esc:Stop")
	}
	return styleBar.Width(m.width).Render(fitLine(fmt.Sprintf("[%s] %s", targetBadge, m.input.View()), max(16, m.width-2)))
}
