package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/sysmon"
)

var (
	dashSpinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	sparkBlocks    = []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
)

type swarmState struct {
	vp           viewport.Model
	standalone   bool
	tickGen      uint64
	spin         int
	fetching     bool
	feedInit     bool
	loadHist     []int
	ev           dashEventSummary
	burstRunning bool
	burstID      uint64
	burstDoneCh  chan uint64
}

type dashTickMsg struct {
	gen uint64
}

type swarmDashDataMsg struct {
	activeJobs     []store.ActiveJob
	activeJobsOK   bool
	stats          store.Stats
	statsOK        bool
	swarm          muxalgo.SwarmSnapshot
	localAvailable bool
	localWorkers   []orchestrator.WorkerPoolStatus
	statusOK       bool
	metrics        sysmon.Metrics
	ev             dashEventSummary
}

func dashTickCmd(gen uint64) tea.Cmd {
	return tea.Tick(250*time.Millisecond, func(_ time.Time) tea.Msg {
		return dashTickMsg{gen: gen}
	})
}

func fetchSwarmDashCmd(orch *orchestrator.Orchestrator) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var msg swarmDashDataMsg
		st := orch.StatusCached(ctx, 2*time.Second)
		msg.statusOK = true
		msg.localAvailable = st.LocalAvailable
		msg.localWorkers = st.LocalWorkers
		msg.swarm = st.Swarm
		msg.activeJobs = st.ActiveJobs
		msg.activeJobsOK = true
		if db := orch.Store(); db != nil {
			if qs, err := db.QuickStats(ctx); err == nil {
				msg.stats = qs
				msg.statsOK = true
			}
		}
		msg.metrics = sysmon.CollectCached(1 * time.Second)
		msg.ev = summarizeEventRecords(orchestrator.ReadRecentEventRecords(50))
		return msg
	}
}

func updateSwarmPolicyCmd(orch *orchestrator.Orchestrator, guard *bool, maxConcurrent *int, ramCeilingPct *int, toast string) tea.Cmd {
	return func() tea.Msg {
		_, err := orch.UpdateSwarmPolicy(guard, maxConcurrent, ramCeilingPct)
		return configSavedMsg{
			toast:        toast,
			err:          err,
			refreshSwarm: true,
		}
	}
}

type dashEventSummary struct {
	Total      int
	CacheHits  int
	Errors     int
	AvgTTFTMs  int64
	TTFTSeries []int64
	ColorLines []string
}

// RunDashboard launches the standalone full-screen live Swarm Telemetry Dashboard (`ionmux dash`).
func RunDashboard(orch *orchestrator.Orchestrator) error {
	m := newModel(orch, true)
	defer m.shutdown()
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m *model) swarmLayoutDims() (innerW, halfW, rightW, vpW, vpH int, compact bool) {
	w := m.width
	if w <= 0 {
		w = 80
	}
	h := m.height
	if h <= 0 {
		h = 24
	}
	// Each bordered box adds 2 chars of border width; keep total rendered width strictly <= w.
	innerW = min(120, max(36, w-2))
	halfW = max(16, (innerW-5)/2)
	rightW = max(16, innerW-5-halfW)
	compact = h < 31
	vpW = max(24, innerW-4)
	// Header(3) + Row1(7) + Row2(5 compact / 7 full) + FlowBar(0 compact / 3 full) + Footer(1) + LogBox chrome(3).
	if compact {
		vpH = max(1, h-19)
	} else {
		vpH = max(2, h-24)
	}
	return innerW, halfW, rightW, vpW, vpH, compact
}

func (m *model) syncSwarmVPSize() {
	_, _, _, vpW, vpH, _ := m.swarmLayoutDims()
	m.swarm.vp.Width = vpW
	m.swarm.vp.Height = vpH
}

