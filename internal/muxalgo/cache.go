package muxalgo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CacheEntry holds a deterministic local inference result.
type CacheEntry struct {
	Model           string
	WorkerPool      string
	Content         string
	FinishReason    string
	Truncated       bool
	FilesLoaded     []string
	BytesLoaded     int
	RawBytesRead    int
	CompressionMode string
	RedactedSecrets int
	CreatedAt       time.Time
}

// MicroCache is a thread-safe, content-addressed TTL + bounded-size cache for
// deterministic (temperature <= 0.15) local subtasks. Keys include model, tier,
// maxTokens, temperature, prompt, and every attached file's size and mtime_ns
// so any edit on disk or parameter change invalidates immediately.
type MicroCache struct {
	mu      sync.RWMutex
	maxSize int
	ttl     time.Duration
	entries map[string]CacheEntry
	hits    atomic.Int64
	misses  atomic.Int64
}

func NewMicroCache(maxSize int, ttl time.Duration) *MicroCache {
	if maxSize <= 0 {
		maxSize = 128
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &MicroCache{
		maxSize: maxSize,
		ttl:     ttl,
		entries: make(map[string]CacheEntry, maxSize),
	}
}

// FingerprintFiles builds a canonical size+mtime fingerprint over filePaths
// (deduplicated and sorted via CanonicalFilePaths) so identical file sets with
// duplicate entries hit the same cache entry and callers can detect TOCTOU edits.
func FingerprintFiles(filePaths []string) string {
	canon := CanonicalFilePaths(filePaths)
	if len(canon) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range canon {
		if info, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "\x00%s:%d:%d", p, info.Size(), info.ModTime().UnixNano())
		} else {
			fmt.Fprintf(&b, "\x00%s:missing", p)
		}
	}
	return b.String()
}

// BuildKeyFromFingerprint hashes all inputs using a pre-captured file fingerprint
// (preventing post-read os.Stat TOCTOU cache poisoning).
func BuildKeyFromFingerprint(model, tier, prompt string, maxTokens int, temp float64, filesFingerprint string) string {
	return BuildKeyForPool(model, tier, prompt, maxTokens, temp, filesFingerprint, false)
}

// BuildKeyForPool hashes all inputs including whether egress secret redaction
// was applied for a non-loopback destination pool, ensuring redacted remote
// responses and unredacted loopback responses never collide in MicroCache.
func BuildKeyForPool(model, tier, prompt string, maxTokens int, temp float64, filesFingerprint string, redacted bool) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%.4f\x00%t\x00%s%s",
		strings.TrimSpace(model), strings.TrimSpace(tier), maxTokens, temp, redacted, strings.TrimSpace(prompt), filesFingerprint)
	return hex.EncodeToString(h.Sum(nil))
}

// BuildKey hashes all inputs that affect deterministic local output.
func BuildKey(model, tier, prompt string, maxTokens int, temp float64, filePaths []string) string {
	return BuildKeyFromFingerprint(model, tier, prompt, maxTokens, temp, FingerprintFiles(filePaths))
}

func (c *MicroCache) Get(key string) (CacheEntry, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		c.misses.Add(1)
		return CacheEntry{}, false
	}
	if time.Since(e.CreatedAt) > c.ttl {
		c.misses.Add(1)
		c.mu.Lock()
		// Re-check under write lock to prevent TOCTOU deletion of a freshly inserted entry.
		if cur, exists := c.entries[key]; exists && time.Since(cur.CreatedAt) > c.ttl {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		return CacheEntry{}, false
	}
	c.hits.Add(1)
	return e, true
}

func (c *MicroCache) Put(key string, e CacheEntry) {
	e.CreatedAt = time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxSize {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.CreatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.CreatedAt
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = e
}

func (c *MicroCache) Stats() (hits, misses int64, size int) {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return c.hits.Load(), c.misses.Load(), n
}
