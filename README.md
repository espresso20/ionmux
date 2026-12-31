<p align="center">
  <img src="docs/banner.jpg" alt="ionmux: Cloud-to-Local GPU LLM Multiplexer" width="100%" />
</p>

<h1 align="center">ionmux</h1>

<p align="center">
  A single-binary Go + SQLite multiplexer that routes work between paid cloud orchestrators and local GPUs (NVIDIA CUDA, Apple MLX, AMD ROCm, or remote LAN servers).
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.26+" />
  <img src="https://img.shields.io/badge/Platforms-macOS%20%C2%B7%20Linux%20%C2%B7%20Windows-4f9cff?style=flat-square" alt="macOS Linux Windows" />
  <img src="https://img.shields.io/badge/Local%20GPUs-vLLM%20%C2%B7%20MLX%20%C2%B7%20CUDA%20%C2%B7%20ROCm%20%C2%B7%20Ollama-34d399?style=flat-square" alt="Local GPUs" />
  <img src="https://img.shields.io/badge/MCP-JSON--RPC%202.0-c084fc?style=flat-square" alt="MCP JSON-RPC 2.0" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-34d399?style=flat-square" alt="MIT License" /></a>
</p>

---

## Why ionmux

If you only want to chat with a local model, use Ollama or LM Studio. If you want a web UI for cloud API keys, use Open WebUI. You do not need `ionmux` for either of those.

`ionmux` targets three specific problems that come up when you run paid AI coding agents every day:

1. **Paid quota burn on grunt work.** People on Claude Code, Antigravity, Cursor, and Gemini CLI burn through paid limits while frontier models read raw files, skim logs, and write boilerplate unit tests. Meanwhile, a local GPU sits idle. `ionmux` gives those IDE and CLI agents an MCP co-processor (`ionmux_batch_local` and `ionmux_summarize_files`) that reads files straight off disk on your local GPU for `$0`.
2. **Mid-thread cloud walls.** When you are 15 turns into debugging hardware, firmware, or code and hit a rate limit or a false-positive filter, you normally lose the thread and end up copy-pasting into a separate local app. `ionmux` queues a Human-in-the-Loop (HITL) handoff so you can switch straight to the local lane with the full thread history intact.
3. **Fragmented tools and heavy stacks.** Instead of Docker, Electron, and heavy web stacks, `ionmux` is a single ~12 MB zero-CGO Go binary (~5 MB compressed release archive). Your IDE (`ionmux mcp`), your terminal console (`ionmux`), and the optional loopback Swarm Monitor (`ionmux dash --web`) all read and write the same SQLite WAL database with zero open ports during normal operation.

Keep architecture, product tradeoffs, and final review in the cloud. Offload file reads, log summaries, unit tests, and well-specified functions to your local GPU for `$0`.

<p align="center">
  <img src="docs/tui-demo.jpg" alt="ionmux Dual-Lane TUI running Local Qwen2.5-Coder-7B alongside Cloud CLI Bridge" width="100%" />
</p>

---

## Architecture

Every entry point (`ionmux mcp`, `ionmux`, `ionmux dash`, and the optional loopback browser monitor `ionmux dash --web`) reads and writes the same local state in `~/.ionmux/` (SQLite WAL database, config, and `AGENT.md`). No HTTP port opens unless you launch the browser monitor.

<p align="center">
  <img src="docs/architecture.svg" alt="ionmux System Architecture" width="100%" />
</p>

---

## Operating modes: MCP vs. direct API vs. offline

You can switch between all four modes live without losing thread history.

