package tui

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/mcpwire"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/updater"
)

type cfgState struct {
	tab           int
	row           int
	orch          string
	draft         config.Config
	catalog       orchestrator.ProviderCatalogs
	catalogSeq    uint64
	mcpClients    []mcpwire.Client
	mcpBin        string
	secretStorage string
	secretAvail   bool
	configPath    string
	cliReady      map[string]bool
	dropOpen      bool
	dropSel       int
	dropOptions   []string
	gemKey        textinput.Model
	antKey        textinput.Model
	oaiKey        textinput.Model
	oaiURL        textinput.Model
	locURL        textinput.Model
	updateBusy    bool
	updateStatus  string
	updateRes     *updater.CheckResult
}

type catalogLoadedMsg struct {
	cat     orchestrator.ProviderCatalogs
	forced  bool
	version uint64
}

type configMetaLoadedMsg struct {
	secretStorage string
	secretAvail   bool
	configPath    string
	mcpBin        string
	mcpClients    []mcpwire.Client
	cliReady      map[string]bool
}

type mcpToggledMsg struct {
	clients []mcpwire.Client
	toast   string
}

func loadCatalogCmd(orch *orchestrator.Orchestrator, force bool, ver uint64) tea.Cmd {
	return func() tea.Msg {
		var cat orchestrator.ProviderCatalogs
		if force {
			cat = orch.RefreshProviderModels(context.Background())
		} else {
			cat = orch.ProviderModels(context.Background())
		}
		return catalogLoadedMsg{cat: cat, forced: force, version: ver}
	}
}

func loadConfigMetaCmd() tea.Cmd {
	return func() tea.Msg {
		cliReady := map[string]bool{}
		for _, bin := range []string{"agy", "claude", "codex", "gemini"} {
			_, err := exec.LookPath(bin)
			cliReady[bin] = err == nil
		}
		return configMetaLoadedMsg{
			secretStorage: config.SecretStorageName(),
			secretAvail:   config.SecretStorageAvailable(),
			configPath:    config.ConfigPath(),
			mcpBin:        mcpwire.BinaryPath(),
			mcpClients:    mcpwire.Clients(),
			cliReady:      cliReady,
		}
	}
}

func toggleMCPCmd(c mcpwire.Client, dbPath string) tea.Cmd {
	return func() tea.Msg {
		var toast string
		if c.Wired {
			if _, err := mcpwire.Unwire(c.ID); err != nil {
				toast = "MCP unwire error: " + err.Error()
			} else {
				toast = "Unwired ionmux from " + c.Name
			}
		} else {
			if _, err := mcpwire.Wire(c.ID, dbPath); err != nil {
				toast = "MCP wire error: " + err.Error()
			} else {
				toast = "Wired ionmux MCP into " + c.Name + " (reload client)"
			}
		}
		return mcpToggledMsg{clients: mcpwire.Clients(), toast: toast}
	}
}

func (m *model) openConfigMenu() tea.Cmd {
	cfg := m.orch.Config()
	m.cfg.draft = cfg
	m.cfg.orch = config.NormalizeProvider(cfg.OrchestratorProvider)
	m.cfg.tab = 0
	m.cfg.row = 0
	m.cfg.dropOpen = false
	if m.cfg.secretStorage == "" {
		m.cfg.secretStorage = "checking..."
		m.cfg.secretAvail = true
	}

	inW := max(20, min(44, m.width-28))
	mk := func(val, placeholder string, secret bool) textinput.Model {
		ti := textinput.New()
		ti.Placeholder = placeholder
		ti.CharLimit = 256
		ti.Width = inW
		if secret {
			ti.EchoMode = textinput.EchoPassword
			ti.EchoCharacter = '•'
			if val != "" {
				ti.Placeholder = "saved (" + config.MaskSecret(val) + ") - type to replace"
			}
		} else {
			ti.SetValue(val)
		}
		return ti
	}

	m.cfg.gemKey = mk(cfg.GeminiAPIKey, "AIza...", true)
	m.cfg.antKey = mk(cfg.AnthropicAPIKey, "sk-ant-...", true)
	m.cfg.oaiKey = mk(cfg.OpenAIAPIKey, "sk-...", true)
	m.cfg.oaiURL = mk(cfg.OpenAIBaseURL, "https://api.openai.com/v1", false)
	m.cfg.locURL = mk(cfg.LocalBaseURL, "http://127.0.0.1:8080/v1", false)

	m.focus = focusConfig
	m.input.Blur()
	m.syncCfgFocus()
	m.cfg.catalogSeq++
	return tea.Batch(loadCatalogCmd(m.orch, false, m.cfg.catalogSeq), loadConfigMetaCmd())
}

