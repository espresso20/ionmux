//go:build !windows

package browser

import (
	"os/exec"
	"runtime"
)

// Open launches rawURL in the default browser and reaps the child process asynchronously.
func Open(rawURL string) error {
	clean, err := ValidateOpenURL(rawURL)
	if err != nil {
		return err
	}
	bin := "xdg-open"
	if runtime.GOOS == "darwin" {
		bin = "open"
	}
	cmd := exec.Command(bin, clean)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
