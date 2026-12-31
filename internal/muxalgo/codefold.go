package muxalgo

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
)

// CodeBlock represents one collapsible top-level function or class method.
type CodeBlock struct {
	Index       int
	Name        string
	StartLine   int // 0-indexed inclusive
	EndLine     int // 0-indexed inclusive
	Header      string
	RawText     string
	FoldedStub  string
	Collapsible bool
}

// FoldResult holds the two-zone prefix-stable code compression output.
// PrefixSkeleton is 100% query-independent so parallel swarm tasks touching the
// same file produce byte-identical token-0 prefixes for MLX/vLLM/SGLang KV caches.
// FocusedBlocks contains only the query-relevant full function bodies chosen via
// cost-normalized submodular facility-location maximization for tail injection.
type FoldResult struct {
	UsedFolding    bool
	PrefixSkeleton string
	FocusedBlocks  string
	BlocksTotal    int
	BlocksFolded   int
	BlocksExpanded int
	OriginalBytes  int
	OutputBytes    int
}

// FoldCodeTwoZone compresses a large source code file into two zones strictly
// bounded by maxBytes:
//   - Zone 1 (PrefixSkeleton): query-independent folded outline (imports, types,
//     structs, interfaces, and all function/method signatures with folded stubs).
//   - Zone 2 (FocusedBlocks): full verbatim bodies of the highest-marginal-gain
//     query-relevant blocks (plus bounded 1-hop called helpers), selected by the
//     Khuller-Moss-Naor cost-normalized submodular greedy algorithm.
//
// Returns UsedFolding=false for non-code files or files that already fit in maxBytes.
func FoldCodeTwoZone(filename, text, query string, maxBytes int) FoldResult {
	orig := len(text)
	if maxBytes <= 0 || orig <= maxBytes {
		return FoldResult{OriginalBytes: orig, OutputBytes: orig}
	}
	lines := strings.Split(text, "\n")
	if len(lines) < 20 {
		return FoldResult{OriginalBytes: orig, OutputBytes: orig}
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	lang, ok := detectFoldableCodeMode(ext, lines)
	if !ok {
		return FoldResult{OriginalBytes: orig, OutputBytes: orig}
	}

	var blocks []CodeBlock
	if lang == "indent" {
		blocks = parseIndentCodeBlocks(lines)
	} else {
		blocks = parseBraceCodeBlocks(ext, lines)
	}

	collapsible := make([]CodeBlock, 0, len(blocks))
	for _, blk := range blocks {
		if blk.Collapsible {
			collapsible = append(collapsible, blk)
		}
	}
	if len(collapsible) < 2 {
		return FoldResult{OriginalBytes: orig, OutputBytes: orig}
	}

	// Build Zone 1 (100% query-independent skeleton).
	rawSkeleton := buildFoldedSkeleton(lines, collapsible, orig)
	if len(rawSkeleton) >= orig-128 {
		return FoldResult{OriginalBytes: orig, OutputBytes: orig}
	}

	skelCap := (maxBytes * 62) / 100
	if skelCap < 512 {
		skelCap = maxBytes / 2
	}
	prefixZone := rawSkeleton
	if len(prefixZone) > skelCap {
		prefixZone = trimSkeletonPreservingHeader(rawSkeleton, skelCap)
	}

	// Build Zone 2 via cost-normalized submodular facility-location maximization.
	detailBudget := maxBytes - len(prefixZone) - 64
	var focused string
	expandedCount := 0
	if detailBudget >= 200 && strings.TrimSpace(query) != "" {
		chosen := selectBlocksSubmodular(collapsible, query, detailBudget)
		if len(chosen) > 0 {
			var b strings.Builder
			b.Grow(min(detailBudget, 8192))
			for _, blk := range chosen {
				hdr := fmt.Sprintf("// [EXPANDED lines %d-%d]\n", blk.StartLine+1, blk.EndLine+1)
				if lang == "indent" {
					hdr = fmt.Sprintf("# [EXPANDED lines %d-%d]\n", blk.StartLine+1, blk.EndLine+1)
				}
				entryLen := len(hdr) + len(blk.RawText) + 2
				if b.Len()+entryLen > detailBudget {
					continue
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(hdr)
				b.WriteString(blk.RawText)
				b.WriteByte('\n')
				expandedCount++
			}
			focused = strings.TrimRight(b.String(), "\n")
		}
	}

	return FoldResult{
		UsedFolding:    true,
		PrefixSkeleton: prefixZone,
		FocusedBlocks:  focused,
		BlocksTotal:    len(blocks),
		BlocksFolded:   len(collapsible),
		BlocksExpanded: expandedCount,
		OriginalBytes:  orig,
		OutputBytes:    len(prefixZone) + len(focused),
	}
}

func detectFoldableCodeMode(ext string, lines []string) (string, bool) {
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".rs", ".c", ".h", ".cc", ".cpp", ".hpp", ".java", ".cs", ".swift", ".kt", ".php":
		return "brace", true
	case ".py":
		return "indent", true
	case ".log", ".txt", ".csv", ".tsv", ".json", ".jsonl", ".ndjson", ".md", ".yaml", ".yml", ".toml", ".xml", ".sql":
		return "", false
	}
	braceDecls := 0
	pyDecls := 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "func ") || strings.HasPrefix(t, "function ") ||
			strings.HasPrefix(t, "export function ") || strings.HasPrefix(t, "fn ") ||
			strings.HasPrefix(t, "pub fn ") || strings.HasPrefix(t, "public ") ||
			strings.HasPrefix(t, "class ") || strings.HasPrefix(t, "export class ") {
			if strings.Contains(t, "{") || strings.HasSuffix(t, ")") {
				braceDecls++
			}
		}
		if strings.HasPrefix(t, "def ") || strings.HasPrefix(t, "async def ") {
			pyDecls++
		}
	}
	if braceDecls >= 2 {
		return "brace", true
	}
	if pyDecls >= 2 {
		return "indent", true
	}
	return "", false
}

