package tui

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/browser"
	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/server"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/sysmon"
	"github.com/espresso20/ionmux/internal/updater"
)

type focusMode int

const (
	focusComposer focusMode = iota
	focusSidebar
	focusConfig
	focusAgent
	focusSwarm
	focusDoctor
	focusHelp
)

var (
	orchProviders = []string{"cli-agy", "cli-claude", "cli-codex", "cli-gemini", "gemini", "anthropic", "openai", "local"}
	cfgTabNames   = []string{"Main", "Gemini", "Anthropic", "OpenAI", "Local", "MCP"}
)

type sendTarget int

const (
	targetBoth sendTarget = iota
	targetA
	targetB
)

type streamDeltaMsg struct {
	gen  uint64
	lane string // "single" | "a" | "b"
	text string
}

type streamDoneMsg struct {
	gen       uint64
	lane      string
	outcome   orchestrator.TurnOutcome
	err       error
	nextLaneB string // non-empty when broadcasting A -> B
	promptB   string
	retryB    bool
}

type streamEvent struct {
	delta *streamDeltaMsg
	done  *streamDoneMsg
}

type syncTickMsg time.Time

type syncDataMsg struct {
	dbSeq        uint64
	status       *orchestrator.Status
	stats        store.Stats
	statsOK      bool
	metrics      sysmon.Metrics
	threads      []store.Thread
	threadsOK    bool
	activeJobs   []store.ActiveJob
	activeJobsOK bool
	models       []orchestrator.ModelInfo
	modelsOK     bool
	activeID     string
	peerID       string
	msgsA        []store.Message
	msgsB        []store.Message
	msgsOK       bool
}

type updateCheckMsg struct {
	res updater.CheckResult
	err error
}

type configSavedMsg struct {
	toast        string
	err          error
	closeConfig  bool
	refreshSwarm bool
}

type swarmKilledMsg struct {
	canceled int
}

type webUIOpenedMsg struct {
	srv   *http.Server
	toast string
}

type dbReloadedMsg struct {
	seq                 uint64
	stats               store.Stats
	threads             []store.Thread
	activeThread        *store.Thread
	peerThread          *store.Thread
	msgsA               []store.Message
	msgsB               []store.Message
	resetTarget         bool
	relayout            bool
	allowWhileStreaming bool
	toast               string
	err                 error
}

type threadLoadedMsg struct {
	seq          uint64
	thread       store.Thread
	peerThread   *store.Thread
	msgsA        []store.Message
	msgsB        []store.Message
	closeSidebar bool
	toast        string
	err          error
}

type model struct {
	orch *orchestrator.Orchestrator

	width  int
	height int

	showSidebar   bool
	stackedFanOut bool
	mouseCapture  bool
	focus         focusMode
	target        sendTarget

	status   orchestrator.Status
	stats    store.Stats
	metrics  sysmon.Metrics
	models   []orchestrator.ModelInfo
	modelIdx [2]int

	threads       []store.Thread
	selThread     int
	sidebarOffset int

	activeThread *store.Thread
	peerThread   *store.Thread
	msgsA        []store.Message
	msgsB        []store.Message

	vpA   viewport.Model
	vpB   viewport.Model
	input textinput.Model

	streaming    bool
	streamGen    uint64
	dbOpSeq      uint64
	streamLane   string
	streamStart  time.Time
	streamChars  int
	streamBufA   string
	streamBufB   string
	cancelStream context.CancelFunc
	streamCh     chan streamEvent
	toast        string
	toastUntil   time.Time
	tickCount    int

	// Grouped modal overlay states
	cfg    cfgState
	doctor doctorState
	help   helpState
	swarm  swarmState
	agent  agentState

	// Optional in-process Web UI server started via Ctrl+W / Swarm 'w'
	webSrv *http.Server
}

// Run launches the interactive Bubble Tea terminal UI.
// Mouse capture is OFF by default so native terminal drag-select & Cmd+C/Ctrl+C
// work out of the box; press Ctrl+E anytime to toggle mouse click/wheel mode.
func Run(orch *orchestrator.Orchestrator) error {
	m := newModel(orch, false)
	defer m.shutdown()
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m *model) cancelActiveStream() {
	if m.cancelStream != nil {
		m.cancelStream()
		m.cancelStream = nil
	}
}

func (m *model) shutdown() {
	m.cancelActiveStream()
	if m.webSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = m.webSrv.Shutdown(shutCtx)
		cancel()
		m.webSrv = nil
	}
}

func filterLocalModels(all []orchestrator.ModelInfo) []orchestrator.ModelInfo {
	var out []orchestrator.ModelInfo
	for _, mi := range all {
		if mi.Lane == store.LaneLocal {
			out = append(out, mi)
		}
	}
	return out
}

func newModel(orch *orchestrator.Orchestrator, dashStandalone bool) *model {
	ti := textinput.New()
	ti.Placeholder = "Type prompt and press Enter (Tab to switch focus/target)..."
	ti.Focus()
	ti.CharLimit = 8192

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m := &model{
		orch:          orch,
		showSidebar:   false,
		stackedFanOut: true,
		mouseCapture:  false,
		focus:         focusComposer,
		target:        targetBoth,
		status:        orch.Status(ctx),
		input:         ti,
		vpA:           viewport.New(60, 20),
		vpB:           viewport.New(60, 20),
		swarm: swarmState{
			standalone:  dashStandalone,
			vp:          viewport.New(76, 5),
			burstDoneCh: make(chan uint64, 4),
		},
	}
	if dashStandalone {
		m.focus = focusSwarm
		m.input.Blur()
		return m
	}
	m.models = filterLocalModels(orch.AvailableModels(ctx))
	if len(m.models) > 1 {
		m.modelIdx = [2]int{0, 1}
	}
	m.applyDBReloaded(loadDBSnapshot(ctx, orch, 0, "", false, false, false, ""))
	return m
}

