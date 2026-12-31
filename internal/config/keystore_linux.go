//go:build linux

package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type linuxKeystore struct{}

func newOSKeystore() secretStore { return linuxKeystore{} }

func (linuxKeystore) Name() string { return "Linux Secret Service" }

func (linuxKeystore) Available() bool {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return false
	}
	// Probe the D-Bus Secret Service daemon directly: headless systemd SSH
	// sessions often set DBUS_SESSION_BUS_ADDRESS without a keyring daemon.
	// secret-tool lookup returns exit 0 (found) or exit 1 with empty stderr
	// (not found) when the daemon is reachable, and non-empty stderr on D-Bus failure.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", "lookup", "service", keychainService, "account", "__probe__")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == ""
}

func (linuxKeystore) Get(account string) (string, error) {
	if err := validateKeychainAccount(account); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", "lookup", "service", keychainService, "account", account)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return "", nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("Linux Secret Service read failed: %s", msg)
	}
	return decodeCLISecret(stdout.String())
}

func (linuxKeystore) Set(account, secret string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// secret-tool reads the secret directly from stdin (never argv).
	cmd := exec.CommandContext(ctx, "secret-tool", "store", "--label=ionmux", "service", keychainService, "account", account)
	cmd.Stdin = strings.NewReader(encodeCLISecret(secret))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("Linux Secret Service write failed: %s", msg)
	}
	return nil
}

func (linuxKeystore) Delete(account string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", "clear", "service", keychainService, "account", account)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("Linux Secret Service delete failed: %s", msg)
	}
	return nil
}
