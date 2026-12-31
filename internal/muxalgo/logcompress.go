package muxalgo

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const maxNumericSlotMag = 1e120

type numSlot struct {
	label string
	val   float64
	unit  string
}

type welfordStats struct {
	label string
	unit  string
	n     int
	mean  float64
	m2    float64
	minV  float64
	maxV  float64
}

func (w *welfordStats) add(x float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > maxNumericSlotMag {
		return
	}
	w.n++
	if w.n == 1 {
		w.mean = x
		w.minV = x
		w.maxV = x
		return
	}
	if x < w.minV {
		w.minV = x
	}
	if x > w.maxV {
		w.maxV = x
	}
	d := x - w.mean
	w.mean += d / float64(w.n)
	w.m2 += d * (x - w.mean)
}

// isOutlierLOO evaluates an exact O(1) algebraic Leave-One-Out Welford z-score
// using cancellation-free downdating (meanOther = mean - diffAll/(n-1)) so a
// single extreme spike in a small sample (e.g. N=10) cannot mask itself.
func (w *welfordStats) isOutlierLOO(x float64, zThresh float64) bool {
	if w.n < 5 || math.IsNaN(x) || math.IsInf(x, 0) {
		return false
	}
	if math.Abs(x) > maxNumericSlotMag {
		return true
	}
	if math.IsInf(w.m2, 0) || math.IsNaN(w.m2) {
		return math.Abs(x-w.mean) > math.Max(1.0, 0.5*math.Abs(w.mean))
	}
	n := float64(w.n)
	n1 := n - 1.0
	diffAll := x - w.mean
	meanOther := w.mean - diffAll/n1
	m2Other := w.m2 - (n/n1)*diffAll*diffAll
	if math.IsNaN(m2Other) || math.IsInf(m2Other, 0) {
		return true
	}
	if m2Other < 0 {
		m2Other = 0
	}
	stdOther := math.Sqrt(m2Other / float64(w.n-2))
	delta := math.Abs(x - meanOther)
	if stdOther <= 1e-9 {
		return delta > math.Max(0.5, 0.20*math.Abs(meanOther))
	}
	return delta > zThresh*stdOther && delta > 0.25*math.Abs(meanOther)
}

// isOutlierAgainst tests x against a pre-trimmed baseline distribution.
func (w *welfordStats) isOutlierAgainst(x float64, zThresh float64) bool {
	if w.n < 4 || math.IsNaN(x) || math.IsInf(x, 0) {
		return false
	}
	if math.Abs(x) > maxNumericSlotMag {
		return true
	}
	if math.IsInf(w.m2, 0) || math.IsNaN(w.m2) {
		return math.Abs(x-w.mean) > math.Max(1.0, 0.5*math.Abs(w.mean))
	}
	std := math.Sqrt(math.Max(0, w.m2) / float64(w.n-1))
	delta := math.Abs(x - w.mean)
	if std <= 1e-9 {
		return delta > math.Max(0.5, 0.20*math.Abs(w.mean))
	}
	return delta > zThresh*std && delta > 0.25*math.Abs(w.mean)
}

type parsedLogLine struct {
	raw        string
	trimmed    string
	tmpl       string
	slots      []numSlot
	isOutlier  bool
	isCodeDecl bool
}

type templateProfile struct {
	count   int
	raw     []welfordStats
	trimmed []welfordStats
}

// discreteCodeKeys are key names whose integer/token values carry semantic
// class meaning (HTTP 200 vs 500, exit=0 vs exit=1) and must NEVER be masked
// into the same template.
var discreteCodeKeys = map[string]bool{
	"status":      true,
	"http_status": true,
	"status_code": true,
	"code":        true,
	"exit":        true,
	"exit_code":   true,
	"errno":       true,
	"rc":          true,
	"level":       true,
	"lvl":         true,
	"severity":    true,
	"signal":      true,
	"err":         true,
	"error":       true,
	"error_code":  true,
}

