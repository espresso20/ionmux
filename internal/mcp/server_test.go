package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ionmux-mcp-test-*")
	if err != nil {
		_, _ = os.Stderr.WriteString("TestMain MkdirTemp: " + err.Error() + "\n")
		os.Exit(1)
	}
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("APPDATA", tmp)
	_ = os.Setenv("IONMUX_KEYSTORE", "off")
	_ = os.Setenv("IONMUX_EVENT_LOG", filepath.Join(tmp, "events.log"))
	_ = os.Setenv("IONMUX_MODEL_CACHE", filepath.Join(tmp, "model_cache.json"))
	_ = os.Setenv("IONMUX_AGENT_MD", filepath.Join(tmp, "AGENT.md"))
	_ = os.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

type fakeProvider struct {
	name    string
	model   string
	content string
	lastMsg string
}

func (f *fakeProvider) Name() string                   { return f.name }
func (f *fakeProvider) Model() string                  { return f.model }
func (f *fakeProvider) Available(context.Context) bool { return true }
func (f *fakeProvider) StreamChat(_ context.Context, _ string, msgs []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	if len(msgs) > 0 {
		f.lastMsg = msgs[len(msgs)-1].Content
	}
	if onDelta != nil {
		_ = onDelta(f.content)
	}
	return llm.Result{Model: f.model, Content: f.content, FinishReason: "stop"}, nil
}

func TestMCPServerStdioEndToEnd(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &fakeProvider{name: "cloud", model: "gemini", content: "cloud ok"}
	local := &fakeProvider{name: "local", model: "qwen-m5", content: "local summary ok"}
	orch := orchestrator.New(st, cloud, local)
	defer orch.Close()
	srv := NewServer(orch)

	// Create a temp file to verify file_paths local disk injection.
	tmpFile := filepath.Join(t.TempDir(), "sample.go")
	if err := os.WriteFile(tmpFile, []byte("package demo\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatalf("write tmpFile: %v", err)
	}

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ionmux_create_thread","arguments":{"title":"T1","lane":"local"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ionmux_summarize_files","arguments":{"file_paths":[` + strconv.Quote(tmpFile) + `]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ionmux_list_threads","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"unknown/method"}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"ionmux_get_thread","arguments":{"thread_id":""}}}`,
		`{not valid json`,
	}

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 9 inputs minus 1 notification = 8 responses.
	if len(lines) != 8 {
		t.Fatalf("expected 8 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}

	// Verify tools/list returned all 11 tools and unknown/parse errors by JSON-RPC id
	// (concurrent tools/call responses may complete out of order per JSON-RPC 2.0).
	byID := map[string]string{}
	var parseErrLine string
	for _, ln := range lines {
		var hdr struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal([]byte(ln), &hdr) == nil {
			idStr := strings.TrimSpace(string(hdr.ID))
			if idStr == "" || idStr == "null" {
				parseErrLine = ln
			} else {
				byID[idStr] = ln
			}
		}
	}

	var listResp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(byID["2"]), &listResp); err != nil {
		t.Fatalf("parse tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 11 {
		t.Fatalf("expected 11 MCP tools, got %d", len(listResp.Result.Tools))
	}

	// Verify file contents were read off disk and passed to local provider.
	if !strings.Contains(local.lastMsg, "func Add(a, b int)") {
		t.Fatalf("expected sample.go injected into local prompt, got %q", local.lastMsg)
	}

	// Verify valid tool calls succeeded and missing thread_id was rejected.
	for _, okID := range []string{"3", "4", "5"} {
		if strings.Contains(byID[okID], `"isError":true`) {
			t.Fatalf("expected id=%s to succeed, got %s", okID, byID[okID])
		}
	}
	if !strings.Contains(byID["7"], `"isError":true`) || !strings.Contains(byID["7"], "thread_id is required") {
		t.Fatalf("expected missing thread_id rejected on id=7, got %s", byID["7"])
	}

	// Verify unknown method (-32601) and parse error (-32700).
	if !strings.Contains(byID["6"], "-32601") {
		t.Fatalf("expected -32601 error, got %s", byID["6"])
	}
	if !strings.Contains(parseErrLine, "-32700") {
		t.Fatalf("expected -32700 parse error, got %s", parseErrLine)
	}
}

func TestMCPCompeteRequiresTwoModelsAndCanonicalID(t *testing.T) {
	if got := canonicalJSONID(json.RawMessage(` "abc" `)); got != `"abc"` {
		t.Fatalf("canonicalJSONID mismatch: %q", got)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	orch := orchestrator.New(st, &fakeProvider{name: "cloud", model: "g"}, &fakeProvider{name: "local", model: "l"})
	defer orch.Close()
	srv := NewServer(orch)

	var out bytes.Buffer
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ionmux_compete_local","arguments":{"prompt":"hi","models":["only-one"]}}}` + "\n"
	if err := srv.ServeStdio(context.Background(), strings.NewReader(req), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if !strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), "at least 2 candidate models") {
		t.Fatalf("expected validation error for <2 models, got %s", out.String())
	}

	// Duplicate/blank models must also be rejected after trim+dedup.
	out.Reset()
	dupReq := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ionmux_compete_local","arguments":{"prompt":"hi","models":["m1"," ","M1"]}}}` + "\n"
	if err := srv.ServeStdio(context.Background(), strings.NewReader(dupReq), &out); err != nil {
		t.Fatalf("ServeStdio dup: %v", err)
	}
	if !strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), "at least 2 candidate models") {
		t.Fatalf("expected duplicate model rejection, got %s", out.String())
	}
}