func loadDBSnapshot(ctx context.Context, orch *orchestrator.Orchestrator, seq uint64, selectThreadID string, resetTarget, relayout, allowWhileStreaming bool, toast string) dbReloadedMsg {
	st := orch.Store()
	msg := dbReloadedMsg{
		seq:                 seq,
		resetTarget:         resetTarget,
		relayout:            relayout,
		allowWhileStreaming: allowWhileStreaming,
		toast:               toast,
	}
	if st == nil {
		return msg
	}
	msg.stats, _ = st.QuickStats(ctx)
	msg.threads, _ = st.ListThreads(ctx, 50)
	if len(msg.threads) == 0 {
		if thr, err := st.CreateThread(ctx, "Terminal Bench", store.LaneLocal); err == nil {
			msg.threads = []store.Thread{thr}
		}
	}
	if len(msg.threads) > 0 {
		picked := msg.threads[0]
		if selectThreadID != "" {
			for _, t := range msg.threads {
				if t.ID == selectThreadID {
					picked = t
					break
				}
			}
		}
		msg.activeThread = &picked
		msg.msgsA, _ = st.ListMessages(ctx, picked.ID, 200)
		if picked.PeerThreadID != "" {
			if peer, err := st.GetThread(ctx, picked.PeerThreadID); err == nil {
				msg.peerThread = &peer
			}
			msg.msgsB, _ = st.ListMessages(ctx, picked.PeerThreadID, 200)
		}
	}
	return msg
}

func reloadDBCmd(orch *orchestrator.Orchestrator, seq uint64, selectThreadID string, resetTarget, relayout, allowWhileStreaming bool, toast string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return loadDBSnapshot(ctx, orch, seq, selectThreadID, resetTarget, relayout, allowWhileStreaming, toast)
	}
}

func loadThreadMsgsCmd(orch *orchestrator.Orchestrator, seq uint64, thr store.Thread, closeSidebar bool, toast string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		st := orch.Store()
		msgsA, err := st.ListMessages(ctx, thr.ID, 200)
		if err != nil {
			return threadLoadedMsg{seq: seq, err: err}
		}
		out := threadLoadedMsg{
			seq:          seq,
			thread:       thr,
			msgsA:        msgsA,
			closeSidebar: closeSidebar,
			toast:        toast,
		}
		if thr.PeerThreadID != "" {
			if peer, perr := st.GetThread(ctx, thr.PeerThreadID); perr == nil {
				out.peerThread = &peer
			}
			out.msgsB, _ = st.ListMessages(ctx, thr.PeerThreadID, 200)
		}
		return out
	}
}

func createThreadCmd(orch *orchestrator.Orchestrator, seq uint64) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		t, err := orch.Store().CreateThread(ctx, fmt.Sprintf("Bench %s", time.Now().Format("15:04")), store.LaneLocal)
		if err != nil {
			return dbReloadedMsg{seq: seq, err: fmt.Errorf("Create thread error: %w", err)}
		}
		return loadDBSnapshot(ctx, orch, seq, t.ID, false, true, false, "Created thread: "+t.Title)
	}
}

func createFanOutCmd(orch *orchestrator.Orchestrator, seq uint64) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a, _, err := orch.Store().CreateFanOutPair(ctx, fmt.Sprintf("Fan-Out %s", time.Now().Format("15:04")))
		if err != nil {
			return dbReloadedMsg{seq: seq, err: fmt.Errorf("Create Fan-Out error: %w", err)}
		}
		return loadDBSnapshot(ctx, orch, seq, a.ID, true, true, false, "Created linked Fan-Out pair")
	}
}

func toggleLaneCmd(orch *orchestrator.Orchestrator, seq uint64, activeID, targetID, nextLane, toast string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := orch.Store().SetThreadLane(ctx, targetID, nextLane); err != nil {
			return dbReloadedMsg{seq: seq, err: fmt.Errorf("Switch lane error: %w", err)}
		}
		return loadDBSnapshot(ctx, orch, seq, activeID, false, false, false, toast)
	}
}

func deleteThreadCmd(orch *orchestrator.Orchestrator, seq uint64, delID, activeID, delTitle string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := orch.Store().DeleteThread(ctx, delID); err != nil {
			return dbReloadedMsg{seq: seq, err: fmt.Errorf("Delete thread error: %w", err)}
		}
		nextSel := activeID
		if activeID == delID {
			nextSel = ""
		}
		return loadDBSnapshot(ctx, orch, seq, nextSel, false, true, false, "Deleted: "+delTitle)
	}
}

func openReleaseURLCmd(releaseURL, latestVer string) tea.Cmd {
	return func() tea.Msg {
		if err := browser.Open(releaseURL); err != nil {
			return webUIOpenedMsg{toast: "Open release error: " + err.Error()}
		}
		return webUIOpenedMsg{toast: "Opened release page: " + latestVer}
	}
}

func checkUpdateCmd() tea.Cmd {
	return func() tea.Msg {
		res, err := updater.Check(context.Background(), updater.CurrentVersion())
		return updateCheckMsg{res: res, err: err}
	}
}

func updateConfigCmd(orch *orchestrator.Orchestrator, mut func(*config.Config) error, successToast string, closeConfig, refreshSwarm bool) tea.Cmd {
	return func() tea.Msg {
		_, err := orch.UpdateConfig(mut)
		return configSavedMsg{
			toast:        successToast,
			err:          err,
			closeConfig:  closeConfig,
			refreshSwarm: refreshSwarm,
		}
	}
}

func cancelAllLocalCmd(orch *orchestrator.Orchestrator) tea.Cmd {
	return func() tea.Msg {
		return swarmKilledMsg{canceled: orch.CancelAllLocal()}
	}
}

