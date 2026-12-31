package mcpwire

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWireAndUnwirePreservesOtherServers(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp_config.json")
	initial := `{
  "theme": "dark",
  "mcpServers": {
    "other-tool": {
      "command": "/usr/local/bin/other",
      "args": ["serve"]
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
		t.Fatalf("write initial: %v", err)
	}

	if err := wireFile(cfgPath, "/opt/homebrew/bin/ionmux", "/tmp/ionmux.db"); err != nil {
		t.Fatalf("wireFile: %v", err)
	}
	if !isWired(cfgPath) {
		t.Fatalf("expected isWired == true after wireFile")
	}

	raw, _ := os.ReadFile(cfgPath)
	var root map[string]any
	_ = json.Unmarshal(raw, &root)
	if root["theme"] != "dark" {
		t.Fatalf("unrelated top-level key lost: %+v", root)
	}
	servers := root["mcpServers"].(map[string]any)
	if _, ok := servers["other-tool"]; !ok {
		t.Fatalf("existing MCP server 'other-tool' was clobbered")
	}
	if _, ok := servers["ionmux"]; !ok {
		t.Fatalf("ionmux entry missing")
	}

	if err := unwireFile(cfgPath); err != nil {
		t.Fatalf("unwireFile: %v", err)
	}
	if isWired(cfgPath) {
		t.Fatalf("expected isWired == false after unwireFile")
	}
	raw2, _ := os.ReadFile(cfgPath)
	var root2 map[string]any
	_ = json.Unmarshal(raw2, &root2)
	if _, ok := root2["mcpServers"].(map[string]any)["other-tool"]; !ok {
		t.Fatalf("existing MCP server 'other-tool' lost after unwire")
	}
}