| Mode | How it connects | Extra API cost | When to use it |
| :--- | :--- | :--- | :--- |
| **1. Local MCP co-processor** *(recommended)* | `ionmux mcp install <client>` wires `ionmux` into Antigravity, Claude Code, Gemini CLI, or Cursor over stdio JSON-RPC 2.0. | `$0` *(uses your existing IDE/CLI plan)* | Daily coding. Your AI client stays the architect and calls `ionmux_batch_local`, `ionmux_ask_local`, and `ionmux_summarize_files` to offload file reads, tests, and boilerplate to your local GPU. |
| **2. Official CLI bridge** *(standalone, no API key)* | Set `IONMUX_ORCHESTRATOR=cli-agy`, `cli-claude`, `cli-codex`, or `cli-gemini`. Calls your already-logged-in official CLI in headless print mode, piping prompts over stdin. | `$0` *(uses your existing CLI login)* | Driving your subscription cloud model directly from the standalone `ionmux` TUI without an API key and without token scraping. |
| **3. Direct cloud API** *(standalone)* | Set `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, or `OPENAI_API_KEY` in `Ctrl+P` Config (or `~/.ionmux/.env`). Streams over REST SSE. | Pay-as-you-go per token | Direct SSE streaming with custom base URLs (OpenRouter, Fireworks, Groq) and automatic HITL fallback to your local GPU. |
| **4. Offline local only** | Pick `Local GPU` as the orchestrator in `Ctrl+P` Config (`orchestrator_provider: "local"`). | `$0` *(no network calls)* | Private hardware work, sensitive code, flights, or comparing two local models side by side in Dual-Lane Fan-Out. |

Do not ask a local 7B model to design a full web app from scratch or settle ambiguous product questions. Have your cloud orchestrator break the work into clear function signatures, unit tests, log digests, or file summaries, then send them to your local GPU in one `ionmux_batch_local` call.

> **Subscription vs. API key boundary:** Consumer subscriptions (Google AI Pro/Ultra, Claude Pro/Max, Cursor) do not expose standalone third-party REST endpoints, and `ionmux` never scrapes web sessions or spoofs OAuth tokens. To use an existing subscription at `$0` extra cost, use either Mode 1 (MCP inside your IDE/CLI) or Mode 2 (the Official CLI Bridge, which delegates to your already-authenticated `agy`, `claude`, `codex`, or `gemini` binary).

---

## Why Go instead of Rust or C

1. **Inference is GPU memory-bandwidth bound, not control-plane CPU bound.** The matrix math already runs in C++, CUDA, Metal, and ROCm kernels inside `vLLM`, `MLX`, `SGLang`, and `llama.cpp`. A local turn spends almost all of its wall time streaming weights across VRAM or unified memory (500 to 5,000 ms) or waiting on cloud SSE bytes, while routing and SQLite lookups in Go take around 1 ms.
2. **Single zero-CGO binary (~12 MB, ~5 MB compressed) with fast cross-compiles.** Pure-Go SQLite (`modernc.org/sqlite`), embedded web assets (`embed.FS`), and Bubble Tea cross-compile to `darwin`, `linux`, and `windows` (`amd64` and `arm64`) with `CGO_ENABLED=0`. There is no C toolchain requirement and no `libsqlite3` mismatch.
3. **Clean concurrency.** Multiplexing SSE streams, background SQLite sync ticks, and per-pool worker queues fits Go goroutines, channels, and `context.Context` cancellation, verified with `-race` in `make test`.
4. **Easy to hack on.** Anyone who wants to add a local engine, tweak the TUI, or add an MCP tool can read the codebase in an afternoon.

---

## How `ionmux` keeps local models fast

`ionmux` does not write custom GPU kernels. `vLLM`, `MLX`, `SGLang`, and `llama.cpp` do the matrix math. Most slowdowns with local coding agents happen before the GPU starts decoding: busted KV caches, RAM swap cliffs, redundant disk reads, and unthrottled parallel bursts. `ionmux` handles those in the control plane:

<p align="center">
  <img src="docs/kv-prefix-pipeline.svg" alt="Naive Wrapper vs ionmux Prefix-Stable KV Caching Pipeline" width="100%" />
</p>

1. **Keep prompt prefixes stable (Two-Zone Code Folding + Shadow KV Trie).** Putting changing timestamps or per-task instructions ahead of shared files forces `mlx-lm`, `vLLM`, and `llama.cpp` to re-prefill from token 0 on every turn. `ionmux` keeps `AGENT.md` static in the system prompt, sorts attached file paths canonically at token 0, and puts task instructions at the turn tail. For oversized source files (`internal/muxalgo/codefold.go`), it splits output into **Zone 1** (a query-independent folded outline frozen at token 0 so parallel tasks share KV cache) and **Zone 2** (query-relevant function bodies plus 1-hop callees chosen via cost-normalized submodular coverage and appended at the tail). Note: the folder uses a fast brace/indent lexer rather than a full AST parser.
2. **Protect your machine's memory ceiling (AIMD + KV-Affinity Queue).** Firing 8 parallel requests or loading two models on a 16 GB laptop pushes the OS into SSD swap and craters throughput. `ionmux` detects available RAM and VRAM, picks hardware defaults (`compact` 1x / 32 KiB per file, `workstation` 4x / 192 KiB, `cluster` 8x / 512 KiB), and runs requests through a per-pool AIMD limiter (`internal/muxalgo/swarm.go`, 35 ns / 0 allocs uncontended) that brakes automatically on RAM/VRAM pressure (>=85%), TTFT spikes, or errors. When requests wait behind the limiter, an affinity queue + linear aging clusters jobs around currently hot prefixes so interleaved calls stop thrashing a 2-slot cache. A lightweight per-worker Shadow KV Trie (`internal/muxalgo/kvtrie.go`, 15 ns lookup) estimates hot prefixes from `ionmux`'s own traffic (it is a scheduling hint, not direct GPU VRAM inspection).
3. **Compress repetitive logs and cache unchanged reads.** For repetitive structured logs (logfmt, syslog, nginx, compact JSON with unique timestamps/UUIDs/IPs), `internal/muxalgo/logcompress.go` projects lines into templates while keeping discrete status/error codes literal, scores template surprisal ($-\log_2 P(T)$), and uses two-pass trimmed Welford z-scores to collapse routine runs while preserving latency spikes and rare errors. For deterministic (`temp <= 0.15`) unchanged-file subtasks, `MicroCache` returns cached answers in 0 ms.
4. **Spread batches across multiple local or LAN GPUs.** When you configure extra endpoints in `local_workers` (such as a laptop plus a LAN RTX 4090 running `vLLM`), `PlanKVBalancedBatch` (`internal/muxalgo/kvbalance.go`) balances `ionmux_batch_local` subtasks across pools using each worker's observed speed and allowed tiers while keeping shared-file tasks on the same GPU. Remote LAN pools run their own concurrency limiter so laptop memory pressure never stalls a LAN GPU.
5. **Speculative decoding on Apple Silicon.** On macOS, `scripts/restart.sh` launches `mlx_lm.server` with `HF_HUB_OFFLINE=1` (skipping Hugging Face Hub checks on startup), a hardware-sized `--prompt-cache-bytes` cap (`2x / 256 MB` on 16 GB laptops, `4x / 500 MB` on 24 GB+), and an optional `0.5B` `--draft-model` for Qwen2.5 7B.
6. **Know where local models stop.** Local 7B models handle disk reads, log summaries, unit tests, and tightly specified functions well, while still missing subtle edge cases. Keep architecture and final review in the cloud; offload the high-token grunt work locally.

---

## Benchmarks

### Reproducible local benchmark (`ionmux bench`)

Run `ionmux bench --ablation` on any machine (no GPU required) to verify the 3 core control-plane algorithms (log compression, two-zone code folding, and KV-affinity queue ordering) against naive baselines, or run `ionmux bench` against your live local GPU:

```bash
ionmux bench --ablation    # Offline A/B ablation gate across 3 core muxalgo engines (<150ms)
ionmux bench               # Live warmup + single-stream, 4-task KV-batch, MicroCache hit, 4x swarm
ionmux bench --swarm 16    # Stress-test the concurrency limiter with 16 concurrent requests
ionmux bench --json        # Machine-readable JSON summary (works with --ablation too)
```

Sample measurements on an Apple MacBook Pro M5 (10-core GPU, 16 GB unified memory, `mlx-lm 0.32.2`, `Qwen2.5-Coder-7B-Instruct-4bit`, tok/s estimated as `chars / 4`):

| Workload | Measurement | Notes |
| :--- | :--- | :--- |
| **Single-stream 7B (`mlx-lm`)** | **21.7 tok/s** (no draft) -> **56 to 61 tok/s** (with `0.5B` speculative draft) | Estimated `chars / 4` over 192 tokens; draft speedup comes from `mlx-lm --draft-model` wired in `scripts/restart.sh` |
| **4-task interleaved file batch** (`ionmux bench`) | First pass **~14.4s** cold -> paired second pass **180 ms** KV-hot | Two ~29 KiB synthetic Go files (`A, B, A, B`), chained in order by `PlanKVBalancedBatch` |
| **Unchanged-file repeat query** (`MicroCache`) | **0 ms** (`cache_hit: true`) | Deterministic `temp <= 0.15` hash hit; skips disk read and GPU |
| **16x concurrent swarm on 16 GB RAM** (`ionmux bench --swarm 16`) | **16/16 OK** in **11.79s** | `compact` hardware profile holds window at `1/1`; `SwarmGovernor` queued and paced 15 requests cleanly without OOM |

Have a Linux or Windows NVIDIA CUDA (`vLLM` / `SGLang` / `llama-server`) or AMD ROCm rig? Run `ionmux bench` and open a PR with the generated Markdown table so we can add verified desktop GPU numbers here.

---

## Core features

- **Parallel batch dispatch (`ionmux_batch_local`)**: send multiple targeted subtasks in one MCP call (`tier: "fast"` for disk reads, summaries, and boilerplate; `tier: "code"` for well-specified functions, unit tests, and C/Go/Python; `tier: "reason"` for step-by-step reasoning).
- **Zero-GPU file compression (`ionmux_summarize_files` with `mode="compress"`)**: collapse repetitive logs, fold large source files into outlines plus relevant functions, and redact secrets under a strict byte cap before bytes ever reach a paid cloud context.
- **Dual-Lane Fan-Out**: run two models in a linked split view (`Ctrl+F`), broadcast one prompt to both (`A+B`), or Tab into Lane A or Lane B independently. Interrupted lanes recover their peer's broadcast prompt automatically on Retry (`Ctrl+R`).
- **Live Swarm Mission Control (`ionmux dash [--web]`) and emergency kill (`ionmux kill`)**: watch active and queued local jobs across `tui`, `web`, `mcp`, and `bench` via SQLite WAL, tune concurrency caps and RAM/VRAM brake thresholds live, or abort every running swarm job across all processes with one key or command.
- **One-click MCP wiring**: wire `ionmux` into Antigravity, Gemini CLI, Claude Code, Claude Desktop, or Cursor on macOS, Linux, or Windows with `ionmux mcp install <client>` or TUI `Ctrl+P` -> `6:MCP`.

---

## Hardware profiles

`ionmux` detects your OS, RAM, and discrete GPU VRAM and sets file caps and default concurrency automatically:

| Platform / rig | Recommended local engine | Hardware profile | Default concurrency / file cap |
| :--- | :--- | :--- | :--- |
| **macOS Apple Silicon (16 GB)** | `mlx_lm.server` (`7B + 0.5B` speculative) | `compact` | 1x serial wave, 32 KiB/file |
| **macOS Studio / Linux / Windows 24 to 47 GB** | MLX Dual-Pool / `llama-server -np 4` / Ollama | `workstation` | Auto up to 4x, 192 KiB/file |
| **Linux / Windows CUDA (2x4090 / 2x5090 / A100 80GB)** | `vLLM` (`:8000`) or `SGLang` (`:30000`) running 32B to 70B+ | `cluster` | Auto up to 8x, 512 KiB/file |
| **Remote LAN / Tailscale GPU box** | Set non-loopback `LOCAL_BASE_URL=http://<gpu-host>:8000/v1` | `remote` | Auto up to 4x (or combine GPUs via `local_workers`) |

