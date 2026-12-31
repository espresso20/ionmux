package mcpwire

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/espresso20/ionmux/skills"
)

func TestIonmuxSkillFrontmatterAndHygiene(t *testing.T) {
	md := skills.IonmuxSkillMD
	if !strings.HasPrefix(md, "---\n") {
		t.Fatalf("SKILL.md must start with YAML frontmatter")
	}
	if !strings.Contains(md, "name: ionmux\n") {
		t.Fatalf("SKILL.md missing 'name: ionmux' frontmatter")
	}
	if !strings.Contains(md, "description:") {
		t.Fatalf("SKILL.md missing 'description:' frontmatter")
	}
	if strings.ContainsAny(md, "—–") {
		t.Fatalf("SKILL.md contains em/en dash")
	}
	for _, tool := range []string{"ionmux_status", "ionmux_batch_local", "ionmux_summarize_files", "ionmux_ask_local"} {
		if !strings.Contains(md, tool) {
			t.Fatalf("SKILL.md missing core MCP tool %q", tool)
		}
	}
}

func TestSkillInstallStatusAndRemoveLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("PATH", t.TempDir()) // prevent host binaries from influencing detection

	// Create only ~/.claude and ~/.gemini/config to test detected-only install.
	if err := os.MkdirAll(filepath.Join(home, ".claude", "skills", "other-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(home, ".claude", "skills", "other-skill", "SKILL.md")
	if err := os.WriteFile(sibling, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}

	installed, err := InstallAllDetectedSkills()
	if err != nil {
		t.Fatalf("InstallAllDetectedSkills: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, item := range installed {
		gotIDs[item.ID] = true
		if !item.Installed || !item.UpToDate {
			t.Fatalf("expected installed & up-to-date target, got %+v", item)
		}
	}
	if !gotIDs["antigravity"] || !gotIDs["claude-code"] {
		t.Fatalf("expected antigravity and claude-code installed, got %v", gotIDs)
	}
	if gotIDs["codex"] || gotIDs["agents"] {
		t.Fatalf("unexpected undetected targets installed: %v", gotIDs)
	}

	// Outdated detection when disk file diverges.
	claudeSkill := filepath.Join(home, ".claude", "skills", "ionmux", "SKILL.md")
	if err := os.WriteFile(claudeSkill, []byte("old version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cTarget, ok := findSkillTarget("claude-code")
	if !ok || !cTarget.Installed || cTarget.UpToDate {
		t.Fatalf("expected claude-code Installed=true UpToDate=false, got %+v", cTarget)
	}

	// Re-installing brings it back up to date.
	cTarget, err = InstallSkill("claude-code")
	if err != nil || !cTarget.Installed || !cTarget.UpToDate {
		t.Fatalf("re-install claude-code failed: %+v err=%v", cTarget, err)
	}

	// Unknown target fails cleanly.
	if _, err := InstallSkill("../evil"); err == nil {
		t.Fatalf("expected unknown/traversal target rejected")
	}

	// RemoveAllInstalledSkills cleans ionmux/SKILL.md and empty ionmux/ dir,
	// while leaving sibling skills untouched.
	removed, err := RemoveAllInstalledSkills()
	if err != nil {
		t.Fatalf("RemoveAllInstalledSkills: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("expected 2 removed targets, got %d", len(removed))
	}
	if _, err := os.Stat(claudeSkill); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, stat err=%v", claudeSkill, err)
	}
	if _, err := os.Stat(filepath.Dir(claudeSkill)); !os.IsNotExist(err) {
		t.Fatalf("expected empty ionmux/ dir removed, stat err=%v", err)
	}
	if raw, err := os.ReadFile(sibling); err != nil || string(raw) != "keep me\n" {
		t.Fatalf("sibling skill disturbed: raw=%q err=%v", string(raw), err)
	}

	// Project skill install & remove in an isolated workspace.
	proj := t.TempDir()
	projPath, err := InstallProjectSkill(proj)
	if err != nil {
		t.Fatalf("InstallProjectSkill: %v", err)
	}
	if raw, err := os.ReadFile(projPath); err != nil || string(raw) != skills.IonmuxSkillMD {
		t.Fatalf("project skill mismatch: err=%v len=%d", err, len(raw))
	}
	if _, err := RemoveProjectSkill(proj); err != nil {
		t.Fatalf("RemoveProjectSkill: %v", err)
	}
	if _, err := os.Stat(projPath); !os.IsNotExist(err) {
		t.Fatalf("expected project skill removed, err=%v", err)
	}
}

func TestInstallAllDetectedFallsBackToUniversalAgentsDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("PATH", t.TempDir())

	installed, err := InstallAllDetectedSkills()
	if err != nil {
		t.Fatalf("InstallAllDetectedSkills fallback: %v", err)
	}
	if len(installed) != 1 || installed[0].ID != "agents" {
		t.Fatalf("expected fallback to universal 'agents' target, got %+v", installed)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "ionmux", "SKILL.md")); err != nil {
		t.Fatalf("expected ~/.agents/skills/ionmux/SKILL.md created: %v", err)
	}
}