// CompressStructuredLogs projects lines into structural log templates by masking
// variable tokens (timestamps, UUIDs, IPs, hex IDs, numeric measurements) while
// preserving semantic status/error codes. It computes two-pass trimmed Welford
// statistics per numeric slot so consecutive routine runs collapse into one
// representative line plus sufficient statistics while statistical outliers
// (z > 3.5) and rare templates (high surprisal -log2 P(T)) are preserved verbatim.
func CompressStructuredLogs(lines []string) (out []string, dropped int, tmplFreq map[string]int, outLineTemplates []string, outLineOutliers []bool) {
	n := len(lines)
	if n == 0 {
		return lines, 0, nil, nil, nil
	}

	parsed := make([]parsedLogLine, n)
	profiles := make(map[string]*templateProfile, min(n, 256))

	// Pass 1: template projection + raw Welford accumulation.
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		decl := isCodeDeclarationLine(trimmed)
		tmpl := trimmed
		var slots []numSlot
		if len(trimmed) > 12 && !decl {
			tmpl, slots = maskLogTemplate(trimmed)
		}
		parsed[i] = parsedLogLine{
			raw:        line,
			trimmed:    trimmed,
			tmpl:       tmpl,
			slots:      slots,
			isCodeDecl: decl,
		}
		if trimmed == "" {
			continue
		}
		prof, ok := profiles[tmpl]
		if !ok {
			prof = &templateProfile{}
			profiles[tmpl] = prof
		}
		prof.count++
		if len(slots) > 0 {
			if len(prof.raw) < len(slots) {
				grown := make([]welfordStats, len(slots))
				copy(grown, prof.raw)
				prof.raw = grown
			}
			for sIdx, sl := range slots {
				if prof.raw[sIdx].label == "" {
					prof.raw[sIdx].label = sl.label
					prof.raw[sIdx].unit = sl.unit
				}
				prof.raw[sIdx].add(sl.val)
			}
		}
	}

	// Pass 2: trimmed Welford baseline (immune to multi-outlier masking on small N).
	for _, pl := range parsed {
		if len(pl.slots) == 0 {
			continue
		}
		prof := profiles[pl.tmpl]
		if prof == nil || prof.count < 5 {
			continue
		}
		if len(prof.trimmed) < len(prof.raw) {
			prof.trimmed = make([]welfordStats, len(prof.raw))
			for sIdx := range prof.raw {
				prof.trimmed[sIdx].label = prof.raw[sIdx].label
				prof.trimmed[sIdx].unit = prof.raw[sIdx].unit
			}
		}
		for sIdx, sl := range pl.slots {
			if sIdx >= len(prof.raw) {
				break
			}
			if !prof.raw[sIdx].isOutlierLOO(sl.val, 2.0) {
				prof.trimmed[sIdx].add(sl.val)
			}
		}
	}

	// Mark statistical outliers against trimmed baseline (fallback to LOO raw if trimmed too small).
	for i := range parsed {
		pl := &parsed[i]
		if len(pl.slots) == 0 {
			continue
		}
		prof := profiles[pl.tmpl]
		if prof == nil || prof.count < 5 {
			continue
		}
		for sIdx, sl := range pl.slots {
			if sIdx < len(prof.trimmed) && prof.trimmed[sIdx].n >= 4 {
				if prof.trimmed[sIdx].isOutlierAgainst(sl.val, 3.5) {
					pl.isOutlier = true
					break
				}
			} else if sIdx < len(prof.raw) && prof.raw[sIdx].isOutlierLOO(sl.val, 3.5) {
				pl.isOutlier = true
				break
			}
		}
	}

	// Pass 3: collapse consecutive runs of >=3 non-outlier lines sharing a template.
	out = make([]string, 0, n)
	outLineTemplates = make([]string, 0, n)
	outLineOutliers = make([]bool, 0, n)
	tmplFreq = make(map[string]int, len(profiles))
	for k, p := range profiles {
		tmplFreq[k] = p.count
	}

	i := 0
	for i < n {
		cur := parsed[i]
		canCollapse := len(cur.trimmed) > 4 && !cur.isCodeDecl && !cur.isOutlier
		j := i + 1
		if canCollapse {
			for j < n {
				nxt := parsed[j]
				if nxt.isOutlier || nxt.isCodeDecl {
					break
				}
				if len(cur.trimmed) <= 12 {
					if nxt.trimmed != cur.trimmed {
						break
					}
				} else if nxt.tmpl != cur.tmpl {
					break
				}
				j++
			}
		}

		runLen := j - i
		if runLen >= 3 {
			exactRun := true
			droppedRunBytes := 0
			for k := i + 1; k < j; k++ {
				droppedRunBytes += len(parsed[k].raw) + 1
				if parsed[k].trimmed != cur.trimmed {
					exactRun = false
				}
			}
			var marker string
			if exactRun {
				marker = fmt.Sprintf("... [repeated %dx] ...", runLen-1)
			} else {
				summary := formatRunStats(parsed[i:j])
				if summary != "" {
					marker = fmt.Sprintf("... [x%d similar lines; %s] ...", runLen-1, summary)
				} else {
					marker = fmt.Sprintf("... [x%d similar lines matching template] ...", runLen-1)
				}
			}
			// Never emit a marker that is larger than the lines it replaces.
			if len(marker)+1 < droppedRunBytes {
				out = append(out, cur.raw)
				outLineTemplates = append(outLineTemplates, cur.tmpl)
				outLineOutliers = append(outLineOutliers, false)

				out = append(out, marker)
				outLineTemplates = append(outLineTemplates, "__marker__")
				outLineOutliers = append(outLineOutliers, true)
				dropped += runLen - 1
				i = j
				continue
			}
		}
		for k := i; k < j; k++ {
			out = append(out, parsed[k].raw)
			outLineTemplates = append(outLineTemplates, parsed[k].tmpl)
			outLineOutliers = append(outLineOutliers, parsed[k].isOutlier)
		}
		i = j
	}
	return out, dropped, tmplFreq, outLineTemplates, outLineOutliers
}