---

## Quick start

### 1. Install
Install with Go 1.26+ in one line:

```bash
go install github.com/espresso20/ionmux/cmd/ionmux@latest
```

Or download a prebuilt zero-CGO binary (~5 MB compressed archive) from [**GitHub Releases**](https://github.com/espresso20/ionmux/releases) (macOS, Linux, Windows `amd64`/`arm64`), or build from source:

```bash
git clone https://github.com/espresso20/ionmux.git
cd ionmux
make install
```

### 2. Connect your local GPU

**Linux / Windows (NVIDIA CUDA / AMD ROCm with `vLLM`, `Ollama`, or `llama-server`):**
`ionmux` automatically adopts the first model advertised by `/v1/models` on your connected engine (no `LOCAL_MODEL` override required unless you want to pin a specific tag).

```bash
# Option A: vLLM with prefix caching (24GB+ CUDA/ROCm rigs)
vllm serve Qwen/Qwen2.5-Coder-32B-Instruct-AWQ --enable-prefix-caching --port 8000
LOCAL_BASE_URL=http://127.0.0.1:8000/v1 ionmux

# Option B: Ollama (Linux; on macOS run `ollama pull qwen2.5-coder:7b` directly)
ionmux pull qwen-7b
LOCAL_BASE_URL=http://127.0.0.1:11434/v1 ionmux
```

```powershell
# Windows PowerShell (Ollama or vLLM)
ionmux pull qwen-7b
$env:LOCAL_BASE_URL = "http://127.0.0.1:11434/v1"; ionmux
```

**macOS Apple Silicon (MLX):**
```bash
ionmux setup                        # Inspect RAM tier, local engines, and CLIs
ionmux pull qwen-7b                 # Bootstrap ~/.ionmux/venv (if missing) and pull 7B 4-bit

# Start mlx_lm.server directly (works for both go install and binary installs):
mkdir -p ~/.ionmux
HF_HUB_OFFLINE=1 ~/.ionmux/venv/bin/mlx_lm.server \
  --model mlx-community/Qwen2.5-Coder-7B-Instruct-4bit \
  --host 127.0.0.1 --port 8080 \
  --max-tokens 2048 --prompt-cache-size 4 --prompt-cache-bytes 500000000 \
  > ~/.ionmux/mlx.log 2>&1 < /dev/null &

# Optional (~2.6x decode speedup): pull the 290 MB 0.5B draft model and add
#   --draft-model mlx-community/Qwen2.5-Coder-0.5B-Instruct-4bit --num-draft-tokens 5
# (or run ./scripts/restart.sh if cloned, which enables it automatically when cached)
ionmux pull mlx-community/Qwen2.5-Coder-0.5B-Instruct-4bit

ionmux                              # Open the Terminal UI
```

### 3. Wire into your cloud orchestrator (MCP or official CLI bridge)

**Option A: MCP co-processor + `/ionmux` skill (recommended inside Antigravity, Claude Code, Codex CLI, Cursor, Gemini CLI):**
```bash
ionmux mcp status                   # See detected AI clients and wiring status
ionmux mcp install antigravity      # Also supports: gemini-cli, claude-code, claude-desktop, cursor
ionmux skill install                # Install the /ionmux SKILL.md into detected orchestrators
```

Once installed, type `/ionmux` (or ask your frontier model to *"run this with /ionmux"*) and it automatically checks `ionmux_status`, offloads file reads, boilerplate, tests, and tight subtasks to your local GPU via `ionmux_batch_local` / `ionmux_summarize_files`, and keeps architecture and final verification on the frontier model. You can also install the skill into a single repo (`ionmux skill install project`) or load directly from [skills/ionmux/SKILL.md](skills/ionmux/SKILL.md).

**Option B: Official CLI bridge (standalone TUI using your existing CLI login, `$0` extra API key):**
```bash
IONMUX_ORCHESTRATOR=cli-agy ionmux       # Antigravity CLI (agy -p) <-> Local GPU
IONMUX_ORCHESTRATOR=cli-claude ionmux    # Claude Code CLI (claude -p) <-> Local GPU
IONMUX_ORCHESTRATOR=cli-codex ionmux     # OpenAI Codex CLI (codex exec -) <-> Local GPU
IONMUX_ORCHESTRATOR=cli-gemini ionmux    # Gemini CLI (gemini -p) <-> Local GPU
```
Press `Ctrl+L` inside the TUI to flip between your cloud CLI lane and your local GPU lane on the same thread. Neither option requires a separate API key.

---

### Multi-GPU and LAN worker pools (`local_workers`)

Add an optional `local_workers` array to `~/.ionmux/config.json` to combine multiple local or LAN OpenAI-compatible GPU servers (Apple MLX, vLLM, SGLang, llama-server, Ollama) into one pool:

```json
{
  "local_workers": [
    {
      "id": "lan-4090",
      "base_url": "http://192.168.1.50:8000/v1",
      "model": "Qwen/Qwen2.5-Coder-32B-Instruct-AWQ",
      "allowed_tiers": ["code", "reason"],
      "speed_tok_s": 140
    },
    {
      "id": "lan-ollama",
      "base_url": "http://192.168.1.60:11434/v1",
      "model": "qwen2.5-coder:7b",
      "allowed_tiers": ["fast", "code"],
      "speed_tok_s": 75
    }
  ]
}
```

`PlanKVBalancedBatch` routes `ionmux_batch_local` subtasks across all live pools, balancing speed-weighted load while keeping shared-file prefixes together. Each remote pool gets its own concurrency limiter so host laptop memory pressure never stalls your LAN GPUs. Open `ionmux dash` (or press `Ctrl+X` in the TUI) to watch live cross-process jobs (`tui`, `web`, `mcp`, `bench`) and worker pool status.

## Terminal commands

| Command | Purpose |
| :--- | :--- |
| `ionmux` / `ionmux tui` | Interactive Terminal UI (Bubble Tea + Lip Gloss) |
| `ionmux dash [--web]` | Live Swarm Mission Control dashboard (250 ms terminal view, or `--web` for loopback 60 FPS Canvas monitor) |
| `ionmux kill` | Emergency cross-process kill switch: aborts running and queued local swarm jobs across `tui`/`web`/`mcp`/`bench` |
| `ionmux serve` | Headless loopback-only Swarm Monitor on `127.0.0.1:7777` (telemetry, AIMD policy, and Kill Switch only; zero chat/secrets endpoints) |
| `ionmux web` | Start and open the loopback Swarm Monitor in your default browser |
| `ionmux agent [subcmd]` | Manage `~/.ionmux/AGENT.md` (`show`, `path`, `scope`, `inherit`, `edit`, `preset`, `reset`) |
| `ionmux setup` | Hardware, RAM/VRAM tier, local engine, and CLI diagnostic |
| `ionmux status` | Live JSON connectivity, cache hits, worker pool status, and telemetry |
| `ionmux bench [--ablation] [--swarm N] [--model id] [--json]` | Run offline A/B algorithm ablations (`--ablation`) or live single-stream, KV-batch, MicroCache, and swarm benchmarks |
| `ionmux pull <alias\|repo>` | Download a local model (MLX on Apple Silicon, Ollama on Intel macOS/Linux/Windows) |
| `ionmux mcp status` | Show which AI clients are detected and MCP-wired |
| `ionmux mcp install <client>` | Wire `ionmux` into Antigravity, Gemini CLI, Claude Code, Claude Desktop, or Cursor |
| `ionmux mcp remove <client>` | Remove `ionmux` from a client's MCP config |
| `ionmux skill [status\|install\|remove\|show]` | Install or manage the `/ionmux` Agent Skill (`SKILL.md`) across Antigravity, Claude Code, Codex CLI, Gemini CLI, Cursor, `~/.agents/skills`, or a workspace (`project`) |
| `ionmux help [topic]` | Embedded manual (`overview`, `tui`, `fanout`, `agent`, `config`, `mcp`, `mlx`) |
| `ionmux update` | Check GitHub Releases on demand for a newer `ionmux` version |
| `ionmux --version` | Print installed version and `GOOS/GOARCH` build target |

> Bare `ionmux mcp` runs the raw JSON-RPC 2.0 stdio server spawned by your AI client. You do not run it manually, and tools like `ionmux_batch_local`, `ionmux_ask_local`, and `ionmux_summarize_files` are called by your AI client over MCP rather than typed in your shell.

---

## Terminal UI keybindings

By default, mouse capture is off, the sidebar is collapsed, and Fan-Out opens as a borderless Top/Bottom Stack so native drag-select and `Cmd+C` / `Ctrl+Shift+C` copy clean text with zero `│` borders. See [docs/TUI_GUIDE.md](docs/TUI_GUIDE.md) for the full TUI and local-model handbook.

| Key | Action |
| :--- | :--- |
| `Enter` | Send prompt (or Broadcast `A+B` in Fan-Out); also accepts `/help`, `/agent`, `/config`, `/setup`, `/dash`, `/web`, `/sidebar`, `/stack`, `/swarm` |
| `Tab` | Cycle target (`A+B` -> `Lane A` -> `Lane B` in Fan-Out; opens/closes sidebar drawer in single-lane) |
| `Ctrl+B` | Toggle Threads sidebar drawer (`Enter` opens, `d`/`x`/`Backspace`/`Delete` deletes) |
| `Ctrl+V` | Toggle Fan-Out layout: borderless Top/Bottom Stack (default) vs Side-by-Side (`A \| B`) |
| `Ctrl+F` / `Ctrl+N` | New linked Dual-Lane Fan-Out / new single-lane thread |
| `Ctrl+P` | 6-tab Config and MCP Wiring menu (`Main`, `Gemini`, `Anthropic`, `OpenAI`, `Local`, `MCP`) |
| `Ctrl+A` | Floating `AGENT.md` Policy Builder, Scope (`local`/`all`/`off`), and Markdown Editor |
| `Ctrl+X` | Full-screen **Swarm Mission Control** (`b`: 6x swarm, `K`: kill swarm, `j`/`k`: scroll, `w`: 60 FPS Web Dash, `g`: Guard, `+/-`: Cap, `0`: Auto, `[/]`: RAM %) |
| `Ctrl+G` | System Setup and AI Stack diagnostic overlay |
| `Ctrl+T` | Cycle installed local models on the active lane |
| `Ctrl+R` | Peer-aware retry (recovers interrupted Fan-Out lanes automatically) |
| `Ctrl+W` | Start (if needed) and open the loopback Swarm Mission Control monitor in your browser |
| `Ctrl+L` | Flip Cloud / Local lane on the active pane (single or Fan-Out) |
| `Ctrl+Y` | Copy the active lane's latest response to clipboard |
| `Ctrl+E` | Toggle Mouse Click/Wheel Mode (off by default so native drag-select and copy work immediately) |
| `Ctrl+K` / `F1` | Built-in Help manual |
| `Esc` / `Ctrl+Q` | Stop active stream immediately / Quit |

### Adding and switching local models

```bash
ionmux pull qwen-7b                                    # Curated alias (qwen-3b, qwen-7b, deepseek-7b, mistral-7b, qwen-14b)
ionmux pull mlx-community/Llama-3.2-3B-Instruct-4bit   # Or any Hugging Face MLX repo (macOS) / Ollama tag (Linux/Windows)
```

`ionmux` discovers models automatically from `~/.cache/huggingface/hub` and your local engine's `/v1/models` (MLX, vLLM, SGLang, llama-server, Ollama, LM Studio). Press `Ctrl+T` in the TUI to cycle installed local models on the active lane. See [docs/TUI_GUIDE.md](docs/TUI_GUIDE.md#adding-switching-and-removing-local-models) for Ollama/LM Studio setup, mixed-family MLX hot-swap mode, and removing cached models.

---

## Optional Swarm Monitor (`ionmux dash --web` / `Ctrl+W`)

During normal `ionmux mcp`, `ionmux` TUI, and `ionmux bench` use, `ionmux` opens **zero HTTP ports**. When you want a live visual view of your local GPU swarm, launch the embedded loopback-only Swarm Mission Control monitor (`http://127.0.0.1:7777`):

```bash
ionmux dash          # Terminal-only 250ms Swarm monitor (zero open ports)
ionmux dash --web    # Ephemeral 60 FPS Canvas Swarm monitor in your browser (Ctrl+C shuts it down)
ionmux serve         # Start the headless loopback Swarm monitor without opening a browser tab
```

<p align="center">
  <img src="docs/swarm-mission-control.jpg" alt="ionmux Swarm Mission Control live telemetry dashboard" width="900" />
  <br />
  <sub><em>Live Swarm Mission Control (<code>ionmux dash --web</code>): 60 FPS Canvas flow topology, radial RAM/VRAM brake gauge, live swarm wave and TTFT waterfall, cross-process SQLite WAL lanes, and emergency Kill Swarm switch.</em></sub>
</p>

Inside the Terminal UI (`ionmux`), press `Ctrl+W` (or `w` inside `Ctrl+X`) to start the monitor in-process and open it in your browser; quitting the TUI (`Ctrl+Q`) shuts it down cleanly. The monitor intentionally exposes only 4 loopback-only swarm endpoints (`/api/swarm/telemetry`, `/api/swarm/policy`, `/api/swarm/test`, `/api/swarm/kill`), never API keys, provider credentials, or chat transcripts.

## Global `AGENT.md` policy builder (`Ctrl+A` / `ionmux agent`)

Local models (`MLX`, `vLLM`, `Ollama`) do not read `AGENTS.md`, `CLAUDE.md`, or `GEMINI.md` on their own. `ionmux` manages `~/.ionmux/AGENT.md` in the static prompt prefix (so local engines cache its KV tensors once) with defaults that do not collide with your existing cloud agents:

- **Scoped to `local` by default**: injected into interactive Local GPU chat and Fan-Out local lanes only. Cloud CLI bridges (`agy`, `claude`, `codex`, `gemini`) keep using their own `AGENTS.md`/`CLAUDE.md`/`GEMINI.md` without duplicate tokens, and headless MCP worker calls (`ionmux_ask_local`, `ionmux_batch_local`, `ionmux_compete_local`) always stay clean. Switch scope (`local`, `all`, or `off`) in `Ctrl+A` or via `ionmux agent scope`.
- **Opt-in workspace inheritance**: toggle `Inherit CWD AGENTS.md` (`w` in `Ctrl+A` or `ionmux agent inherit on`) to let local lanes pick up your repo's `AGENTS.md`, `CLAUDE.md`, or `GEMINI.md` (capped at 16 KiB, off by default to prevent untrusted-repo prompt injection).
- **TUI (`Ctrl+A`)**: floating Policy Builder with 4 presets (`Coder`, `Electronics`, `Technical Analysis`, `Architect`), 7 toggleable directives, live preview, and a built-in Markdown editor (`e` to edit, `Ctrl+S` to save). Always preserves `## Custom Rules`.
- **CLI**: `ionmux agent`, `ionmux agent path`, `ionmux agent scope <local|all|off>`, `ionmux agent inherit <on|off>`, `ionmux agent edit`, `ionmux agent preset coder`, `ionmux agent reset`.

See [docs/AGENT_MD.md](docs/AGENT_MD.md) for the full scope matrix and directive reference.

## Security and state (`~/.ionmux/`)

- **Credentials and permissions:** `~/.ionmux/` uses `0700` permissions and state files use `0600`. API keys saved in Config (`Ctrl+P`) live in your OS keyring (macOS Keychain, Windows Credential Manager, or Linux Secret Service) and are never written in plaintext to `config.json`. On headless hosts without a keyring, `ionmux` refuses plaintext writes and directs you to environment variables; ephemeral env-var keys are never persisted.
- **Loopback-only Swarm Monitor:** Binds strictly to `127.0.0.1` / `[::1]`, rejects non-loopback peers, bad `Host`/`Origin`/`Sec-Fetch-Site` headers, and non-JSON CSRF requests, enforces a strict CSP without `'unsafe-inline'`, and exposes no credentials or chat transcripts.
- **Safe local disk reads (`file_paths`):** Blocks `/proc`, `/sys`, `/dev`, `.env*`, `~/.ionmux/`, MCP client configs, SSH/cloud/Terraform/Kubernetes credentials, binary files, and symlink swaps (via `os.OpenRoot`). Set `allowed_roots` in `config.json` (or `IONMUX_ALLOWED_ROOTS`) to pin reads to specific workspace folders.
- **Remote/LAN worker egress:** Non-loopback pools automatically redact high-confidence secrets before requests leave loopback and use per-pool circuit breakers with stateless batch failover.

State files in `~/.ionmux/`:

- `~/.ionmux/config.json` (`0600`): non-secret settings only (active orchestrator, model selections, swarm limiter safeguards, `allowed_roots`, and `local_workers` endpoints; API keys live in the OS keyring)
- `~/.ionmux/.env` (optional): environment overrides (untrusted `./.env` files in project directories are ignored)
- `~/.ionmux/AGENT.md` (`0600`): global operating instructions injected into interactive local lanes by default (scope: `local`, `all`, or `off`)
- `~/.ionmux/ionmux.db` (`0600`): SQLite WAL database (threads, messages, HITL handoffs, tournaments, cross-process `active_jobs`, and monotonic swarm kill generation)
- `~/.ionmux/events.log` (`0600`): structured delegation telemetry log (tail-read by Swarm Mission Control, rotated at 5 MB)
- `~/.ionmux/model_cache.json` (`0600`): 6-hour provider model catalog cache (skipped in offline `local` mode; public OpenRouter catalog is only fetched on explicit catalog refresh)

---

## Development and releases

```bash
make test           # Race-checked test suite across all 12 tested Go packages
make release-bins   # Cross-compile macOS/Linux/Windows (arm64/amd64) archives and SHA256SUMS
```

## Contributing

Forks, issues, and PRs are welcome. This project is MIT-licensed, so take it, modify it, or build your own variant.

Areas where contributions help most:
- Verified Linux and Windows benchmark captures via `ionmux bench` (`vLLM`, `SGLang`, `llama-server`, `Ollama`, NVIDIA CUDA, AMD ROCm)
- Additional local engine or CLI bridge adapters
- TUI and Swarm Monitor ergonomics and bug fixes

Before opening a PR, run the race-checked test suite:

```bash
make test
```

## Built with

- [Charmbracelet](https://github.com/charmbracelet) (`bubbletea`, `bubbles`, `lipgloss`, MIT) for the Terminal UI
- [`modernc.org/sqlite`](https://gitlab.com/cznic/sqlite) (BSD-3-Clause, wrapping public-domain SQLite) for the zero-CGO WAL store
- Integrates with [Apple MLX (`mlx-lm`)](https://github.com/ml-explore/mlx-lm), [vLLM](https://github.com/vllm-project/vllm), [SGLang](https://github.com/sgl-project/sglang), [`llama.cpp`](https://github.com/ggml-org/llama.cpp), [Ollama](https://github.com/ollama/ollama), and the [Model Context Protocol (MCP)](https://modelcontextprotocol.io)

See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for bundled dependency license notices.

## License

MIT License. See [LICENSE](LICENSE).