func (m *model) isModelDropdownRow() bool {
	switch m.cfg.tab {
	case 1, 2, 3:
		return m.cfg.row == 0
	case 4:
		return m.cfg.row == 0 || m.cfg.row == 1
	default:
		return false
	}
}

func (m *model) currentModelDropdown() ([]string, string) {
	switch {
	case m.cfg.tab == 1 && m.cfg.row == 0:
		return m.cfg.catalog.Gemini, m.cfg.draft.GeminiModel
	case m.cfg.tab == 2 && m.cfg.row == 0:
		return m.cfg.catalog.Anthropic, m.cfg.draft.AnthropicModel
	case m.cfg.tab == 3 && m.cfg.row == 0:
		return m.cfg.catalog.OpenAI, m.cfg.draft.OpenAIModel
	case m.cfg.tab == 4 && m.cfg.row == 0:
		return m.cfg.catalog.Local, m.cfg.draft.LocalModel
	case m.cfg.tab == 4 && m.cfg.row == 1:
		return m.cfg.catalog.Local, m.cfg.draft.LocalOrchestratorModel
	default:
		return nil, ""
	}
}

func (m *model) applyDropdownSelection(val string) {
	switch {
	case m.cfg.tab == 1 && m.cfg.row == 0:
		m.cfg.draft.GeminiModel = val
	case m.cfg.tab == 2 && m.cfg.row == 0:
		m.cfg.draft.AnthropicModel = val
	case m.cfg.tab == 3 && m.cfg.row == 0:
		m.cfg.draft.OpenAIModel = val
	case m.cfg.tab == 4 && m.cfg.row == 0:
		m.cfg.draft.LocalModel = val
	case m.cfg.tab == 4 && m.cfg.row == 1:
		m.cfg.draft.LocalOrchestratorModel = val
	}
}

func (m *model) cfgMaxRows() int {
	switch m.cfg.tab {
	case 0:
		return len(orchProviders)
	case 1, 2:
		return 2
	case 3, 4:
		return 3
	case 5:
		return max(1, len(m.cfg.mcpClients))
	default:
		return 1
	}
}

func (m *model) activeCfgInput() *textinput.Model {
	switch m.cfg.tab {
	case 1:
		if m.cfg.row == 1 {
			return &m.cfg.gemKey
		}
	case 2:
		if m.cfg.row == 1 {
			return &m.cfg.antKey
		}
	case 3:
		if m.cfg.row == 1 {
			return &m.cfg.oaiKey
		}
		if m.cfg.row == 2 {
			return &m.cfg.oaiURL
		}
	case 4:
		if m.cfg.row == 2 {
			return &m.cfg.locURL
		}
	}
	return nil
}

func (m *model) syncCfgFocus() {
	m.cfg.gemKey.Blur()
	m.cfg.antKey.Blur()
	m.cfg.oaiKey.Blur()
	m.cfg.oaiURL.Blur()
	m.cfg.locURL.Blur()
	if inp := m.activeCfgInput(); inp != nil {
		inp.Focus()
	}
}

