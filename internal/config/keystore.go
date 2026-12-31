package config

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	keychainService     = "ionmux"
	legacyVaultAcct     = "api_keys"
	encodedSecretPrefix = "b64v1:"

	acctGeminiKey    = "gemini_api_key"
	acctAnthropicKey = "anthropic_api_key"
	acctOpenAIKey    = "openai_api_key"
	acctLocalKey     = "local_api_key"
)

// ErrKeyringUnavailable is returned when the caller tries to persist a new API
// key on a host without an active OS keyring (e.g. headless Linux SSH server).
var ErrKeyringUnavailable = errors.New("OS keyring unavailable on this host; set GEMINI_API_KEY, ANTHROPIC_API_KEY, or OPENAI_API_KEY as environment variables instead of storing plaintext keys on disk")

var validAccountRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// secretStore abstracts OS-native encrypted per-key credential storage
// (macOS Keychain, Windows Credential Manager, Linux Secret Service) with zero CGO.
type secretStore interface {
	Name() string
	Available() bool
	Get(account string) (string, error) // returns ("", nil) when entry does not exist
	Set(account, secret string) error
	Delete(account string) error
}

var (
	keystoreMu        sync.RWMutex
	activeKeystore    secretStore = newOSKeystore()
	keystoreSeq       atomic.Uint64
	availCacheMu      sync.Mutex
	availCachedSeq    uint64
	availCachedEnv    string
	availCachedAt     time.Time
	availCachedResult bool
)

func getKeystore() (secretStore, uint64) {
	if isKeystoreDisabledByEnv() {
		return unavailableKeystore{label: "env-only (IONMUX_KEYSTORE=off)"}, 0
	}
	keystoreMu.RLock()
	ks := activeKeystore
	seq := keystoreSeq.Load()
	keystoreMu.RUnlock()
	if ks == nil {
		return unavailableKeystore{label: "env-only (no OS keyring)"}, seq
	}
	return ks, seq
}

func isKeystoreDisabledByEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("IONMUX_KEYSTORE")))
	return v == "off" || v == "0" || v == "false" || v == "disabled" || v == "none"
}

func invalidateAvailCache() {
	keystoreSeq.Add(1)
	availCacheMu.Lock()
	availCachedAt = time.Time{}
	availCacheMu.Unlock()
}

// SecretStorageAvailable reports whether an OS-native encrypted keyring is usable
// right now, caching the OS probe for 30s so UI renders never fork subprocesses.
func SecretStorageAvailable() bool {
	if isKeystoreDisabledByEnv() {
		return false
	}
	ks, seq := getKeystore()
	envVal := strings.TrimSpace(os.Getenv("IONMUX_KEYSTORE"))

	availCacheMu.Lock()
	if availCachedSeq == seq && availCachedEnv == envVal && !availCachedAt.IsZero() && time.Since(availCachedAt) < 30*time.Second {
		ok := availCachedResult
		availCacheMu.Unlock()
		return ok
	}
	availCacheMu.Unlock()

	ok := ks.Available()

	availCacheMu.Lock()
	availCachedSeq = seq
	availCachedEnv = envVal
	availCachedResult = ok
	availCachedAt = time.Now()
	availCacheMu.Unlock()
	return ok
}

// SecretStorageName reports the active credential backend for UI/CLI display.
func SecretStorageName() string {
	if isKeystoreDisabledByEnv() {
		return "env-only (IONMUX_KEYSTORE=off)"
	}
	ks, _ := getKeystore()
	if SecretStorageAvailable() {
		return ks.Name()
	}
	return "env-only (no OS keyring)"
}

// workerSecretAccount binds a worker's OS keychain entry to both its ID and
// canonical base URL so deleting, renaming, or retargeting a worker to a new
// host can never silently reuse an old host's API key.
func workerSecretAccount(workerID, baseURL string) string {
	id := strings.TrimSpace(workerID)
	canonURL := strings.TrimRight(strings.ToLower(strings.TrimSpace(baseURL)), "/")
	sum := sha256.Sum256([]byte(id + "\x00" + canonURL))
	return "worker_" + hex.EncodeToString(sum[:8])
}