// parseBraceCodeBlocks scans a brace-delimited source file in O(N), handling
// strings, JS/TS escaped template literals, Rust lifetimes vs char literals,
// C++14 digit separators, Allman-brace & nested containers (namespace -> class),
// and line/block comments.
func parseBraceCodeBlocks(ext string, lines []string) []CodeBlock {
	var blocks []CodeBlock
	depth := 0
	inBlockComment := false
	inBacktick := false
	backtickEscapes := ext == ".js" || ext == ".jsx" || ext == ".ts" || ext == ".tsx" || ext == ".mjs" || ext == ".cjs"
	isRust := ext == ".rs"
	isCPP := ext == ".c" || ext == ".h" || ext == ".cc" || ext == ".cpp" || ext == ".hpp"

	type openFrame struct {
		startLine   int
		targetDepth int
		isContainer bool
	}
	var stack []openFrame

	for i, line := range lines {
		inSingle := false
		inDouble := false
		escaped := false

		for j := 0; j < len(line); j++ {
			c := line[j]
			if inBlockComment {
				if c == '*' && j+1 < len(line) && line[j+1] == '/' {
					inBlockComment = false
					j++
				}
				continue
			}
			if inBacktick {
				if backtickEscapes {
					if escaped {
						escaped = false
						continue
					}
					if c == '\\' {
						escaped = true
						continue
					}
				}
				if c == '`' {
					inBacktick = false
				}
				continue
			}
			if inDouble {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
				} else if c == '\'' {
					inSingle = false
				}
				continue
			}

			if c == '/' && j+1 < len(line) {
				if line[j+1] == '/' {
					break
				}
				if line[j+1] == '*' {
					inBlockComment = true
					j++
					continue
				}
			}
			switch c {
			case '"':
				inDouble = true
			case '\'':
				// Rust lifetimes (&'a str, 'static) and C++14 digit separators (1'000)
				// are not character literals and must not swallow braces.
				if isRust && !isRustCharLiteral(line, j) {
					continue
				}
				if isCPP && j > 0 && j+1 < len(line) && isHexByte(line[j-1]) && isHexByte(line[j+1]) {
					continue
				}
				inSingle = true
			case '`':
				inBacktick = true
			case '{':
				inContainer := len(stack) > 0 && stack[len(stack)-1].isContainer && depth == stack[len(stack)-1].targetDepth
				if depth == 0 || inContainer {
					startLine := findBlockHeaderStart(lines, i)
					headerTrim := strings.TrimSpace(lines[startLine])
					isCont := isContainerDecl(headerTrim)
					stack = append(stack, openFrame{
						startLine:   startLine,
						targetDepth: depth + 1,
						isContainer: isCont,
					})
				}
				depth++
			case '}':
				if depth > 0 {
					depth--
				}
				if len(stack) > 0 && depth < stack[len(stack)-1].targetDepth {
					fr := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					if !fr.isContainer && i > fr.startLine {
						bodyLines := i - fr.startLine - 1
						hdrText := strings.Join(lines[fr.startLine:min(i, fr.startLine+3)], "\n")
						isTypeDecl := isSmallTypeDecl(lines[fr.startLine], bodyLines)
						collapsible := bodyLines >= 6 && !isTypeDecl
						raw := strings.Join(lines[fr.startLine:i+1], "\n")
						openIdx := findOpeningBraceLine(lines, fr.startLine, i)
						openLine := strings.Join(lines[fr.startLine:openIdx+1], "\n")
						// Strip any trailing `//` comment on the opening `{` line so
						// the stub's closing `}` is never swallowed by a line comment.
						openLine = stripTrailingLineComment(openLine)
						stub := fmt.Sprintf("%s /* ... %d lines folded ... */ }", strings.TrimRight(openLine, " \t"), bodyLines)
						blocks = append(blocks, CodeBlock{
							Index:       len(blocks),
							Name:        extractBlockSymbolName(hdrText),
							StartLine:   fr.startLine,
							EndLine:     i,
							Header:      hdrText,
							RawText:     raw,
							FoldedStub:  stub,
							Collapsible: collapsible,
						})
					}
				}
			}
		}
	}
	return blocks
}