func (m *model) openSwarmOverlay() tea.Cmd {
	_, _, _, vpW, vpH, _ := m.swarmLayoutDims()
	m.swarm.vp = viewport.New(vpW, vpH)
	m.swarm.feedInit = false
	m.swarm.fetching = true
	m.focus = focusSwarm
	m.input.Blur()
	m.swarm.tickGen++
	return tea.Batch(dashTickCmd(m.swarm.tickGen), fetchSwarmDashCmd(m.orch), refreshSyncCmd(m.orch, true, m.dbOpSeq, "", ""))
}

func (m *model) applySwarmDashData(msg swarmDashDataMsg) {
	m.swarm.fetching = false
	if msg.statusOK {
		m.status.LocalAvailable = msg.localAvailable
		m.status.LocalWorkers = msg.localWorkers
	}
	if msg.activeJobsOK {
		m.status.ActiveJobs = msg.activeJobs
	}
	if msg.statsOK {
		m.stats = msg.stats
	}
	m.status.Swarm = msg.swarm
	m.metrics = msg.metrics
	m.swarm.ev = msg.ev

	loadVal := len(m.status.ActiveJobs)
	if loadVal == 0 {
		loadVal = m.status.Swarm.Active + m.status.Swarm.Queued
	}
	m.swarm.loadHist = append(m.swarm.loadHist, loadVal)
	if len(m.swarm.loadHist) > 28 {
		m.swarm.loadHist = m.swarm.loadHist[len(m.swarm.loadHist)-28:]
	}

	// Preserve scroll offset when the user scrolled up to inspect older events;
	// only auto-follow the bottom if already at the bottom (or on initial load).
	wasAtBottom := !m.swarm.feedInit || m.swarm.vp.AtBottom()
	m.swarm.feedInit = true
	if len(m.swarm.ev.ColorLines) == 0 {
		m.swarm.vp.SetContent(styleMuted.Render("Standing by. Press 'b' to fire a 6-job test swarm, 'w' for Web Dash, or run `ionmux bench`."))
	} else {
		m.swarm.vp.SetContent(strings.Join(m.swarm.ev.ColorLines, "\n"))
		if wasAtBottom {
			m.swarm.vp.GotoBottom()
		}
	}
}

func (m *model) triggerDashboardTestSwarm() {
	if m.swarm.burstRunning {
		m.setToast("Test swarm already running...")
		return
	}
	if !m.status.LocalAvailable {
		m.setToast("Local GPU engine offline: start MLX/vLLM/Ollama first")
		return
	}
	m.swarm.burstID++
	burstID := m.swarm.burstID
	doneCh := m.swarm.burstDoneCh
	n, started := m.orch.StartTestBurst("Dash", 6, func() {
		select {
		case doneCh <- burstID:
		default:
		}
	})
	if !started {
		m.setToast("A test swarm burst is already running")
		return
	}
	m.swarm.burstRunning = true
	m.setToast(fmt.Sprintf("Firing %d-job live swarm burst...", n))
}

func (m *model) updateSwarmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+x", "q":
		if m.swarm.standalone {
			m.cancelActiveStream()
			return m, tea.Quit
		}
		m.focus = focusComposer
		m.input.Focus()
		return m, nil
	case "b":
		m.triggerDashboardTestSwarm()
		return m, nil
	case "K":
		m.swarm.burstID++
		m.swarm.burstRunning = false
		m.setToast("Sending swarm kill signal...")
		return m, cancelAllLocalCmd(m.orch)
	case "w":
		return m, m.openWebUI()
	case "g":
		next := !m.orch.Config().SwarmGuardEnabled
		return m, updateSwarmPolicyCmd(m.orch, &next, nil, nil, "Updated Swarm Guard (saved)")
	case "+", "=":
		cur := m.orch.Config().SwarmMaxConcurrent
		next := min(config.SwarmMaxConcurrentCap, cur+1)
		return m, updateSwarmPolicyCmd(m.orch, nil, &next, nil, "")
	case "-", "_":
		cur := m.orch.Config().SwarmMaxConcurrent
		next := max(0, cur-1)
		return m, updateSwarmPolicyCmd(m.orch, nil, &next, nil, "")
	case "0":
		zero := 0
		return m, updateSwarmPolicyCmd(m.orch, nil, &zero, nil, "Swarm concurrency set to Auto (hardware math)")
	case "[":
		cur := m.orch.Config().SwarmRAMCeilingPct
		next := max(config.SwarmMinRAMCeiling, cur-5)
		return m, updateSwarmPolicyCmd(m.orch, nil, nil, &next, "")
	case "]":
		cur := m.orch.Config().SwarmRAMCeilingPct
		next := min(config.SwarmMaxRAMCeiling, cur+5)
		return m, updateSwarmPolicyCmd(m.orch, nil, nil, &next, "")
	case "r":
		m.swarm.fetching = true
		return m, tea.Batch(fetchSwarmDashCmd(m.orch), refreshSyncCmd(m.orch, true, m.dbOpSeq, "", ""))
	case "up", "k":
		m.swarm.vp.LineUp(1)
	case "down", "j":
		m.swarm.vp.LineDown(1)
	case "pgup", "ctrl+u":
		m.swarm.vp.HalfPageUp()
	case "pgdown", "ctrl+d":
		m.swarm.vp.HalfPageDown()
	}
	return m, nil
}

