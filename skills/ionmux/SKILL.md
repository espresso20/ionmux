---
name: ionmux
description: >-
  Offload bulk coding, file reading, summarization, unit tests, targeted
  refactors, and multi-model comparisons to local GPU workers via ionmux MCP
  tools at $0 cloud tokens while keeping the frontier orchestrator focused on
  architecture and final verification. Use whenever the user invokes /ionmux,
  asks to run a task with ionmux, wants local GPU offloading, or has
  independent file or code subtasks suited for local batching.
---

# ionmux Local GPU Offloading Skill

Use `ionmux` MCP tools to delegate high-token grunt work to the user's local
(or LAN) GPU at `$0` cloud cost while you stay in charge of architecture,
integration, and final verification.

## 1. Preflight Check

Call `ionmux_status` once before delegating:
- Confirm `local_available: true`, note the active local model, hardware
  profile (`hardware_profile` / `swarm.hardware_tier`: `compact`, `workstation`,
  `cluster`, or `remote`), and AIMD swarm window (`swarm.window` /
  `swarm.max_window`).
- If `local_available` is `false`, tell the user the local GPU server is
  offline (suggest checking `ionmux setup` or starting MLX / vLLM / Ollama)
  and ask whether to continue on the cloud model alone instead of retrying
  broken local calls.

## 2. Apply the 95/5 Cloud-to-Local Split

| Keep on Frontier Orchestrator (You) | Offload to Local GPU via `ionmux` (`$0`) |
| :--- | :--- |
| System architecture & trade-off decisions | Reading & summarizing files or logs off disk (`file_paths`) |
| Ambiguous requirements & UX design | Well-specified functions, structs, parsers, helpers |
| Cross-file integration & dependency wiring | Unit tests, table-driven test cases, docstrings |
| Final diff review, edge-case audit, test execution | Boilerplate transforms, JSON/regex/schema extraction |
| Security-sensitive judgment calls | Multi-model local shootouts (`ionmux_compete_local`) |

Never waste frontier context tokens reading large source files or logs just to
summarize or scan them when `ionmux_summarize_files` or `file_paths` can read
them straight off disk on the local GPU.

## 3. Tool Routing Guide

- **`ionmux_summarize_files`**: Read and compress one or more files or logs off
  disk. Defaults to `mode="llm"` (local fast worker summary); pass
  `mode="compress"` (with optional `max_bytes`, default `16384`, max `65536`)
  for a zero-GPU, secret-redacted deterministic view (log template folding,
  two-zone code folding, or entropy pruning) when you want exact compressed
  lines directly on the frontier model.
- **`ionmux_batch_local`** (preferred for 2+ subtasks): Fan out independent
  subtasks in a single call. `ionmux` sorts attached `file_paths` canonically
  for KV-cache prefix reuse, routes across multi-GPU `local_workers`, and
  chains shared-file subtasks back-to-back automatically.
- **`ionmux_ask_local`**: Single targeted local subtask (supports `tier`,
  `file_paths`, `temperature`, `max_tokens`, and `model`).
- **`ionmux_compete_local`** + **`ionmux_adopt_winner`**: Run 2+ local models
  against the same prompt/rubric when comparing output quality.
- **`ionmux_request_hitl`**: Pause cloud orchestration and hand control to the
  user's local lane when human takeover is needed.

## 4. Fast-Path Rules (KV Cache, Tiers & MicroCache)

1. **Pass `file_paths`, not pasted files.** Let `ionmux` read files off disk so
   token-0 prefixes stay identical across tasks and oversized files are pruned
   automatically to fit the local GPU's context cap.
2. **Batch related subtasks together.** Put tasks touching the same file(s) in
   one `ionmux_batch_local` call so the second task hits the warm KV prefix
   cache (typically 10x to 60x faster TTFT).
3. **Pick the right `tier`:**
   - `"fast"`: file/log summaries, extraction, docstrings, boilerplate.
   - `"code"`: implementations, refactors, unit tests with explicit signatures.
   - `"reason"`: step-by-step math, bitfields, register or algorithm debugging.
4. **Use low `temperature` (`0.0` to `0.15`) for stateless deterministic tasks.**
   Repeat stateless calls (`thread_id` omitted) against unchanged files hit
   `ionmux`'s `MicroCache` in 0 ms with zero GPU cycles.
5. **Respect hardware limits.** Do not ask the user to disable the Swarm
   Governor; `ionmux` paces batches automatically according to live RAM/VRAM.

## 5. Write Tight Specs for Local Models

Local 7B to 32B models perform best when specs leave zero guesswork. Every
local task prompt should state:
- Exact target language, file path, and function/type signatures.
- Explicit invariants, error handling rules, and edge cases.
- Exact output format (for example: "Return only the Go function inside one
  fenced code block" or "Return a bullet list of `file:line` bugs only").

## 6. Mandatory Frontier Verification

Treat every local GPU response as a fast draft:
1. Inspect the returned code or analysis for subtle edge cases (boundary wraps,
   concurrency/lock ordering, nil handling, unclosed resources, error paths).
2. Apply edits cleanly using your own file tools and wire cross-file imports.
3. Run the project's build, linter, and test suite yourself before reporting
   completion.
4. Briefly note what was offloaded locally vs verified/fixed on the frontier
   model so the user can see the split clearly.