// TryCompressRepetitiveLog compresses a text payload even below maxBytes when it
// is demonstrably high-redundancy log noise (>= 8 KiB raw and >= 3x compression
// via structural log template collapsing), without running a destructive second
// pass if maxBytes pruning is also needed.
func TryCompressRepetitiveLog(text string, maxBytes int) (string, PruneStats, bool) {
	orig := len(text)
	if orig < 8*1024 {
		return text, PruneStats{}, false
	}
	lines := strings.Split(text, "\n")
	if len(lines) < 40 {
		return text, PruneStats{}, false
	}
	collapsed, dropped, tmplFreq, lineTemplates, lineOutliers := CompressStructuredLogs(lines)
	if dropped == 0 {
		return text, PruneStats{}, false
	}
	joined := strings.Join(collapsed, "\n")
	// Require >= 3x byte reduction so normal code or config files are never touched.
	if len(joined)*3 > orig {
		return text, PruneStats{}, false
	}
	if maxBytes > 0 && len(joined) > maxBytes {
		pruned, st := pruneCollapsedLines(text, orig, len(lines), collapsed, dropped, tmplFreq, lineTemplates, lineOutliers, maxBytes)
		return pruned, st, true
	}
	return joined, PruneStats{
		OriginalBytes: orig,
		PrunedBytes:   len(joined),
		LinesKept:     len(collapsed),
		LinesDropped:  dropped,
	}, true
}

func formatRunStats(run []parsedLogLine) string {
	maxSlots := 0
	for _, pl := range run {
		if len(pl.slots) > maxSlots {
			maxSlots = len(pl.slots)
		}
	}
	if maxSlots == 0 {
		return ""
	}
	stats := make([]welfordStats, maxSlots)
	for _, pl := range run {
		for sIdx, sl := range pl.slots {
			if stats[sIdx].label == "" {
				stats[sIdx].label = sl.label
				stats[sIdx].unit = sl.unit
			}
			stats[sIdx].add(sl.val)
		}
	}
	var parts []string
	for sIdx, st := range stats {
		if st.n < 2 || st.maxV == st.minV {
			continue
		}
		lbl := st.label
		if lbl == "" {
			lbl = fmt.Sprintf("v%d", sIdx+1)
		}
		parts = append(parts, fmt.Sprintf("%s=%s..%s%s (mean=%s%s)",
			lbl, formatCompactFloat(st.minV), formatCompactFloat(st.maxV), st.unit,
			formatCompactFloat(st.mean), st.unit))
		if len(parts) >= 3 {
			break
		}
	}
	return strings.Join(parts, ", ")
}