// isRustCharLiteral distinguishes Rust char literals ('c', '\n', '\x7f', '\u{...}')
// from lifetimes (&'a, 'static, 'label: loop).
func isRustCharLiteral(line string, idx int) bool {
	if idx+2 >= len(line) {
		return false
	}
	if line[idx+1] == '\\' {
		for k := idx + 2; k < len(line) && k <= idx+12; k++ {
			if line[k] == '\'' {
				return true
			}
		}
		return false
	}
	// Single-byte char literal: 'x'
	if line[idx+2] == '\'' {
		return true
	}
	// Multi-byte UTF-8 char literal (up to 4 bytes).
	for k := idx + 2; k < len(line) && k <= idx+5; k++ {
		if line[k] == '\'' {
			return true
		}
		if line[k] == ' ' || line[k] == '\t' || line[k] == '>' || line[k] == ',' || line[k] == ':' {
			return false
		}
	}
	return false
}

func stripTrailingLineComment(s string) string {
	lastNL := strings.LastIndexByte(s, '\n')
	prefix := ""
	tail := s
	if lastNL >= 0 {
		prefix = s[:lastNL+1]
		tail = s[lastNL+1:]
	}
	inSingle, inDouble, inBack, esc := false, false, false, false
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\\' {
				esc = true
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inBack {
			if c == '`' {
				inBack = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '`':
			inBack = true
		case '/':
			if i+1 < len(tail) && tail[i+1] == '/' {
				return prefix + strings.TrimRight(tail[:i], " \t")
			}
		}
	}
	return s
}

func findBlockHeaderStart(lines []string, braceLine int) int {
	start := braceLine
	for k := braceLine - 1; k >= 0 && k >= braceLine-3; k-- {
		t := strings.TrimSpace(lines[k])
		if t == "" || strings.HasSuffix(t, ";") || strings.HasSuffix(t, "}") || strings.HasPrefix(t, "//") {
			break
		}
		if strings.HasPrefix(t, "func ") || strings.HasPrefix(t, "function ") ||
			strings.HasPrefix(t, "export ") || strings.HasPrefix(t, "async ") ||
			strings.HasPrefix(t, "public ") || strings.HasPrefix(t, "private ") ||
			strings.HasPrefix(t, "protected ") || strings.HasPrefix(t, "fn ") ||
			strings.HasPrefix(t, "pub ") || strings.HasPrefix(t, "static ") ||
			strings.HasPrefix(t, "class ") || strings.HasPrefix(t, "impl ") ||
			strings.HasPrefix(t, "namespace ") || strings.HasPrefix(t, "type ") ||
			strings.HasPrefix(t, "struct ") {
			start = k
			break
		}
		if strings.HasSuffix(t, ",") || strings.HasSuffix(t, "(") || strings.HasSuffix(t, ")") {
			start = k
		} else {
			break
		}
	}
	return start
}

