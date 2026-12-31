package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/espresso20/ionmux/internal/browser"
	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/discovery"
	"github.com/espresso20/ionmux/internal/helpdocs"
	"github.com/espresso20/ionmux/internal/mcp"
	"github.com/espresso20/ionmux/internal/mcpwire"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/server"
	"github.com/espresso20/ionmux/internal/store"
	"github.com/espresso20/ionmux/internal/tui"
	"github.com/espresso20/ionmux/internal/updater"
	"github.com/espresso20/ionmux/skills"
)

var version = "dev"

func main() {
	if version != "" && version != "dev" {
		updater.SetVersion(version)
	}
	curVersion := updater.CurrentVersion()

	cmd := "tui"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	// Handle commands that do not need SQLite before opening ionmux.db so
	// `ionmux --help`, `ionmux --version`, and `ionmux update` work on read-only filesystems.
	switch cmd {
	case "version", "-v", "--version":
		fmt.Printf("ionmux %s (%s/%s)\n", curVersion, runtime.GOOS, runtime.GOARCH)
		return
	case "update", "check-update":
		res, err := updater.Check(context.Background(), curVersion)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ionmux update: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(res.Summary)
		if res.UpdateAvailable {
			fmt.Printf("  Release: %s\n", res.ReleaseURL)
			fmt.Printf("  Upgrade: %s\n", res.UpgradeCommand)
		}
		return
	case "help", "-h", "--help":
		topicSlug := ""
		if len(os.Args) > 2 {
			topicSlug = os.Args[2]
		}
		printHelp(topicSlug)
		return
	case "skill", "skills":
		handleSkillSubcommand(os.Args[2:])
		return
	case "bench":
		if benchArgsNeedNoStore(os.Args[2:]) {
			runBench(nil, nil, config.Config{}, os.Args[2:])
			return
		}
	case "pull":
		if len(os.Args) < 3 {
			fmt.Println("Usage: ionmux pull <preset-or-hf-repo>")
			fmt.Println("\nCurated local model presets:")
			for _, p := range discovery.Presets {
				fmt.Printf("  %-13s  (%2dGB+ RAM)  %s\n", p.Alias, p.MinRAMGB, p.Description)
			}
			os.Exit(0)
		}
		if err := discovery.PullMLXModel(os.Args[2]); err != nil {
			log.Fatalf("ionmux pull: %v", err)
		}
		return
	}

	cfg := config.Load()

	// Commands that only need config (no DB write).
	switch cmd {
	case "setup", "doctor":
		rep := discovery.Scan(context.Background(), cfg)
		printSetup(rep)
		return
	case "agent":
		handleAgentSubcommand(cfg, os.Args[2:])
		return
	case "mcp":
		if len(os.Args) > 2 {
			handleMCPSubcommand(cfg, os.Args[2:])
			return
		}
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("ionmux: open store: %v", err)
	}
	defer st.Close()

	orch := orchestrator.NewFromConfig(st, cfg)
	defer orch.Close()

	switch cmd {
	case "tui":
		orch.SetSource("tui")
		if err := tui.Run(orch); err != nil {
			log.Fatalf("ionmux tui: %v", err)
		}

	case "dash", "dashboard", "top":
		if len(os.Args) > 2 && (os.Args[2] == "--web" || os.Args[2] == "web") {
			orch.SetSource("web")
			normAddr, err := browser.NormalizeLoopbackAddr(cfg.Addr)
			if err != nil {
				log.Fatalf("ionmux dash --web: %v", err)
			}
			u, err := browser.LoopbackURL(normAddr, "")
			if err != nil {
				log.Fatalf("ionmux dash --web: %v", err)
			}
			// If a ionmux Swarm Monitor is already serving valid telemetry on this loopback port,
			// reuse it directly; otherwise start our own loopback-only listener here.
			if server.ProbeLoopbackTelemetry(context.Background(), normAddr) {
				if err := browser.Open(u); err != nil {
					log.Printf("ionmux dash --web: open browser: %v", err)
				}
				fmt.Println("Opened Swarm Mission Control:", u)
				return
			}
			srv := server.New(orch)
			if err := serveHTTP(normAddr, srv, u, func() {
				log.Printf("ionmux Swarm Mission Control live on %s (loopback-only telemetry monitor)", u)
			}); err != nil {
				log.Fatalf("ionmux dash --web: %v", err)
			}
			return
		}
		orch.SetSource("dash")
		if err := tui.RunDashboard(orch); err != nil {
			log.Fatalf("ionmux dash: %v", err)
		}

	case "serve", "web":
		orch.SetSource("web")
		normAddr, err := browser.NormalizeLoopbackAddr(cfg.Addr)
		if err != nil {
			log.Fatalf("ionmux %s: %v", cmd, err)
		}
		u, err := browser.LoopbackURL(normAddr, "")
		if err != nil {
			log.Fatalf("ionmux %s: %v", cmd, err)
		}
		openURL := ""
		if cmd == "web" {
			openURL = u
		}
		srv := server.New(orch)
		if err := serveHTTP(normAddr, srv, openURL, func() {
			log.Printf("ionmux Swarm Mission Control monitor listening on %s (db: %s)", u, cfg.DBPath)
		}); err != nil {
			log.Fatalf("ionmux %s: %v", cmd, err)
		}

	case "mcp":
		orch.SetSource("mcp")
		sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ms := mcp.NewServer(orch)
		ms.SetVersion(curVersion)
		if err := ms.ServeStdio(sigCtx, os.Stdin, os.Stdout); err != nil {
			log.Fatalf("ionmux mcp: %v", err)
		}

	case "status":
		b, err := json.MarshalIndent(orch.Status(context.Background()), "", "  ")
		if err != nil {
			log.Fatalf("ionmux status: %v", err)
		}
		fmt.Println(string(b))

	case "bench":
		orch.SetSource("bench")
		runBench(st, orch, cfg, os.Args[2:])

	case "kill":
		n := orch.CancelAllLocal()
		fmt.Printf("Sent global swarm kill signal via SQLite WAL (canceled %d local jobs; running tui/web/mcp/bench swarms abort within ~300ms)\n", n)

	default:
		if strings.HasPrefix(cmd, "ionmux_") {
			fmt.Fprintf(os.Stderr, "'%s' is an internal MCP tool called by your AI client, not a terminal command.\n", cmd)
			fmt.Fprintf(os.Stderr, "For terminal status, run:  ionmux status  (or: ionmux mcp status)\n")
			fmt.Fprintf(os.Stderr, "For all terminal commands: ionmux help\n")
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "unknown command: %s\nrun 'ionmux help' for usage\n", cmd)
		os.Exit(2)
	}
}

