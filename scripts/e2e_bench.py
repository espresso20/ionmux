#!/usr/bin/env python3
"""End-to-end QA and smoke gate for ionmux (ablation + loopback Swarm Monitor + MCP stdio)."""
import json
import os
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(ROOT, "ionmux.exe" if os.name == "nt" else "ionmux")
LOCAL_URL = os.environ.get("LOCAL_BASE_URL", "http://127.0.0.1:8080/v1")
LOCAL_MODEL = os.environ.get("LOCAL_MODEL", "mlx-community/Qwen2.5-Coder-7B-Instruct-4bit")


def http_req(url, method="GET", body=None, headers=None):
    hdrs = dict(headers) if headers is not None else {"X-Ionmux-Request": "1"}
    data = body
    if isinstance(body, (dict, list)):
        data = json.dumps(body).encode()
        hdrs.setdefault("Content-Type", "application/json")
    elif isinstance(body, str):
        data = body.encode()
    req = urllib.request.Request(url, data=data, method=method)
    for k, v in hdrs.items():
        req.add_header(k, v)
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return resp.status, resp.read().decode(), dict(resp.headers), (time.perf_counter() - t0) * 1000
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode(errors="replace"), dict(e.headers), (time.perf_counter() - t0) * 1000


def http_json(url, method="GET", body=None):
    code, raw, _, ms = http_req(url, method=method, body=body)
    return code, json.loads(raw), ms


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def main():
    if not os.path.exists(BIN):
        raise SystemExit(f"ionmux binary not found at {BIN} (run 'make build' first)")

    # 1. Offline algorithm ablation gate
    out = subprocess.check_output([BIN, "bench", "--ablation", "--json"], text=True)
    ab = json.loads(out)
    assert ab["all_passed"], f"ablation failed: {ab}"
    assert ab["log_smart_bytes"] <= 4096 and ab["log_naive_bytes"] <= 4096
    assert ab["code_output_bytes"] <= 8000 and ab["code_query2_intact"] is True
    assert ab["queue_completed"] == 6 and ab["queue_reorders"] > 0
    print(
        f"[1/3] Ablation gate PASS: log={ab['log_compression_ratio']:.1f}x, "
        f"code_z1={ab['code_zone1_identical']}, "
        f"queue_sw={ab['queue_affinity_switches']}/{ab['queue_fifo_switches']}"
    )

    with tempfile.TemporaryDirectory() as tmp:
        port = free_port()
        base = f"http://127.0.0.1:{port}"
        sample_log = os.path.join(tmp, "service.log")
        with open(sample_log, "w", encoding="utf-8") as f:
            for i in range(400):
                lat = 7800.0 if i == 200 else 12.0 + (i % 5) * 0.2
                f.write(f'{{"ts":"2026-12-30T10:00:{i%60:02d}Z","level":"info","req":"{0xaa0000+i:08x}","latency_ms":{lat:.1f},"status":200}}\n')

        env = os.environ.copy()
        env.update({
            "IONMUX_KEYSTORE": "off",
            "IONMUX_ADDR": f"127.0.0.1:{port}",
            "IONMUX_DB_PATH": os.path.join(tmp, "bench.db"),
            "IONMUX_CONFIG_PATH": os.path.join(tmp, "config.json"),
            "IONMUX_EVENT_LOG": os.path.join(tmp, "events.log"),
            "IONMUX_MODEL_CACHE": os.path.join(tmp, "model_cache.json"),
            "IONMUX_AGENT_MD": os.path.join(tmp, "AGENT.md"),
            "LOCAL_BASE_URL": LOCAL_URL,
            "LOCAL_MODEL": LOCAL_MODEL,
        })

        # 2. Slim Swarm Monitor smoke + security headers + removed routes + CSRF + policy persistence
        proc = subprocess.Popen([BIN, "serve"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            for _ in range(40):
                try:
                    code, tel, _ = http_json(base + "/api/swarm/telemetry")
                    if code == 200:
                        break
                except Exception:
                    time.sleep(0.1)
            else:
                raise RuntimeError("ionmux Swarm Monitor failed to start")

            code, html, hdrs, _ = http_req(base + "/")
            assert code == 200 and "SWARM MISSION CONTROL" in html, f"GET / failed: {code}"
            csp = hdrs.get("Content-Security-Policy", hdrs.get("content-security-policy", ""))
            assert "unsafe-inline" not in csp, f"CSP unexpectedly permits unsafe-inline: {csp}"

            code, _, _, _ = http_req(base + "/api/config")
            assert code == 404, f"removed /api/config should return 404, got {code}"

            code, _, _, _ = http_req(base + "/api/swarm/kill", method="POST", body="x=1", headers={"Content-Type": "text/plain"})
            assert code == 415, f"CSRF simple-request should return 415, got {code}"

            code, pol, _ = http_json(base + "/api/swarm/policy", "PUT", {"swarm_ram_ceiling_pct": 80})
            assert code == 200 and pol["swarm_ram_ceiling_pct"] == 80
            code, tel2, _ = http_json(base + "/api/swarm/telemetry")
            assert code == 200 and tel2["config"]["swarm_ram_ceiling_pct"] == 80, f"policy did not persist: {tel2['config']}"

            code, kil, _ = http_json(base + "/api/swarm/kill", "POST")
            assert code == 200 and kil["ok"] is True
            print(f"[2/3] Swarm Monitor live & hardened: local_available={tel['status']['local_available']} model={tel['status']['local_model']}")
        finally:
            proc.terminate()
            proc.wait(timeout=5)

        # 3. MCP stdio JSON-RPC initialize + tools/list + ionmux_status + zero-GPU mode='compress'
        reqs = "\n".join([
            json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "e2e", "version": "1"}}}),
            json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}}),
            json.dumps({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "ionmux_status", "arguments": {}}}),
            json.dumps({"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "ionmux_summarize_files", "arguments": {"file_paths": [sample_log], "mode": "compress", "max_bytes": 4096}}}),
        ]) + "\n"
        mcp_out = subprocess.check_output([BIN, "mcp"], input=reqs, text=True, env=env, timeout=30)
        by_id = {obj["id"]: obj for obj in (json.loads(l) for l in mcp_out.strip().splitlines() if l.strip())}
        assert set(by_id.keys()) == {1, 2, 3, 4}, f"missing MCP responses: {by_id.keys()}"
        tools = [t["name"] for t in by_id[2]["result"]["tools"]]
        assert len(tools) == 11 and "ionmux_batch_local" in tools, f"unexpected tools/list: {tools}"
        for rid in (3, 4):
            res = by_id[rid]["result"]
            assert not res.get("isError"), f"MCP call {rid} returned error: {res}"
        comp = json.loads(by_id[4]["result"]["content"][0]["text"])
        assert comp["compression_mode"] == "log_compress" and "7800.0" in comp["content"] and comp["bytes_loaded"] <= 4096
        print(f"[3/3] MCP stdio JSON-RPC PASS ({len(tools)} tools, mode='compress' {comp['raw_bytes_read']}B -> {comp['bytes_loaded']}B)")


if __name__ == "__main__":
    main()