func openWebUICmd(orch *orchestrator.Orchestrator, hasExistingSrv bool) tea.Cmd {
	return func() tea.Msg {
		cfg := orch.Config()
		normAddr, err := browser.NormalizeLoopbackAddr(cfg.Addr)
		if err != nil {
			return webUIOpenedMsg{toast: "Invalid Swarm Dash addr: " + err.Error()}
		}
		openURL, err := browser.LoopbackURL(normAddr, "")
		if err != nil {
			return webUIOpenedMsg{toast: "Invalid Swarm Dash addr: " + err.Error()}
		}

		var startedSrv *http.Server
		if !hasExistingSrv {
			ln, lerr := net.Listen("tcp", normAddr)
			if lerr == nil {
				srv := server.New(orch)
				httpSrv := server.NewHTTPServer(normAddr, srv.Handler())
				startedSrv = httpSrv
				go func() { _ = httpSrv.Serve(ln) }()
				if oerr := browser.Open(openURL); oerr != nil {
					return webUIOpenedMsg{srv: startedSrv, toast: "Swarm Dash started at " + openURL + " (open manually: " + oerr.Error() + ")"}
				}
				return webUIOpenedMsg{srv: startedSrv, toast: "Started & opened Swarm Dash: " + openURL}
			}
			if !server.ProbeLoopbackTelemetry(context.Background(), normAddr) {
				return webUIOpenedMsg{toast: "Swarm Dash port busy (" + normAddr + "): " + lerr.Error()}
			}
		}
		if oerr := browser.Open(openURL); oerr != nil {
			return webUIOpenedMsg{toast: "Swarm Dash at " + openURL + " (open failed: " + oerr.Error() + ")"}
		}
		return webUIOpenedMsg{toast: "Opened Swarm Dash: " + openURL}
	}
}

func syncTickCmd() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
		return syncTickMsg(t)
	})
}

func refreshSyncCmd(orch *orchestrator.Orchestrator, includeStatus bool, dbSeq uint64, activeID, peerID string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		msg := syncDataMsg{
			dbSeq:    dbSeq,
			metrics:  sysmon.CollectCached(2 * time.Second),
			activeID: activeID,
			peerID:   peerID,
		}
		if includeStatus {
			s := orch.Status(ctx)
			msg.status = &s
			msg.models = filterLocalModels(orch.AvailableModels(ctx))
			msg.modelsOK = true
		}
		if st := orch.Store(); st != nil {
			if qs, err := st.QuickStats(ctx); err == nil {
				msg.stats = qs
				msg.statsOK = true
			}
			if thrs, err := st.ListThreads(ctx, 50); err == nil {
				msg.threads = thrs
				msg.threadsOK = true
			}
			if jobs, err := st.ListActiveJobs(ctx); err == nil {
				msg.activeJobs = jobs
				msg.activeJobsOK = true
			}
			if activeID != "" {
				if ma, err := st.ListMessages(ctx, activeID, 200); err == nil {
					msg.msgsA = ma
					msg.msgsOK = true
					if peerID != "" {
						if mb, perr := st.ListMessages(ctx, peerID, 200); perr == nil {
							msg.msgsB = mb
						}
					}
				}
			}
		}
		return msg
	}
}

func (m *model) activeThreadIDs() (string, string) {
	if m.activeThread == nil {
		return "", ""
	}
	return m.activeThread.ID, m.activeThread.PeerThreadID
}

func (m *model) Init() tea.Cmd {
	if m.swarm.standalone || m.focus == focusSwarm {
		m.swarm.tickGen++
		m.swarm.fetching = true
		return tea.Batch(textinput.Blink, syncTickCmd(), dashTickCmd(m.swarm.tickGen), fetchSwarmDashCmd(m.orch))
	}
	aid, pid := m.activeThreadIDs()
	return tea.Batch(textinput.Blink, syncTickCmd(), refreshSyncCmd(m.orch, false, m.dbOpSeq, aid, pid))
}

func (m *model) isFanOut() bool {
	return m.activeThread != nil && m.activeThread.PeerThreadID != ""
}

func (m *model) sidebarWidth() int {
	if m.showSidebar && m.width >= 90 {
		return 28
	}
	return 0
}

func (m *model) effectiveStacked() bool {
	return m.stackedFanOut || (m.width-m.sidebarWidth()) < 56
}

func (m *model) laneModel(idx int) string {
	if len(m.models) == 0 {
		return m.status.LocalModel
	}
	i := m.modelIdx[idx] % len(m.models)
	return m.models[i].ID
}

func (m *model) fanOutLane(idx int) string {
	if m.activeThread == nil {
		return store.LaneLocal
	}
	if idx == 0 {
		if m.activeThread.ActiveLane == store.LaneCloud {
			return store.LaneCloud
		}
		return store.LaneLocal
	}
	if m.peerThread != nil && m.peerThread.ActiveLane == store.LaneCloud {
		return store.LaneCloud
	}
	return store.LaneLocal
}

func (m *model) setToast(msg string) {
	m.toast = msg
	m.toastUntil = time.Now().Add(4 * time.Second)
}

func (m *model) openWebUI() tea.Cmd {
	m.setToast("Opening Web Swarm Dash...")
	return openWebUICmd(m.orch, m.webSrv != nil)
}

func (m *model) syncActiveThreadSelection() {
	if len(m.threads) == 0 {
		m.activeThread = nil
		m.selThread = 0
		m.sidebarOffset = 0
		return
	}
	if m.activeThread == nil {
		t := m.threads[0]
		m.activeThread = &t
		m.selThread = 0
		m.syncSidebarScroll()
		return
	}
	for i, t := range m.threads {
		if t.ID == m.activeThread.ID {
			tc := t
			m.activeThread = &tc
			m.selThread = i
			m.syncSidebarScroll()
			return
		}
	}
	t := m.threads[0]
	m.activeThread = &t
	m.selThread = 0
	m.syncSidebarScroll()
}

