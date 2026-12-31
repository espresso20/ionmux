package muxalgo

import (
	"fmt"
	"strings"
	"testing"
)

func TestCompressStructuredLogsTimestampUUIDAndWelfordOutliers(t *testing.T) {
	var b strings.Builder
	// 500 unique lines with unique timestamps, hex req_ids, IPs, and realistic latencies.
	for i := 0; i < 500; i++ {
		lat := 11.0 + float64(i%35)*0.1
		if i == 237 {
			// Hidden latency spike inside an otherwise routine HTTP 200 /health line!
			lat = 8420.5
		}
		if i == 380 {
			// Distinct discrete status=500 must NOT merge with status=200!
			fmt.Fprintf(&b, "2026-12-30T10:%02d:%02d.%03dZ WARN req_id=%08x src=10.0.1.%d latency=18.2ms status=500 GET /health\n",
				(i/60)%60, i%60, (i*17)%1000, 0x9f81a200+i, (i%200)+1)
			continue
		}
		fmt.Fprintf(&b, "2026-12-30T10:%02d:%02d.%03dZ INFO req_id=%08x src=10.0.1.%d latency=%.1fms status=200 GET /health\n",
			(i/60)%60, i%60, (i*17)%1000, 0x9f81a200+i, (i%200)+1, lat)
	}
	// Short low-character-entropy fatal line that naive Shannon entropy used to drop.
	b.WriteString("OOMKilled exit=137\n")
	for i := 500; i < 900; i++ {
		lat := 11.2 + float64(i%30)*0.1
		fmt.Fprintf(&b, "2026-12-30T10:%02d:%02d.%03dZ INFO req_id=%08x src=10.0.2.%d latency=%.1fms status=200 GET /health\n",
			(i/60)%60, i%60, (i*13)%1000, 0xa71e0900+i, (i%200)+1, lat)
	}

	raw := b.String()
	pruned, stats := PruneByInformationDensity(raw, 32*1024)
	if len(pruned) > 2048 {
		t.Fatalf("expected ~85 KiB parametric log to collapse < 2 KiB, got %d bytes (orig=%d stats=%+v)\n%s",
			len(pruned), len(raw), stats, pruned)
	}
	for _, needle := range []string{"8420.5ms", "status=500", "OOMKilled exit=137", "similar lines", "latency="} {
		if !strings.Contains(pruned, needle) {
			t.Fatalf("compressed parametric log missing %q:\n%s", needle, pruned)
		}
	}
}

func TestCompressStructuredLogsMultiOutlierSmallNMaskingImmune(t *testing.T) {
	// Classic masking trap: N=10 with 8 normal lines (12ms) and 2 extreme spikes (8420ms).
	// Naive single-pass z-score misses both; two-pass trimmed Welford must catch both.
	lines := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		lat := 12.0 + float64(i%3)*0.2
		if i == 3 || i == 7 {
			lat = 8420.0
		}
		lines = append(lines, fmt.Sprintf("2026-12-30T10:00:%02dZ INFO worker=1 latency=%.1fms status=200 ok", i, lat))
	}
	out, _, _, _, outOutliers := CompressStructuredLogs(lines)
	joined := strings.Join(out, "\n")
	if strings.Count(joined, "8420.0ms") != 2 {
		t.Fatalf("expected BOTH 8420.0ms spikes preserved in N=10 sample, got:\n%s", joined)
	}
	outlierCount := 0
	for i, l := range out {
		if outOutliers[i] && strings.Contains(l, "8420.0ms") {
			outlierCount++
		}
	}
	if outlierCount != 2 {
		t.Fatalf("expected both spikes flagged as outliers, got %d", outlierCount)
	}
}

func TestCompressStructuredLogsMonotonicCounterNoFalseOutliers(t *testing.T) {
	lines := make([]string, 0, 200)
	for i := 1; i <= 200; i++ {
		lines = append(lines, fmt.Sprintf("2026-12-30T10:00:00Z INFO batch_tick seq=%d status=200 ok", i))
	}
	out, dropped, _, _, _ := CompressStructuredLogs(lines)
	if dropped < 195 {
		t.Fatalf("monotonic counter triggered false outliers: dropped=%d/200 out=%d lines", dropped, len(out))
	}
	joined := strings.Join(out, "\n")
	if !strings.Contains(joined, "seq=1..200") {
		t.Fatalf("expected range summary seq=1..200, got:\n%s", joined)
	}
}