func findOpeningBraceLine(lines []string, start, end int) int {
	for k := start; k <= end && k <= start+4; k++ {
		if strings.Contains(lines[k], "{") {
			return k
		}
	}
	return start
}

func isContainerDecl(trimmed string) bool {
	low := strings.ToLower(trimmed)
	for _, kw := range []string{
		"class ", "export class ", "export default class ", "abstract class ",
		"public class ", "private class ", "internal class ", "sealed class ",
		"impl ", "impl<", "namespace ", "module ",
	} {
		if strings.HasPrefix(low, kw) {
			return true
		}
	}
	return false
}

func isSmallTypeDecl(firstLine string, bodyLines int) bool {
	t := strings.TrimSpace(firstLine)
	if bodyLines <= 28 && (strings.HasPrefix(t, "type ") || strings.HasPrefix(t, "interface ") ||
		strings.HasPrefix(t, "export interface ") || strings.HasPrefix(t, "export type ") ||
		strings.HasPrefix(t, "struct ") || strings.HasPrefix(t, "enum ") ||
		strings.HasPrefix(t, "import (") || strings.HasPrefix(t, "const (")) {
		return true
	}
	return false
}

// parseIndentCodeBlocks extracts collapsible Python def/async def blocks in strict
// O(N) time and memory: tracks triple-quoted multiline strings ("""/”'), strips
// inline `#` comments on def headers, ignores column-0 `#` comments inside bodies,
// and advances past emitted collapsible blocks so nested `def`s never overlap.
func parseIndentCodeBlocks(lines []string) []CodeBlock {
	n := len(lines)
	// Precompute line-entry triple-quote state in one O(N) pass so unindented lines
	// inside multiline strings never trigger false dedents or fake `def ` headers.
	inTripleAtStart := make([]bool, n)
	inTripleAtEnd := make([]bool, n)
	var tripleDelim byte // '"' or '\'' or 0
	for i, line := range lines {
		inTripleAtStart[i] = tripleDelim != 0
		tripleDelim = scanPythonTripleQuotes(line, tripleDelim)
		inTripleAtEnd[i] = tripleDelim != 0
	}

	var blocks []CodeBlock
	for i := 0; i < n; i++ {
		if inTripleAtStart[i] {
			continue
		}
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, "def ") && !strings.HasPrefix(trimmed, "async def ") {
			continue
		}
		defIndent := leadingSpaces(lines[i])
		sigEnd := i
		for sigEnd < n-1 && sigEnd < i+5 && !strings.HasSuffix(stripPythonInlineComment(lines[sigEnd]), ":") {
			sigEnd++
		}
		endLine := sigEnd
		for j := sigEnd + 1; j < n; j++ {
			if inTripleAtStart[j] {
				endLine = j
				continue
			}
			t := strings.TrimSpace(lines[j])
			if t == "" || strings.HasPrefix(t, "#") {
				if inTripleAtEnd[j] {
					endLine = j
				}
				continue
			}
			if leadingSpaces(lines[j]) <= defIndent {
				break
			}
			endLine = j
		}
		bodyLines := endLine - sigEnd
		collapsible := bodyLines >= 6
		sig := strings.Join(lines[i:sigEnd+1], "\n")
		bodyIndent := strings.Repeat(" ", defIndent+4)
		stub := fmt.Sprintf("%s\n%s... # %d lines folded", sig, bodyIndent, bodyLines)
		blocks = append(blocks, CodeBlock{
			Index:       len(blocks),
			Name:        extractBlockSymbolName(sig),
			StartLine:   i,
			EndLine:     endLine,
			Header:      sig,
			RawText:     strings.Join(lines[i:endLine+1], "\n"),
			FoldedStub:  stub,
			Collapsible: collapsible,
		})
		if collapsible {
			// Advance past the folded block to guarantee strict O(N) time/memory
			// and prevent nested inner defs from duplicating outer blocks.
			i = endLine
		}
	}
	return blocks
}

func scanPythonTripleQuotes(line string, tripleDelim byte) byte {
	inSingle, inDouble, esc := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if tripleDelim != 0 {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == tripleDelim && i+2 < len(line) && line[i+1] == tripleDelim && line[i+2] == tripleDelim {
				tripleDelim = 0
				i += 2
			}
			continue
		}
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\\' {
				esc = true
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '#' {
			break
		}
		if (c == '"' || c == '\'') && i+2 < len(line) && line[i+1] == c && line[i+2] == c {
			tripleDelim = c
			i += 2
			continue
		}
		if c == '"' {
			inDouble = true
		} else if c == '\'' {
			inSingle = true
		}
	}
	return tripleDelim
}

