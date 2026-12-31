//go:build !darwin && !windows && !linux

package config

func newOSKeystore() secretStore {
	return unavailableKeystore{label: "env-only (no OS keyring)"}
}
