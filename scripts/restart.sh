#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
mkdir -p ~/.ionmux
chmod 700 ~/.ionmux

MODEL="${LOCAL_MODEL:-mlx-community/Qwen2.5-Coder-7B-Instruct-4bit}"
DRAFT_MODEL="${LOCAL_DRAFT_MODEL:-mlx-community/Qwen2.5-Coder-0.5B-Instruct-4bit}"
FAST_MODEL="${LOCAL_FAST_MODEL:-mlx-community/Qwen2.5-Coder-3B-Instruct-4bit}"
MLX_PORT="${MLX_PORT:-8080}"
MLX_FAST_PORT="${MLX_FAST_PORT:-8081}"
IONMUX_ADDR="${IONMUX_ADDR:-127.0.0.1:7777}"
PROBE_ADDR="${IONMUX_ADDR}"
case "${PROBE_ADDR}" in
  :*) PROBE_ADDR="127.0.0.1${PROBE_ADDR}" ;;
  0.0.0.0:*) PROBE_ADDR="127.0.0.1:${PROBE_ADDR#0.0.0.0:}" ;;
  "[::]:"*) PROBE_ADDR="127.0.0.1:${PROBE_ADDR#\[::\]:}" ;;
esac

RESTART_MLX="${IONMUX_RESTART_MLX:-0}"
for arg in "$@"; do
  if [ "${arg}" = "--mlx" ] || [ "${arg}" = "--all" ]; then
    RESTART_MLX=1
  fi
done

TOTAL_RAM_GB="$(($(sysctl -n hw.memsize 2>/dev/null || echo 17179869184) / 1073741824))"
if [ "${TOTAL_RAM_GB}" -ge 24 ]; then
  PROMPT_CACHE_SIZE=4
  PROMPT_CACHE_BYTES=500000000
else
  PROMPT_CACHE_SIZE=2
  PROMPT_CACHE_BYTES=268435456
fi
if [ -z "${IONMUX_DUAL_POOL+x}" ]; then
  if [ "${TOTAL_RAM_GB}" -ge 24 ]; then
    DUAL_POOL=1
  else
    DUAL_POOL=0
  fi
else
  DUAL_POOL="${IONMUX_DUAL_POOL}"
fi

MLX_BIN="${HOME}/.ionmux/venv/bin/mlx_lm.server"
if [ ! -x "${MLX_BIN}" ]; then
  MLX_BIN="$(command -v mlx_lm.server || true)"
fi

# Extract coarse model family so --draft-model is only attached when both target
# and draft belong to the same tokenizer family (prevents vocab mismatch crashes).
model_family() {
  local s
  s="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
  case "${s}" in
    *qwen2.5*) echo "qwen2.5" ;;
    *qwen3*)   echo "qwen3" ;;
    *llama-3*|*llama3*) echo "llama3" ;;
    *gemma-3*|*gemma3*) echo "gemma3" ;;
    *gemma-2*|*gemma2*) echo "gemma2" ;;
    *mistral*) echo "mistral" ;;
    *deepseek-r1-distill-qwen*) echo "qwen2.5" ;;
    *) echo "other" ;;
  esac
}

# Only enable --draft-model when it is cached locally and family-compatible (avoids
# HF_HUB_OFFLINE=1 startup errors or tokenizer mismatches when switching model families).
DRAFT_ARGS=()
if [ -n "${DRAFT_MODEL}" ]; then
  DRAFT_CACHE_DIR="${HOME}/.cache/huggingface/hub/models--${DRAFT_MODEL//\//--}"
  MODEL_FAM="$(model_family "${MODEL}")"
  DRAFT_FAM="$(model_family "${DRAFT_MODEL}")"
  if [ -d "${DRAFT_CACHE_DIR}" ] && [ "${MODEL_FAM}" != "other" ] && [ "${MODEL_FAM}" = "${DRAFT_FAM}" ]; then
    DRAFT_ARGS=(--draft-model "${DRAFT_MODEL}" --num-draft-tokens 5)
  else
    echo "[ionmux] Skipping --draft-model (${DRAFT_MODEL} not cached locally or family mismatch: ${DRAFT_FAM} != ${MODEL_FAM})"
  fi
fi

