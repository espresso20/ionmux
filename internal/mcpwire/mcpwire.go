package mcpwire

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/espresso20/ionmux/internal/config"
)

// Client describes an external orchestrator that supports stdio MCP servers.
type Client struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ConfigPath string `json:"config_path"`
	Detected   bool   `json:"detected"`
	Wired      bool   `json:"wired"`
}

// BinaryPath returns the best stable path to the ionmux binary.
// Prefers the currently executing binary (unless running under go test / go run)
// before falling back to PATH lookup.
func BinaryPath() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		base := strings.ToLower(filepath.Base(exe))
		if strings.HasPrefix(base, "ionmux") && !strings.Contains(exe, "go-build") {
			return exe
		}
	}
	if p, err := exec.LookPath("ionmux"); err == nil && p != "" {
		return p
	}
	return "ionmux"
}

// Clients returns all supported MCP orchestrators with live detection and wiring status
// across macOS, Linux, and Windows.
func Clients() []Client {
	home, _ := os.UserHomeDir()
	claudeDesktop := filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
	claudeAppDir := "/Applications/Claude.app"
	cursorAppDir := "/Applications/Cursor.app"
	switch runtime.GOOS {
	case "linux":
		claudeDesktop = filepath.Join(home, ".config", "Claude", "claude_desktop_config.json")
		claudeAppDir = ""
		cursorAppDir = filepath.Join(home, ".cursor")
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		claudeDesktop = filepath.Join(appData, "Claude", "claude_desktop_config.json")
		claudeAppDir = filepath.Join(appData, "Claude")
		cursorAppDir = filepath.Join(home, ".cursor")
	}

	defs := []struct {
		id, name, path, bin, appDir string
	}{
		{"antigravity", "Antigravity (Gemini)", filepath.Join(home, ".gemini", "config", "mcp_config.json"), "agy", filepath.Join(home, ".gemini", "antigravity")},
		{"gemini-cli", "Gemini CLI", filepath.Join(home, ".gemini", "settings.json"), "gemini", filepath.Join(home, ".gemini")},
		{"claude-code", "Claude Code CLI", filepath.Join(home, ".claude.json"), "claude", filepath.Join(home, ".claude")},
		{"claude-desktop", "Claude Desktop", claudeDesktop, "", claudeAppDir},
		{"cursor", "Cursor IDE", filepath.Join(home, ".cursor", "mcp.json"), "cursor", cursorAppDir},
	}

	out := make([]Client, 0, len(defs))
	for _, d := range defs {
		detected := pathExists(d.path) || (d.appDir != "" && pathExists(d.appDir))
		if !detected && d.bin != "" {
			if _, err := exec.LookPath(d.bin); err == nil {
				detected = true
			}
		}
		out = append(out, Client{
			ID:         d.id,
			Name:       d.name,
			ConfigPath: d.path,
			Detected:   detected,
			Wired:      isWired(d.path),
		})
	}
	return out
}

// Wire adds (or updates) the "ionmux" stdio MCP server entry in the target client's JSON config
// without disturbing any other keys or existing MCP servers.
func Wire(clientID, dbPath string) (Client, error) {
	c, ok := findClient(clientID)
	if !ok {
		return Client{}, fmt.Errorf("unknown MCP client: %s", clientID)
	}
	if err := wireFile(c.ConfigPath, BinaryPath(), dbPath); err != nil {
		return c, err
	}
	c.Wired = true
	c.Detected = true
	return c, nil
}

// Unwire removes only the "ionmux" entry from the target client's mcpServers map.
func Unwire(clientID string) (Client, error) {
	c, ok := findClient(clientID)
	if !ok {
		return Client{}, fmt.Errorf("unknown MCP client: %s", clientID)
	}
	if err := unwireFile(c.ConfigPath); err != nil {
		return c, err
	}
	c.Wired = false
	return c, nil
}

func findClient(id string) (Client, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, c := range Clients() {
		if c.ID == id {
			return c, true
		}
	}
	return Client{}, false
}

func pathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func isWired(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok {
		return false
	}
	_, exists := servers["ionmux"]
	return exists
}

func wireFile(path, binPath, dbPath string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("parse existing %s: %w", path, err)
		}
		if root == nil {
			root = map[string]any{}
		}
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = map[string]any{}
	}

	// Do not pin LOCAL_BASE_URL in MCP env so future TUI/Web config.json changes take effect live.
	entry := map[string]any{
		"command": binPath,
		"args":    []string{"mcp"},
	}
	if strings.TrimSpace(dbPath) != "" {
		entry["env"] = map[string]string{"IONMUX_DB_PATH": dbPath}
	}
	servers["ionmux"] = entry
	root["mcpServers"] = servers

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicPreserveMode(path, append(out, '\n'))
}

func unwireFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if root == nil {
		return nil
	}
	if servers, ok := root["mcpServers"].(map[string]any); ok {
		delete(servers, "ionmux")
		root["mcpServers"] = servers
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicPreserveMode(path, append(out, '\n'))
}

func writeFileAtomicPreserveMode(path string, data []byte) error {
	// Follow symlinks so dotfile managers keep their link target intact.
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		target = resolved
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return config.AtomicWriteFile(target, data, mode)
}
