package orchestrator

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/store"
)

// DefaultAgentMD is seeded into ~/.ionmux/AGENT.md on first run if no file exists.
const DefaultAgentMD = `# ionmux Global Agent Standard (AGENT.md)

You are operating inside **ionmux**, a local-first cloud-to-local GPU multiplexer workbench.

## Core Directives
- Be concise, direct, and technically accurate. Avoid filler and lecturing.
- Never invent hardware pinouts, register addresses, or API signatures; ask for a datasheet or file snippet if missing.
- Format code in fenced Markdown blocks with language tags (` + "```go" + `, ` + "```python" + `, ` + "```c" + `, etc.).

## Smart Orchestrator Delegation Policy (Save Paid Cloud Tokens)
- **Keep in Cloud**: high-level architecture, UI/UX design, ambiguous product decisions, final multi-file integration review.
- **Offload to Local GPU (` + "`ionmux_batch_local`" + ` / ` + "`ionmux_ask_local`" + ` / ` + "`ionmux_summarize_files`" + `)**:
  - ` + "`tier: \"fast\"`" + `: reading/summarizing files or logs off disk (0 cloud tokens), JSON/regex extraction, docstrings, boilerplate transforms.
  - ` + "`tier: \"code\"`" + `: well-specified functions, unit tests, C/Go/Python snippets, register math, targeted refactors with explicit signatures.
  - Batch independent subtasks into a single ` + "`ionmux_batch_local`" + ` call for KV prefix reuse and parallel execution.
`

// AgentMDPath returns the canonical path to ~/.ionmux/AGENT.md (overridable via IONMUX_AGENT_MD).
func AgentMDPath() string {
	if p := strings.TrimSpace(os.Getenv("IONMUX_AGENT_MD")); p != "" {
		return config.ExpandHome(p)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "AGENT.md"
	}
	return filepath.Join(home, ".ionmux", "AGENT.md")
}

// ReadAgentMD loads AGENT.md, creating it with DefaultAgentMD if it does not yet exist.
func ReadAgentMD() (string, string, error) {
	p := AgentMDPath()
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			_ = config.AtomicWriteFile(p, []byte(DefaultAgentMD), 0o600)
			return DefaultAgentMD, p, nil
		}
		return "", p, err
	}
	return string(data), p, nil
}

// WriteAgentMD atomically persists updated AGENT.md contents to disk with strict 0600 permissions.
func WriteAgentMD(content string) (string, error) {
	p := AgentMDPath()
	return p, config.AtomicWriteFile(p, []byte(content), 0o600)
}

// AgentRule defines one toggleable directive in the AGENT.md Policy Builder.
type AgentRule struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Marker string `json:"-"` // substring used to detect if this directive is active in AGENT.md
	Bullet string `json:"-"` // markdown line emitted under ## Active Directives
}

// AgentPreset defines a curated bundle of AgentRule keys.
type AgentPreset struct {
	Key   string   `json:"key"`
	Label string   `json:"label"`
	Rules []string `json:"rules"`
}