func (m *model) applyDBReloaded(msg dbReloadedMsg) {
	if msg.seq != 0 && msg.seq != m.dbOpSeq {
		return
	}
	if msg.err != nil {
		m.setToast(msg.err.Error())
		return
	}
	if m.streaming && !msg.allowWhileStreaming {
		return
	}
	m.stats = msg.stats
	m.threads = msg.threads
	if m.streaming {
		if m.activeThread != nil && msg.activeThread != nil && m.activeThread.ID == msg.activeThread.ID {
			m.msgsA = msg.msgsA
			m.msgsB = msg.msgsB
			m.refreshViewports()
		}
		return
	}
	m.activeThread = msg.activeThread
	m.peerThread = msg.peerThread
	m.msgsA = msg.msgsA
	m.msgsB = msg.msgsB
	if msg.resetTarget {
		m.target = targetBoth
	}
	m.syncActiveThreadSelection()
	if m.selThread >= len(m.threads) && m.selThread > 0 {
		m.selThread = len(m.threads) - 1
	}
	if msg.relayout {
		m.layout()
	} else {
		m.refreshViewports()
	}
	if msg.toast != "" {
		m.setToast(msg.toast)
	}
}

func (m *model) applyThreadLoaded(msg threadLoadedMsg) {
	if msg.seq != m.dbOpSeq || m.streaming {
		return
	}
	if msg.err != nil {
		m.setToast("Open thread error: " + msg.err.Error())
		return
	}
	t := msg.thread
	m.activeThread = &t
	m.peerThread = msg.peerThread
	m.msgsA = msg.msgsA
	m.msgsB = msg.msgsB
	if msg.closeSidebar {
		m.showSidebar = false
	}
	m.focus = focusComposer
	m.target = targetBoth
	m.input.Focus()
	m.syncActiveThreadSelection()
	m.layout()
	if msg.toast != "" {
		m.setToast(msg.toast)
	}
}

func (m *model) bodyHeight() int {
	return max(5, m.height-6)
}

// composerY returns the exact 0-indexed terminal row of the composer bar
// matching the current layout (header=4 rows + body rows).
func (m *model) composerY() int {
	const headerRows = 4
	sidebarOpen := m.sidebarWidth() > 0
	if m.isFanOut() && m.effectiveStacked() {
		if !sidebarOpen {
			return headerRows + m.vpA.Height + m.vpB.Height + 3
		}
		return headerRows + (m.vpA.Height + 3) + (m.vpB.Height + 3)
	}
	return headerRows + m.bodyHeight()
}

// sidebarMaxVisibleThreads is monotonically non-decreasing with terminal height
// so short terminals never jump upward and overflow the sidebar pane.
func (m *model) sidebarMaxVisibleThreads() int {
	return max(2, m.bodyHeight()-6)
}

func (m *model) syncSidebarScroll() {
	vis := m.sidebarMaxVisibleThreads()
	if m.selThread < m.sidebarOffset {
		m.sidebarOffset = m.selThread
	}
	if m.selThread >= m.sidebarOffset+vis {
		m.sidebarOffset = m.selThread - vis + 1
	}
	maxOff := max(0, len(m.threads)-vis)
	if m.sidebarOffset > maxOff {
		m.sidebarOffset = maxOff
	}
	if m.sidebarOffset < 0 {
		m.sidebarOffset = 0
	}
}

func (m *model) layout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	sideW := m.sidebarWidth()
	mainW := m.width - sideW
	bodyH := m.bodyHeight()

	if m.isFanOut() {
		if m.effectiveStacked() {
			overhead := 3
			if sideW > 0 {
				overhead = 6
			}
			avail := max(8, bodyH-overhead)
			hA := max(4, avail/2)
			hB := max(4, avail-hA)
			w := max(16, mainW-2)
			if sideW > 0 {
				w = max(16, mainW-4)
			}
			m.vpA.Width = w
			m.vpA.Height = hA
			m.vpB.Width = w
			m.vpB.Height = hB
		} else {
			half := max(14, (mainW-4)/2)
			m.vpA.Width = max(10, half-2)
			m.vpA.Height = max(4, bodyH-3)
			m.vpB.Width = max(10, (mainW-4-half)-2)
			m.vpB.Height = max(4, bodyH-3)
		}
	} else {
		if sideW == 0 {
			m.vpA.Width = max(16, mainW-2)
			m.vpA.Height = max(4, bodyH-2)
		} else {
			m.vpA.Width = max(16, mainW-4)
			m.vpA.Height = max(4, bodyH-3)
		}
	}
	m.input.Width = max(16, mainW-22)

	if m.focus == focusHelp {
		vpW, vpH := m.helpVPSize()
		m.help.vp.Width = vpW
		m.help.vp.Height = vpH
	}
	if m.focus == focusAgent {
		m.syncAgentLayout()
	}
	if m.focus == focusSwarm {
		m.syncSwarmVPSize()
	}
	m.syncSidebarScroll()
	m.refreshViewports()
}

func (m *model) refreshViewports() {
	m.vpA.SetContent(renderMessagesText(m.msgsA, m.streamBufA, m.vpA.Width))
	m.vpA.GotoBottom()
	if m.isFanOut() {
		m.vpB.SetContent(renderMessagesText(m.msgsB, m.streamBufB, m.vpB.Width))
		m.vpB.GotoBottom()
	}
}

func waitForStreamEvent(ch chan streamEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		if ev.delta != nil {
			return *ev.delta
		}
		if ev.done != nil {
			return *ev.done
		}
		return nil
	}
}