// benchArgsNeedNoStore reports whether `ionmux bench <args>` can run completely
// offline without opening ionmux.db (e.g. `--ablation`, `--ablation=true`, `--help`).
func benchArgsNeedNoStore(args []string) bool {
	for _, raw := range args {
		if raw == "--" {
			break
		}
		a := strings.ToLower(strings.TrimSpace(raw))
		switch a {
		case "-h", "--help", "-help", "--ablation", "-ablation", "--ablation=true", "-ablation=true", "--ablation=1", "-ablation=1":
			return true
		}
	}
	return false
}

func serveHTTP(addr string, srv *server.Server, openURL string, onListen func()) error {
	normAddr, err := browser.NormalizeLoopbackAddr(addr)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", normAddr)
	if err != nil {
		return err
	}
	httpSrv := server.NewHTTPServer(normAddr, srv.Handler())

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-sigCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	if onListen != nil {
		onListen()
	}
	if openURL != "" {
		if err := browser.Open(openURL); err != nil {
			log.Printf("ionmux: open browser: %v", err)
		}
	}
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func helpTopicSlugs() string {
	slugs := make([]string, len(helpdocs.Topics))
	for i, t := range helpdocs.Topics {
		slugs[i] = t.Slug
	}
	return strings.Join(slugs, ", ")
}

func mcpClientIDs() string {
	clients := mcpwire.Clients()
	ids := make([]string, len(clients))
	for i, c := range clients {
		ids[i] = c.ID
	}
	return strings.Join(ids, "|")
}

func agentPresetKeys(sep string) string {
	keys := make([]string, len(orchestrator.AgentPresets))
	for i, p := range orchestrator.AgentPresets {
		keys[i] = p.Key
	}
	return strings.Join(keys, sep)
}

func printHelp(slug string) {
	t, ok := helpdocs.Find(slug)
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown help topic: %s\navailable topics: %s\n", slug, helpTopicSlugs())
		os.Exit(2)
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#c084fc"))
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#2e3c54")).Padding(1, 2)
	fmt.Println(box.Render(title.Render("⑂ IONMUX MANUAL // "+t.Title) + "\n\n" + t.Body))
}

func handleMCPSubcommand(cfg config.Config, args []string) {
	switch args[0] {
	case "status":
		for _, c := range mcpwire.Clients() {
			st := "not wired"
			if c.Wired {
				st = "WIRED"
			}
			det := ""
			if c.Detected {
				det = " (detected)"
			}
			fmt.Printf("  %-15s  %-10s  %s%s\n", c.ID, st, c.ConfigPath, det)
		}
	case "install", "wire":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "usage: ionmux mcp install <%s>\n", mcpClientIDs())
			os.Exit(2)
		}
		c, err := mcpwire.Wire(args[1], cfg.DBPath)
		if err != nil {
			log.Fatalf("ionmux mcp install: %v", err)
		}
		fmt.Printf("✓ Wired ionmux MCP into %s (%s)\n", c.Name, c.ConfigPath)
		fmt.Println("  Tip: run 'ionmux skill install' to add the /ionmux orchestrator skill.")
	case "remove", "unwire":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "usage: ionmux mcp remove <%s>\n", mcpClientIDs())
			os.Exit(2)
		}
		c, err := mcpwire.Unwire(args[1])
		if err != nil {
			log.Fatalf("ionmux mcp remove: %v", err)
		}
		fmt.Printf("✓ Removed ionmux MCP from %s (%s)\n", c.Name, c.ConfigPath)
	default:
		fmt.Fprintln(os.Stderr, "usage: ionmux mcp [status|install <client>|remove <client>]")
		os.Exit(2)
	}
}