type swarmRenderCtx struct {
	w, h, innerW, halfW, rightW int
	compactH                    bool
	cfg                         config.Config
	sw                          muxalgo.SwarmSnapshot
	jobs                        []store.ActiveJob
	busyPools                   map[string]int
	runCount, queueCount        int
	memPct                      float64
	memLabel                    string
}

func (m *model) buildSwarmRenderCtx() swarmRenderCtx {
	w, h := m.width, m.height
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}
	innerW, halfW, rightW, _, _, compactH := m.swarmLayoutDims()
	sw := m.status.Swarm
	jobs := m.status.ActiveJobs
	runCount, queueCount := 0, 0
	busyPools := map[string]int{}
	for _, j := range jobs {
		if j.State == "running" {
			runCount++
			busyPools[j.WorkerPool]++
		} else {
			queueCount++
		}
	}
	if runCount == 0 && sw.Active > 0 {
		runCount = sw.Active
	}
	if queueCount == 0 && sw.Queued > 0 {
		queueCount = sw.Queued
	}
	memPct := m.metrics.RAMPercent
	memLabel := fmt.Sprintf("%.1f/%.0fG", m.metrics.UsedRAMGB, m.metrics.TotalRAMGB)
	if !m.metrics.UnifiedMemory && m.metrics.VRAMPercent > 0 {
		memPct = m.metrics.VRAMPercent
		memLabel = fmt.Sprintf("%.1f/%.0fG VRAM", m.metrics.UsedVRAMGB, m.metrics.TotalVRAMGB)
	}
	return swarmRenderCtx{
		w: w, h: h, innerW: innerW, halfW: halfW, rightW: rightW, compactH: compactH,
		cfg: m.orch.Config(), sw: sw, jobs: jobs, busyPools: busyPools,
		runCount: runCount, queueCount: queueCount, memPct: memPct, memLabel: memLabel,
	}
}

func (m *model) renderSwarmModal() string {
	rc := m.buildSwarmRenderCtx()

	exitHint := "Esc/Ctrl+X:Back"
	if m.swarm.standalone {
		exitHint = "q/Ctrl+Q:Quit"
	}
	footerText := truncateRunes("b:6x Swarm  K:Kill  w:Web  g:Guard  +/-:Slots  0:Auto  [/]:RAM%  j/k:Scroll  "+exitHint, max(20, rc.w-2))
	footer := styleFooter.Render(footerText)

	var sections []string
	sections = append(sections, m.renderSwarmHeader(rc))
	if !rc.compactH {
		sections = append(sections, m.renderSwarmFlowBar(rc))
	}
	sections = append(sections, m.renderSwarmMetricsRow(rc), m.renderSwarmPoolsRow(rc))

	usedH := lipgloss.Height(footer)
	for _, sec := range sections {
		usedH += lipgloss.Height(sec)
	}
	if remH := rc.h - usedH; remH >= 4 {
		sections = append(sections, m.renderSwarmFeedBox(rc, remH))
	}
	sections = append(sections, footer)

	out := lipgloss.JoinVertical(lipgloss.Left, sections...)
	lines := strings.Split(out, "\n")
	if len(lines) > rc.h {
		lines = append(lines[:rc.h-1], lines[len(lines)-1])
	}
	for i := range lines {
		if lipgloss.Width(lines[i]) > rc.w {
			lines[i] = fitLine(lines[i], rc.w)
		}
	}
	return strings.Join(lines, "\n")
}