func (m *model) startTurn(threadID, laneKey, laneOverride, modelOverride, sender, prompt string, retry bool, chainLaneB string) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelStream = cancel
	m.streamGen++
	m.dbOpSeq++
	gen := m.streamGen
	m.streaming = true
	m.streamLane = laneKey
	m.streamStart = time.Now()
	m.streamChars = 0
	if laneKey == "b" {
		m.streamBufB = ""
	} else {
		m.streamBufA = ""
	}

	ch := make(chan streamEvent, 128)
	m.streamCh = ch

	go func() {
		defer cancel()
		defer close(ch)
		out, err := m.orch.SendAdvanced(ctx, orchestrator.SendRequest{
			ThreadID:      threadID,
			LaneOverride:  laneOverride,
			ModelOverride: modelOverride,
			SenderLabel:   sender,
			UserText:      prompt,
			Retry:         retry,
		}, func(delta string) error {
			select {
			case ch <- streamEvent{delta: &streamDeltaMsg{gen: gen, lane: laneKey, text: delta}}:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
		select {
		case ch <- streamEvent{done: &streamDoneMsg{
			gen:       gen,
			lane:      laneKey,
			outcome:   out,
			err:       err,
			nextLaneB: chainLaneB,
			promptB:   prompt,
			retryB:    retry,
		}}:
		case <-ctx.Done():
		}
	}()

	return waitForStreamEvent(ch)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.width < 90 && m.focus == focusSidebar {
			m.showSidebar = false
			m.focus = focusComposer
			m.input.Focus()
		}
		m.layout()
		return m, nil

	case dashTickMsg:
		if msg.gen != m.swarm.tickGen {
			return m, nil
		}
		select {
		case doneID := <-m.swarm.burstDoneCh:
			if doneID == m.swarm.burstID {
				m.swarm.burstRunning = false
				m.setToast("6-job test swarm complete")
			}
		default:
		}
		if m.focus == focusSwarm || m.swarm.burstRunning {
			var cmds []tea.Cmd
			cmds = append(cmds, dashTickCmd(msg.gen))
			if m.focus == focusSwarm {
				m.swarm.spin++
				if !m.swarm.fetching {
					m.swarm.fetching = true
					cmds = append(cmds, fetchSwarmDashCmd(m.orch))
				}
			}
			return m, tea.Batch(cmds...)
		}
		return m, nil

	case swarmDashDataMsg:
		m.applySwarmDashData(msg)
		return m, nil

	case swarmKilledMsg:
		m.setToast(fmt.Sprintf("Killed swarm (%d local + cross-process signal sent)", msg.canceled))
		if m.focus == focusSwarm && !m.swarm.fetching {
			m.swarm.fetching = true
			return m, fetchSwarmDashCmd(m.orch)
		}
		return m, nil

	case configMetaLoadedMsg:
		m.cfg.secretStorage = msg.secretStorage
		m.cfg.secretAvail = msg.secretAvail
		m.cfg.configPath = msg.configPath
		m.cfg.mcpBin = msg.mcpBin
		m.cfg.mcpClients = msg.mcpClients
		m.cfg.cliReady = msg.cliReady
		return m, nil

	case mcpToggledMsg:
		m.cfg.mcpClients = msg.clients
		if msg.toast != "" {
			m.setToast(msg.toast)
		}
		return m, nil

	case configSavedMsg:
		if msg.err != nil {
			m.setToast("Config save error: " + msg.err.Error())
			return m, nil
		}
		if msg.closeConfig && m.focus == focusConfig {
			m.focus = focusComposer
			m.input.Focus()
		}
		if msg.toast != "" {
			m.setToast(msg.toast)
		}
		aid, pid := m.activeThreadIDs()
		var cmds []tea.Cmd
		cmds = append(cmds, refreshSyncCmd(m.orch, true, m.dbOpSeq, aid, pid))
		if msg.refreshSwarm && !m.swarm.fetching {
			m.swarm.fetching = true
			cmds = append(cmds, fetchSwarmDashCmd(m.orch))
		}
		return m, tea.Batch(cmds...)

	case agentLoadedMsg:
		m.applyAgentLoaded(msg)
		return m, nil

	case agentSavedMsg:
		if msg.err != nil {
			m.setToast(msg.err.Error())
			return m, nil
		}
		m.agent.path = msg.path
		m.agent.dirty = false
		m.setToast(fmt.Sprintf("Saved AGENT.md (scope: %s); active on next turn", msg.scope))
		return m, nil

	case dbReloadedMsg:
		m.applyDBReloaded(msg)
		return m, nil

	case threadLoadedMsg:
		m.applyThreadLoaded(msg)
		return m, nil

	case webUIOpenedMsg:
		if msg.srv != nil {
			m.webSrv = msg.srv
		}
		if msg.toast != "" {
			m.setToast(msg.toast)
		}
		return m, nil

	case catalogLoadedMsg:
		if msg.version == m.cfg.catalogSeq {
			m.cfg.catalog = msg.cat
			if msg.forced {
				m.setToast("Refreshed live model catalog (" + msg.cat.Source + ")")
			}
		}
		return m, nil

	case doctorScanMsg:
		m.doctor.rep = msg.rep
		m.doctor.loading = false
		return m, nil

	case clipboardDoneMsg:
		if msg.err != nil {
			m.setToast("Copy failed: " + msg.err.Error())
		} else {
			m.setToast(fmt.Sprintf("Copied %d chars to clipboard", msg.chars))
		}
		return m, nil

	case updateCheckMsg:
		m.cfg.updateBusy = false
		if msg.err != nil {
			m.cfg.updateRes = nil
			m.cfg.updateStatus = "Update check failed: " + msg.err.Error()
			m.setToast(m.cfg.updateStatus)
		} else {
			res := msg.res
			m.cfg.updateRes = &res
			if res.UpdateAvailable {
				m.cfg.updateStatus = "⬆ " + res.Summary
			} else {
				m.cfg.updateStatus = "✓ " + res.Summary
			}
			m.setToast(res.Summary)
		}
		return m, nil

	case syncTickMsg:
		m.tickCount++
		if m.swarm.standalone {
			if m.tickCount%3 == 0 {
				return m, tea.Batch(syncTickCmd(), refreshSyncCmd(m.orch, true, m.dbOpSeq, "", ""))
			}
			return m, syncTickCmd()
		}
		if m.streaming {
			return m, syncTickCmd()
		}
		aid, pid := m.activeThreadIDs()
		return m, tea.Batch(syncTickCmd(), refreshSyncCmd(m.orch, m.tickCount%5 == 0, m.dbOpSeq, aid, pid))

	case syncDataMsg:
		m.applySyncData(msg)
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case streamDeltaMsg:
		if msg.gen != m.streamGen {
			return m, nil
		}
		m.streamChars += len(msg.text)
		if msg.lane == "b" {
			m.streamBufB += msg.text
		} else {
			m.streamBufA += msg.text
		}
		m.refreshViewports()
		if m.streamCh != nil {
			return m, waitForStreamEvent(m.streamCh)
		}
		return m, nil

	case streamDoneMsg:
		return m, m.applyStreamDone(msg)

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" || msg.String() == "ctrl+q" {
			m.cancelActiveStream()
			return m, tea.Quit
		}
		switch m.focus {
		case focusHelp:
			return m.updateHelpKey(msg)
		case focusDoctor:
			return m.updateDoctorKey(msg)
		case focusSwarm:
			return m.updateSwarmKey(msg)
		case focusAgent:
			return m.updateAgentKey(msg)
		case focusConfig:
			return m.updateConfigKey(msg)
		}
		return m.updateMainKey(msg)
	}

	var cmd tea.Cmd
	if m.focus == focusComposer {
		m.input, cmd = m.input.Update(msg)
	}
	return m, cmd
}