# 1. Start primary Code MLX worker (7B + optional 0.5B speculative decoding).
# HF_HUB_OFFLINE=1 eliminates 5-7s HuggingFace Hub network checks on startup.
if [ "${RESTART_MLX}" = "1" ]; then
  echo "[ionmux] Force-restarting MLX worker(s) on :${MLX_PORT} / :${MLX_FAST_PORT}..."
  for p in "${MLX_PORT}" "${MLX_FAST_PORT}"; do
    pkill -f "mlx_lm\\.server.*--port ${p}([[:space:]]|$)" 2>/dev/null || true
  done
  sleep 1
  for p in "${MLX_PORT}" "${MLX_FAST_PORT}"; do
    pkill -9 -f "mlx_lm\\.server.*--port ${p}([[:space:]]|$)" 2>/dev/null || true
  done
  sleep 0.3
fi
if ! curl -sf "http://127.0.0.1:${MLX_PORT}/v1/models" >/dev/null 2>&1; then
  if [ -z "${MLX_BIN}" ]; then
    echo "[ionmux] mlx_lm.server not found (run 'ionmux pull qwen-7b' first to bootstrap ~/.ionmux/venv)" >&2
    exit 1
  fi
  echo "[ionmux] Starting Code MLX worker on :${MLX_PORT} (${MODEL}, cache=${PROMPT_CACHE_SIZE}x/${PROMPT_CACHE_BYTES}B)..."
  HF_HUB_OFFLINE=1 nohup "${MLX_BIN}" \
    --model "${MODEL}" \
    ${DRAFT_ARGS[@]+"${DRAFT_ARGS[@]}"} \
    --host 127.0.0.1 \
    --port "${MLX_PORT}" \
    --max-tokens 2048 \
    --prompt-cache-size "${PROMPT_CACHE_SIZE}" \
    --prompt-cache-bytes "${PROMPT_CACHE_BYTES}" \
    > ~/.ionmux/mlx.log 2>&1 < /dev/null &
fi

# 2. Dual-resident Fast MLX worker (:8081 3B continuous-batched) on 24GB+ RAM (or IONMUX_DUAL_POOL=1).
# On 16GB Macs, keeping a single worker resident prevents SSD swap thrashing.
FAST_CACHE_DIR="${HOME}/.cache/huggingface/hub/models--${FAST_MODEL//\//--}"
if [ "${DUAL_POOL}" = "1" ] && [ -n "${MLX_BIN}" ] && [ -d "${FAST_CACHE_DIR}" ] && ! curl -sf "http://127.0.0.1:${MLX_FAST_PORT}/v1/models" >/dev/null 2>&1; then
  echo "[ionmux] Starting Fast MLX worker on :${MLX_FAST_PORT} (${FAST_MODEL}, batch=4)..."
  HF_HUB_OFFLINE=1 nohup "${MLX_BIN}" \
    --model "${FAST_MODEL}" \
    --host 127.0.0.1 \
    --port "${MLX_FAST_PORT}" \
    --max-tokens 2048 \
    --prompt-cache-size 4 \
    --prompt-cache-bytes 500000000 \
    --decode-concurrency 4 \
    --prompt-concurrency 2 \
    > ~/.ionmux/mlx-fast.log 2>&1 < /dev/null &
fi

# 3. Hot-restart optional Swarm Monitor without touching MLX.
pkill -f "[r]emuxd (serve|web|dash --web)" 2>/dev/null || true
sleep 0.2

IONMUX_BIN="./ionmux"
if [ ! -x "${IONMUX_BIN}" ]; then
  IONMUX_BIN="$(command -v ionmux || true)"
fi
if [ -z "${IONMUX_BIN}" ]; then
  echo "[ionmux] binary not found (build with 'make build' or install with 'go install')" >&2
  exit 1
fi

IONMUX_ADDR="${IONMUX_ADDR}" nohup "${IONMUX_BIN}" serve \
  > ~/.ionmux/ionmux.log 2>&1 < /dev/null &

for _ in $(seq 1 20); do
  if curl -sf "http://${PROBE_ADDR}/api/swarm/telemetry" >/dev/null 2>&1; then
    echo "[ionmux] Swarm Mission Control monitor live on http://${PROBE_ADDR}"
    exit 0
  fi
  sleep 0.1
done

echo "[ionmux] Failed to come up - check ~/.ionmux/ionmux.log" >&2
exit 1