func (m *model) saveConfigMenu() tea.Cmd {
	newOaiURL := strings.TrimSpace(m.cfg.oaiURL.Value())
	newLocURL := strings.TrimSpace(m.cfg.locURL.Value())
	if err := config.ValidateHTTPBaseURL(newOaiURL); err != nil {
		m.setToast("Invalid OpenAI URL: " + err.Error())
		return nil
	}
	if err := config.ValidateHTTPBaseURL(newLocURL); err != nil {
		m.setToast("Invalid Local URL: " + err.Error())
		return nil
	}

	orchProvider := m.cfg.orch
	gemModel := m.cfg.draft.GeminiModel
	antModel := m.cfg.draft.AnthropicModel
	oaiModel := m.cfg.draft.OpenAIModel
	locModel := m.cfg.draft.LocalModel
	locOrchModel := m.cfg.draft.LocalOrchestratorModel
	newGemKey := strings.TrimSpace(m.cfg.gemKey.Value())
	newAntKey := strings.TrimSpace(m.cfg.antKey.Value())
	newOaiKey := strings.TrimSpace(m.cfg.oaiKey.Value())

	m.setToast("Saving config...")
	return updateConfigCmd(m.orch, func(cfg *config.Config) error {
		cfg.OrchestratorProvider = orchProvider
		if gemModel != "" {
			cfg.GeminiModel = gemModel
		}
		if antModel != "" {
			cfg.AnthropicModel = antModel
		}
		if oaiModel != "" {
			cfg.OpenAIModel = oaiModel
		}
		if locModel != "" {
			cfg.LocalModel = locModel
		}
		if locOrchModel != "" {
			cfg.LocalOrchestratorModel = locOrchModel
		}
		if newGemKey != "" {
			cfg.GeminiAPIKey = newGemKey
		}
		if newAntKey != "" {
			cfg.AnthropicAPIKey = newAntKey
		}
		if newOaiURL != "" && strings.TrimRight(newOaiURL, "/") != strings.TrimRight(strings.TrimSpace(cfg.OpenAIBaseURL), "/") {
			cfg.OpenAIBaseURL = newOaiURL
			if newOaiKey == "" {
				cfg.OpenAIAPIKey = ""
			}
		}
		if newOaiKey != "" {
			cfg.OpenAIAPIKey = newOaiKey
		}
		if newLocURL != "" && strings.TrimRight(newLocURL, "/") != strings.TrimRight(strings.TrimSpace(cfg.LocalBaseURL), "/") {
			cfg.LocalBaseURL = newLocURL
			cfg.LocalAPIKey = ""
		}
		return nil
	}, "Saved · Orchestrator -> "+strings.ToUpper(orchProvider), true, false)
}