func (m *model) applyStreamDone(msg streamDoneMsg) tea.Cmd {
	if msg.gen != m.streamGen {
		return nil
	}
	m.streaming = false
	m.cancelStream = nil
	m.streamBufA = ""
	m.streamBufB = ""
	if msg.err != nil {
		m.setToast("Error: " + msg.err.Error())
	} else if msg.outcome.HITLTriggered {
		m.setToast("HITL Handoff -> press Ctrl+L to switch to Local GPU")
	}
	aid, pid := m.activeThreadIDs()
	if msg.nextLaneB != "" && msg.err == nil {
		laneB := m.fanOutLane(1)
		modB := m.laneModel(1)
		if laneB == store.LaneCloud {
			modB = ""
		}
		turnCmd := m.startTurn(msg.nextLaneB, "b", laneB, modB, "Broadcast (A+B)", msg.promptB, msg.retryB, "")
		reloadCmd := reloadDBCmd(m.orch, m.dbOpSeq, aid, false, false, true, "")
		return tea.Batch(reloadCmd, turnCmd)
	}
	m.dbOpSeq++
	reloadCmd := reloadDBCmd(m.orch, m.dbOpSeq, aid, false, false, false, "")
	return tea.Batch(reloadCmd, refreshSyncCmd(m.orch, true, m.dbOpSeq, aid, pid))
}

func (m *model) applySyncData(msg syncDataMsg) {
	m.metrics = msg.metrics
	if msg.statsOK {
		m.stats = msg.stats
	}
	if msg.status != nil {
		m.status = *msg.status
	}
	if msg.activeJobsOK {
		m.status.ActiveJobs = msg.activeJobs
	}
	if msg.modelsOK {
		m.models = msg.models
		for i := range m.modelIdx {
			if len(m.models) == 0 || m.modelIdx[i] >= len(m.models) {
				m.modelIdx[i] = 0
			}
		}
	}
	if m.swarm.standalone || m.streaming || msg.dbSeq != m.dbOpSeq {
		return
	}
	prevA, prevB := len(m.msgsA), len(m.msgsB)
	if msg.threadsOK {
		m.threads = msg.threads
		m.syncActiveThreadSelection()
	}
	if msg.msgsOK && m.activeThread != nil && msg.activeID == m.activeThread.ID {
		if len(msg.msgsA) != prevA || len(msg.msgsB) != prevB {
			m.msgsA = msg.msgsA
			m.msgsB = msg.msgsB
			m.refreshViewports()
		}
	}
}

func (m *model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	switch m.focus {
	case focusHelp:
		if msg.Button == tea.MouseButtonWheelUp {
			m.help.vp.LineUp(3)
		} else if msg.Button == tea.MouseButtonWheelDown {
			m.help.vp.LineDown(3)
		}
		return m, nil
	case focusAgent:
		if msg.Button == tea.MouseButtonWheelUp {
			m.agent.vp.LineUp(3)
		} else if msg.Button == tea.MouseButtonWheelDown {
			m.agent.vp.LineDown(3)
		}
		return m, nil
	case focusSwarm:
		if msg.Button == tea.MouseButtonWheelUp {
			m.swarm.vp.LineUp(3)
		} else if msg.Button == tea.MouseButtonWheelDown {
			m.swarm.vp.LineDown(3)
		}
		return m, nil
	case focusConfig, focusDoctor:
		return m, nil
	}

	sideW := m.sidebarWidth()
	if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
		delta := 3
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -3
		}
		inLaneB := false
		if m.isFanOut() {
			if m.effectiveStacked() {
				inLaneB = msg.Y > m.height/2
			} else {
				inLaneB = msg.X > sideW+(m.width-sideW)/2
			}
		}
		if inLaneB {
			if delta < 0 {
				m.vpB.LineUp(-delta)
			} else {
				m.vpB.LineDown(delta)
			}
		} else {
			if delta < 0 {
				m.vpA.LineUp(-delta)
			} else {
				m.vpA.LineDown(delta)
			}
		}
		return m, nil
	}

	if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
		compRow := m.composerY()
		if msg.Y == compRow {
			m.focus = focusComposer
			m.input.Focus()
			if m.isFanOut() && msg.X <= 14 {
				switch m.target {
				case targetBoth:
					m.target = targetA
				case targetA:
					m.target = targetB
				default:
					m.target = targetBoth
				}
			}
			return m, nil
		}
		if msg.Y < 4 || msg.Y > compRow {
			return m, nil
		}
		if sideW > 0 && msg.X < sideW {
			visThreads := min(len(m.threads)-m.sidebarOffset, m.sidebarMaxVisibleThreads())
			row := msg.Y - 6
			if row >= 0 && row < visThreads {
				if m.streaming {
					m.setToast("Stop active stream (Esc) before switching threads")
					return m, nil
				}
				idx := m.sidebarOffset + row
				m.selThread = idx
				t := m.threads[idx]
				m.dbOpSeq++
				return m, loadThreadMsgsCmd(m.orch, m.dbOpSeq, t, false, "Opened: "+t.Title)
			}
			return m, nil
		}
		m.focus = focusComposer
		m.input.Focus()
		if m.isFanOut() {
			inLaneB := msg.X > sideW+(m.width-sideW)/2
			if m.effectiveStacked() {
				inLaneB = msg.Y > m.height/2
			}
			if inLaneB {
				m.target = targetB
				m.setToast("Focused Lane B")
			} else {
				m.target = targetA
				m.setToast("Focused Lane A")
			}
		}
	}
	return m, nil
}

