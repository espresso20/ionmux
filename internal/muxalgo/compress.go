package muxalgo

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// PruneStats reports how much low-entropy filler was removed before local prefill.
type PruneStats struct {
	OriginalBytes int
	PrunedBytes   int
	LinesKept     int
	LinesDropped  int
}

// PruneByInformationDensity trims a large file or log strictly within maxBytes by
// collapsing repetitive log templates (with two-pass trimmed Welford outlier
// retention), scoring remaining lines with template surprisal + deterministic
// Shannon entropy + structural code/error signal, and preserving original order.
func PruneByInformationDensity(text string, maxBytes int) (string, PruneStats) {
	orig := len(text)
	if maxBytes <= 0 || orig <= maxBytes {
		lines := strings.Split(text, "\n")
		return text, PruneStats{OriginalBytes: orig, PrunedBytes: orig, LinesKept: len(lines)}
	}

	rawLines := strings.Split(text, "\n")
	origLineCount := len(rawLines)

	maxLineLen := 0
	for _, l := range rawLines {
		if len(l) > maxLineLen {
			maxLineLen = len(l)
		}
	}
	// Single-line or minified bundle (including bundles with a short license/shebang header).
	if origLineCount == 1 || (origLineCount <= 4 && maxLineLen > maxBytes) {
		out := headTailUTF8(text, maxBytes)
		return out, PruneStats{OriginalBytes: orig, PrunedBytes: len(out), LinesKept: 1, LinesDropped: origLineCount - 1}
	}

	collapsed, collapsedDropped, tmplFreq, lineTemplates, lineOutliers := CompressStructuredLogs(rawLines)
	if collapsedDropped > 0 {
		joined := strings.Join(collapsed, "\n")
		if len(joined) <= maxBytes {
			return joined, PruneStats{
				OriginalBytes: orig,
				PrunedBytes:   len(joined),
				LinesKept:     len(collapsed),
				LinesDropped:  collapsedDropped,
			}
		}
	}
	return pruneCollapsedLines(text, orig, origLineCount, collapsed, collapsedDropped, tmplFreq, lineTemplates, lineOutliers, maxBytes)
}