func skillTargetIDs() string {
	targets := mcpwire.SkillTargets()
	ids := make([]string, 0, len(targets)+2)
	ids = append(ids, "all")
	for _, t := range targets {
		ids = append(ids, t.ID)
	}
	ids = append(ids, "project")
	return strings.Join(ids, "|")
}

func handleSkillSubcommand(args []string) {
	sub := "status"
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
	}
	switch sub {
	case "status", "list":
		for _, t := range mcpwire.SkillTargets() {
			st := "not installed"
			if t.Installed {
				if t.UpToDate {
					st = "INSTALLED"
				} else {
					st = "OUTDATED"
				}
			}
			det := ""
			if t.Detected {
				det = " (detected)"
			}
			fmt.Printf("  %-13s  %-14s  %s%s\n", t.ID, st, t.SkillPath, det)
		}
	case "show", "print":
		fmt.Print(skills.IonmuxSkillMD)
	case "install", "add":
		target := "all"
		if len(args) > 1 {
			target = strings.ToLower(strings.TrimSpace(args[1]))
		}
		switch target {
		case "all", "auto":
			installed, err := mcpwire.InstallAllDetectedSkills()
			if err != nil {
				log.Fatalf("ionmux skill install: %v", err)
			}
			for _, t := range installed {
				fmt.Printf("✓ Installed /ionmux skill for %s (%s)\n", t.Name, t.SkillPath)
			}
		case "project", "workspace", "local":
			p, err := mcpwire.InstallProjectSkill("")
			if err != nil {
				log.Fatalf("ionmux skill install project: %v", err)
			}
			fmt.Printf("✓ Installed project /ionmux skill (%s)\n", p)
		default:
			t, err := mcpwire.InstallSkill(target)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ionmux skill install: %v\nusage: ionmux skill install [%s]\n", err, skillTargetIDs())
				os.Exit(2)
			}
			fmt.Printf("✓ Installed /ionmux skill for %s (%s)\n", t.Name, t.SkillPath)
		}
	case "remove", "uninstall":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "usage: ionmux skill remove <%s>\n", skillTargetIDs())
			os.Exit(2)
		}
		target := strings.ToLower(strings.TrimSpace(args[1]))
		switch target {
		case "all":
			removed, err := mcpwire.RemoveAllInstalledSkills()
			if err != nil {
				log.Fatalf("ionmux skill remove all: %v", err)
			}
			if len(removed) == 0 {
				fmt.Println("No global /ionmux skills installed.")
				return
			}
			for _, t := range removed {
				fmt.Printf("✓ Removed /ionmux skill from %s (%s)\n", t.Name, t.SkillPath)
			}
		case "project", "workspace", "local":
			p, err := mcpwire.RemoveProjectSkill("")
			if err != nil {
				log.Fatalf("ionmux skill remove project: %v", err)
			}
			fmt.Printf("✓ Removed project /ionmux skill (%s)\n", p)
		default:
			t, err := mcpwire.RemoveSkill(target)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ionmux skill remove: %v\nusage: ionmux skill remove <%s>\n", err, skillTargetIDs())
				os.Exit(2)
			}
			fmt.Printf("✓ Removed /ionmux skill from %s (%s)\n", t.Name, t.SkillPath)
		}
	default:
		fmt.Fprintf(os.Stderr, "usage: ionmux skill [status|install [%s]|remove <%s>|show]\n", skillTargetIDs(), skillTargetIDs())
		os.Exit(2)
	}
}

