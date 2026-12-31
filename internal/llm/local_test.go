package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLocalProviderStreamIdleTimeoutUnblocksWedgedServer(t *testing.T) {
	t.Setenv("IONMUX_LOCAL_IDLE_TIMEOUT_SEC", "1")
	release := make(chan struct{})
	defer close(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Simulate a wedged local GPU engine that flushed 200 headers then stalled.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()

	p := NewLocalProvider(srv.URL, "local", "test-model")
	start := time.Now()
	_, err := p.StreamChat(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, nil)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "stream idle timeout") {
		t.Fatalf("expected stream idle timeout error, got err=%v", err)
	}
	if ClassifyError(err) != ErrKindTimeout || !IsBackendFailure(err) {
		t.Fatalf("expected ErrKindTimeout backend failure, got kind=%s", ClassifyError(err))
	}
	if elapsed > 4*time.Second {
		t.Fatalf("idle timeout took too long: %s", elapsed)
	}
}

func TestLocalProviderEmptyModelsEmbedSkipErrorClassificationAndStreamCap(t *testing.T) {
	// 1. Empty {"data":[]} must report Available=false.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer emptySrv.Close()
	if NewLocalProvider(emptySrv.URL, "", "default-chat").Available(context.Background()) {
		t.Fatalf("expected Available=false when /models returns empty data array")
	}

	// 2. adoptFromModelIDs must skip embedding/whisper/tts models and adopt chat model.
	mixSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"nomic-embed-text"},{"id":"whisper-large-v3"},{"id":"qwen2.5-coder:7b"}]}`))
		case "/chat/completions":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req["model"] {
			case "bad-400":
				http.Error(w, "invalid parameter", http.StatusBadRequest)
			case "bad-401":
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			case "bad-500":
				http.Error(w, "engine crashed", http.StatusInternalServerError)
			case "loop-huge":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				chunk := strings.Repeat("A", 32*1024)
				line, _ := json.Marshal(map[string]any{
					"model":   "loop-huge",
					"choices": []map[string]any{{"delta": map[string]any{"content": chunk}}},
				})
				for i := 0; i < 80; i++ {
					_, _ = w.Write([]byte("data: " + string(line) + "\n\n"))
				}
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"model\":\"qwen2.5-coder:7b\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
			}
		}
	}))
	defer mixSrv.Close()

	p := NewLocalProvider(mixSrv.URL, "", "mlx-community/missing-default")
	if !p.Available(context.Background()) {
		t.Fatalf("expected Available=true for mixSrv")
	}
	if got := p.Model(); got != "qwen2.5-coder:7b" {
		t.Fatalf("expected auto-adopted chat model qwen2.5-coder:7b (skipping embed/whisper), got %q", got)
	}

	// 3. Error classification: 400/401 -> IsClientError, 500 -> IsBackendFailure.
	_, err400 := p.StreamChatWithOptions(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{Model: "bad-400"}, nil)
	if !IsClientError(err400) || IsBackendFailure(err400) {
		t.Fatalf("400 misclassified: kind=%s err=%v", ClassifyError(err400), err400)
	}
	_, err401 := p.StreamChatWithOptions(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{Model: "bad-401"}, nil)
	if ClassifyError(err401) != ErrKindAuth || !IsClientError(err401) || IsBackendFailure(err401) {
		t.Fatalf("401 misclassified: kind=%s err=%v", ClassifyError(err401), err401)
	}
	_, err500 := p.StreamChatWithOptions(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{Model: "bad-500"}, nil)
	if ClassifyError(err500) != ErrKindServer || !IsBackendFailure(err500) || IsClientError(err500) {
		t.Fatalf("500 misclassified: kind=%s err=%v", ClassifyError(err500), err500)
	}

	// 4. MaxStreamResponseBytes cap must stop looping responses cleanly.
	resHuge, err := p.StreamChatWithOptions(context.Background(), "", []ChatMessage{{Role: "user", Content: "loop"}}, ChatOptions{Model: "loop-huge"}, nil)
	if err != nil {
		t.Fatalf("expected clean truncation at 2 MiB cap, got err=%v", err)
	}
	if !resHuge.Truncated || resHuge.FinishReason != "max_response_bytes" || len(resHuge.Content) > MaxStreamResponseBytes {
		t.Fatalf("expected truncated <=2 MiB response, got truncated=%v reason=%q len=%d", resHuge.Truncated, resHuge.FinishReason, len(resHuge.Content))
	}

	// 5. URL userinfo must be stripped from unreachable error messages.
	credProv := NewLocalProvider("http://secretuser:supersecretpass@127.0.0.1:1/v1", "", "m")
	_, uerr := credProv.StreamChat(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, nil)
	if uerr == nil || strings.Contains(uerr.Error(), "supersecretpass") || strings.Contains(uerr.Error(), "secretuser") {
		t.Fatalf("URL userinfo leaked in provider error: %v", uerr)
	}
}

func TestCLIProviderIdleTimeoutKillsHungProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub test runs on unix")
	}
	t.Setenv("IONMUX_CLI_IDLE_TIMEOUT_SEC", "1")
	tmpDir := t.TempDir()
	stub := filepath.Join(tmpDir, "agy")
	script := "#!/bin/sh\ncat >/dev/null\nsleep 30\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmpDir+":"+os.Getenv("PATH"))

	start := time.Now()
	_, err := NewCLIProvider("cli-agy", "").StreamChat(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, nil)
	if err == nil || ClassifyError(err) != ErrKindTimeout {
		t.Fatalf("expected ErrKindTimeout for hung CLI, got kind=%s err=%v", ClassifyError(err), err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("CLI idle timeout took too long: %s", time.Since(start))
	}
}
