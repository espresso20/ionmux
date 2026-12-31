package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/espresso20/ionmux/internal/config"
)

func TestResolveEditorCommandPathWithSpaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Editor With Spaces")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "my-editor")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := resolveEditorCommand(bin, "/tmp/AGENT.md")
	if cmd.Path != bin {
		t.Fatalf("Path = %q, want %q", cmd.Path, bin)
	}
	if len(cmd.Args) != 2 || cmd.Args[1] != "/tmp/AGENT.md" {
		t.Fatalf("Args = %#v, want [bin, /tmp/AGENT.md]", cmd.Args)
	}

	// Quoted path with spaces
	cmdQ := resolveEditorCommand(`"`+bin+`"`, "/tmp/AGENT.md")
	if cmdQ.Path != bin {
		t.Fatalf("quoted Path = %q, want %q", cmdQ.Path, bin)
	}

	// Command with flags
	cmdFlags := resolveEditorCommand("code --wait", "/tmp/AGENT.md")
	if len(cmdFlags.Args) != 3 || cmdFlags.Args[0] != "code" || cmdFlags.Args[1] != "--wait" || cmdFlags.Args[2] != "/tmp/AGENT.md" {
		t.Fatalf("flagged Args = %#v", cmdFlags.Args)
	}

	// Quoted whitespace must fall back cleanly to default editor without panicking.
	cmdBlank := resolveEditorCommand(`"   "`, "/tmp/AGENT.md")
	if len(cmdBlank.Args) != 2 || (cmdBlank.Args[0] != "vi" && cmdBlank.Args[0] != "notepad") {
		t.Fatalf("quoted whitespace fallback Args = %#v", cmdBlank.Args)
	}
}

func TestBenchHelpers(t *testing.T) {
	if got := meanNonZeroInt64(0, 100, 200, 0); got != 150 {
		t.Fatalf("meanNonZeroInt64 = %d, want 150", got)
	}
	if got := meanNonZeroInt64(0, 0); got != 0 {
		t.Fatalf("meanNonZeroInt64 zeros = %d, want 0", got)
	}
	code := benchSyntheticGoFile("", 2)
	if !strings.Contains(code, "package bench") || !strings.Contains(code, "BenchEngine") {
		t.Fatalf("unexpected synthetic file for empty pkg:\n%s", code)
	}
}

func TestBenchPreStoreFlagsAndOfflineAblation(t *testing.T) {
	for _, args := range [][]string{
		{"--ablation"},
		{"-ablation"},
		{"--ablation=true"},
		{"--ablation=1", "--json"},
		{"--help"},
		{"-h"},
	} {
		if !benchArgsNeedNoStore(args) {
			t.Fatalf("expected benchArgsNeedNoStore(%v) == true", args)
		}
	}
	for _, args := range [][]string{
		nil,
		{"--swarm", "4"},
		{"--ablation=false"},
		{"--", "--ablation"},
	} {
		if benchArgsNeedNoStore(args) {
			t.Fatalf("expected benchArgsNeedNoStore(%v) == false", args)
		}
	}

	// Offline ablation and --help must both succeed with nil store/orchestrator and zero disk DB.
	if err := runBenchErr(nil, nil, config.Config{}, []string{"--ablation", "--json"}); err != nil {
		t.Fatalf("runBenchErr(--ablation --json): %v", err)
	}
	if err := runBenchErr(nil, nil, config.Config{}, []string{"--help"}); err != nil {
		t.Fatalf("runBenchErr(--help) should exit cleanly with nil error, got: %v", err)
	}
}

func TestServeHTTPRejectsNonLoopbackAddr(t *testing.T) {
	if err := serveHTTP("192.168.1.50:7777", nil, "", nil); err == nil {
		t.Fatalf("expected serveHTTP to reject non-loopback LAN bind address")
	}
}