// AgentRules is the canonical ordered list of toggleable AGENT.md directives
// shared across the TUI Policy Builder (Ctrl+A) and CLI (ionmux agent).
var AgentRules = []AgentRule{
	{
		Key:    "concise",
		Label:  "Zero Fluff / Concise",
		Marker: "**Zero Fluff:**",
		Bullet: `- **Zero Fluff:** Skip pleasantries ("Certainly!", "Great question!"). Answer directly and concisely.`,
	},
	{
		Key:    "code_first",
		Label:  "Code-First Output",
		Marker: "**Code-First:**",
		Bullet: `- **Code-First:** Lead with clean, runnable fenced code blocks (with language tags) before brief explanation.`,
	},
	{
		Key:    "no_hallucinate",
		Label:  "Anti-Hallucination",
		Marker: "**Strict Accuracy:**",
		Bullet: `- **Strict Accuracy:** Never guess pinouts, register hex addresses, library APIs, or file paths; say when a datasheet or snippet is needed.`,
	},
	{
		Key:    "hw_safety",
		Label:  "3.3V/5V Hardware Safety",
		Marker: "**Hardware Safety:**",
		Bullet: `- **Hardware Safety:** Always flag logic-level mismatches (3.3V vs 5V), missing pull-ups, and power-rail hazards before wiring advice.`,
	},
	{
		Key:    "diff_only",
		Label:  "Minimal Diffs Only",
		Marker: "**Minimal Diffs:**",
		Bullet: `- **Minimal Diffs:** Only output changed functions or concise diffs instead of repeating unchanged boilerplate.`,
	},
	{
		Key:    "unit_tests",
		Label:  "Include Unit Tests",
		Marker: "**Verify With Tests:**",
		Bullet: `- **Verify With Tests:** Pair non-trivial generated functions with a minimal, runnable unit test.`,
	},
	{
		Key:    "edge_cases",
		Label:  "Edge-Case Checklist",
		Marker: "**Edge Cases:**",
		Bullet: `- **Edge Cases:** End complex solutions with a 2-3 bullet checklist of edge cases and assumptions.`,
	},
}

// AgentPresets are one-click policy bundles for common engineering workflows.
var AgentPresets = []AgentPreset{
	{
		Key:   "coder",
		Label: "Coder",
		Rules: []string{"concise", "code_first", "no_hallucinate", "diff_only", "unit_tests"},
	},
	{
		Key:   "electronics",
		Label: "Electronics",
		Rules: []string{"concise", "code_first", "no_hallucinate", "hw_safety"},
	},
	{
		Key:   "analysis",
		Label: "Technical Analysis",
		Rules: []string{"concise", "no_hallucinate", "edge_cases"},
	},
	{
		Key:   "architect",
		Label: "Architect",
		Rules: []string{"concise", "code_first", "no_hallucinate", "edge_cases"},
	},
}

// DetectAgentToggles inspects raw AGENT.md content and returns which standard
// directives are currently enabled.
func DetectAgentToggles(raw string) map[string]bool {
	out := make(map[string]bool, len(AgentRules))
	for _, r := range AgentRules {
		if r.Marker != "" && strings.Contains(raw, r.Marker) {
			out[r.Key] = true
		}
	}
	// Compatibility with DefaultAgentMD prose before first toggle regeneration.
	if strings.Contains(raw, "Be concise, direct, and technically accurate") || strings.Contains(raw, "Be direct, technical, and concise") {
		out["concise"] = true
	}
	if strings.Contains(raw, "Format code in fenced Markdown blocks") {
		out["code_first"] = true
	}
	if strings.Contains(raw, "Never invent hardware pinouts") {
		out["no_hallucinate"] = true
	}
	return out
}

// ExtractCustomAgentSection returns the existing "## Custom Rules" block (if any)
// so regenerating from toggles never clobbers user-written instructions.
func ExtractCustomAgentSection(raw string) string {
	const marker = "## Custom Rules"
	if idx := strings.Index(raw, marker); idx >= 0 {
		return strings.TrimSpace(raw[idx:])
	}
	return "## Custom Rules\n- Add any personal preferences or project standards here."
}

// GenerateAgentMD renders a complete AGENT.md from active toggle keys while
// preserving any existing "## Custom Rules" section.
func GenerateAgentMD(active map[string]bool, existingRaw string) string {
	customBlock := ExtractCustomAgentSection(existingRaw)

	var b strings.Builder
	b.WriteString("# ionmux Global Agent Standard (AGENT.md)\n\n")
	b.WriteString("You are operating inside **ionmux**, a local-first cloud-to-local GPU multiplexer workbench.\n\n")
	b.WriteString("## Active Directives\n")
	anyBullet := false
	for _, r := range AgentRules {
		if active[r.Key] && r.Bullet != "" {
			b.WriteString(r.Bullet + "\n")
			anyBullet = true
		}
	}
	if !anyBullet {
		b.WriteString("- Follow the Custom Rules below.\n")
	}
	b.WriteString("\n")
	b.WriteString(customBlock)
	b.WriteString("\n")
	return b.String()
}

