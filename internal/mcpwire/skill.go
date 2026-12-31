package mcpwire

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/skills"
)

// SkillTarget describes an orchestrator's global Agent Skills directory where
// the `/ionmux` SKILL.md can be installed and discovered automatically.
type SkillTarget struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SkillPath string `json:"skill_path"`
	Detected  bool   `json:"detected"`
	Installed bool   `json:"installed"`
	UpToDate  bool   `json:"up_to_date"`
}

// SkillTargets returns all supported global Agent Skill targets across macOS,
// Linux, and Windows with live detection and installation status.
func SkillTargets() []SkillTarget {
	home, _ := os.UserHomeDir()

	defs := []struct {
		id, name, skillPath, bin string
		detectPaths              []string
	}{
		{
			id:          "antigravity",
			name:        "Antigravity",
			skillPath:   filepath.Join(home, ".gemini", "config", "skills", "ionmux", "SKILL.md"),
			bin:         "agy",
			detectPaths: []string{filepath.Join(home, ".gemini", "config"), filepath.Join(home, ".gemini", "antigravity")},
		},
		{
			id:          "claude-code",
			name:        "Claude Code",
			skillPath:   filepath.Join(home, ".claude", "skills", "ionmux", "SKILL.md"),
			bin:         "claude",
			detectPaths: []string{filepath.Join(home, ".claude"), filepath.Join(home, ".claude.json")},
		},
		{
			id:          "codex",
			name:        "OpenAI Codex CLI",
			skillPath:   filepath.Join(home, ".codex", "skills", "ionmux", "SKILL.md"),
			bin:         "codex",
			detectPaths: []string{filepath.Join(home, ".codex")},
		},
		{
			id:          "gemini-cli",
			name:        "Gemini CLI",
			skillPath:   filepath.Join(home, ".gemini", "skills", "ionmux", "SKILL.md"),
			bin:         "gemini",
			detectPaths: []string{filepath.Join(home, ".gemini", "settings.json")},
		},
		{
			id:          "cursor",
			name:        "Cursor IDE",
			skillPath:   filepath.Join(home, ".cursor", "skills", "ionmux", "SKILL.md"),
			bin:         "cursor",
			detectPaths: []string{filepath.Join(home, ".cursor")},
		},
		{
			id:          "agents",
			name:        "Universal (~/.agents/skills)",
			skillPath:   filepath.Join(home, ".agents", "skills", "ionmux", "SKILL.md"),
			detectPaths: []string{filepath.Join(home, ".agents")},
		},
	}

	out := make([]SkillTarget, 0, len(defs))
	for _, d := range defs {
		detected := false
		for _, p := range d.detectPaths {
			if pathExists(p) {
				detected = true
				break
			}
		}
		if !detected && d.bin != "" {
			if _, err := exec.LookPath(d.bin); err == nil {
				detected = true
			}
		}
		installed, upToDate := skillInstallState(d.skillPath)
		out = append(out, SkillTarget{
			ID:        d.id,
			Name:      d.name,
			SkillPath: d.skillPath,
			Detected:  detected || installed,
			Installed: installed,
			UpToDate:  upToDate,
		})
	}
	return out
}

// InstallSkill writes the embedded ionmux SKILL.md to a single supported target.
func InstallSkill(targetID string) (SkillTarget, error) {
	t, ok := findSkillTarget(targetID)
	if !ok {
		return SkillTarget{}, fmt.Errorf("unknown skill target: %s", targetID)
	}
	if err := writeSkillFile(t.SkillPath); err != nil {
		return t, err
	}
	t.Detected = true
	t.Installed = true
	t.UpToDate = true
	return t, nil
}

// InstallAllDetectedSkills installs the ionmux SKILL.md into every detected
// orchestrator skill directory. If none are detected, it falls back to the
// universal ~/.agents/skills/ionmux/SKILL.md location.
func InstallAllDetectedSkills() ([]SkillTarget, error) {
	targets := SkillTargets()
	var selected []SkillTarget
	for _, t := range targets {
		if t.Detected {
			selected = append(selected, t)
		}
	}
	if len(selected) == 0 {
		t, err := InstallSkill("agents")
		if err != nil {
			return nil, err
		}
		return []SkillTarget{t}, nil
	}
	out := make([]SkillTarget, 0, len(selected))
	for _, t := range selected {
		if err := writeSkillFile(t.SkillPath); err != nil {
			return out, err
		}
		t.Installed = true
		t.UpToDate = true
		out = append(out, t)
	}
	return out, nil
}

// RemoveSkill deletes ionmux/SKILL.md (and its empty ionmux/ folder) from a target.
func RemoveSkill(targetID string) (SkillTarget, error) {
	t, ok := findSkillTarget(targetID)
	if !ok {
		return SkillTarget{}, fmt.Errorf("unknown skill target: %s", targetID)
	}
	if err := removeSkillFile(t.SkillPath); err != nil {
		return t, err
	}
	t.Installed = false
	t.UpToDate = false
	return t, nil
}

// RemoveAllInstalledSkills removes ionmux/SKILL.md from every global target
// where it is currently installed.
func RemoveAllInstalledSkills() ([]SkillTarget, error) {
	var removed []SkillTarget
	for _, t := range SkillTargets() {
		if !t.Installed {
			continue
		}
		if err := removeSkillFile(t.SkillPath); err != nil {
			return removed, err
		}
		t.Installed = false
		t.UpToDate = false
		removed = append(removed, t)
	}
	return removed, nil
}

// InstallProjectSkill writes <workDir>/.agents/skills/ionmux/SKILL.md so a
// repository shares the /ionmux skill with anyone working in that workspace.
func InstallProjectSkill(workDir string) (string, error) {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	p := filepath.Join(dir, ".agents", "skills", "ionmux", "SKILL.md")
	if err := writeSkillFile(p); err != nil {
		return p, err
	}
	return p, nil
}

// RemoveProjectSkill removes <workDir>/.agents/skills/ionmux/SKILL.md.
func RemoveProjectSkill(workDir string) (string, error) {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	p := filepath.Join(dir, ".agents", "skills", "ionmux", "SKILL.md")
	if err := removeSkillFile(p); err != nil {
		return p, err
	}
	return p, nil
}

func findSkillTarget(id string) (SkillTarget, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, t := range SkillTargets() {
		if t.ID == id {
			return t, true
		}
	}
	return SkillTarget{}, false
}

func skillInstallState(path string) (installed bool, upToDate bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	return true, string(raw) == skills.IonmuxSkillMD
}

func writeSkillFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return config.AtomicWriteFile(path, []byte(skills.IonmuxSkillMD), 0o644)
}

func removeSkillFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Remove the ionmux/ directory only if empty (preserves any user-added files).
	_ = os.Remove(filepath.Dir(path))
	return nil
}