func (m *model) renderSwarmHeader(rc swarmRenderCtx) string {
	spin := styleMuted.Render("○ IDLE")
	if rc.runCount > 0 || rc.queueCount > 0 || m.swarm.burstRunning {
		frame := dashSpinFrames[m.swarm.spin%len(dashSpinFrames)]
		spin = stylePillLoc.Render(fmt.Sprintf("%s LIVE %d RUN · %d Q", frame, rc.runCount, rc.queueCount))
	}
	guardBadge := stylePillLoc.Render("GUARD ON")
	if !rc.sw.Enabled {
		guardBadge = stylePillWarn.Render("GUARD OFF")
	}

	brakeLabel := strings.ToUpper(rc.sw.BrakeReason)
	brakeStyle := stylePillLoc
	brakeArmed := rc.cfg.SwarmGuardEnabled && rc.sw.HardwareTier != "remote" && rc.memPct >= rc.sw.RAMCeilingPct
	if brakeArmed && (rc.sw.BrakeReason == "nominal" || rc.sw.BrakeReason == "manual-cap") {
		brakeLabel = "RAM-BRAKE ARMED (1x)"
		brakeStyle = stylePillHot
	} else if rc.sw.BrakeReason == "ram-pressure" || rc.sw.BrakeReason == "ttft-spike" || rc.sw.BrakeReason == "error-brake" {
		brakeStyle = stylePillHot
	} else if rc.sw.BrakeReason == "guard-off" || rc.sw.BrakeReason == "manual-cap" {
		brakeStyle = stylePillWarn
	}

	toastPart := ""
	if t := m.activeToastLine(max(12, rc.innerW/3)); t != "" {
		toastPart = "  " + t
	}
	hdrLine := fitLine(fmt.Sprintf("%s %s │ %s │ %s %s%s",
		styleBrand.Render("⑂ IONMUX"),
		styleSubBrand.Render("// SWARM"),
		spin,
		guardBadge,
		brakeStyle.Render(brakeLabel),
		toastPart,
	), rc.innerW-4)
	return styleHeader.Width(rc.innerW).Render(hdrLine)
}

func (m *model) renderSwarmFlowBar(rc swarmRenderCtx) string {
	wireW := max(6, min(14, (rc.innerW-52)/2))
	wire1 := renderAnimatedWire(wireW, m.swarm.spin, rc.runCount+rc.queueCount > 0, stylePillFan)
	wire2 := renderAnimatedWire(wireW, m.swarm.spin+3, rc.runCount > 0, stylePillLoc)
	srcBox := styleMuted.Render("[ORCH·MCP·BENCH]")
	if rc.runCount+rc.queueCount > 0 {
		srcBox = stylePillCld.Render(fmt.Sprintf("[⚡ %d IN-FLIGHT]", rc.runCount+rc.queueCount))
	}
	gateBox := styleBrand.Render(fmt.Sprintf("⑂ AIMD %d/%d", rc.runCount, rc.sw.Window))
	if rc.queueCount > 0 {
		gateBox += " " + stylePillWarn.Render(fmt.Sprintf("◷ Q:%d", rc.queueCount))
	}
	gpuBox := styleMuted.Render("[○ GPU IDLE]")
	if rc.runCount > 0 {
		gpuBox = stylePillLoc.Render(fmt.Sprintf("[⚡ %d ACTIVE]", rc.runCount))
	} else if m.status.LocalAvailable {
		gpuBox = stylePillLoc.Render("[● GPU READY]")
	}
	return stylePane.Width(rc.innerW).Padding(0, 1).Render(
		fitLine(fmt.Sprintf(" %s %s %s %s %s", srcBox, wire1, gateBox, wire2, gpuBox), rc.innerW-4),
	)
}