func TestMCPOversizedFrameRemovedToolsAndCompressMode(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := orchestrator.New(st, &fakeProvider{name: "cloud", model: "g"}, &fakeProvider{name: "local", model: "l"})
	defer orch.Close()
	srv := NewServer(orch)

	// Write a secret-bearing repetitive log file to test zero-GPU mode="compress".
	logPath := filepath.Join(t.TempDir(), "app.log")
	var lb strings.Builder
	for i := 0; i < 300; i++ {
		if i == 150 {
			lb.WriteString(`{"ts":"2026-12-30T10:00:00Z","level":"error","token":"sk-proj-1234567890abcdefghijklmno","latency_ms":9100.0,"status":502}` + "\n")
			continue
		}
		lb.WriteString(`{"ts":"2026-12-30T10:00:01Z","level":"info","latency_ms":12.1,"status":200}` + "\n")
	}
	if err := os.WriteFile(logPath, []byte(lb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Oversized (>4 MiB) JSON-RPC line must return -32600 WITHOUT killing subsequent requests.
	hugeLine := `{"jsonrpc":"2.0","id":99,"method":"ping","params":"` + strings.Repeat("a", maxMCPLineBytes+1024) + `"}`
	reqs := strings.Join([]string{
		hugeLine,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ionmux_save_note","arguments":{"content":"removed"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ionmux_search_notes","arguments":{"query":"removed"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ionmux_delete_note","arguments":{"key":"removed"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ionmux_summarize_files","arguments":{"file_paths":[` + strconv.Quote(logPath) + `],"mode":"compress","max_bytes":4096}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("ServeStdio crashed on oversized frame: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 responses (including -32600 + 5 subsequent calls), got %d:\n%s", len(lines), out.String())
	}
	byID := map[string]string{}
	var frameErr string
	for _, ln := range lines {
		if strings.Contains(ln, "-32600") {
			frameErr = ln
			continue
		}
		var hdr struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal([]byte(ln), &hdr) == nil {
			byID[strings.TrimSpace(string(hdr.ID))] = ln
		}
	}
	if frameErr == "" {
		t.Fatalf("expected -32600 error for >4 MiB line, got:\n%s", out.String())
	}
	if !strings.Contains(byID["1"], `"result":{}`) {
		t.Fatalf("server failed to recover ping after oversized line: %s", byID["1"])
	}
	for _, removedID := range []string{"2", "3", "4"} {
		if !strings.Contains(byID[removedID], `"isError":true`) || !strings.Contains(byID[removedID], "unknown tool") {
			t.Fatalf("expected removed note tool on id=%s to return unknown tool error: %s", removedID, byID[removedID])
		}
	}
	if strings.Contains(byID["5"], `"isError":true`) || strings.Contains(byID["5"], "sk-proj-") || !strings.Contains(byID["5"], "9100.0") || !strings.Contains(byID["5"], "log_compress") {
		t.Fatalf("unexpected mode='compress' output: %s", byID["5"])
	}
}
