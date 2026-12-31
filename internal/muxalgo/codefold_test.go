package muxalgo

import (
	"fmt"
	"strings"
	"testing"
)

func buildLargeGoFile() string {
	var b strings.Builder
	b.WriteString("package payments\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"fmt\"\n)\n\n")
	b.WriteString("type LedgerEntry struct {\n\tID string\n\tAmountCents int64\n}\n\n")
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&b, "func RoutineHandler%02d(ctx context.Context, id string) (int, error) {\n", i)
		for line := 0; line < 14; line++ {
			fmt.Fprintf(&b, "\tv%d := len(id) + %d\n\t_ = v%d\n", line, line+i, line)
		}
		b.WriteString("\treturn 0, nil\n}\n\n")
	}
	// Target function + 1-hop callee helper buried deep in the file.
	b.WriteString("func ValidateLedgerSignature(entry LedgerEntry, secret string) error {\n")
	for line := 0; line < 8; line++ {
		fmt.Fprintf(&b, "\tcheck%d := len(secret) + %d\n\t_ = check%d\n", line, line, line)
	}
	b.WriteString("\tif entry.AmountCents < 0 {\n\t\treturn errors.New(\"negative ledger amount\")\n\t}\n\treturn nil\n}\n\n")

	b.WriteString("func ReconcileCheckoutBatch(ctx context.Context, entries []LedgerEntry, secret string) error {\n")
	b.WriteString("\tvar total int64\n")
	for line := 0; line < 8; line++ {
		fmt.Fprintf(&b, "\tstep%d := %d\n\t_ = step%d\n", line, line, line)
	}
	b.WriteString("\tfor _, e := range entries {\n")
	b.WriteString("\t\tif err := ValidateLedgerSignature(e, secret); err != nil {\n")
	b.WriteString("\t\t\treturn fmt.Errorf(\"signature failure: %w\", err)\n")
	b.WriteString("\t\t}\n")
	b.WriteString("\t\ttotal += e.AmountCents\n")
	b.WriteString("\t}\n\t_ = total\n\treturn nil\n}\n")
	return b.String()
}

func TestFoldCodeTwoZonePrefixStabilityAndSubmodularExpansion(t *testing.T) {
	src := buildLargeGoFile()
	if len(src) < 15000 {
		t.Fatalf("expected large test Go file, got %d bytes", len(src))
	}

	// Two DIFFERENT queries on the exact same huge file MUST produce byte-identical
	// Zone 1 PrefixSkeleton (preserving MLX/vLLM/SGLang prefix KV caches!),
	// while expanding different relevant functions in Zone 2!
	r1 := FoldCodeTwoZone("payments.go", src, "Audit ReconcileCheckoutBatch for negative amount handling", 7000)
	r2 := FoldCodeTwoZone("payments.go", src, "Check RoutineHandler17 return value", 7000)

	if !r1.UsedFolding || !r2.UsedFolding {
		t.Fatalf("expected folding enabled: r1=%+v r2=%+v", r1, r2)
	}
	if r1.PrefixSkeleton != r2.PrefixSkeleton {
		t.Fatalf("KV-cache violation: Zone 1 PrefixSkeleton differed between queries!")
	}
	if r1.OutputBytes > 7000 || r2.OutputBytes > 7000 {
		t.Fatalf("budget exceeded: r1=%d r2=%d > 7000", r1.OutputBytes, r2.OutputBytes)
	}
	// Zone 1 keeps struct definition + folded stubs.
	if !strings.Contains(r1.PrefixSkeleton, "type LedgerEntry struct") || !strings.Contains(r1.PrefixSkeleton, "lines folded") {
		t.Fatalf("Zone 1 skeleton missing struct or folded markers:\n%s", r1.PrefixSkeleton[:min(len(r1.PrefixSkeleton), 600)])
	}
	// Zone 2 for query 1 must expand BOTH ReconcileCheckoutBatch AND its 1-hop callee ValidateLedgerSignature!
	if !strings.Contains(r1.FocusedBlocks, "func ReconcileCheckoutBatch") {
		t.Fatalf("Zone 2 missing primary matched function ReconcileCheckoutBatch:\n%s", r1.FocusedBlocks)
	}
	if !strings.Contains(r1.FocusedBlocks, "func ValidateLedgerSignature") {
		t.Fatalf("Zone 2 missing 1-hop callee ValidateLedgerSignature:\n%s", r1.FocusedBlocks)
	}
	// Zone 2 for query 2 must expand RoutineHandler17.
	if !strings.Contains(r2.FocusedBlocks, "func RoutineHandler17") {
		t.Fatalf("Zone 2 missing RoutineHandler17:\n%s", r2.FocusedBlocks)
	}
}

func TestFoldCodeTwoZonePythonAndTypeScriptClassMethods(t *testing.T) {
	// TypeScript class: container stays open, individual methods fold cleanly.
	var ts strings.Builder
	ts.WriteString("export class BillingService {\n")
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&ts, "  async method%02d(id: string): Promise<number> {\n", i)
		for l := 0; l < 10; l++ {
			fmt.Fprintf(&ts, "    const x%d = id.length + %d;\n", l, l)
		}
		ts.WriteString("    return x0;\n  }\n")
	}
	ts.WriteString("  async refundInvoice(invoiceId: string): Promise<boolean> {\n")
	for l := 0; l < 8; l++ {
		fmt.Fprintf(&ts, "    const r%d = invoiceId.length + %d;\n", l, l)
	}
	ts.WriteString("    return r0 > 0;\n  }\n}\n")

	tsRes := FoldCodeTwoZone("billing.ts", ts.String(), "Inspect refundInvoice logic", 3500)
	if !tsRes.UsedFolding || !strings.Contains(tsRes.PrefixSkeleton, "export class BillingService") {
		t.Fatalf("TS class folding failed: %+v", tsRes)
	}
	if !strings.Contains(tsRes.FocusedBlocks, "refundInvoice") {
		t.Fatalf("TS Zone 2 missing refundInvoice:\n%s", tsRes.FocusedBlocks)
	}

	// Python indent-based folding.
	var py strings.Builder
	py.WriteString("import os\n\nclass Pipeline:\n")
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&py, "    def stage_%02d(self, data):\n", i)
		for l := 0; l < 10; l++ {
			fmt.Fprintf(&py, "        v%d = len(data) + %d\n", l, l)
		}
		py.WriteString("        return v0\n\n")
	}
	py.WriteString("    def detect_drift(self, readings):\n")
	for l := 0; l < 8; l++ {
		fmt.Fprintf(&py, "        d%d = len(readings) + %d\n", l, l)
	}
	py.WriteString("        return d0 > 5\n")

	pyRes := FoldCodeTwoZone("pipeline.py", py.String(), "explain detect_drift threshold", 3000)
	if !pyRes.UsedFolding || !strings.Contains(pyRes.FocusedBlocks, "def detect_drift") {
		t.Fatalf("Python folding failed: used=%v focused=%s", pyRes.UsedFolding, pyRes.FocusedBlocks)
	}
}

func BenchmarkFoldCodeTwoZone(b *testing.B) {
	src := buildLargeGoFile()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = FoldCodeTwoZone("payments.go", src, "Audit ReconcileCheckoutBatch negative amount", 7000)
	}
}