func (m *model) renderSwarmMetricsRow(rc swarmRenderCtx) string {
	cardLInner := max(14, rc.halfW-4)
	cardRInner := max(14, rc.rightW-4)
	barW := max(6, min(18, cardLInner-24))
	memBar := renderMeterBar(rc.memPct, rc.sw.RAMCeilingPct, barW)
	slotBar := renderSlotDots(rc.runCount, rc.sw.Window, rc.sw.MaxWindow)
	capMode := fmt.Sprintf("Auto (max %d)", rc.sw.MaxWindow)
	if rc.cfg.SwarmMaxConcurrent > 0 {
		capMode = fmt.Sprintf("Manual %d", rc.cfg.SwarmMaxConcurrent)
	}
	gpuLbl := m.metrics.GPUName
	if gpuLbl == "" {
		gpuLbl = rc.sw.HardwareTier
	}

	var leftTop strings.Builder
	leftTop.WriteString(fitLine(stylePillCld.Render("SILICON & AIMD"), cardLInner) + "\n")
	leftTop.WriteString(fitLine(fmt.Sprintf("GPU:   %s %s", truncateRunes(gpuLbl, max(10, cardLInner-18)), styleMuted.Render("["+rc.sw.HardwareTier+"]")), cardLInner) + "\n")
	leftTop.WriteString(fitLine(fmt.Sprintf("Mem:   %s %3.0f%% %s", memBar, rc.memPct, styleMuted.Render(rc.memLabel)), cardLInner) + "\n")
	leftTop.WriteString(fitLine(fmt.Sprintf("Slots: %s %s", slotBar, styleMuted.Render(capMode)), cardLInner) + "\n")
	leftTop.WriteString(fitLine(fmt.Sprintf("Limit: Q %d/%d · Brake>=%.0f%% · L %s", rc.queueCount, rc.sw.MaxQueue, rc.sw.RAMCeilingPct, m.metrics.Load1m), cardLInner))

	ev := m.swarm.ev
	cachePct := 0.0
	if ev.Total > 0 {
		cachePct = float64(ev.CacheHits) * 100.0 / float64(ev.Total)
	}
	sparkW := max(8, min(24, cardRInner-22))
	loadSpark := renderSparkline(m.swarm.loadHist, sparkW)
	ttftSpark := renderSparkline(ev.TTFTSeries, sparkW)

	var rightTop strings.Builder
	rightTop.WriteString(fitLine(stylePillCld.Render("TELEMETRY & SPARKLINES"), cardRInner) + "\n")
	rightTop.WriteString(fitLine(fmt.Sprintf("Load: %s %s", stylePillFan.Render(loadSpark), styleMuted.Render(fmt.Sprintf("(now %d)", rc.runCount+rc.queueCount))), cardRInner) + "\n")
	rightTop.WriteString(fitLine(fmt.Sprintf("TTFT: %s %s", stylePillLoc.Render(ttftSpark), styleMuted.Render(fmt.Sprintf("(avg %dms)", ev.AvgTTFTMs))), cardRInner) + "\n")
	rightTop.WriteString(fitLine(fmt.Sprintf("Log:  %d jobs · %d cache (%.0f%%) · %d err", ev.Total, ev.CacheHits, cachePct, ev.Errors), cardRInner) + "\n")
	rightTop.WriteString(fitLine(fmt.Sprintf("AIMD: Adm %d · Thr %d · Rej %d", rc.sw.TotalAdmitted, rc.sw.TotalThrottled, rc.sw.TotalRejected), cardRInner))

	cardL1 := stylePane.Width(rc.halfW).Padding(0, 1).Render(leftTop.String())
	cardR1 := stylePane.Width(rc.rightW).Padding(0, 1).Render(rightTop.String())
	return lipgloss.JoinHorizontal(lipgloss.Top, cardL1, " ", cardR1)
}

