# `ionmux` Terminal UI and local models guide

This guide covers daily Terminal UI navigation, clean copy-paste ergonomics, managing conversations, Swarm Mission Control, and pulling or removing local models.

---

## Layout and clean copy-paste

Terminal emulators select full horizontal rows when you click and drag. To make native copy-paste (`Cmd+C` / `Ctrl+Shift+C`) work cleanly without grabbing box-drawing `│` characters:

- **Mouse capture is off by default**, so dragging selects text like a normal terminal.
- **Single-lane view** starts with the sidebar collapsed and renders with horizontal rules only (no vertical `│` borders, no trailing spaces, and no `│` gutter on code blocks).
- **Dual-Lane Fan-Out (`Ctrl+F`)** defaults to a borderless Top/Bottom Stack (`Lane A` on top, `Lane B` on bottom) with shaded `ACTIVE` / `IDLE` banners and a bottom divider so you can drag-copy cleanly from either lane.
- **Side-by-side diff**: press `Ctrl+V` (or type `/stack`) to toggle between Top/Bottom Stack and Side-by-Side (`Lane A │ Lane B`). In Side-by-Side mode, hold `Option` + drag on macOS for rectangular selection, or press `Ctrl+Y` to copy the active lane's latest response.
- **Mouse clicks and scroll wheel**: press `Ctrl+E` to toggle Mouse Mode on or off.

---

## Managing conversations (sidebar drawer)

- Press `Ctrl+B` (or `Tab` in single-lane mode, or `/sidebar`) to open the **Threads** drawer.
- Use `↑` / `↓` (or `j` / `k`) to highlight a thread or Fan-Out pair.
- Press `Enter` to open it (the drawer closes automatically back to the borderless canvas).
- Press `d`, `x`, `Backspace`, or `Delete` to delete the highlighted thread or Fan-Out pair (linked Fan-Out lanes are deleted together).
- Press `Esc` or `Ctrl+B` to close the drawer without switching.

---

## Swarm Mission Control (`ionmux dash`, `Ctrl+X`, and `ionmux kill`)

Watch and control active local swarms across all running processes (`tui`, `web`, `mcp`, `bench`) via SQLite WAL:

- **Terminal dashboard**: run `ionmux dash` standalone or press `Ctrl+X` (or type `/swarm` or `/dash`) inside the TUI. Refreshes every 250 ms with an animated flow conduit, RAM/VRAM bar, slot capacity indicator, load and TTFT sparklines, worker pool table, and live cross-process queue.
- **60 FPS Web dashboard**: run `ionmux dash --web` (or press `w` inside `ionmux dash` / `Ctrl+X`, or `Ctrl+W` / `/web`) to open the loopback HTML5 Canvas 2D topology at `http://127.0.0.1:7777`.
- **Dashboard hotkeys**:
  - `b`: fire a 6-job live test swarm burst
  - `K` (`Shift+K`): emergency cross-process kill switch (aborts all running and queued local swarm jobs across `tui`, `web`, `mcp`, and `bench`)
  - `j` / `k` or `↑` / `↓`: scroll the live delegation feed
  - `w`: launch the 60 FPS Web Swarm Mission Control in your browser
  - `g`: toggle the AIMD Swarm Guard on or off
  - `+` / `-` / `0`: raise cap (`0` to `32`), lower cap, or reset to `Auto`
  - `[` / `]`: lower or raise the RAM/VRAM brake ceiling (`50%` to `98%` across TUI, Web Dash, `config.json`, and `IONMUX_SWARM_RAM_CEILING`)
  - `Esc` / `q`: close the dashboard
- **CLI kill switch**: run `ionmux kill` from any terminal to abort all running and queued local swarm jobs across every `ionmux` process within ~300 ms.

---

## Complete TUI keybindings

### Navigation and layout
| Key | Action |
| :--- | :--- |
| `Enter` | Send prompt (or Broadcast `A+B` in Fan-Out); also accepts slash shortcuts below |
| `Tab` | Cycle target (`A+B` -> `Lane A` -> `Lane B` in Fan-Out; opens/closes sidebar in single-lane) |
| `PgUp` / `PgDn` | Scroll chat output up / down |
| `Ctrl+U` / `Ctrl+D` | Half-page scroll up / down |
| `Ctrl+B` | Toggle Threads sidebar drawer (`/sidebar`) |
| `Ctrl+V` | Toggle Fan-Out layout: borderless Top/Bottom Stack (default) vs Side-by-Side (`A \| B`) (`/stack`) |
| `Ctrl+Y` | Copy active lane's latest full response to clipboard |
| `Ctrl+E` | Toggle Mouse Click/Wheel Mode (off by default for native text selection) |
| `Esc` | Stop active stream immediately, or close open overlay/sidebar |
| `Ctrl+Q` / `Ctrl+C` | Quit cleanly (stops active stream and any in-process Swarm Dash) |