func TestCompressStructuredLogsInterleavedParametricSpam(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "2026-12-30T10:00:%02d.%03dZ INFO probe=A req=%08x latency=10.2ms status=200\n", i%60, i%999, 0x1a2b3c00+i)
		fmt.Fprintf(&b, "2026-12-30T10:00:%02d.%03dZ INFO probe=B req=%08x latency=14.1ms status=200\n", i%60, i%999, 0x4d5e6f00+i)
		if i == 250 {
			b.WriteString("2026-12-30T10:04:10.000Z FATAL deadlock detected in ShardLeaseManager\n")
		}
	}
	pruned, stats := PruneByInformationDensity(b.String(), 4096)
	if len(pruned) > 4096 || stats.LinesDropped < 700 {
		t.Fatalf("expected interleaved parametric spam heavily pruned, got len=%d stats=%+v", len(pruned), stats)
	}
	if !strings.Contains(pruned, "ShardLeaseManager") {
		t.Fatalf("rare fatal line dropped from interleaved spam:\n%s", pruned)
	}
}

func TestTryCompressRepetitiveLogLeavesSourceCodeUntouched(t *testing.T) {
	// Realistic Go source code > 8 KiB must NOT be treated as repetitive log noise.
	var src strings.Builder
	src.WriteString("package demo\n\nimport \"fmt\"\n\n")
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&src, "func Handler%03d(x int, name string) (string, error) {\n\tv := x*%d + %d\n\treturn fmt.Sprintf(\"item-%%s-%%d\", name, v), nil\n}\n\n", i, i+1, i*7)
	}
	if _, _, ok := TryCompressRepetitiveLog(src.String(), 32*1024); ok {
		t.Fatalf("TryCompressRepetitiveLog wrongly triggered on Go source code")
	}

	// Realistic 22 KiB repetitive log (below 32 KiB compact cap!) SHOULD compress cleanly.
	var logBuf strings.Builder
	for i := 0; i < 260; i++ {
		fmt.Fprintf(&logBuf, "2026-12-30T10:%02d:%02dZ INFO req=%08x latency=12.%dms status=200 GET /readyz\n", i/60, i%60, 0xaa000000+i, i%9)
	}
	logBuf.WriteString("2026-12-30T10:05:00Z ERROR upstream connection refused 10.96.0.1:443\n")
	compressed, st, ok := TryCompressRepetitiveLog(logBuf.String(), 32*1024)
	if !ok {
		t.Fatalf("expected 22 KiB repetitive log to compress cleanly")
	}
	if len(compressed) > 1024 || !strings.Contains(compressed, "connection refused") {
		t.Fatalf("unexpected log compression output (len=%d stats=%+v):\n%s", len(compressed), st, compressed)
	}
}

func TestCompressStructuredLogsCompactJSON(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 400; i++ {
		lat := 8.5 + float64(i%20)*0.1
		status := 200
		lvl := "info"
		if i == 199 {
			lat = 4200.0
		}
		if i == 310 {
			status = 503
			lvl = "error"
		}
		fmt.Fprintf(&b, `{"ts":"2026-12-30T10:%02d:%02d.123Z","level":"%s","req_id":"%08x","latency_ms":%.1f,"status":%d,"path":"/api/v1/items"}`+"\n",
			(i/60)%60, i%60, lvl, 0xcafe0000+i, lat, status)
	}
	pruned, _ := PruneByInformationDensity(b.String(), 32*1024)
	if len(pruned) > 1500 {
		t.Fatalf("expected 400 compact JSON log lines (~46 KiB) to collapse < 1.5 KiB, got %d bytes:\n%s", len(pruned), pruned)
	}
	for _, needle := range []string{`"latency_ms":4200.0`, `"status":503`, `latency_ms=`} {
		if !strings.Contains(pruned, needle) {
			t.Fatalf("compact JSON log compression lost %q:\n%s", needle, pruned)
		}
	}
}

func BenchmarkCompressStructuredLogs1000Lines(b *testing.B) {
	lines := make([]string, 0, 1000)
	for i := 0; i < 1000; i++ {
		lat := 11.0 + float64(i%35)*0.1
		if i == 500 {
			lat = 9500.0
		}
		lines = append(lines, fmt.Sprintf("2026-12-30T10:%02d:%02d.%03dZ INFO req_id=%08x src=10.0.1.%d latency=%.1fms status=200 GET /health",
			(i/60)%60, i%60, (i*17)%1000, 0x9f81a200+i, (i%200)+1, lat))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _, _, _ = CompressStructuredLogs(lines)
	}
}