func pruneCollapsedLines(
	origText string,
	origBytes int,
	origLineCount int,
	rawLines []string,
	collapsedDropped int,
	tmplFreq map[string]int,
	lineTemplates []string,
	lineOutliers []bool,
	maxBytes int,
) (string, PruneStats) {
	n := len(rawLines)
	totalOrigLines := float64(max(1, origLineCount))

	type scoredLine struct {
		idx       int
		score     float64
		bytes     int
		tmpl      string
		isOutlier bool
	}

	scored := make([]scoredLine, n)
	maxLineLen := 0
	for i, l := range rawLines {
		if len(l) > maxLineLen {
			maxLineLen = len(l)
		}
		tmpl := strings.TrimSpace(l)
		isOut := false
		if i < len(lineTemplates) {
			tmpl = lineTemplates[i]
		}
		if i < len(lineOutliers) {
			isOut = lineOutliers[i]
		}
		tCount := tmplFreq[tmpl]
		if tCount < 1 {
			tCount = 1
		}
		base := scoreLine(l, i, n, tCount)
		if tmpl != "" && tmpl != "__marker__" {
			pT := float64(tCount) / totalOrigLines
			if pT > 0 && pT < 1 {
				base += -math.Log2(pT) * 0.75
			}
		}
		if isOut {
			base += 8.0
		}
		scored[i] = scoredLine{
			idx:       i,
			score:     base,
			bytes:     len(l) + 1,
			tmpl:      tmpl,
			isOutlier: isOut,
		}
	}

	byScore := make([]scoredLine, n)
	copy(byScore, scored)
	sort.SliceStable(byScore, func(i, j int) bool {
		return byScore[i].score > byScore[j].score
	})

	keep := make([]bool, n)
	keptTmpl := make(map[string]int, 32)
	used := 0
	keptCount := 0
	budget := maxBytes - 160
	if budget < maxBytes/2 {
		budget = maxBytes / 2
	}
	for _, sl := range byScore {
		if !sl.isOutlier && len(sl.tmpl) > 16 && tmplFreq[sl.tmpl] >= 5 {
			if keptTmpl[sl.tmpl] >= 2 {
				continue
			}
		}
		if used+sl.bytes > budget {
			continue
		}
		keep[sl.idx] = true
		if !sl.isOutlier && len(sl.tmpl) > 16 && tmplFreq[sl.tmpl] >= 5 {
			keptTmpl[sl.tmpl]++
		}
		used += sl.bytes
		keptCount++
	}

	// If oversized minified lines prevented meaningful selection, fall back to UTF-8 head+tail.
	if keptCount == 0 || (maxLineLen > maxBytes && used < maxBytes/4) {
		out := headTailUTF8(origText, maxBytes)
		return out, PruneStats{OriginalBytes: origBytes, PrunedBytes: len(out), LinesKept: 1, LinesDropped: origLineCount - 1}
	}

	// Precompute suffix byte sum of kept lines so omission markers never starve
	// high-priority tail lines (e.g. final FATAL / stack trace at EOF).
	remainingKept := make([]int, n+1)
	for i := n - 1; i >= 0; i-- {
		remainingKept[i] = remainingKept[i+1]
		if keep[i] {
			remainingKept[i] += len(rawLines[i]) + 1
		}
	}

	var b strings.Builder
	b.Grow(maxBytes)
	droppedRun := 0
	droppedNonEmpty := 0
	droppedBytes := 0
	emittedCount := 0
	for i, l := range rawLines {
		if keep[i] {
			if droppedRun > 0 {
				if droppedNonEmpty > 0 && droppedBytes > 28 {
					sep := ""
					if b.Len() > 0 {
						sep = "\n"
					}
					marker := fmt.Sprintf("%s... [%d lines pruned] ...", sep, droppedRun)
					// Emit marker only if all remaining kept lines still fit after it.
					if b.Len()+len(marker)+1+remainingKept[i] <= maxBytes {
						b.WriteString(marker)
					}
				}
				droppedRun = 0
				droppedNonEmpty = 0
				droppedBytes = 0
			}
			need := len(l)
			if b.Len() > 0 {
				need++
			}
			if b.Len()+need > maxBytes {
				// Treat as dropped instead of breaking early so shorter kept lines near EOF still fit.
				droppedRun++
				droppedBytes += len(l) + 1
				if strings.TrimSpace(l) != "" {
					droppedNonEmpty++
				}
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(l)
			emittedCount++
		} else {
			droppedRun++
			droppedBytes += len(l) + 1
			if strings.TrimSpace(l) != "" {
				droppedNonEmpty++
			}
		}
	}
	if droppedRun > 0 && droppedNonEmpty > 0 && droppedBytes > 28 {
		sep := ""
		if b.Len() > 0 {
			sep = "\n"
		}
		marker := fmt.Sprintf("%s... [%d lines pruned] ...", sep, droppedRun)
		if b.Len()+len(marker) <= maxBytes {
			b.WriteString(marker)
		}
	}

	out := b.String()
	if len(out) > maxBytes {
		out = truncateUTF8(out, maxBytes)
	}
	linesDropped := max(0, origLineCount-emittedCount)
	return out, PruneStats{
		OriginalBytes: origBytes,
		PrunedBytes:   len(out),
		LinesKept:     emittedCount,
		LinesDropped:  linesDropped,
	}
}

func headTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	sep := "\n... [pruned] ...\n"
	if maxBytes <= len(sep)+16 {
		return truncateUTF8(s, maxBytes)
	}
	half := (maxBytes - len(sep)) / 2
	head := truncateUTF8(s, half)
	tailStart := len(s) - half
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return head + sep + s[tailStart:]
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func scoreLine(line string, idx, total, dupCount int) float64 {
	t := strings.TrimSpace(line)
	if t == "" {
		return -10.0
	}
	if isDivider(t) {
		return -5.0
	}

	h := shannonEntropy(t)
	sig := 0.0
	low := strings.ToLower(t)
	if strings.HasPrefix(t, "package ") || strings.HasPrefix(t, "type ") ||
		strings.HasPrefix(t, "struct ") || strings.HasPrefix(t, "interface ") ||
		strings.HasPrefix(t, "export type ") || strings.HasPrefix(t, "export interface ") {
		sig += 8.0
	} else if strings.HasPrefix(t, "func ") || strings.HasPrefix(t, "class ") ||
		strings.HasPrefix(t, "def ") || strings.HasPrefix(t, "export ") ||
		strings.HasPrefix(t, "const ") {
		sig += 6.0
	}
	if strings.HasPrefix(t, "return") || strings.HasPrefix(t, "if ") ||
		strings.HasPrefix(t, "for ") || strings.HasPrefix(t, "switch ") ||
		strings.HasPrefix(t, "case ") || t == "}" || t == "};" || strings.HasPrefix(t, "} else") {
		sig += 3.0
	}
	// Real runtime error / fault signals (avoid triggering on Go's `error)` return type).
	hasFaultWord := strings.Contains(low, "panic") || strings.Contains(low, "fatal") ||
		strings.Contains(low, "traceback") || strings.Contains(low, "exception") ||
		strings.Contains(low, "oom") || strings.Contains(low, "deadlock") ||
		strings.Contains(low, "segfault") || strings.Contains(low, "error:") ||
		strings.Contains(low, "errors.new") || strings.Contains(low, "err !=") ||
		strings.Contains(low, "fail") || strings.Contains(t, "ERROR")
	if hasFaultWord {
		sig += 5.0
	}
	if strings.Contains(t, "0x") || strings.Contains(t, "=") || strings.Contains(t, "->") {
		sig += 1.5
	}
	if idx < 12 || idx >= total-12 {
		sig += 2.5
	}
	if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "* ") {
		sig -= 1.2
	}
	dupPenalty := 0.0
	if dupCount > 1 && t != "}" && t != "{" && t != "return nil" && t != "break" {
		dupPenalty = math.Log2(float64(dupCount)) * 2.0
	}
	return h + sig - dupPenalty
}

// shannonEntropy computes bit-for-bit deterministic Shannon character entropy
// (avoiding Go map iteration order non-associativity so KV-cache prefixes stay
// byte-identical across repeated calls).
func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var ascii [128]int
	var nonASCII map[rune]int
	total := 0
	for _, r := range s {
		if r >= 0 && r < 128 {
			ascii[r]++
		} else {
			if nonASCII == nil {
				nonASCII = make(map[rune]int, 8)
			}
			nonASCII[r]++
		}
		total++
	}
	if total == 0 {
		return 0
	}
	invLen := 1.0 / float64(total)
	var h float64
	for _, c := range ascii {
		if c == 0 {
			continue
		}
		p := float64(c) * invLen
		h -= p * math.Log2(p)
	}
	if len(nonASCII) > 0 {
		keys := make([]int, 0, len(nonASCII))
		for r := range nonASCII {
			keys = append(keys, int(r))
		}
		sort.Ints(keys)
		for _, k := range keys {
			p := float64(nonASCII[rune(k)]) * invLen
			h -= p * math.Log2(p)
		}
	}
	return h
}

func isDivider(s string) bool {
	if len(s) < 3 {
		return false
	}
	first := s[0]
	if first != '-' && first != '=' && first != '_' && first != '*' && first != '/' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != first && s[i] != ' ' {
			return false
		}
	}
	return true
}
