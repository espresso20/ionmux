//go:build darwin

package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	macSecurityBin     = "/usr/bin/security"
	maxMacEncodedBytes = 3800 // stays safely below security -i's 4096-byte fgets line buffer
)

type darwinKeystore struct{}

func newOSKeystore() secretStore { return darwinKeystore{} }

func (darwinKeystore) Name() string { return "macOS Keychain" }

func (darwinKeystore) Available() bool {
	if _, err := os.Stat(macSecurityBin); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	return exec.CommandContext(ctx, macSecurityBin, "default-keychain").Run() == nil
}

func (darwinKeystore) Get(account string) (string, error) {
	if err := validateKeychainAccount(account); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, macSecurityBin, "find-generic-password", "-s", keychainService, "-a", account, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if isDarwinNotFound(err, stderr.String()) {
			return "", nil
		}
		return "", fmt.Errorf("macOS Keychain read failed (%s)", darwinErrSummary(ctx, err))
	}
	return decodeCLISecret(stdout.String())
}

func (darwinKeystore) Set(account, secret string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	encoded := encodeCLISecret(secret)
	if len(encoded) > maxMacEncodedBytes {
		return fmt.Errorf("API key exceeds macOS Keychain single-item limit (%d bytes)", maxMacEncodedBytes)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Pipe the base64url-encoded payload over stdin via `security -i` so the
	// secret never appears in argv / `ps` output. Never echo raw stderr back to
	// callers in case security reports command syntax details.
	cmd := exec.CommandContext(ctx, macSecurityBin, "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", keychainService, account, encoded))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS Keychain write failed (%s)", darwinErrSummary(ctx, err))
	}
	return nil
}

func (darwinKeystore) Delete(account string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, macSecurityBin, "delete-generic-password", "-s", keychainService, "-a", account)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if isDarwinNotFound(err, stderr.String()) {
			return nil
		}
		return fmt.Errorf("macOS Keychain delete failed (%s)", darwinErrSummary(ctx, err))
	}
	return nil
}

func darwinErrSummary(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "timed out waiting for Keychain unlock"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		switch exitErr.ExitCode() {
		case 36:
			return "keychain locked or user canceled"
		case 51:
			return "access denied by Keychain"
		default:
			return fmt.Sprintf("exit code %d", exitErr.ExitCode())
		}
	}
	return err.Error()
}

func isDarwinNotFound(err error, stderr string) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
		return true
	}
	low := strings.ToLower(stderr)
	return strings.Contains(low, "could not be found") || strings.Contains(low, "-25300")
}