func (m *model) updateConfigKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.cfg.dropOpen {
		switch msg.String() {
		case "esc":
			m.cfg.dropOpen = false
		case "up", "k":
			if m.cfg.dropSel > 0 {
				m.cfg.dropSel--
			}
		case "down", "j":
			if m.cfg.dropSel < len(m.cfg.dropOptions)-1 {
				m.cfg.dropSel++
			}
		case "enter", " ":
			if m.cfg.dropSel >= 0 && m.cfg.dropSel < len(m.cfg.dropOptions) {
				m.applyDropdownSelection(m.cfg.dropOptions[m.cfg.dropSel])
			}
			m.cfg.dropOpen = false
		}
		return m, nil
	}

	inTextField := m.activeCfgInput() != nil
	switch msg.String() {
	case "esc":
		m.focus = focusComposer
		m.input.Focus()
		return m, nil
	case "ctrl+s":
		return m, m.saveConfigMenu()
	case "enter":
		if m.cfg.tab == 5 {
			if m.cfg.row < len(m.cfg.mcpClients) {
				return m, toggleMCPCmd(m.cfg.mcpClients[m.cfg.row], m.cfg.draft.DBPath)
			}
			return m, nil
		}
		if m.isModelDropdownRow() {
			opts, cur := m.currentModelDropdown()
			if len(opts) == 0 {
				m.setToast("Catalog still loading; press 'r' to refresh models")
				return m, nil
			}
			m.cfg.dropOptions = opts
			m.cfg.dropSel = 0
			for i, o := range opts {
				if o == cur {
					m.cfg.dropSel = i
					break
				}
			}
			m.cfg.dropOpen = true
			return m, nil
		}
		if m.cfg.tab == 0 && m.cfg.row < len(orchProviders) {
			m.cfg.orch = orchProviders[m.cfg.row]
		}
		return m, m.saveConfigMenu()
	case "tab":
		m.cfg.tab = (m.cfg.tab + 1) % len(cfgTabNames)
		m.cfg.row = 0
		m.syncCfgFocus()
		return m, nil
	case "shift+tab":
		m.cfg.tab = (m.cfg.tab - 1 + len(cfgTabNames)) % len(cfgTabNames)
		m.cfg.row = 0
		m.syncCfgFocus()
		return m, nil
	case "1", "2", "3", "4", "5", "6":
		if !inTextField {
			m.cfg.tab = int(msg.String()[0] - '1')
			m.cfg.row = 0
			m.syncCfgFocus()
			return m, nil
		}
	case "up":
		if m.cfg.row > 0 {
			m.cfg.row--
			m.syncCfgFocus()
		}
		return m, nil
	case "down":
		if m.cfg.row < m.cfgMaxRows()-1 {
			m.cfg.row++
			m.syncCfgFocus()
		}
		return m, nil
	case "r":
		if !inTextField {
			m.setToast("Refreshing live model catalogs...")
			m.cfg.catalogSeq++
			return m, loadCatalogCmd(m.orch, true, m.cfg.catalogSeq)
		}
	case "u":
		if !inTextField && !m.cfg.updateBusy {
			m.cfg.updateBusy = true
			m.cfg.updateStatus = "Checking GitHub Releases for updates..."
			return m, checkUpdateCmd()
		}
	case "o":
		if !inTextField && m.cfg.updateRes != nil && m.cfg.updateRes.UpdateAvailable && m.cfg.updateRes.ReleaseURL != "" {
			url := m.cfg.updateRes.ReleaseURL
			ver := m.cfg.updateRes.LatestVersion
			m.setToast("Opening release page...")
			return m, openReleaseURLCmd(url, ver)
		}
	case " ":
		if m.cfg.tab == 5 && m.cfg.row < len(m.cfg.mcpClients) {
			return m, toggleMCPCmd(m.cfg.mcpClients[m.cfg.row], m.cfg.draft.DBPath)
		}
		if m.cfg.tab == 0 && m.cfg.row < len(orchProviders) {
			m.cfg.orch = orchProviders[m.cfg.row]
			return m, nil
		}
		if m.isModelDropdownRow() {
			opts, cur := m.currentModelDropdown()
			if len(opts) > 0 {
				m.cfg.dropOptions = opts
				m.cfg.dropSel = 0
				for i, o := range opts {
					if o == cur {
						m.cfg.dropSel = i
						break
					}
				}
				m.cfg.dropOpen = true
			}
			return m, nil
		}
	}
	if inp := m.activeCfgInput(); inp != nil {
		var cmd tea.Cmd
		*inp, cmd = inp.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) renderConfigModal() string {
	boxW := min(76, max(44, m.width-4))
	innerW := max(24, boxW-6)

	var b strings.Builder
	ksPill := stylePillCld.Render("🔒 " + m.cfg.secretStorage)
	if !m.cfg.secretAvail {
		ksPill = stylePillWarn.Render("⚠ env-only")
	}
	hdr := styleBrand.Render("⚙ ionmux Config") + " " + stylePillLoc.Render(updater.CurrentVersion()) + " " + ksPill
	if m.width >= 90 && m.cfg.configPath != "" {
		hdr += " " + styleMuted.Render(truncateRunes(m.cfg.configPath, max(12, innerW-lipgloss.Width(hdr)-2)))
	}
	b.WriteString(fitLine(hdr, innerW) + "\n")

	var tabs []string
	for i, name := range cfgTabNames {
		lbl := fmt.Sprintf(" %d:%s ", i+1, name)
		if i == m.cfg.tab {
			tabs = append(tabs, styleSelected.Render(lbl))
		} else {
			tabs = append(tabs, styleMuted.Render(lbl))
		}
	}
	b.WriteString(fitLine(strings.Join(tabs, " "), innerW) + "\n")
	b.WriteString(styleMuted.Render(strings.Repeat("─", innerW)) + "\n")

	rowPrefix := func(r int) string {
		if m.cfg.row == r {
			return stylePillFan.Render("▸ ")
		}
		return "  "
	}

	renderDropdown := func(rowIdx int, label, val string, count int) string {
		var db strings.Builder
		db.WriteString(fitLine(fmt.Sprintf("%s%-16s %s %s",
			rowPrefix(rowIdx),
			label+":",
			styleSelected.Render(" ▾ "+truncateRunes(shortModel(val), max(12, innerW-36))+" "),
			styleMuted.Render(fmt.Sprintf("(%d · Space)", count)),
		), innerW) + "\n")
		if m.cfg.dropOpen && m.cfg.row == rowIdx {
			start := 0
			const maxVis = 6
			if m.cfg.dropSel >= maxVis {
				start = m.cfg.dropSel - maxVis + 1
			}
			end := min(len(m.cfg.dropOptions), start+maxVis)
			optW := max(18, min(48, innerW-8))
			var list strings.Builder
			for i := start; i < end; i++ {
				opt := m.cfg.dropOptions[i]
				mark := "  "
				if opt == val {
					mark = "✓ "
				}
				line := truncateRunes(mark+opt, optW)
				if i == m.cfg.dropSel {
					list.WriteString(styleSelected.Width(optW).Render(line) + "\n")
				} else {
					list.WriteString(line + "\n")
				}
			}
			db.WriteString(stylePane.MarginLeft(2).Padding(0, 1).Render(strings.TrimRight(list.String(), "\n")) + "\n")
		}
		return db.String()
	}

	switch m.cfg.tab {
	case 0:
		b.WriteString(styleMuted.Render(truncateRunes("Active Orchestrator (Space:Select, Enter/Ctrl+S:Save):", innerW)) + "\n")
		cliState := func(bin string) string {
			if m.cfg.cliReady[bin] {
				return stylePillLoc.Render("● CLI ready")
			}
			return styleMuted.Render("○ not installed")
		}
		infos := []struct {
			id, name, model, state string
		}{
			{"cli-agy", "Antigravity CLI (agy)", "sub", cliState("agy")},
			{"cli-claude", "Claude Code CLI", "sub", cliState("claude")},
			{"cli-codex", "OpenAI Codex CLI", "sub", cliState("codex")},
			{"cli-gemini", "Gemini CLI (gemini)", "sub", cliState("gemini")},
			{"gemini", "Gemini API (REST)", shortModel(m.cfg.draft.GeminiModel), keyState(m.cfg.draft.GeminiAPIKey)},
			{"anthropic", "Anthropic API (REST)", shortModel(m.cfg.draft.AnthropicModel), keyState(m.cfg.draft.AnthropicAPIKey)},
			{"openai", "OpenAI / Compat API", shortModel(m.cfg.draft.OpenAIModel), keyState(m.cfg.draft.OpenAIAPIKey)},
			{"local", "Local GPU (Offline)", shortModel(m.cfg.draft.LocalOrchestratorModel), localState(m.status.LocalAvailable)},
		}
		for i, inf := range infos {
			radio := "( )"
			if m.cfg.orch == inf.id {
				radio = stylePillLoc.Render("(●)")
			}
			b.WriteString(fitLine(fmt.Sprintf("%s%s %-22s %-16s %s",
				rowPrefix(i), radio, truncateRunes(inf.name, 22), styleMuted.Render(truncateRunes(inf.model, 16)), inf.state), innerW) + "\n")
		}
		b.WriteString(styleMuted.Render(truncateRunes("Tip: Pick a CLI bridge for $0 key cost, or press 2-6 for API keys/MCP.", innerW)))

	case 1:
		b.WriteString(renderDropdown(0, "Gemini Model", m.cfg.draft.GeminiModel, len(m.cfg.catalog.Gemini)) + "\n")
		b.WriteString(fitLine(fmt.Sprintf("%s%-16s %s", rowPrefix(1), "Gemini Key:", m.cfg.gemKey.View()), innerW))

	case 2:
		b.WriteString(renderDropdown(0, "Anthropic Model", m.cfg.draft.AnthropicModel, len(m.cfg.catalog.Anthropic)) + "\n")
		b.WriteString(fitLine(fmt.Sprintf("%s%-16s %s", rowPrefix(1), "Anthropic Key:", m.cfg.antKey.View()), innerW))

	case 3:
		b.WriteString(renderDropdown(0, "OpenAI Model", m.cfg.draft.OpenAIModel, len(m.cfg.catalog.OpenAI)) + "\n")
		b.WriteString(fitLine(fmt.Sprintf("%s%-16s %s", rowPrefix(1), "OpenAI Key:", m.cfg.oaiKey.View()), innerW) + "\n")
		b.WriteString(fitLine(fmt.Sprintf("%s%-16s %s", rowPrefix(2), "OpenAI Base URL:", m.cfg.oaiURL.View()), innerW))

	case 4:
		b.WriteString(styleMuted.Render(fmt.Sprintf("Detected %d installed local model(s):", len(m.cfg.catalog.Local))) + "\n")
		b.WriteString(renderDropdown(0, "Local Worker", m.cfg.draft.LocalModel, len(m.cfg.catalog.Local)))
		b.WriteString(renderDropdown(1, "Local Orch", m.cfg.draft.LocalOrchestratorModel, len(m.cfg.catalog.Local)))
		b.WriteString(fitLine(fmt.Sprintf("%s%-16s %s", rowPrefix(2), "Local Base URL:", m.cfg.locURL.View()), innerW))

	case 5:
		b.WriteString(styleMuted.Render(truncateRunes("MCP Auto-Wire (Space/Enter toggles ionmux in client JSON):", innerW)) + "\n")
		for i, c := range m.cfg.mcpClients {
			badge := styleMuted.Render("[not wired]")
			if c.Wired {
				badge = stylePillLoc.Render("[● WIRED]  ")
			} else if c.Detected {
				badge = stylePillWarn.Render("[detected] ")
			}
			b.WriteString(fitLine(fmt.Sprintf("%s%-19s %s %s", rowPrefix(i), truncateRunes(c.Name, 19), badge, styleMuted.Render(c.ConfigPath)), innerW) + "\n")
		}
		b.WriteString(styleMuted.Render(truncateRunes("Binary: "+m.cfg.mcpBin+" mcp", innerW)))
	}

	if m.cfg.updateStatus != "" {
		stStyle := stylePillLoc
		if m.cfg.updateRes != nil && m.cfg.updateRes.UpdateAvailable {
			stStyle = stylePillFan
		} else if strings.HasPrefix(m.cfg.updateStatus, "Update check failed") {
			stStyle = stylePillHot
		} else if m.cfg.updateBusy {
			stStyle = stylePillWarn
		}
		b.WriteString("\n" + stStyle.Render(truncateRunes(m.cfg.updateStatus, innerW)))
		if m.cfg.updateRes != nil && m.cfg.updateRes.UpdateAvailable {
			b.WriteString("\n" + styleMuted.Render(truncateRunes("o:Open release · "+m.cfg.updateRes.UpgradeCommand, innerW)))
		}
	}
	if toast := m.activeToastLine(innerW); toast != "" {
		b.WriteString("\n" + toast)
	}
	b.WriteString("\n" + styleMuted.Render(truncateRunes("1-6/Tab:Tabs  ↑/↓:Move  Space:Toggle  r:Models  u:Updates  Ctrl+S:Save  Esc:Close", innerW)))

	body := clampBoxLines(b.String(), max(8, m.height-4), innerW)
	box := stylePaneAct.Padding(1, 2).Width(boxW).Render(body)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
}

func keyState(k string) string {
	if strings.TrimSpace(k) != "" {
		return stylePillLoc.Render("[key set]")
	}
	return styleMuted.Render("[no key]")
}

func localState(ok bool) string {
	if ok {
		return stylePillLoc.Render("[online]")
	}
	return styleMuted.Render("[offline]")
}