func (m *model) updateMainKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if handled, cmd := m.handleMainHotkey(msg.String()); handled {
		return m, cmd
	}
	if m.focus == focusSidebar {
		return m.handleSidebarKey(msg.String())
	}
	if msg.String() == "enter" {
		return m.handleComposerSubmit()
	}
	var cmd tea.Cmd
	if m.focus == focusComposer {
		m.input, cmd = m.input.Update(msg)
	}
	return m, cmd
}

func (m *model) handleMainHotkey(key string) (bool, tea.Cmd) {
	switch key {
	case "ctrl+w":
		return true, m.openWebUI()
	case "ctrl+p":
		if !m.streaming {
			return true, m.openConfigMenu()
		}
		return true, nil
	case "ctrl+a":
		if !m.streaming {
			return true, m.openAgentOverlay()
		}
		return true, nil
	case "ctrl+x":
		if !m.streaming {
			return true, m.openSwarmOverlay()
		}
		return true, nil
	case "ctrl+g":
		if !m.streaming {
			return true, m.openDoctorOverlay()
		}
		return true, nil
	case "f1", "ctrl+k":
		if !m.streaming {
			m.openHelpOverlay()
		}
		return true, nil
	case "esc":
		if m.streaming && m.cancelStream != nil {
			m.streamGen++
			m.cancelStream()
			m.cancelStream = nil
			m.streaming = false
			m.streamBufA = ""
			m.streamBufB = ""
			m.refreshViewports()
			m.setToast("Stream stopped")
			return true, nil
		}
		if m.focus == focusSidebar {
			m.showSidebar = false
			m.focus = focusComposer
			m.input.Focus()
			m.layout()
		}
		return true, nil
	case "ctrl+b":
		if !m.showSidebar && m.width < 90 {
			m.setToast("Widen terminal (>=90 cols) to open sidebar")
			return true, nil
		}
		m.showSidebar = !m.showSidebar
		if m.showSidebar {
			m.focus = focusSidebar
			m.input.Blur()
		} else if m.focus == focusSidebar {
			m.focus = focusComposer
			m.input.Focus()
		}
		m.layout()
		return true, nil
	case "ctrl+v":
		if m.isFanOut() {
			m.stackedFanOut = !m.stackedFanOut
			m.layout()
			if m.stackedFanOut {
				m.setToast("Stacked Fan-Out ON (borderless - clean drag-copy)")
			} else {
				m.setToast("Side-by-Side Fan-Out ON")
			}
		}
		return true, nil
	case "tab":
		m.handleTabCycle()
		return true, nil
	case "ctrl+n":
		if !m.streaming {
			m.dbOpSeq++
			return true, createThreadCmd(m.orch, m.dbOpSeq)
		}
		return true, nil
	case "ctrl+f":
		if !m.streaming {
			m.dbOpSeq++
			return true, createFanOutCmd(m.orch, m.dbOpSeq)
		}
		return true, nil
	case "ctrl+e":
		m.mouseCapture = !m.mouseCapture
		if m.mouseCapture {
			m.setToast("Mouse click/wheel ON (Option+drag or Ctrl+E to return to native select)")
			return true, tea.EnableMouseCellMotion
		}
		m.setToast("Native text select ON - drag to highlight & copy (Ctrl+E for mouse clicks)")
		return true, tea.DisableMouse
	case "ctrl+y":
		return true, m.copyLastAssistantCmd()
	case "ctrl+l":
		return true, m.toggleActiveLane()
	case "ctrl+t":
		if len(m.models) > 0 {
			slot := 0
			if m.isFanOut() && m.target == targetB {
				slot = 1
			}
			m.modelIdx[slot] = (m.modelIdx[slot] + 1) % len(m.models)
			m.setToast(fmt.Sprintf("Lane %c model -> %s", 'A'+slot, shortModel(m.laneModel(slot))))
		}
		return true, nil
	case "ctrl+r":
		return true, m.startActiveTurn("", true)
	case "pgup", "ctrl+u":
		m.vpA.HalfPageUp()
		if m.isFanOut() {
			m.vpB.HalfPageUp()
		}
		return true, nil
	case "pgdown", "ctrl+d":
		m.vpA.HalfPageDown()
		if m.isFanOut() {
			m.vpB.HalfPageDown()
		}
		return true, nil
	}
	return false, nil
}

func (m *model) handleTabCycle() {
	if m.isFanOut() {
		if m.focus == focusSidebar {
			m.focus = focusComposer
			m.target = targetBoth
			m.input.Focus()
		} else if m.target == targetBoth {
			m.target = targetA
		} else if m.target == targetA {
			m.target = targetB
		} else if m.showSidebar && m.width >= 90 {
			m.focus = focusSidebar
			m.input.Blur()
		} else {
			m.target = targetBoth
		}
		return
	}
	if m.focus == focusComposer {
		if m.width < 90 {
			m.setToast("Widen terminal (>=90 cols) for sidebar")
			return
		}
		m.showSidebar = true
		m.focus = focusSidebar
		m.input.Blur()
		m.layout()
	} else {
		m.showSidebar = false
		m.focus = focusComposer
		m.input.Focus()
		m.layout()
	}
}