// ApplyAgentPreset generates AGENT.md for a named preset ("coder", "electronics",
// "analysis", "architect"), preserving existing custom rules.
func ApplyAgentPreset(presetKey, existingRaw string) (string, map[string]bool, bool) {
	k := strings.ToLower(strings.TrimSpace(presetKey))
	for _, p := range AgentPresets {
		if p.Key == k {
			active := make(map[string]bool, len(p.Rules))
			for _, rk := range p.Rules {
				active[rk] = true
			}
			return GenerateAgentMD(active, existingRaw), active, true
		}
	}
	return "", nil, false
}

// ReadWorkspaceAgentMD looks for an existing repo-level agent instructions file
// (AGENTS.md, CLAUDE.md, or GEMINI.md) in dir, capped at 16 KiB so small local
// models never overflow their context window. Symlinks are rejected via OpenRoot+Lstat.
func ReadWorkspaceAgentMD(dir string) (string, string) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil || dir == "" {
			return "", ""
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", ""
	}
	defer root.Close()

	const maxBytes = 16 * 1024
	candidates := []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"}
	for _, name := range candidates {
		fi, err := root.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		f, err := root.Open(name)
		if err != nil {
			continue
		}
		fInfo, serr := f.Stat()
		if serr != nil || !fInfo.Mode().IsRegular() || !os.SameFile(fi, fInfo) {
			_ = f.Close()
			continue
		}
		b, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
		_ = f.Close()
		if rerr != nil {
			continue
		}
		if len(b) > maxBytes {
			cut := maxBytes
			for cut > 0 && !utf8.RuneStart(b[cut]) {
				cut--
			}
			b = append(b[:cut], []byte("\n...[truncated at 16 KiB]")...)
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			return s, filepath.Join(dir, name)
		}
	}
	return "", ""
}

// buildStaticSystemPrompt returns an immutable prefix (role + scoped AGENT.md) so local
// engines' prefix KV cache stays warm across turns without re-prefilling token 0..N.
//
// When isMCPWorker is true (ionmux_ask_local, ionmux_batch_local, ionmux_compete_local),
// global AGENT.md is intentionally omitted so the calling cloud orchestrator has clean,
// deterministic control over the local worker without conflicting style directives.
func buildStaticSystemPrompt(lane string, cfg config.Config, isMCPWorker bool, workspaceDir string) string {
	if isMCPWorker {
		return "You are a fast, precise local GPU worker executing a delegated subtask for a cloud orchestrator inside ionmux. Follow the caller's exact instructions and requested output format strictly.\n"
	}

	var b strings.Builder
	if lane == store.LaneCloud {
		b.WriteString("You are the Cloud Orchestrator inside ionmux, a local-first Cloud-to-Local-GPU multiplexer.\n")
	} else {
		b.WriteString("You are the Local GPU Silicon Model running on the user's machine inside ionmux.\n")
	}

	scope := config.NormalizeAgentScope(cfg.AgentMDScope)
	injectGlobal := scope == "all" || (scope == "local" && lane == store.LaneLocal)
	if injectGlobal {
		if agentMD, _, err := ReadAgentMD(); err == nil && strings.TrimSpace(agentMD) != "" {
			b.WriteString("\n--- AGENT.MD STANDARD INSTRUCTIONS ---\n")
			b.WriteString(strings.TrimSpace(agentMD))
			b.WriteString("\n")
		}
	}

	if lane == store.LaneLocal && cfg.AgentMDInheritWorkspace {
		if wsMD, wsPath := ReadWorkspaceAgentMD(workspaceDir); wsMD != "" {
			b.WriteString("\n--- WORKSPACE AGENT RULES (" + filepath.Base(wsPath) + ") ---\n")
			b.WriteString(wsMD)
			b.WriteString("\n")
		}
	}
	return b.String()
}