func printSetup(r discovery.Report) {
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#c084fc"))
	okSt := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#34d399"))
	dim := lipgloss.NewStyle().Foreground(lipgloss.Color("#8b9ab0"))
	head := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#4f9cff"))
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#c084fc")).Padding(1, 2)

	out := title.Render("⑂ IONMUX // SYSTEM SETUP & AI STACK") + "\n\n"
	out += head.Render("HARDWARE & SILICON TIER") + "\n"
	out += fmt.Sprintf("  Chip:        %s (%s/%s)\n", r.Chip, r.OS, r.Arch)
	memKind := "RAM"
	if r.OS == "darwin" {
		memKind = "unified"
	}
	out += fmt.Sprintf("  Memory:      %.1f / %.0f GB %s  [%s]\n", r.UsedRAMGB, r.TotalRAMGB, memKind, okSt.Render(r.RAMTier))
	out += fmt.Sprintf("  Recommended: %s\n\n", dim.Render(r.RecommendedSpec))

	out += head.Render("LOCAL LLM ENGINES") + "\n"
	for _, e := range r.LocalEngines {
		st := dim.Render("not installed")
		if e.Running {
			st = okSt.Render("● LIVE") + dim.Render(fmt.Sprintf(" (%s · %d models)", e.Endpoint, len(e.Models)))
		} else if e.Installed {
			st = lipgloss.NewStyle().Foreground(lipgloss.Color("#f59e0b")).Render("○ installed (stopped)")
		}
		out += fmt.Sprintf("  %-14s %s\n", e.Name, st)
	}

	out += "\n" + head.Render("ORCHESTRATORS") + "\n"
	for _, o := range r.Orchestrators {
		badge := dim.Render("○ unconfigured")
		if o.MCPWired {
			badge = okSt.Render("● MCP WIRED")
		} else if o.Offline {
			badge = okSt.Render("● READY (offline)")
		} else if o.KeySet {
			badge = okSt.Render("● API KEY SET")
		}
		cliNote := ""
		if o.CLIPath != "" {
			cliNote = dim.Render(" · CLI detected")
		}
		act := ""
		if o.Active {
			act = title.Render(" ★")
		}
		out += fmt.Sprintf("  %-18s %s  %s%s%s\n", o.Name, badge, dim.Render(o.ActiveName), cliNote, act)
	}

	out += "\n" + head.Render("CURATED LOCAL MODELS (ionmux pull <alias>)") + "\n"
	for _, p := range r.Presets {
		tag := dim.Render("○ ionmux pull " + p.Alias)
		if p.Installed {
			tag = okSt.Render("✓ installed")
		}
		out += fmt.Sprintf("  %-13s  %-22s  %s\n", p.Alias, tag, dim.Render(p.Description))
	}

	fmt.Println(box.Render(out))
}