func (m *model) copyLastAssistantCmd() tea.Cmd {
	msgs := m.msgsA
	if m.isFanOut() && m.target == targetB {
		msgs = m.msgsB
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
			return copyToClipboardCmd(msgs[i].Content)
		}
	}
	m.setToast("No assistant response to copy yet")
	return nil
}

func (m *model) toggleActiveLane() tea.Cmd {
	if m.streaming {
		m.setToast("Stop active stream (Esc) before switching lanes")
		return nil
	}
	if m.activeThread == nil {
		return nil
	}
	if m.isFanOut() {
		targetID := m.activeThread.ID
		slot := 0
		label := "Lane A"
		if m.target == targetB {
			targetID = m.activeThread.PeerThreadID
			slot = 1
			label = "Lane B"
		}
		next := store.LaneCloud
		if m.fanOutLane(slot) == store.LaneCloud {
			next = store.LaneLocal
		}
		m.dbOpSeq++
		return toggleLaneCmd(m.orch, m.dbOpSeq, m.activeThread.ID, targetID, next, label+" -> "+strings.ToUpper(next))
	}
	next := store.LaneLocal
	if m.activeThread.ActiveLane == store.LaneLocal {
		next = store.LaneCloud
	}
	m.dbOpSeq++
	return toggleLaneCmd(m.orch, m.dbOpSeq, m.activeThread.ID, m.activeThread.ID, next, "Switched lane -> "+strings.ToUpper(next))
}

func (m *model) startActiveTurn(prompt string, retry bool) tea.Cmd {
	if m.streaming || m.activeThread == nil {
		return nil
	}
	sender := "You"
	if retry {
		sender = ""
	}
	if m.isFanOut() {
		laneA, laneB := m.fanOutLane(0), m.fanOutLane(1)
		modA, modB := m.laneModel(0), m.laneModel(1)
		if laneA == store.LaneCloud {
			modA = ""
		}
		if laneB == store.LaneCloud {
			modB = ""
		}
		switch m.target {
		case targetA:
			return m.startTurn(m.activeThread.ID, "a", laneA, modA, sender, prompt, retry, "")
		case targetB:
			return m.startTurn(m.activeThread.PeerThreadID, "b", laneB, modB, sender, prompt, retry, "")
		default:
			return m.startTurn(m.activeThread.ID, "a", laneA, modA, "Broadcast (A+B)", prompt, retry, m.activeThread.PeerThreadID)
		}
	}
	mod := m.laneModel(0)
	if m.activeThread.ActiveLane == store.LaneCloud {
		mod = ""
	}
	return m.startTurn(m.activeThread.ID, "single", m.activeThread.ActiveLane, mod, sender, prompt, retry, "")
}

func (m *model) handleSidebarKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k":
		if m.selThread > 0 {
			m.selThread--
			m.syncSidebarScroll()
		}
	case "down", "j":
		if m.selThread < len(m.threads)-1 {
			m.selThread++
			m.syncSidebarScroll()
		}
	case "d", "x", "backspace", "delete":
		if m.streaming {
			m.setToast("Stop active stream (Esc) before deleting a thread")
			return m, nil
		}
		if m.selThread >= 0 && m.selThread < len(m.threads) {
			delTitle := m.threads[m.selThread].Title
			delID := m.threads[m.selThread].ID
			activeID, _ := m.activeThreadIDs()
			m.dbOpSeq++
			return m, deleteThreadCmd(m.orch, m.dbOpSeq, delID, activeID, delTitle)
		}
	case "enter":
		if m.streaming {
			m.setToast("Stop active stream (Esc) before switching threads")
			return m, nil
		}
		if m.selThread >= 0 && m.selThread < len(m.threads) {
			t := m.threads[m.selThread]
			m.dbOpSeq++
			return m, loadThreadMsgsCmd(m.orch, m.dbOpSeq, t, true, "")
		}
	}
	return m, nil
}

func (m *model) handleComposerSubmit() (tea.Model, tea.Cmd) {
	prompt := strings.TrimSpace(m.input.Value())
	if prompt == "" || m.streaming || m.activeThread == nil {
		return m, nil
	}
	m.input.SetValue("")
	switch strings.ToLower(prompt) {
	case "/help", "/?":
		m.openHelpOverlay()
		return m, nil
	case "/agent":
		return m, m.openAgentOverlay()
	case "/config":
		return m, m.openConfigMenu()
	case "/setup", "/doctor":
		return m, m.openDoctorOverlay()
	case "/web":
		return m, m.openWebUI()
	case "/sidebar":
		_, cmd := m.handleMainHotkey("ctrl+b")
		return m, cmd
	case "/stack":
		_, cmd := m.handleMainHotkey("ctrl+v")
		return m, cmd
	case "/swarm", "/dash":
		return m, m.openSwarmOverlay()
	}
	return m, m.startActiveTurn(prompt, false)
}

func (m *model) View() string {
	if m.width == 0 {
		return "Initializing ionmux TUI..."
	}
	switch m.focus {
	case focusConfig:
		return m.renderConfigModal()
	case focusAgent:
		return m.renderAgentModal()
	case focusSwarm:
		return m.renderSwarmModal()
	case focusDoctor:
		return m.renderDoctorModal()
	case focusHelp:
		return m.renderHelpModal()
	}

	topBar := m.renderHeaderDeck()
	body := m.renderMainBody()
	composer := m.renderComposerBar()
	footerRaw := "Enter:Send  Tab:Target  Ctrl+B:Sidebar  Ctrl+V:Stack  Ctrl+X:Dash  Ctrl+L:Lane  Ctrl+A:Agent  Ctrl+W:WebDash  Ctrl+Y:Copy  Ctrl+P:Config  Ctrl+K:Help"
	footer := styleFooter.Render(truncateRunes(footerRaw, max(20, m.width-2)))

	return lipgloss.JoinVertical(lipgloss.Left, topBar, body, composer, footer)
}