func (m *model) renderSwarmPoolsRow(rc swarmRenderCtx) string {
	cardLInner := max(14, rc.halfW-4)
	cardRInner := max(14, rc.rightW-4)
	maxListRows := 4
	if rc.compactH {
		maxListRows = 2
	}

	var leftMid strings.Builder
	leftMid.WriteString(fitLine(stylePillCld.Render(fmt.Sprintf("GPU POOLS (%d)", len(m.status.LocalWorkers))), cardLInner) + "\n")
	if len(m.status.LocalWorkers) == 0 {
		leftMid.WriteString(fitLine(styleMuted.Render("No local worker pools detected."), cardLInner))
	} else {
		for i, wp := range m.status.LocalWorkers {
			if i >= maxListRows {
				break
			}
			led := styleMuted.Render("○ OFF ")
			if wp.Available {
				if rc.busyPools[wp.ID] > 0 {
					led = stylePillWarn.Render("⚡ BUSY")
				} else {
					led = stylePillLoc.Render("● LIVE")
				}
			}
			leftMid.WriteString(fitLine(fmt.Sprintf("%s %-11s %s",
				led,
				truncateRunes(wp.ID, 11),
				truncateRunes(shortModel(wp.Model), max(8, cardLInner-20)),
			), cardLInner) + "\n")
		}
	}

	var rightMid strings.Builder
	rightMid.WriteString(fitLine(stylePillCld.Render(fmt.Sprintf("LIVE QUEUE (%d)", len(rc.jobs))), cardRInner) + "\n")
	if len(rc.jobs) == 0 {
		rightMid.WriteString(fitLine(styleMuted.Render("Idle across tui/web/mcp/bench."), cardRInner) + "\n")
		rightMid.WriteString(fitLine(styleMuted.Render("Press 'b' for 6-job test swarm."), cardRInner))
	} else {
		for i, j := range rc.jobs {
			if i >= maxListRows {
				rightMid.WriteString(fitLine(styleMuted.Render(fmt.Sprintf("... +%d more", len(rc.jobs)-maxListRows)), cardRInner))
				break
			}
			badge := stylePillWarn.Render("◷ Q")
			if j.State == "running" {
				frame := dashSpinFrames[(m.swarm.spin+i)%len(dashSpinFrames)]
				badge = stylePillLoc.Render(frame + " R")
			}
			el := time.Since(j.StartedAt).Round(100 * time.Millisecond)
			rightMid.WriteString(fitLine(fmt.Sprintf("%s [%s] %s %s",
				badge,
				strings.ToUpper(truncateRunes(j.Source, 4)),
				formatShortDur(el),
				styleMuted.Render(j.PromptPreview),
			), cardRInner) + "\n")
		}
	}

	row2H := maxListRows + 1
	cardL2 := stylePane.Width(rc.halfW).Height(row2H).Padding(0, 1).Render(strings.TrimRight(leftMid.String(), "\n"))
	cardR2 := stylePane.Width(rc.rightW).Height(row2H).Padding(0, 1).Render(strings.TrimRight(rightMid.String(), "\n"))
	return lipgloss.JoinHorizontal(lipgloss.Top, cardL2, " ", cardR2)
}

func (m *model) renderSwarmFeedBox(rc swarmRenderCtx, remH int) string {
	vpLines := strings.Split(m.swarm.vp.View(), "\n")
	maxVPLines := max(1, remH-3)
	if len(vpLines) > maxVPLines {
		vpLines = vpLines[:maxVPLines]
	}
	for i := range vpLines {
		vpLines[i] = fitLine(vpLines[i], rc.innerW-4)
	}
	return stylePane.Width(rc.innerW).Padding(0, 1).Render(
		fitLine(stylePillCld.Render("LIVE DELEGATION FEED (~/.ionmux/events.log)"), rc.innerW-4) + "\n" + strings.Join(vpLines, "\n"),
	)
}

