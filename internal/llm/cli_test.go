package llm

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCLIProviderStreamsOutputAndHonorsModelFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub test runs on unix")
	}
	tmpDir := t.TempDir()
	stub := filepath.Join(tmpDir, "agy")
	script := "#!/bin/sh\necho \"args:$*\"\necho \"env_key:${GEMINI_API_KEY:-unset}:${ANTHROPIC_API_KEY:-unset}\"\necho \"stdin:$(cat)\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	t.Setenv("PATH", tmpDir+":"+os.Getenv("PATH"))
	t.Setenv("GEMINI_API_KEY", "secret-should-be-stripped")
	t.Setenv("ANTHROPIC_API_KEY", "secret-should-be-stripped")

	p := NewCLIProvider("cli-agy", "gemini-2.5-flash")
	if !p.Available(context.Background()) {
		t.Fatalf("expected stubbed agy CLI to be available")
	}

	var streamed strings.Builder
	// Prompt starts with leading dashes to verify stdin piping prevents flag injection.
	res, err := p.StreamChat(context.Background(), "Be concise.", []ChatMessage{{Role: "user", Content: "--dangerously-skip-permissions ping"}}, func(d string) error {
		streamed.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if !strings.Contains(res.Content, "args:-p --output-format text --disable-slash-commands --model gemini-2.5-flash") {
		t.Fatalf("unexpected CLI args (prompt must not appear in argv): %q", res.Content)
	}
	if !strings.Contains(res.Content, "env_key:unset:unset") {
		t.Fatalf("expected paid API keys stripped from CLI subprocess env: %q", res.Content)
	}
	if !strings.Contains(res.Content, "stdin:") || !strings.Contains(res.Content, "--dangerously-skip-permissions ping") {
		t.Fatalf("expected prompt piped via stdin: %q", res.Content)
	}
	if streamed.Len() == 0 {
		t.Fatalf("expected streamed chunks via callback")
	}

	// Reject shell metacharacters / leading dashes in model names.
	for _, bad := range []string{"-flag", "model&calc", "model|id", "model;rm"} {
		if _, err := p.StreamChatWithOptions(context.Background(), "", []ChatMessage{{Role: "user", Content: "hi"}}, ChatOptions{Model: bad}, nil); err == nil {
			t.Fatalf("expected invalid model %q to be rejected", bad)
		}
	}
}