func legacyWorkerSecretAccount(workerID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(workerID)))
	return "worker_" + hex.EncodeToString(sum[:8])
}

func validateKeychainAccount(account string) error {
	if !validAccountRe.MatchString(account) {
		return fmt.Errorf("invalid keychain account name %q", account)
	}
	return nil
}

// encodeCLISecret encodes arbitrary UTF-8 secrets into a strict [A-Za-z0-9_:-]
// ASCII token so CLI keychain tools never see quotes, spaces, or newlines.
func encodeCLISecret(raw string) string {
	return encodedSecretPrefix + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCLISecret(stored string) (string, error) {
	s := strings.TrimSpace(stored)
	if strings.HasPrefix(s, encodedSecretPrefix) {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, encodedSecretPrefix))
		if err != nil {
			return "", fmt.Errorf("corrupt encoded keychain secret: %w", err)
		}
		return string(b), nil
	}
	return s, nil
}

// loadSecretsForConfig reads only the per-key OS keychain entries relevant to
// extraAccounts (plus the 4 primary keys and one-time migration from the legacy
// single-blob "api_keys" entry if present). Returns (secretsMap, keyringAvailable, firstError).
func loadSecretsForConfig(extraAccounts []string) (map[string]string, bool, error) {
	if !SecretStorageAvailable() {
		return nil, false, nil
	}
	ks, _ := getKeystore()

	// Transparently migrate any legacy single-blob "api_keys" entry to per-key entries,
	// without ever clobbering a newer per-key secret that already exists.
	if legacyRaw, err := ks.Get(legacyVaultAcct); err == nil && strings.TrimSpace(legacyRaw) != "" {
		var legacyMap map[string]string
		if json.Unmarshal([]byte(legacyRaw), &legacyMap) == nil && len(legacyMap) > 0 {
			migratedAll := true
			for k, v := range legacyMap {
				v = strings.TrimSpace(v)
				if v == "" {
					continue
				}
				acct := k
				if strings.HasPrefix(k, "worker:") {
					acct = legacyWorkerSecretAccount(strings.TrimPrefix(k, "worker:"))
				}
				if validateKeychainAccount(acct) != nil {
					continue
				}
				existing, gerr := ks.Get(acct)
				if gerr != nil {
					migratedAll = false
					continue
				}
				if strings.TrimSpace(existing) == "" {
					if serr := ks.Set(acct, v); serr != nil {
						migratedAll = false
					}
				}
			}
			if migratedAll {
				_ = ks.Delete(legacyVaultAcct)
			}
		}
	}

	seen := map[string]bool{}
	accounts := make([]string, 0, 4+len(extraAccounts))
	for _, acct := range []string{acctGeminiKey, acctAnthropicKey, acctOpenAIKey, acctLocalKey} {
		seen[acct] = true
		accounts = append(accounts, acct)
	}
	for _, acct := range extraAccounts {
		acct = strings.TrimSpace(acct)
		if acct != "" && !seen[acct] && validateKeychainAccount(acct) == nil {
			seen[acct] = true
			accounts = append(accounts, acct)
		}
	}

	out := make(map[string]string, len(accounts))
	for _, acct := range accounts {
		val, err := ks.Get(acct)
		if err != nil {
			return nil, true, err
		}
		if strings.TrimSpace(val) != "" {
			out[acct] = strings.TrimSpace(val)
		}
	}
	return out, true, nil
}

type unavailableKeystore struct {
	label string
}

func (u unavailableKeystore) Name() string {
	if u.label != "" {
		return u.label
	}
	return "env-only (no OS keyring)"
}
func (u unavailableKeystore) Available() bool            { return false }
func (u unavailableKeystore) Get(string) (string, error) { return "", nil }
func (u unavailableKeystore) Set(string, string) error   { return ErrKeyringUnavailable }
func (u unavailableKeystore) Delete(string) error        { return nil }