func stripPythonInlineComment(line string) string {
	inSingle, inDouble, esc := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\\' {
				esc = true
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

func leadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
}

func buildFoldedSkeleton(lines []string, collapsible []CodeBlock, origBytes int) string {
	sorted := make([]CodeBlock, len(collapsible))
	copy(sorted, collapsible)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartLine != sorted[j].StartLine {
			return sorted[i].StartLine < sorted[j].StartLine
		}
		return sorted[i].EndLine > sorted[j].EndLine
	})

	var b strings.Builder
	b.Grow(min(len(lines)*32, origBytes))
	blkIdx := 0
	i := 0
	prevBlank := false
	for i < len(lines) {
		for blkIdx < len(sorted) && sorted[blkIdx].StartLine < i {
			blkIdx++
		}
		if blkIdx < len(sorted) && sorted[blkIdx].StartLine == i {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(sorted[blkIdx].FoldedStub)
			prevBlank = false
			i = sorted[blkIdx].EndLine + 1
			blkIdx++
			continue
		}
		if strings.TrimSpace(lines[i]) == "" {
			if prevBlank {
				i++
				continue
			}
			prevBlank = true
		} else {
			prevBlank = false
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(lines[i])
		i++
	}
	return b.String()
}

func trimSkeletonPreservingHeader(skeleton string, maxBytes int) string {
	if len(skeleton) <= maxBytes {
		return skeleton
	}
	lines := strings.Split(skeleton, "\n")
	headerCap := (maxBytes * 35) / 100
	headerEnd := 0
	headerBytes := 0
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.Contains(t, "lines folded") {
			break
		}
		if headerBytes+len(l)+1 > headerCap {
			break
		}
		headerBytes += len(l) + 1
		headerEnd = i + 1
	}
	header := strings.Join(lines[:headerEnd], "\n")
	rest := strings.Join(lines[headerEnd:], "\n")
	remBudget := maxBytes - len(header) - 2
	if remBudget < 128 {
		pruned, _ := PruneByInformationDensity(skeleton, maxBytes)
		return pruned
	}
	prunedRest, _ := PruneByInformationDensity(rest, remBudget)
	if header == "" {
		return prunedRest
	}
	out := header + "\n" + prunedRest
	if len(out) > maxBytes {
		return truncateUTF8(out, maxBytes)
	}
	return out
}

func extractBlockSymbolName(header string) string {
	s := strings.TrimSpace(header)
	if strings.HasPrefix(s, "func ") {
		rest := strings.TrimSpace(s[5:])
		if strings.HasPrefix(rest, "(") {
			if closeIdx := strings.IndexByte(rest, ')'); closeIdx > 0 {
				rest = strings.TrimSpace(rest[closeIdx+1:])
			}
		}
		return firstIdentifier(rest)
	}
	for _, kw := range []string{"async def ", "def ", "export async function ", "export function ", "async function ", "function ", "pub async fn ", "pub fn ", "fn "} {
		if idx := strings.Index(s, kw); idx >= 0 {
			return firstIdentifier(strings.TrimSpace(s[idx+len(kw):]))
		}
	}
	if paren := strings.IndexByte(s, '('); paren > 0 {
		prefix := strings.TrimSpace(s[:paren])
		parts := strings.Fields(prefix)
		if len(parts) > 0 {
			return firstIdentifier(strings.TrimLeft(parts[len(parts)-1], "*&"))
		}
	}
	return ""
}

func firstIdentifier(s string) string {
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			end++
		} else {
			break
		}
	}
	return s[:end]
}