func renderAnimatedWire(width, tick int, active bool, st lipgloss.Style) string {
	if !active {
		return styleMuted.Render(strings.Repeat("─", width) + "▸")
	}
	pos := tick % width
	var b strings.Builder
	for i := 0; i < width; i++ {
		if i == pos || i == (pos+width/2)%width {
			b.WriteString(st.Render("▶"))
		} else {
			b.WriteString(styleMuted.Render("━"))
		}
	}
	b.WriteString(st.Render("▶"))
	return b.String()
}

func renderMeterBar(pct, ceiling float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(pct / 100.0 * float64(width))
	if filled > width {
		filled = width
	}
	st := stylePillLoc
	if pct >= ceiling {
		st = stylePillHot
	} else if pct >= ceiling-10 {
		st = stylePillWarn
	}
	return st.Render(strings.Repeat("█", filled)) + styleMuted.Render(strings.Repeat("░", width-filled))
}

func renderSlotDots(active, window, maxWindow int) string {
	if maxWindow < 1 {
		maxWindow = 1
	}
	if maxWindow > 8 {
		maxWindow = 8
	}
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < maxWindow; i++ {
		switch {
		case i < active:
			b.WriteString(stylePillWarn.Render("●"))
		case i < window:
			b.WriteString(stylePillLoc.Render("○"))
		default:
			b.WriteString(styleMuted.Render("·"))
		}
	}
	b.WriteString("] ")
	b.WriteString(fmt.Sprintf("%d/%d", window, maxWindow))
	return b.String()
}

func renderSparkline[T ~int | ~int64](vals []T, width int) string {
	if len(vals) == 0 {
		return strings.Repeat("▁", min(10, width))
	}
	if len(vals) > width {
		vals = vals[len(vals)-width:]
	}
	var maxV T = 1
	for _, v := range vals {
		if v > maxV {
			maxV = v
		}
	}
	var b strings.Builder
	scale := int64(len(sparkBlocks) - 1)
	for _, v := range vals {
		idx := int((int64(v) * scale) / int64(maxV))
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sparkBlocks) {
			idx = len(sparkBlocks) - 1
		}
		b.WriteRune(sparkBlocks[idx])
	}
	return b.String()
}

func formatShortDur(d time.Duration) string {
	if d < 0 {
		return "0.0s"
	}
	if d < 10*time.Second {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func summarizeEventRecords(recs []orchestrator.EventRecord) dashEventSummary {
	var out dashEventSummary
	var ttftSum, ttftN int64

	for _, rec := range recs {
		out.Total++
		if rec.CacheHit {
			out.CacheHits++
		}
		if rec.Error != "" {
			out.Errors++
		}
		if rec.TTFTMs > 0 {
			ttftSum += rec.TTFTMs
			ttftN++
			out.TTFTSeries = append(out.TTFTSeries, rec.TTFTMs)
		}

		var badge string
		switch {
		case rec.Error != "":
			badge = stylePillHot.Render("[ERR]  ")
		case rec.CacheHit:
			badge = stylePillLoc.Render("[CACHE]")
		case rec.Lane == "cloud":
			badge = stylePillCld.Render("[CLOUD]")
		default:
			badge = stylePillFan.Render("[LOCAL]")
		}
		pool := rec.Provider
		if pool == "" {
			pool = rec.Lane
		}
		mod := shortModel(rec.Model)
		if mod == "" {
			mod = "-"
		}
		tail := fmt.Sprintf("TTFT %4dms · Total %5dms", rec.TTFTMs, rec.TotalMs)
		if rec.Error != "" {
			tail += " · " + stylePillHot.Render(truncateRunes(rec.Error, 36))
		}
		out.ColorLines = append(out.ColorLines, fmt.Sprintf("%s %s %-12s %-24s %s",
			styleMuted.Render(rec.TimeShort), badge, truncateRunes(pool, 12), truncateRunes(mod, 24), tail))
	}
	if ttftN > 0 {
		out.AvgTTFTMs = ttftSum / ttftN
	}
	return out
}
