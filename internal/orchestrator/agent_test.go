package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/store"
)

func TestGenerateAndDetectAgentMD(t *testing.T) {
	existing := "# old\n\n## Custom Rules\n- Always use Go 1.26 idioms.\n- Prefer stdlib over third-party libs.\n"
	active := map[string]bool{
		"concise":    true,
		"code_first": true,
		"unit_tests": true,
	}

	md := GenerateAgentMD(active, existing)
	if !strings.Contains(md, "**Zero Fluff:**") {
		t.Fatalf("expected concise directive in generated AGENT.md")
	}
	if !strings.Contains(md, "Always use Go 1.26 idioms.") {
		t.Fatalf("expected existing Custom Rules section to be preserved")
	}

	detected := DetectAgentToggles(md)
	for _, want := range []string{"concise", "code_first", "unit_tests"} {
		if !detected[want] {
			t.Errorf("expected DetectAgentToggles to detect %q", want)
		}
	}
	if detected["hw_safety"] || detected["diff_only"] {
		t.Errorf("unexpected toggle detected: %+v", detected)
	}
}

func TestApplyAgentPreset(t *testing.T) {
	md, active, ok := ApplyAgentPreset("electronics", "## Custom Rules\n- 3.3V logic only.\n")
	if !ok {
		t.Fatal("expected electronics preset to exist")
	}
	if !active["hw_safety"] {
		t.Fatal("expected electronics preset to enable hw_safety")
	}
	if !strings.Contains(md, "**Hardware Safety:**") {
		t.Fatal("expected Hardware Safety directive in generated output")
	}
	if !strings.Contains(md, "- 3.3V logic only.") {
		t.Fatal("expected custom rules to survive preset application")
	}

	if _, _, ok := ApplyAgentPreset("nonexistent", ""); ok {
		t.Fatal("expected unknown preset to return ok=false")
	}
}

func TestAgentMDScopeAndWorkspaceInheritance(t *testing.T) {
	tmp := t.TempDir()
	agentFile := filepath.Join(tmp, "AGENT.md")
	if err := os.WriteFile(agentFile, []byte("# Global Marker\n- GLOBAL_RULE_SENTINEL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IONMUX_AGENT_MD", agentFile)

	wsDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "CLAUDE.md"), []byte("WORKSPACE_RULE_SENTINEL"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Default scope ("local"): injects on Local interactive, skips Cloud interactive, skips MCP workers.
	cfgLocal := config.Config{AgentMDScope: "local"}
	if got := buildStaticSystemPrompt(store.LaneLocal, cfgLocal, false, wsDir); !strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("scope=local should inject AGENT.md on local interactive lane")
	}
	if got := buildStaticSystemPrompt(store.LaneCloud, cfgLocal, false, wsDir); strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("scope=local must NOT inject AGENT.md on cloud lane (avoids colliding with user's CLAUDE.md/GEMINI.md)")
	}
	if got := buildStaticSystemPrompt(store.LaneLocal, cfgLocal, true, wsDir); strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("MCP workers must NOT inherit global AGENT.md")
	}

	// 2. Scope "all": injects on both Cloud and Local interactive, still keeps MCP workers clean.
	cfgAll := config.Config{AgentMDScope: "all"}
	if got := buildStaticSystemPrompt(store.LaneCloud, cfgAll, false, wsDir); !strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("scope=all should inject AGENT.md on cloud interactive lane")
	}
	if got := buildStaticSystemPrompt(store.LaneLocal, cfgAll, true, wsDir); strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("scope=all must still keep headless MCP workers clean")
	}

	// 3. Scope "off": injects nowhere.
	cfgOff := config.Config{AgentMDScope: "off"}
	if got := buildStaticSystemPrompt(store.LaneLocal, cfgOff, false, wsDir); strings.Contains(got, "GLOBAL_RULE_SENTINEL") {
		t.Fatalf("scope=off must not inject AGENT.md")
	}

	// 4. Opt-in Workspace inheritance: picks up CLAUDE.md on Local interactive only, never Cloud.
	cfgInherit := config.Config{AgentMDScope: "off", AgentMDInheritWorkspace: true}
	if got := buildStaticSystemPrompt(store.LaneLocal, cfgInherit, false, wsDir); !strings.Contains(got, "WORKSPACE_RULE_SENTINEL") {
		t.Fatalf("AgentMDInheritWorkspace=true should inject workspace CLAUDE.md on local lane")
	}
	if got := buildStaticSystemPrompt(store.LaneCloud, cfgInherit, false, wsDir); strings.Contains(got, "WORKSPACE_RULE_SENTINEL") {
		t.Fatalf("AgentMDInheritWorkspace=true must NOT duplicate workspace rules on cloud lane")
	}
}
