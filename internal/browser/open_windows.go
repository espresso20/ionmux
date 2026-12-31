//go:build windows

package browser

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Open launches rawURL in the default browser via rundll32 url.dll,FileProtocolHandler
// (bypassing cmd.exe completely so &, |, ^, and % metacharacters can never execute).
func Open(rawURL string) error {
	clean, err := ValidateOpenURL(rawURL)
	if err != nil {
		return err
	}
	rundll := "rundll32.exe"
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		rundll = filepath.Join(sysRoot, "System32", "rundll32.exe")
	}
	cmd := exec.Command(rundll, "url.dll,FileProtocolHandler", clean)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