func resolveEditorCommand(editor, filePath string) *exec.Cmd {
	ed := strings.TrimSpace(editor)
	if len(ed) >= 2 && ((ed[0] == '"' && ed[len(ed)-1] == '"') || (ed[0] == '\'' && ed[len(ed)-1] == '\'')) {
		ed = strings.TrimSpace(ed[1 : len(ed)-1])
	}
	defaultEditor := func() string {
		if runtime.GOOS == "windows" {
			return "notepad"
		}
		return "vi"
	}
	if ed == "" {
		ed = defaultEditor()
	}
	if info, err := os.Stat(ed); err == nil && !info.IsDir() {
		return exec.Command(ed, filePath)
	}
	parts := strings.Fields(ed)
	if len(parts) == 0 {
		return exec.Command(defaultEditor(), filePath)
	}
	return exec.Command(parts[0], append(parts[1:], filePath)...)
}

func handleAgentSubcommand(cfg config.Config, args []string) {
	sub := "show"
	if len(args) > 0 {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
	}
	raw, path, err := orchestrator.ReadAgentMD()
	if err != nil {
		log.Fatalf("ionmux agent: %v", err)
	}

	switch sub {
	case "show", "path":
		if sub == "path" {
			fmt.Println(path)
			return
		}
		fmt.Printf("# Path: %s\n# Scope: %s | Inherit Workspace AGENTS.md: %v\n\n%s\n",
			path, config.NormalizeAgentScope(cfg.AgentMDScope), cfg.AgentMDInheritWorkspace, strings.TrimSpace(raw))

	case "scope":
		if len(args) < 2 {
			fmt.Printf("Current AGENT.md scope: %s (options: local | all | off)\n", config.NormalizeAgentScope(cfg.AgentMDScope))
			return
		}
		next := config.NormalizeAgentScope(args[1])
		cfg.AgentMDScope = next
		if _, err := config.Save(cfg); err != nil {
			log.Fatalf("ionmux agent scope: %v", err)
		}
		fmt.Printf("✓ Set AGENT.md scope to %q (active on next turn)\n", next)

	case "inherit":
		if len(args) < 2 {
			fmt.Printf("Inherit workspace AGENTS.md/CLAUDE.md/GEMINI.md: %v (usage: ionmux agent inherit <on|off>)\n", cfg.AgentMDInheritWorkspace)
			return
		}
		v := strings.ToLower(strings.TrimSpace(args[1]))
		cfg.AgentMDInheritWorkspace = v == "1" || v == "true" || v == "yes" || v == "on"
		if _, err := config.Save(cfg); err != nil {
			log.Fatalf("ionmux agent inherit: %v", err)
		}
		fmt.Printf("✓ Set workspace AGENTS.md inheritance to %v\n", cfg.AgentMDInheritWorkspace)

	case "edit":
		editor := strings.TrimSpace(os.Getenv("VISUAL"))
		if editor == "" {
			editor = strings.TrimSpace(os.Getenv("EDITOR"))
		}
		cmd := resolveEditorCommand(editor, path)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			log.Fatalf("ionmux agent edit (%s): %v", cmd.Path, err)
		}
		fmt.Printf("✓ Updated %s (active on next turn)\n", path)

	case "preset":
		if len(args) < 2 {
			fmt.Printf("Usage: ionmux agent preset <%s>\n", agentPresetKeys("|"))
			fmt.Println("\nAvailable presets:")
			for _, p := range orchestrator.AgentPresets {
				fmt.Printf("  %-13s  %s\n", p.Key, strings.Join(p.Rules, ", "))
			}
			os.Exit(0)
		}
		md, _, ok := orchestrator.ApplyAgentPreset(args[1], raw)
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown preset %q (choose: %s)\n", args[1], agentPresetKeys(", "))
			os.Exit(2)
		}
		savedPath, err := orchestrator.WriteAgentMD(md)
		if err != nil {
			log.Fatalf("ionmux agent preset: %v", err)
		}
		fmt.Printf("✓ Applied %q preset to %s (preserved ## Custom Rules)\n", args[1], savedPath)

	case "reset":
		savedPath, err := orchestrator.WriteAgentMD(orchestrator.DefaultAgentMD)
		if err != nil {
			log.Fatalf("ionmux agent reset: %v", err)
		}
		fmt.Printf("✓ Reset %s to DefaultAgentMD\n", savedPath)

	default:
		fmt.Fprintln(os.Stderr, "usage: ionmux agent [show|path|edit|scope <local|all|off>|inherit <on|off>|preset <coder|electronics|analysis|architect>|reset]")
		os.Exit(2)
	}
}
