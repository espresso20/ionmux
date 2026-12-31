package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type clipboardDoneMsg struct {
	chars int
	err   error
}

func copyToClipboardCmd(text string) tea.Cmd {
	return func() tea.Msg {
		err := copyToClipboard(text)
		return clipboardDoneMsg{chars: len(text), err: err}
	}
}

func copyToClipboard(text string) error {
	timeout := 2 * time.Second
	if runtime.GOOS == "windows" {
		timeout = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "pbcopy")
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
			"[Console]::InputEncoding = [System.Text.Encoding]::UTF8; Set-Clipboard -Value ([Console]::In.ReadToEnd())")
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			if _, err := exec.LookPath("wl-copy"); err == nil {
				cmd = exec.CommandContext(ctx, "wl-copy")
			}
		}
		if cmd == nil {
			if _, err := exec.LookPath("xclip"); err == nil {
				cmd = exec.CommandContext(ctx, "xclip", "-selection", "clipboard")
			} else if _, err := exec.LookPath("xsel"); err == nil {
				cmd = exec.CommandContext(ctx, "xsel", "--clipboard", "--input")
			} else {
				return fmt.Errorf("install wl-copy, xclip, or xsel for clipboard support")
			}
		}
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}