### Lanes, models, and retries
| Key | Action |
| :--- | :--- |
| `Ctrl+N` | New single-lane thread |
| `Ctrl+F` | New linked Dual-Lane Fan-Out session |
| `Ctrl+L` | Flip Cloud / Local lane on the active pane (single or Fan-Out) |
| `Ctrl+T` | Cycle installed local models on the active lane |
| `Ctrl+R` | Peer-aware retry (re-runs last prompt; recovers interrupted Fan-Out lanes automatically) |

### Overlays and built-in slash shortcuts
| Key | Slash command | Overlay |
| :--- | :--- | :--- |
| `Ctrl+P` | `/config` | 6-tab Config and MCP Wiring menu (`Main`, `Gemini`, `Anthropic`, `OpenAI`, `Local`, `MCP`, plus `u` to check for updates) |
| `Ctrl+A` | `/agent` | Global `AGENT.md` Policy Builder, Scope (`local`/`all`/`off`), and Markdown Editor |
| `Ctrl+X` | `/swarm`, `/dash` | Full-screen **Swarm Mission Control** (`b`: 6x swarm, `K`: kill, `j`/`k`: scroll, `w`: 60 FPS Web Dash, `g`/`+/-`/`0`/`[/]`) |
| `Ctrl+G` | `/setup` | Hardware, RAM/VRAM tier, Local Engine, and CLI diagnostic |
| `Ctrl+W` | `/web` | Start (if needed) and open the loopback Swarm Monitor in your browser |
| `Ctrl+K` / `F1` | `/help` | Built-in Help manual |

---

## Adding, switching, and removing local models

`ionmux` discovers models automatically from `~/.cache/huggingface/hub` (MLX) and your local engine's `/v1/models` endpoint (MLX, vLLM, SGLang, llama-server, Ollama, LM Studio). You do not need to register models manually.

### Pull a model (`ionmux pull`)
```bash
# Built-in curated shortcuts (run `ionmux pull` with no args to list all):
ionmux pull qwen-3b          # ~1.8 GB fast coder
ionmux pull qwen-7b          # ~4.5 GB daily driver coder
ionmux pull deepseek-7b      # ~4.5 GB step-by-step reasoning
ionmux pull mistral-7b       # ~4.0 GB general / low-refusal
ionmux pull qwen-14b         # ~9.0 GB heavy coder (24GB+ RAM recommended)

# Or any Hugging Face MLX repo directly (macOS) / Ollama tag (Linux/Windows):
ionmux pull mlx-community/Llama-3.2-3B-Instruct-4bit
ionmux pull mlx-community/gemma-3-4b-it-4bit
```

Once downloaded, press `Ctrl+T` in the TUI to switch to it.

### Using Ollama or LM Studio instead of MLX
Pull models with `ollama pull <model>` (or in LM Studio), then open `Ctrl+P` -> `5:Local` and point `Base URL` to:
- Ollama: `http://127.0.0.1:11434/v1`
- LM Studio: `http://127.0.0.1:1234/v1`

### Apple Silicon speculative decoding vs. mixed model families
`scripts/restart.sh` launches `mlx_lm.server` with `--draft-model mlx-community/Qwen2.5-Coder-0.5B-Instruct-4bit` when that draft model is cached locally and the active model is in the Qwen2.5 family (~56 tok/s on 7B). Speculative decoding requires the target model and draft model to share the same tokenizer (Qwen2.5 family).

To hot-swap across different model families (Llama, Gemma, Mistral, Qwen3) on MLX, start `mlx_lm.server` without `--draft-model`:

```bash
pkill -f mlx_lm.server
HF_HUB_OFFLINE=1 nohup ~/.ionmux/venv/bin/mlx_lm.server \
  --host 127.0.0.1 --port 8080 \
  --max-tokens 2048 \
  --prompt-cache-size 4 \
  --prompt-cache-bytes 500000000 \
  > ~/.ionmux/mlx.log 2>&1 < /dev/null &
```

### Benchmarking your local GPU (`ionmux bench`)
Run the built-in benchmark suite on any macOS, Linux, or Windows machine:

```bash
ionmux bench               # Single-stream tok/s, 4-task KV-batch, MicroCache hit, 4x swarm load
ionmux bench --swarm 16    # Stress-test the AIMD Swarm Limiter with 16 concurrent requests
ionmux bench --model <id>  # Benchmark a specific installed local model
ionmux bench --json        # Machine-readable JSON output
```

`ionmux bench` prints a copy-pasteable GitHub Markdown table with no personal paths so you can compare hardware or contribute Linux/Windows CUDA numbers in a PR.

### Removing a cached MLX model
Models downloaded via `ionmux pull` live in `~/.cache/huggingface/hub/models--<org>--<repo>`. Delete any folder you no longer need and `ionmux` drops it from the model list automatically:

```bash
ls ~/.cache/huggingface/hub/
rm -rf ~/.cache/huggingface/hub/models--<org>--<repo>
```