// selectBlocksSubmodular chooses a subset of collapsible blocks fitting within
// budgetBytes that maximizes a monotone submodular facility-location coverage
// objective over query tokens + bounded 1-hop called helper symbols, using the
// Khuller-Moss-Naor (1999) 2-candidate cost-normalized greedy algorithm.
func selectBlocksSubmodular(blocks []CodeBlock, query string, budgetBytes int) []CodeBlock {
	qTokens := extractSubwordTerms(query)
	if len(qTokens) == 0 {
		return nil
	}

	// Freeze read-only queryWeights so 1-hop callee expansion is strictly 1-hop,
	// order-independent, and bounded in universe size.
	queryWeights := make(map[string]float64, len(qTokens))
	for _, tok := range qTokens {
		w := 2.0
		if len(tok) >= 6 {
			w = 3.0
		}
		if w > queryWeights[tok] {
			queryWeights[tok] = w
		}
	}

	type blockProfile struct {
		blk     CodeBlock
		nameLow string
		cost    int
		sigToks map[string]bool
		allToks map[string]bool
		rawLow  string
	}
	profs := make([]blockProfile, len(blocks))
	definedSyms := make(map[string]bool, len(blocks))

	for i, blk := range blocks {
		sigSet := make(map[string]bool)
		for _, t := range extractSubwordTerms(blk.Header) {
			sigSet[t] = true
		}
		allSet := make(map[string]bool, len(sigSet)*2)
		for k := range sigSet {
			allSet[k] = true
		}
		for _, t := range extractSubwordTerms(blk.RawText) {
			allSet[t] = true
		}
		nameLow := strings.ToLower(blk.Name)
		profs[i] = blockProfile{
			blk:     blk,
			nameLow: nameLow,
			cost:    len(blk.RawText) + 48,
			sigToks: sigSet,
			allToks: allSet,
			rawLow:  strings.ToLower(blk.RawText),
		}
		if len(nameLow) >= 4 {
			definedSyms[nameLow] = true
		}
	}

	// Collect up to top-8 direct-matching blocks (strictly against read-only queryWeights),
	// then expand at most 16 unique 1-hop callees via O(1) token pre-filtering.
	weights := make(map[string]float64, len(queryWeights)+16)
	for k, v := range queryWeights {
		weights[k] = v
	}
	directCount := 0
	addedCallees := 0
	for i := range profs {
		if directCount >= 8 || addedCallees >= 16 {
			break
		}
		directHit := false
		for tok := range queryWeights {
			if profs[i].sigToks[tok] {
				directHit = true
				break
			}
		}
		if !directHit {
			continue
		}
		directCount++
		// Iterate block's own token set (O(|tokens in block|)), NOT all symbols in the file!
		candSyms := make([]string, 0, 8)
		for tok := range profs[i].allToks {
			if tok != profs[i].nameLow && definedSyms[tok] {
				candSyms = append(candSyms, tok)
			}
		}
		sort.Strings(candSyms)
		for _, sym := range candSyms {
			if addedCallees >= 16 {
				break
			}
			if strings.Contains(profs[i].rawLow, sym+"(") {
				if _, exists := weights[sym]; !exists {
					weights[sym] = 1.6
					addedCallees++
				}
			}
		}
	}

	type uItem struct {
		term   string
		weight float64
	}
	universe := make([]uItem, 0, len(weights))
	for term, w := range weights {
		universe = append(universe, uItem{term: term, weight: w})
	}
	sort.Slice(universe, func(i, j int) bool { return universe[i].term < universe[j].term })

	// Coverage matrix cov[blockIdx][uIdx] in [0, 1].
	cov := make([][]float64, len(profs))
	for i, pr := range profs {
		row := make([]float64, len(universe))
		for uIdx, u := range universe {
			if pr.sigToks[u.term] {
				row[uIdx] = 1.0
			} else if pr.allToks[u.term] {
				row[uIdx] = 0.72
			} else if len(u.term) >= 4 && strings.Contains(pr.rawLow, u.term) {
				row[uIdx] = 0.45
			}
		}
		cov[i] = row
	}

	evalSingle := func(i int) float64 {
		val := 0.0
		for uIdx, u := range universe {
			val += u.weight * cov[i][uIdx]
		}
		return val
	}

	// Candidate B: best single fitting block.
	bestSingleIdx := -1
	bestSingleVal := 0.0
	for i, pr := range profs {
		if pr.cost > budgetBytes {
			continue
		}
		v := evalSingle(i)
		if v > bestSingleVal {
			bestSingleVal = v
			bestSingleIdx = i
		}
	}

	// Candidate A: cost-normalized submodular greedy (max marginal gain per byte).
	curCov := make([]float64, len(universe))
	selected := make([]bool, len(profs))
	var greedyIdxs []int
	usedBytes := 0
	greedyVal := 0.0

	for {
		bestIdx := -1
		bestRatio := 0.0
		bestGain := 0.0
		for i, pr := range profs {
			if selected[i] || usedBytes+pr.cost > budgetBytes {
				continue
			}
			gain := 0.0
			for uIdx, u := range universe {
				if cov[i][uIdx] > curCov[uIdx] {
					gain += u.weight * (cov[i][uIdx] - curCov[uIdx])
				}
			}
			if gain <= 1e-9 {
				continue
			}
			// Apply a 128-byte floor on denominator so tiny blocks do not dominate purely by small size.
			ratio := gain / math.Max(128.0, float64(pr.cost))
			if ratio > bestRatio {
				bestRatio = ratio
				bestGain = gain
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		selected[bestIdx] = true
		greedyIdxs = append(greedyIdxs, bestIdx)
		usedBytes += profs[bestIdx].cost
		greedyVal += bestGain
		for uIdx := range universe {
			if cov[bestIdx][uIdx] > curCov[uIdx] {
				curCov[uIdx] = cov[bestIdx][uIdx]
			}
		}
	}

	var finalIdxs []int
	if bestSingleIdx >= 0 && bestSingleVal > greedyVal {
		finalIdxs = []int{bestSingleIdx}
	} else {
		finalIdxs = greedyIdxs
	}
	if len(finalIdxs) == 0 {
		return nil
	}

	sort.Slice(finalIdxs, func(i, j int) bool {
		return profs[finalIdxs[i]].blk.StartLine < profs[finalIdxs[j]].blk.StartLine
	})
	out := make([]CodeBlock, len(finalIdxs))
	for i, idx := range finalIdxs {
		out[i] = profs[idx].blk
	}
	return out
}

// extractSubwordTerms splits identifiers on camelCase, snake_case, kebab-case,
// and punctuation boundaries, emitting both full normalized identifiers and
// component subwords (>= 3 chars, plus high-signal 2-char tech tokens like kv/db/go/io).
func extractSubwordTerms(s string) []string {
	var out []string
	seen := make(map[string]struct{}, 32)
	add := func(tok string) {
		tok = strings.ToLower(tok)
		if len(tok) < 2 {
			return
		}
		if len(tok) == 2 && !shortTechTokens[tok] {
			return
		}
		if codeStopWords[tok] {
			return
		}
		if _, dup := seen[tok]; !dup {
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}

	n := len(s)
	i := 0
	for i < n {
		for i < n && !isIdentChar(s[i]) {
			i++
		}
		j := i
		for j < n && isIdentChar(s[j]) {
			j++
		}
		if j > i {
			word := s[i:j]
			add(word)
			for _, part := range splitCamelSnake(word) {
				add(part)
			}
		}
		i = j
	}
	return out
}

var shortTechTokens = map[string]bool{
	"kv": true, "go": true, "io": true, "db": true, "ai": true,
	"os": true, "id": true, "ip": true, "ts": true, "js": true,
	"py": true, "rs": true, "ui": true, "ci": true, "cd": true,
	"s3": true, "vm": true, "fd": true, "gc": true, "tx": true,
}

func splitCamelSnake(word string) []string {
	var parts []string
	for _, seg := range strings.Split(word, "_") {
		if seg == "" {
			continue
		}
		start := 0
		for i := 1; i < len(seg); i++ {
			prev := seg[i-1]
			cur := seg[i]
			nextIsLower := i+1 < len(seg) && seg[i+1] >= 'a' && seg[i+1] <= 'z'
			isUpper := cur >= 'A' && cur <= 'Z'
			prevLower := prev >= 'a' && prev <= 'z'
			prevUpper := prev >= 'A' && prev <= 'Z'
			if isUpper && (prevLower || (prevUpper && nextIsLower)) {
				parts = append(parts, seg[start:i])
				start = i
			}
		}
		if start < len(seg) {
			parts = append(parts, seg[start:])
		}
	}
	return parts
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

var codeStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"this": true, "that": true, "into": true, "does": true, "how": true,
	"what": true, "where": true, "when": true, "why": true, "func": true,
	"return": true, "const": true, "var": true, "let": true, "nil": true,
	"null": true, "true": true, "false": true, "err": true, "string": true,
	"int": true, "bool": true, "byte": true, "void": true, "self": true,
	"none": true, "def": true, "class": true, "import": true, "package": true,
}
