package helpdocs

import "strings"

// Topic is one embedded help page accessible via `ionmux help <slug>` and TUI F1.
type Topic struct {
	Slug  string
	Title string
	Body  string
}

// Topics holds the complete embedded manual for ionmux.
var Topics = []Topic{
	{
		Slug:  "overview",
		Title: "Overview & Commands",
		Body: `ionmux is a single-binary Go + SQLite multiplexer that sits between cloud
orchestrators (Gemini, Anthropic, OpenAI, or Antigravity via MCP/CLI) and local
GPU models (MLX, vLLM, SGLang, llama-server, Ollama, or LM Studio).

Every surface (stdio MCP server, terminal UI, and optional loopback Swarm
Monitor) shares the same SQLite WAL database (~/.ionmux/ionmux.db),
~/.ionmux/config.json, and ~/.ionmux/AGENT.md.
Zero HTTP ports open during normal MCP, TUI, or bench operation.

COMMANDS (run in your terminal)
  ionmux                       Launch the interactive Terminal UI (default).
  ionmux tui                   Same as bare ionmux.
  ionmux dash [--web]          Swarm Mission Control (250ms TUI, or --web 60 FPS browser monitor).
  ionmux kill                  Abort all running & queued local swarm jobs cross-process.
  ionmux serve                 Start the loopback-only Swarm Monitor on :7777 (no chat/secrets API).
  ionmux web                   Start and open the loopback Swarm Monitor in your browser.
  ionmux agent [subcmd]        Manage AGENT.md (show, path, scope, inherit, edit, preset, reset).
  ionmux setup                 Inspect hardware, RAM/VRAM tier, local engines, and CLIs.
  ionmux status                Print live JSON status for Cloud and Local lanes.
  ionmux bench [--ablation]    Run offline A/B ablation proofs (--ablation) or live GPU benchmarks.
  ionmux pull <model>          Download a local model (MLX on Apple Silicon, Ollama elsewhere).
  ionmux mcp status            See which AI clients are detected and MCP-wired.
  ionmux mcp install <client>  Wire ionmux into Antigravity, Claude, Cursor, etc.
  ionmux mcp remove <client>   Unwire ionmux from an AI client.
  ionmux skill [subcmd]        Install/manage the /ionmux orchestrator SKILL.md
                               (status, install [all|target|project], remove, show).
  ionmux help [topic]          Show this manual or a specific topic.
  ionmux update                Check GitHub Releases on demand for a newer version.
  ionmux --version             Print version and GOOS/GOARCH build target.

TOPICS
  ionmux help tui        Terminal UI keybindings and navigation
  ionmux help fanout     Dual-Lane Fan-Out, Broadcast A+B, and peer recovery
  ionmux help agent      Global AGENT.md Policy Builder, presets, and custom rules
  ionmux help config     API keys, Local-as-Orchestrator, and self-healing models
  ionmux help mcp        Wiring AI clients (Antigravity, Claude, Cursor) via MCP
  ionmux help mlx        Hardware engines, worker pools, and mux algorithms`,
	},
	{
		Slug:  "tui",
		Title: "Terminal UI (TUI)",
		Body: `The TUI runs in any 256-color terminal and auto-syncs from SQLite every 2s so
external MCP turns appear live.

CORE KEYS
  Enter            Send prompt (or Broadcast A+B). Slash shortcuts also work:
                     /help /agent /config /setup /dash /web /sidebar /stack /swarm
  Tab              Cycle target (A+B -> Lane A -> Lane B in Fan-Out; toggles
                     the sidebar drawer in single-lane mode).
  Esc              Stop an active stream immediately, or close an overlay/drawer.
  PgUp / PgDn      Scroll chat panes.
  Ctrl+U / Ctrl+D  Half-page scroll up / down.
  Ctrl+B           Toggle Threads sidebar drawer (closed by default so native
                     drag-select and Cmd+C copy clean text).
  Ctrl+V           Toggle Fan-Out layout: borderless Top/Bottom Stack (default)
                     vs Side-by-Side (A | B).
  Ctrl+Q / Ctrl+C  Quit cleanly (cancels any active stream and in-process Swarm Dash).

WORKBENCH KEYS
  Ctrl+F           Create a new linked Dual-Lane Fan-Out session.
  Ctrl+N           Create a new single-lane thread.
  Ctrl+T           Cycle installed local models on the active lane.
  Ctrl+L           Toggle Cloud <-> Local lane on the active pane (single or Fan-Out).
  Ctrl+W           Start (if needed) and open the loopback Swarm Monitor in your browser.
  Ctrl+Y           Copy the active lane's latest response to your clipboard.
  Ctrl+E           Toggle Mouse Click/Wheel Mode (off by default for native text copy).
  Ctrl+R           Retry / re-run the last prompt without duplicating it.
  Ctrl+P           Open the 6-tab Config & MCP Wiring menu.
  Ctrl+A           Open the floating AGENT.md Policy Builder & Editor.
  Ctrl+X           Open Swarm Mission Control (b: 6x swarm, K: kill, j/k: scroll,
                     w: Web Dash, g: Guard, +/-: Cap, 0: Auto, [/]: RAM ceiling).
  Ctrl+G           Open the System Setup & AI Stack diagnostic overlay.
  Ctrl+K / F1      Open this Help reader.

SIDEBAR KEYS (when Sidebar drawer is open)
  Up / Down (j/k)  Move selection.
  Enter            Open selected thread or Fan-Out pair (auto-closes drawer).
  d / x / Del      Delete selected thread (cascades to Fan-Out Lane B).
  Esc / Ctrl+B     Close drawer without switching.`,
	},
	{
		Slug:  "fanout",
		Title: "Dual-Lane Fan-Out",
		Body: `A Fan-Out session links two SQLite threads (Lane A and Lane B) via
peer_thread_id. Lane B stays hidden in the sidebar so the pair behaves as one
linked workspace: borderless Top/Bottom Stack by default for clean copy-paste,
or press Ctrl+V to toggle Side-by-Side (A | B).

HOW IT RUNS ON 16GB RAM
  When you broadcast a prompt to A+B on a compact 16GB machine, ionmux runs
  Lane A first and streams tokens live, then lets the local server unload
  Lane A and swap in Lane B. Only one model sits in memory at a time, avoiding
  OOM crashes and SSD swap thrashing.

INDEPENDENT DRILL-DOWN
  Press Tab until the composer badge reads [LANE A] or [LANE B] to follow up
  with just one model without waking the other.

INTERRUPTED-LANE RECOVERY
  If a Broadcast A+B run is interrupted while Lane A is streaming, Lane B may
  have never received the prompt. Pressing Ctrl+R on Lane B pulls the missing
  broadcast prompt from its linked peer Lane A, saves it, and runs it.`,
	},
	{
		Slug:  "agent",
		Title: "Global AGENT.md Policy Builder",
		Body: `Local models (MLX, vLLM, Ollama) do not read CLAUDE.md or AGENTS.md natively.
ionmux puts ~/.ionmux/AGENT.md in the static system prompt prefix (so local
engines cache its KV tensors once). Override path with IONMUX_AGENT_MD.

SCOPE (never clashes with your own Cloud agents)
  local (default)  Interactive Local GPU lanes only. Cloud CLIs keep their own
                   CLAUDE.md/GEMINI.md/AGENTS.md; MCP workers always stay clean.
  all              Both interactive Cloud and Local lanes (MCP stays clean).
  off              Disable AGENT.md injection completely.

TUI POLICY BUILDER & EDITOR (Ctrl+A)
  c                Cycle scope: Local Only -> All Lanes -> Off.
  w                Toggle opt-in workspace AGENTS.md/CLAUDE.md/GEMINI.md pickup.
  1 - 4            Apply a preset (Coder, Electronics, Analysis, Architect).
  Up / Down (j/k)  Move through the 7 directive toggles.
  Space / Enter    Toggle a directive (regenerates while keeping ## Custom Rules).
  e                Switch to direct Markdown edit mode (Esc returns to Builder).
  r                Regenerate directives from active toggles.
  s / Ctrl+S       Save ~/.ionmux/AGENT.md + scope (active on next turn).

CLI COMMANDS
  ionmux agent                       Print path, scope, and current AGENT.md.
  ionmux agent path                  Print the resolved AGENT.md file path.
  ionmux agent scope <local|all|off> Set injection scope.
  ionmux agent inherit <on|off>      Toggle opt-in CWD AGENTS.md inheritance.
  ionmux agent edit                  Open AGENT.md in $VISUAL / $EDITOR (vi or notepad).
  ionmux agent preset <name>         Apply coder | electronics | analysis | architect.
  ionmux agent reset                 Restore the default AGENT.md template.`,
	},
	{
		Slug:  "config",
		Title: "Config & Self-Healing",
		Body: `Runtime settings live in ~/.ionmux/config.json (0600 permissions inside a 0700
directory). API keys entered in Config are encrypted in your OS keyring (macOS
Keychain, Windows Credential Manager, or Linux Secret Service) and are never
written in plaintext to config.json. Environment variables override saved values.

PRECEDENCE
  defaults -> ~/.ionmux/config.json + OS keyring -> ~/.ionmux/.env -> env vars
  (Untrusted ./.env files in working directories are intentionally ignored.)

ORCHESTRATOR PROVIDERS
  Open Config with Ctrl+P in the TUI to switch live without restarting ionmux:
    - gemini      Google Gemini REST SSE API (GEMINI_API_KEY)
    - anthropic   Anthropic Messages SSE API (ANTHROPIC_API_KEY)
    - openai      OpenAI or any compatible host via Base URL (OPENAI_API_KEY)
    - local       Offline: uses a local GPU model as the orchestrator
    - cli-agy     Official Antigravity CLI bridge (agy -p, $0 extra API key)
    - cli-claude  Official Claude Code CLI bridge (claude -p)
    - cli-codex   Official OpenAI Codex CLI bridge (codex exec)
    - cli-gemini  Official Gemini CLI bridge (gemini -p)

  Example: IONMUX_ORCHESTRATOR=cli-agy ionmux

SELF-HEALING MODEL DISCOVERY
  - Local models are always scanned live from /v1/models and ~/.cache/huggingface/hub.
  - Cloud model catalogs pull from each provider's live /models endpoint when
    an API key is set (cached for 6 hours in ~/.ionmux/model_cache.json).
  - Press r inside the TUI Config menu to force a fresh catalog pull (includes
    the public unauthenticated OpenRouter catalog when no API key is set).
  - Press u inside the TUI Config menu (or run 'ionmux update') to check
    GitHub Releases on demand.
  - If a cloud request fails with HTTP 404 or a deprecated-model error, ionmux
    refreshes that provider's live catalog, picks the closest active model in
    the same tier, updates config.json, and retries once automatically.`,
	},
	{
		Slug:  "mcp",
		Title: "MCP Wiring & AI Tools",
		Body: `MCP lets your existing AI client (Antigravity, Gemini CLI, Claude Code,
Claude Desktop, or Cursor) orchestrate your local GPU models using your
existing subscription with no separate API key required.

TERMINAL COMMANDS (run in your shell)
  ionmux mcp status              Show which AI clients are detected & wired.
  ionmux mcp install <client>    Wire ionmux into a client's config file.
  ionmux mcp remove <client>     Unwire ionmux from a client.
  ionmux status                  Check live Cloud/Local engine health.

  Supported <client> IDs:
    antigravity | gemini-cli | claude-code | claude-desktop | cursor

  Prefer an interactive menu? Wire/unwire inside the TUI:
    Ctrl+P -> tab 6:MCP -> Enter

ORCHESTRATOR SKILL (/ionmux)
  Install the bundled Agent Skill (SKILL.md) so you can invoke "/ionmux" in
  Antigravity, Claude Code, Codex CLI, Gemini CLI, or Cursor to teach your
  frontier model the 95/5 cloud-to-local split and KV-batching rules:

    ionmux skill status              List detected orchestrator skill folders
    ionmux skill install             Install /ionmux into all detected clients
    ionmux skill install claude-code Target one client (or 'project' for CWD)
    ionmux skill remove all          Remove installed global /ionmux skills

  Note: bare 'ionmux mcp' speaks raw JSON-RPC over stdin/stdout and is launched
  automatically in the background by your AI client (do not run it by hand).

INTERNAL AI TOOLS (called by your AI client, NOT terminal commands)
  Do NOT type these in your shell. Once wired, your AI assistant invokes them
  automatically when you ask it to delegate work to your local GPU:

  ionmux_status            Check live Cloud and Local engine availability.
  ionmux_list_threads      List threads and active lanes.
  ionmux_create_thread     Start a new thread in cloud or local lane.
  ionmux_get_thread        Read thread messages and pending HITL handoffs.
  ionmux_delete_thread     Delete a thread (cascades to Fan-Out peer).
  ionmux_ask_local         Delegate a subtask to your local model; supports
                           tier (fast|code|reason), file_paths (0 cloud tokens),
                           temperature, and max_tokens.
  ionmux_batch_local       Fan out N targeted subtasks concurrently across your
                           local GPU worker pool (scaled by hardware RAM/VRAM).
  ionmux_summarize_files   Summarize local files/logs on your local fast worker
                           (mode='llm') or return a zero-GPU compressed view
                           (mode='compress', secret-redacted, max_bytes cap).
  ionmux_compete_local     Run 2+ local models sequentially with optional rubric.
  ionmux_adopt_winner      Promote a tournament winner into the thread.
  ionmux_request_hitl      Pause cloud orchestration and flag HITL takeover.`,
	},
	{
		Slug:  "mlx",
		Title: "Hardware Engines & Mux Algorithms",
		Body: `ionmux auto-detects Apple Silicon (MLX), Linux/Windows NVIDIA CUDA (vLLM,
llama-server, Ollama, LM Studio), and AMD ROCm, scaling batch concurrency and
file budgets automatically by hardware profile:
  - compact (<24GB):       1x serial wave, 32 KiB/file (avoids SSD swap)
  - workstation (24-47GB): 4x parallel batch, 192 KiB/file
  - cluster (48GB+ VRAM):  8x parallel batch, 512 KiB/file (32B-70B vLLM)
  - remote (LAN URL):      Auto 4x + AIMD (or combine pools via local_workers)

CONTROL-PLANE ALGORITHMS (internal/muxalgo, verified via 'ionmux bench --ablation')
  - Structural Log Compression (logcompress.go): masks timestamps, UUIDs, IPs,
    hex IDs, and numeric measurements while keeping status/error codes literal;
    uses template surprisal (-log2 P(T)) + two-pass trimmed Welford z-scores to
    collapse routine runs while retaining statistical spikes and rare faults.
  - Two-Zone Prefix-Stable Code Folding (codefold.go): freezes a query-independent
    file skeleton in Zone 1 (byte-identical token-0 prefix for MLX/vLLM KV caches)
    and expands query-relevant functions + 1-hop callees at the tail via
    cost-normalized submodular coverage. Heuristic lexer (not a full AST).
  - Shadow KV-Cache Prefix Trie + AIMD Affinity Queue (kvtrie.go, swarm.go):
    estimates per-worker hot prefixes (15ns lookup) and clusters waiting swarm
    jobs around hot VRAM prefixes with linear aging to prevent starvation.
  - KV-Affinity Batch Planner (kvbalance.go) & File-Mtime MicroCache (cache.go).

SWARM DASHBOARD, MULTI-GPU POOLS & BENCHMARKING
  - ionmux dash [--web]: Live cross-process swarm telemetry (TUI or 60 FPS browser monitor).
  - ionmux kill:         Abort all running and queued local swarm jobs across processes.
  - ionmux bench --ablation: Offline A/B proof across 3 core muxalgo engines vs naive baselines.
  - ionmux bench:        Live GPU throughput, KV-batch, MicroCache, and swarm tests.
  - local_workers:       Add multiple local/LAN OpenAI-compatible servers in config.json.

APPLE SILICON SPECULATIVE MODE (scripts/restart.sh)
  1. Code Worker (:8080): 7B + optional 0.5B draft (when cached locally and
     model family matches Qwen2.5; ~56 tok/s, 2.6x faster)
  2. Fast Worker (:8081, 24GB+): 3B Continuous Batching (when cached locally)

LINUX / WINDOWS NVIDIA CUDA & REMOTE LAN RIGS
  vllm serve Qwen/Qwen2.5-Coder-32B-Instruct-AWQ --enable-prefix-caching --port 8000
  LOCAL_BASE_URL=http://127.0.0.1:8000/v1 ionmux

INSTALLING & REMOVING MODELS
  ionmux pull qwen-3b        ~1.8 GB  (MLX on Apple Silicon, Ollama elsewhere)
  ionmux pull qwen-7b        ~4.5 GB  Daily driver coder
  ionmux pull deepseek-7b    ~4.5 GB  Step-by-step reasoning
  ionmux pull <repo-or-tag>  Any Hugging Face MLX repo or Ollama tag

  Models are discovered automatically from ~/.cache/huggingface/hub and /v1/models
  (press Ctrl+T in the TUI to cycle). Speculative decoding (--draft-model)
  requires a matching tokenizer (Qwen2.5); start mlx_lm.server without
  --draft-model to hot-swap freely across Llama, Gemma, or Mistral families.
  To remove a cached MLX model: rm -rf ~/.cache/huggingface/hub/models--<org>--<repo>`,
	},
}

// Find returns the matching help topic (defaulting to overview if slug is empty).
func Find(slug string) (Topic, bool) {
	s := strings.ToLower(strings.TrimSpace(slug))
	if s == "" {
		return Topics[0], true
	}
	for _, t := range Topics {
		if t.Slug == s {
			return t, true
		}
	}
	return Topic{}, false
}
