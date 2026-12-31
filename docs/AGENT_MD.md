# Global `AGENT.md` policy builder

`ionmux` lets you keep a local-worker operating standard in `~/.ionmux/AGENT.md` without colliding with your existing `AGENTS.md`, `CLAUDE.md`, or `GEMINI.md` files. You can edit it from the Terminal UI (`Ctrl+A`), the CLI (`ionmux agent`), or any text editor.

Override the file location with `IONMUX_AGENT_MD=/path/to/AGENT.md`.

---

## Scope and isolation

By default, `AGENT.md` is scoped to **`local`** (interactive Local GPU chat and Fan-Out local lanes only):

| Scope | Interactive Local GPU | Interactive Cloud Lane | Headless MCP Workers (`ask_local`, `batch_local`, `compete_local`) |
| :--- | :--- | :--- | :--- |
| **`local`** *(default)* | Injected | Skipped (uses your Cloud CLI's own `CLAUDE.md` / `GEMINI.md` / `AGENTS.md`) | Always clean (follows caller's exact prompt) |
| **`all`** | Injected | Injected | Always clean |
| **`off`** | Skipped | Skipped | Always clean |

Headless MCP workers always stay clean because when a cloud orchestrator delegates a strict subtask (such as "return raw JSON only"), injecting global prose or unit-test directives into a 3B-7B local model can break structured output.

### Workspace `AGENTS.md` inheritance (opt-in)
Raw local models (`MLX`, `vLLM`, `Ollama`) do not read repo-level instruction files on their own. If you want interactive Local GPU lanes to inherit your current repository's `AGENTS.md`, `CLAUDE.md`, or `GEMINI.md` (capped at 16 KiB), turn on **Inherit CWD AGENTS.md**:

- TUI: `Ctrl+A` -> press `w` -> `s` / `Ctrl+S`
- CLI: `ionmux agent inherit on`
- Env: `IONMUX_AGENT_MD_INHERIT_WORKSPACE=true`

This is **off by default** so opening an untrusted repository never injects prompt instructions automatically.

---

## Why `AGENT.md` exists

When you switch between a paid frontier orchestrator and a local 7B or 32B coding model, repeating formatting rules and safety constraints in every prompt wastes tokens and causes drift between lanes.

`ionmux` puts `AGENT.md` in the static system prompt prefix ahead of conversation history. On local engines with prompt prefix caching (`mlx_lm.server`, `vLLM --enable-prefix-caching`, `SGLang`, `llama-server`), the KV tensors for `AGENT.md` are computed once and reused on subsequent turns at near-zero prefill cost.

---

## Three ways to customize `AGENT.md`

### 1. Terminal UI (`Ctrl+A`)
Inside `ionmux`, press `Ctrl+A` to open the floating **Global AGENT.md Policy Builder & Editor**:

- **Scope (`c`)**: cycle `Local Only` (default) -> `All Lanes` -> `Off`.
- **Workspace inheritance (`w`)**: toggle opt-in loading of the current directory's `AGENTS.md`, `CLAUDE.md`, or `GEMINI.md` for local lanes.
- **Presets (`1`-`4`)**: load `Coder`, `Electronics`, `Technical Analysis`, or `Architect`.
- **Directives (`↑/↓`, `Space` or `Enter`)**: toggle individual rules on or off; the right-hand preview updates live while keeping your `## Custom Rules` block.
- **Direct Markdown editor (`e`)**: edit the full file inside the terminal. Press `Esc` to return to the builder (checkboxes sync back from your edits).
- **Regenerate (`r`)**: rebuild the directives section from the active toggles.
- **Save (`s` or `Ctrl+S`)**: write `~/.ionmux/AGENT.md` to disk. Changes take effect on the next turn without a restart.

### 2. Terminal CLI (`ionmux agent`)
Manage `AGENT.md` from your shell or scripts:

```bash
ionmux agent                       # Print path, scope, and current AGENT.md contents
ionmux agent path                  # Print the resolved AGENT.md file path
ionmux agent scope local           # Set scope: local (default) | all | off
ionmux agent inherit on            # Opt-in: let local lanes inherit CWD AGENTS.md / CLAUDE.md / GEMINI.md
ionmux agent edit                  # Open AGENT.md in $VISUAL / $EDITOR (vi on macOS/Linux, notepad on Windows)
ionmux agent preset coder          # Apply a preset (coder | electronics | analysis | architect)
ionmux agent reset                 # Restore the built-in DefaultAgentMD
```

---

## Built-in directives

| Key | Label | What it instructs the model to do |
| :--- | :--- | :--- |
| `concise` | Zero Fluff / Concise | Skip filler openers ("Certainly!", "Great question!") and answer directly. |
| `code_first` | Code-First Output | Lead with runnable fenced code blocks (with language tags) before explanation. |
| `no_hallucinate` | Anti-Hallucination | Never guess pinouts, register addresses, library APIs, or file paths; ask when a datasheet or snippet is needed. |
| `hw_safety` | 3.3V/5V Hardware Safety | Flag logic-level mismatches, missing pull-ups, and power-rail hazards before wiring advice. |
| `diff_only` | Minimal Diffs Only | Output only changed functions or minimal diffs instead of repeating unchanged boilerplate. |
| `unit_tests` | Include Unit Tests | Pair non-trivial generated functions with a minimal, runnable unit test. |
| `edge_cases` | Edge-Case Checklist | End complex answers with a 2-3 bullet checklist of edge cases and assumptions. |

---

## Presets

| Preset | Active directives |
| :--- | :--- |
| `coder` | `concise`, `code_first`, `no_hallucinate`, `diff_only`, `unit_tests` |
| `electronics` | `concise`, `code_first`, `no_hallucinate`, `hw_safety` |
| `analysis` | `concise`, `no_hallucinate`, `edge_cases` |
| `architect` | `concise`, `code_first`, `no_hallucinate`, `edge_cases` |

---

## Preserving `## Custom Rules`

Whenever you toggle a directive or apply a preset in the TUI or CLI, `ionmux` extracts everything from `## Custom Rules` to the end of `~/.ionmux/AGENT.md` and appends it untouched to the regenerated file. Put your repo-specific conventions, coding standards, or preferred stack under `## Custom Rules`:

```markdown
## Custom Rules
- Target Go 1.26 and prefer the standard library over external dependencies.
- Never hardcode secrets or absolute home directory paths in examples.
```
