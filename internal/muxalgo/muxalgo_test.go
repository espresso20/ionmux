package muxalgo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdaptiveRouterConvergesAndCapsErrors(t *testing.T) {
	r := NewAdaptiveRouter()

	for i := 0; i < 6; i++ {
		doneA := r.Begin("worker-a")
		doneA(900, 3900, 240, false)
		doneA(900, 3900, 240, false) // idempotent double-call must not corrupt state
		doneB := r.Begin("worker-b")
		doneB(120, 670, 240, false)
	}

	if best := r.PickBest([]string{"worker-a", "worker-b"}, 128); best != "worker-b" {
		t.Fatalf("expected worker-b, got %s", best)
	}

	// 25 transient errors must NOT explode EWMATTFTMs past cap.
	for i := 0; i < 25; i++ {
		done := r.Begin("worker-c")
		done(0, 0, 0, true)
	}
	for _, s := range r.Snapshot() {
		if s.ID == "worker-c" && s.EWMATTFTMs > maxEWMATTFTMs {
			t.Fatalf("expected capped EWMATTFTMs <= %.0f, got %.1f", maxEWMATTFTMs, s.EWMATTFTMs)
		}
	}
}

func TestPruneByInformationDensityStrictCapAndMinifiedSingleLine(t *testing.T) {
	var b strings.Builder
	b.WriteString("package sensor\n")
	b.WriteString("func ReadBME280(addr uint8) (float64, error) {\n")
	for i := 0; i < 80; i++ {
		b.WriteString("    // repetitive low-entropy log line heartbeat ok ok ok\n")
	}
	b.WriteString("    return 0, errors.New(\"FATAL: I2C NACK at 0x76\")\n")
	b.WriteString("}\n")

	pruned, stats := PruneByInformationDensity(b.String(), 600)
	if len(pruned) > 600 || stats.PrunedBytes > 600 || stats.LinesDropped == 0 {
		t.Fatalf("strict maxBytes=600 violated: len=%d stats=%+v", len(pruned), stats)
	}
	if !strings.Contains(pruned, "func ReadBME280") || !strings.Contains(pruned, "0x76") {
		t.Fatalf("pruner dropped critical signature or error line:\n%s", pruned)
	}

	// Single-line minified JSON must NOT return 0 bytes of content.
	minified := `{"start":"ok",` + strings.Repeat(`"k":"v",`, 500) + `"end":"done"}`
	minPruned, _ := PruneByInformationDensity(minified, 200)
	if len(minPruned) > 200 || !strings.Contains(minPruned, `"start":"ok"`) || !strings.Contains(minPruned, `"end":"done"`) {
		t.Fatalf("minified single-line fallback failed (len=%d): %q", len(minPruned), minPruned)
	}
}

func TestPruneByInformationDensityCollapsesRepetitiveLogSpam(t *testing.T) {
	var b strings.Builder
	b.WriteString("2026-12-30T10:00:01Z ERROR db_pool_exhausted addr=0x7f1a0010\n")
	for i := 0; i < 600; i++ {
		b.WriteString("2026-12-30T10:00:00Z INFO healthcheck ok status=200 latency=1ms\n")
	}
	b.WriteString("2026-12-30T10:02:14Z FATAL panic: nil pointer dereference in HandleCheckout\n")
	for i := 0; i < 600; i++ {
		b.WriteString("2026-12-30T10:00:00Z INFO healthcheck ok status=200 latency=1ms\n")
	}
	b.WriteString("2026-12-30T10:05:00Z ERROR redis_timeout host=10.0.4.12:6379\n")

	pruned, stats := PruneByInformationDensity(b.String(), 32*1024)
	if len(pruned) > 2048 {
		t.Fatalf("expected repetitive 78 KiB log to collapse well below 2 KiB, got %d bytes (stats=%+v)", len(pruned), stats)
	}
	for _, needle := range []string{"db_pool_exhausted", "HandleCheckout", "redis_timeout", "repeated"} {
		if !strings.Contains(pruned, needle) {
			t.Fatalf("collapsed log missing %q:\n%s", needle, pruned)
		}
	}
}

func TestMicroCacheKeySensitivityAndNoOverwriteEviction(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "sample.go")
	_ = os.WriteFile(tmp, []byte("v1"), 0o644)

	mc := NewMicroCache(2, time.Minute)
	k1 := BuildKey("qwen-7b", "code", "summarize", 200, 0.1, []string{tmp})
	kDiffMax := BuildKey("qwen-7b", "code", "summarize", 500, 0.1, []string{tmp})
	kDiffRedacted := BuildKeyForPool("qwen-7b", "code", "summarize", 200, 0.1, FingerprintFiles([]string{tmp}), true)
	if k1 == kDiffMax || k1 == kDiffRedacted {
		t.Fatalf("expected MaxTokens and egress redaction flag to differentiate cache keys")
	}

	mc.Put(k1, CacheEntry{Content: "v1"})
	mc.Put("other", CacheEntry{Content: "other"})
	// Overwriting k1 at capacity must NOT evict "other".
	mc.Put(k1, CacheEntry{Content: "v1-updated"})
	if _, ok := mc.Get("other"); !ok {
		t.Fatalf("overwriting existing key evicted unrelated entry")
	}

	time.Sleep(2 * time.Millisecond)
	_ = os.WriteFile(tmp, []byte("v2-longer"), 0o644)
	k2 := BuildKey("qwen-7b", "code", "summarize", 200, 0.1, []string{tmp})
	if k1 == k2 {
		t.Fatalf("expected cache key to invalidate when file changed on disk")
	}
}

func BenchmarkPruneByInformationDensity(b *testing.B) {
	payload := strings.Repeat("INFO 2026-12-29 heartbeat ok\n", 400) +
		"func CriticalHandler(ctx context.Context) error { return ErrTimeout }\n" +
		strings.Repeat("DEBUG polling loop idle\n", 400)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = PruneByInformationDensity(payload, 2048)
	}
}