func formatCompactFloat(v float64) string {
	abs := math.Abs(v)
	if abs < 1e9 && math.Abs(v-math.Round(v)) < 1e-6 {
		return strconv.FormatInt(int64(math.Round(v)), 10)
	}
	if abs > 0 && abs < 1.0 {
		return strconv.FormatFloat(v, 'g', 3, 64)
	}
	if abs >= 1e9 {
		return strconv.FormatFloat(v, 'g', 4, 64)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

func isCodeDeclarationLine(trimmed string) bool {
	for _, pref := range []string{
		"package ", "import ", "func ", "type ", "struct ", "interface ",
		"class ", "def ", "async def ", "const ", "var ", "export ",
		"public ", "private ", "protected ", "fn ", "pub ", "impl ",
	} {
		if strings.HasPrefix(trimmed, pref) {
			return true
		}
	}
	return false
}

// maskLogTemplate converts one log line into a canonical structural template
// and extracts numeric measurement slots in a single linear pass (no regexes).
// Handles whitespace-delimited logs (syslog, nginx, klog, logfmt) AND compact
// JSON structured logs (slog, zap, zerolog, pino) without spaces after commas.
func maskLogTemplate(trimmed string) (string, []numSlot) {
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		return maskJSONLogTemplate(trimmed)
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	var slots []numSlot

	for idx, rawTok := range fields {
		if idx > 0 {
			b.WriteByte(' ')
		}
		if eq := strings.IndexByte(rawTok, '='); eq > 0 && eq < len(rawTok)-1 {
			k := rawTok[:eq]
			v := rawTok[eq+1:]
			normKey := strings.ToLower(strings.Trim(k, `"'[{,`))
			if discreteCodeKeys[normKey] {
				b.WriteString(rawTok)
				continue
			}
			b.WriteString(k)
			b.WriteByte('=')
			masked, sl, hasNum := maskTokenValue(v, normKey)
			b.WriteString(masked)
			if hasNum {
				slots = append(slots, sl)
			}
			continue
		}
		if colon := strings.IndexByte(rawTok, ':'); colon > 1 && colon < len(rawTok)-1 && rawTok[0] == '"' {
			k := rawTok[:colon]
			v := rawTok[colon+1:]
			normKey := strings.ToLower(strings.Trim(k, `"'[{,`))
			if discreteCodeKeys[normKey] {
				b.WriteString(rawTok)
				continue
			}
			b.WriteString(k)
			b.WriteByte(':')
			masked, sl, hasNum := maskTokenValue(v, normKey)
			b.WriteString(masked)
			if hasNum {
				slots = append(slots, sl)
			}
			continue
		}

		label := ""
		if idx > 0 && strings.HasSuffix(fields[idx-1], ":") {
			prevKey := strings.ToLower(strings.Trim(fields[idx-1], `"'[{,:`))
			if discreteCodeKeys[prevKey] {
				b.WriteString(rawTok)
				continue
			}
			label = prevKey
		}

		masked, sl, hasNum := maskTokenValue(rawTok, label)
		b.WriteString(masked)
		if hasNum {
			slots = append(slots, sl)
		}
	}
	return b.String(), slots
}

// maskJSONLogTemplate masks JSON structured log fields (including elements
// inside JSON arrays) in O(N) without JSON unmarshaling overhead while
// preserving discrete status/level/error keys.
func maskJSONLogTemplate(trimmed string) (string, []numSlot) {
	var b strings.Builder
	b.Grow(len(trimmed))
	var slots []numSlot

	n := len(trimmed)
	i := 0
	lastKey := ""
	expectVal := false
	arrayDepth := 0

	for i < n {
		c := trimmed[i]
		if c == '"' {
			j := i + 1
			for j < n {
				if trimmed[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if trimmed[j] == '"' {
					j++
					break
				}
				j++
			}
			tok := trimmed[i:j]
			k := j
			for k < n && (trimmed[k] == ' ' || trimmed[k] == '\t') {
				k++
			}
			if k < n && trimmed[k] == ':' {
				lastKey = strings.ToLower(strings.Trim(tok, `"`))
				expectVal = true
				b.WriteString(tok)
			} else if expectVal || arrayDepth > 0 {
				if discreteCodeKeys[lastKey] && arrayDepth == 0 {
					b.WriteString(tok)
				} else {
					masked, sl, hasNum := maskTokenValue(tok, lastKey)
					b.WriteString(masked)
					if hasNum {
						slots = append(slots, sl)
					}
				}
				if arrayDepth == 0 {
					expectVal = false
				}
			} else {
				b.WriteString(tok)
			}
			i = j
			continue
		}
		if (expectVal || arrayDepth > 0) && c != ':' && c != ' ' && c != '\t' && c != '{' && c != '[' && c != ',' && c != '}' && c != ']' {
			j := i
			for j < n && trimmed[j] != ',' && trimmed[j] != '}' && trimmed[j] != ']' && trimmed[j] != ' ' && trimmed[j] != '\t' {
				j++
			}
			tok := trimmed[i:j]
			if discreteCodeKeys[lastKey] && arrayDepth == 0 {
				b.WriteString(tok)
			} else {
				masked, sl, hasNum := maskTokenValue(tok, lastKey)
				b.WriteString(masked)
				if hasNum {
					slots = append(slots, sl)
				}
			}
			if arrayDepth == 0 {
				expectVal = false
			}
			i = j
			continue
		}
		switch c {
		case '[':
			arrayDepth++
			expectVal = false
		case ']':
			if arrayDepth > 0 {
				arrayDepth--
			}
			expectVal = false
		case ',', '}':
			if arrayDepth == 0 {
				expectVal = false
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), slots
}

func maskTokenValue(tok, label string) (string, numSlot, bool) {
	start := 0
	end := len(tok)
	for start < end && (tok[start] == '[' || tok[start] == '(' || tok[start] == '{' || tok[start] == '"' || tok[start] == '\'') {
		start++
	}
	for end > start && (tok[end-1] == ']' || tok[end-1] == ')' || tok[end-1] == '}' || tok[end-1] == '"' || tok[end-1] == '\'' || tok[end-1] == ',' || tok[end-1] == ';') {
		end--
	}
	if start >= end {
		return tok, numSlot{}, false
	}
	core := tok[start:end]
	prefix := tok[:start]
	suffix := tok[end:]

	if isTimestampToken(core) {
		return prefix + "<TS>" + suffix, numSlot{}, false
	}
	if isUUIDToken(core) {
		return prefix + "<UUID>" + suffix, numSlot{}, false
	}
	if isIPv4Token(core) {
		return prefix + "<IP>" + suffix, numSlot{}, false
	}
	if isHexIDToken(core) {
		return prefix + "<HEX>" + suffix, numSlot{}, false
	}
	// Pure unitless integers > 15 digits (e.g. 64-bit/512-bit snowflake/decimal IDs)
	// are identifiers, not continuous measurements — mask as <ID> so they cannot
	// overflow float64 variance math.
	if len(core) > 15 && isDigits(core) {
		return prefix + "<ID>" + suffix, numSlot{}, false
	}
	if val, unit, ok := parseNumberWithUnit(core); ok {
		return prefix + "<NUM>" + unit + suffix, numSlot{label: label, val: val, unit: unit}, true
	}
	return tok, numSlot{}, false
}

func isTimestampToken(s string) bool {
	if len(s) >= 10 && isDigits(s[0:4]) && (s[4] == '-' || s[4] == '/') && isDigits(s[5:7]) && s[7] == s[4] && isDigits(s[8:10]) {
		if len(s) == 10 {
			return true
		}
		if s[10] == 'T' || s[10] == 't' || s[10] == '_' {
			return len(s) >= 19 && isTimeToken(s[11:])
		}
	}
	return isTimeToken(s)
}

func isTimeToken(s string) bool {
	if len(s) < 8 || !isDigits(s[0:2]) || s[2] != ':' || !isDigits(s[3:5]) || s[5] != ':' || !isDigits(s[6:8]) {
		return false
	}
	for i := 8; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || c == '.' || c == ',' || c == 'Z' || c == 'z' || c == '+' || c == '-' || c == ':') {
			return false
		}
	}
	return true
}

func isUUIDToken(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

func isIPv4Token(s string) bool {
	host := s
	if colon := strings.LastIndexByte(s, ':'); colon > 0 {
		if isDigits(s[colon+1:]) && len(s[colon+1:]) > 0 && len(s[colon+1:]) <= 5 {
			host = s[:colon]
		}
	}
	dots := 0
	partLen := 0
	val := 0
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c == '.' {
			if partLen == 0 || val > 255 {
				return false
			}
			dots++
			partLen = 0
			val = 0
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		partLen++
		if partLen > 3 {
			return false
		}
		val = val*10 + int(c-'0')
	}
	return dots == 3 && partLen > 0 && val <= 255
}

func isHexIDToken(s string) bool {
	if len(s) >= 4 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
		for i := 2; i < len(s); i++ {
			if !isHexByte(s[i]) {
				return false
			}
		}
		return true
	}
	if len(s) < 8 {
		return false
	}
	hasDigit := false
	hasHexAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasHexAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasHexAlpha
}

func parseNumberWithUnit(s string) (float64, string, bool) {
	if len(s) == 0 {
		return 0, "", false
	}
	i := 0
	if s[i] == '-' || s[i] == '+' {
		i++
	}
	digits := 0
	dots := 0
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			i++
		} else if c == '.' && dots == 0 {
			dots++
			i++
		} else {
			break
		}
	}
	if digits == 0 {
		return 0, "", false
	}
	numStr := s[:i]
	unit := s[i:]
	if unit != "" && !isKnownUnit(unit) {
		return 0, "", false
	}
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > maxNumericSlotMag {
		return 0, "", false
	}
	return v, unit, true
}

func isKnownUnit(u string) bool {
	switch strings.ToLower(u) {
	case "ms", "us", "µs", "ns", "s", "m", "h", "%", "b", "kb", "mb", "gb", "tb", "kib", "mib", "gib", "bps", "kbps", "mbps", "tok/s":
		return true
	default:
		return false
	}
}

func isDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
