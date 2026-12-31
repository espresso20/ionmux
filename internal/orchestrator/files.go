package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/muxalgo"
	"github.com/espresso20/ionmux/internal/sysmon"
)

const (
	maxAttachedFiles        = 16
	defaultCompressMaxBytes = 16 * 1024
	hardCompressMaxBytes    = 64 * 1024
)

func isUNCOrDevicePath(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, `//`)
}

func isBlockedSensitivePath(candidate string, cfg config.Config) bool {
	low := strings.ToLower(filepath.ToSlash(candidate))
	base := strings.ToLower(filepath.Base(candidate))

	// Block virtual OS proc/sys/dev filesystems (/proc/self/environ leaks all env API keys).
	for _, sysPref := range []string{"/proc/", "/sys/", "/dev/"} {
		if strings.HasPrefix(low, sysPref) || low == strings.TrimSuffix(sysPref, "/") {
			return true
		}
	}

	// Block ionmux's own config, DB, logs, and cache paths even when overridden via env vars.
	selfPaths := []string{
		config.ConfigPath(),
		AgentMDPath(),
		modelCachePath(),
	}
	if evPath := EventLogPath(); evPath != "" {
		selfPaths = append(selfPaths, evPath, evPath+".1")
	}
	if cfg.DBPath != "" && cfg.DBPath != ":memory:" {
		selfPaths = append(selfPaths, cfg.DBPath, cfg.DBPath+"-wal", cfg.DBPath+"-shm")
	}
	for _, selfPath := range selfPaths {
		if selfPath == "" || selfPath == ":memory:" {
			continue
		}
		absSelf, err := filepath.Abs(selfPath)
		if err != nil {
			absSelf = filepath.Clean(selfPath)
		}
		if resSelf, err := filepath.EvalSymlinks(absSelf); err == nil {
			if absRes, aerr := filepath.Abs(resSelf); aerr == nil {
				resSelf = absRes
			}
			if strings.EqualFold(filepath.ToSlash(resSelf), filepath.ToSlash(candidate)) {
				return true
			}
		}
		if strings.EqualFold(filepath.ToSlash(absSelf), filepath.ToSlash(candidate)) {
			return true
		}
	}

	// Block .env / .envrc files anywhere (e.g. .env, .env.local, prod.env, .envrc) and private keys / credential files.
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") ||
		base == ".envrc" || strings.HasPrefix(base, ".envrc.") {
		return true
	}
	for _, secretExt := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx", ".ppk", ".tfvars", ".p8", ".ovpn"} {
		if strings.HasSuffix(base, secretExt) {
			return true
		}
	}
	for _, secretName := range []string{
		"claude_desktop_config.json",
		".pgpass",
		".my.cnf",
		".vault-token",
		"credentials.json",
		"credentials.tfrc.json",
		"application_default_credentials.json",
		"terraform.tfstate",
		"terraform.tfstate.backup",
		"kubeconfig",
		".s3cfg",
		".boto",
		"rclone.conf",
		".htpasswd",
		".dbshell",
		".yarnrc.yml",
	} {
		if base == secretName {
			return true
		}
	}
	if strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") ||
		strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_dsa") ||
		strings.HasSuffix(base, "_history") {
		return true
	}

	blockedSegments := []string{
		"/.ssh/", "/.aws/", "/.gnupg/", "/.kube/",
		"/.ionmux/", "/.config/gh/", "/.config/gcloud/", "/.config/op/", "/.azure/", "/.docker/",
		"/.local/share/keyrings/", "/.password-store/", "/.cargo/credentials", "/.git/config",
		"/.claude/", "/.claude.json", "/.gemini/", "/.codex/", "/.cursor/mcp.json",
		"/.m2/settings.xml", "/.gradle/gradle.properties",
		"/var/run/secrets/", "/library/keychains/",
		"/.npmrc", "/.netrc", "/.pypirc", "/.git-credentials",
		"/etc/shadow", "/etc/master.passwd",
	}
	for _, seg := range blockedSegments {
		if strings.Contains(low, seg) || strings.HasSuffix(low, strings.TrimSuffix(seg, "/")) {
			return true
		}
	}
	return false
}

func pathWithinRoot(candidate, root string) bool {
	c := filepath.Clean(candidate)
	r := filepath.Clean(root)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		c = strings.ToLower(c)
		r = strings.ToLower(r)
	}
	rel, err := filepath.Rel(r, c)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathWithinAllowedRoots(candidate string, roots []string, preEval bool) bool {
	if len(roots) == 0 {
		return true
	}
	for _, r := range roots {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		absRoot, err := filepath.Abs(config.ExpandHome(trimmed))
		if err != nil {
			continue
		}
		if preEval && pathWithinRoot(candidate, absRoot) {
			return true
		}
		evalRoot := absRoot
		if er, err := filepath.EvalSymlinks(absRoot); err == nil {
			evalRoot = er
		}
		if pathWithinRoot(candidate, evalRoot) {
			return true
		}
	}
	return false
}

func isBinaryContent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
		// Trim at most 3 trailing bytes if a valid multibyte UTF-8 rune straddles offset 8192.
		for k := 1; k <= 3 && k <= len(sample); k++ {
			if utf8.RuneStart(sample[len(sample)-k]) {
				if !utf8.FullRune(sample[len(sample)-k:]) {
					sample = sample[:len(sample)-k]
				}
				break
			}
		}
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	return !utf8.Valid(sample)
}

func validateLocalFilePath(clean string, cfg config.Config) (string, error) {
	// Reject Windows UNC/device paths before any filesystem call (prevents SMB NTLM leaks).
	if isUNCOrDevicePath(clean) {
		return "", fmt.Errorf("access denied: network/device path not allowed: %s", clean)
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", fmt.Errorf("resolve local file %s: %w", clean, err)
	}
	// Check sensitive paths and allowed_roots BEFORE EvalSymlinks to avoid existence oracles.
	if isBlockedSensitivePath(abs, cfg) {
		return "", fmt.Errorf("access denied for sensitive path: %s", clean)
	}
	if len(cfg.AllowedRoots) > 0 && !pathWithinAllowedRoots(abs, cfg.AllowedRoots, true) {
		return "", fmt.Errorf("access denied: path %s is outside configured allowed_roots", clean)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve local file %s: %w", clean, err)
	}
	if absRes, aerr := filepath.Abs(resolved); aerr == nil {
		resolved = absRes
	}
	if isUNCOrDevicePath(resolved) || isBlockedSensitivePath(resolved, cfg) {
		return "", fmt.Errorf("access denied for sensitive path: %s", clean)
	}
	if !pathWithinAllowedRoots(resolved, cfg.AllowedRoots, false) {
		return "", fmt.Errorf("access denied: path %s is outside configured allowed_roots", clean)
	}
	return resolved, nil
}

func isBelowBudgetLogCandidate(filename string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case ".log", ".out", ".err", ".txt", ".jsonl", ".ndjson", "":
		return true
	default:
		// Never alter code, config, CSV, JSON, Markdown, or SQL files when they
		// already fit verbatim inside fileBudget.
		return false
	}
}

func trimExpandedBlocksToBudget(blocks string, budget int) string {
	if len(blocks) <= budget {
		return blocks
	}
	// Split on expanded block markers so we only emit whole, syntactically intact blocks.
	var parts []string
	cur := blocks
	for len(cur) > 0 {
		nextGo := strings.Index(cur[1:], "\n// [EXPANDED lines ")
		nextPy := strings.Index(cur[1:], "\n# [EXPANDED lines ")
		splitAt := -1
		if nextGo >= 0 {
			splitAt = nextGo + 1
		}
		if nextPy >= 0 && (splitAt < 0 || nextPy+1 < splitAt) {
			splitAt = nextPy + 1
		}
		if splitAt < 0 {
			parts = append(parts, cur)
			break
		}
		parts = append(parts, strings.TrimRight(cur[:splitAt], "\n"))
		cur = strings.TrimLeft(cur[splitAt:], "\n")
	}
	var out strings.Builder
	for _, p := range parts {
		need := len(p)
		if out.Len() > 0 {
			need += 2
		}
		if out.Len()+need > budget {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(p)
	}
	return out.String()
}

type attachedFilesResult struct {
	UserPrompt      string
	CleanContent    string
	FilesLoaded     []string
	RawBytesRead    int
	BytesLoaded     int
	CompressionMode string
	RedactedSecrets int
}

func attachLocalFiles(prompt string, paths []string, cfg config.Config) (string, []string, int, error) {
	res, err := attachLocalFilesBudgeted(prompt, paths, cfg, 0, false)
	if err != nil {
		return "", nil, 0, err
	}
	return res.UserPrompt, res.FilesLoaded, res.BytesLoaded, nil
}

func attachLocalFilesBudgeted(prompt string, paths []string, cfg config.Config, overrideTotalBudget int, redactAll bool) (attachedFilesResult, error) {
	if len(paths) == 0 {
		return attachedFilesResult{UserPrompt: prompt}, nil
	}
	_, hwMaxBytes, _ := sysmon.HardwareProfile()
	maxBytes := hwMaxBytes
	maxTotalBytes := hwMaxBytes * 2
	if maxTotalBytes < 64*1024 {
		maxTotalBytes = 64 * 1024
	}
	if overrideTotalBudget > 0 {
		maxTotalBytes = overrideTotalBudget
		if maxBytes > overrideTotalBudget {
			maxBytes = overrideTotalBudget
		}
	}
	// Cap raw disk read to 4x hwMaxBytes (max 2 MiB) so huge files can still be
	// log-compressed or two-zone folded into tight budgets without OOMing.
	readCap := int64(hwMaxBytes) * 4
	if readCap < 512*1024 {
		readCap = 512 * 1024
	}
	if readCap > 2*1024*1024 {
		readCap = 2 * 1024 * 1024
	}

	type pendingFocus struct {
		clean  string
		blocks string
	}
	var b strings.Builder
	var pendingFocused []pendingFocus
	var loaded []string
	seenResolved := map[string]bool{}
	prefixBytes := 0
	rawBytesRead := 0
	redactedCount := 0
	modesUsed := map[string]bool{}

	// Sort canonically so [a.go, b.go] and [b.go, a.go] produce identical token-0
	// prefixes and hit MLX / vLLM / SGLang prefix KV caches.
	canonPaths := muxalgo.CanonicalFilePaths(paths)
	for fileIdx, clean := range canonPaths {
		if len(loaded) >= maxAttachedFiles {
			return attachedFilesResult{}, fmt.Errorf("too many attached files (max %d)", maxAttachedFiles)
		}
		resolved, err := validateLocalFilePath(clean, cfg)
		if err != nil {
			return attachedFilesResult{}, err
		}
		if seenResolved[resolved] {
			continue
		}
		seenResolved[resolved] = true
		// Pre-open Lstat rejects symlinks, directories, and FIFOs BEFORE Open can block.
		preInfo, preErr := os.Lstat(resolved)
		if preErr != nil || !preInfo.Mode().IsRegular() {
			return attachedFilesResult{}, fmt.Errorf("not a regular file: %s", clean)
		}
		// Open via os.OpenRoot and verify os.SameFile to eliminate same-dir symlink-swap TOCTOU.
		root, err := os.OpenRoot(filepath.Dir(resolved))
		if err != nil {
			return attachedFilesResult{}, fmt.Errorf("open parent dir for %s: %w", clean, err)
		}
		f, err := root.Open(filepath.Base(resolved))
		_ = root.Close()
		if err != nil {
			return attachedFilesResult{}, fmt.Errorf("open local file %s: %w", clean, err)
		}
		info, serr := f.Stat()
		if serr != nil || !info.Mode().IsRegular() || !os.SameFile(preInfo, info) {
			_ = f.Close()
			return attachedFilesResult{}, fmt.Errorf("not a regular file: %s", clean)
		}
		data, rerr := io.ReadAll(io.LimitReader(f, readCap))
		_ = f.Close()
		if rerr != nil {
			return attachedFilesResult{}, fmt.Errorf("read local file %s: %w", clean, rerr)
		}
		if isBinaryContent(data) {
			return attachedFilesResult{}, fmt.Errorf("binary file not supported: %s", clean)
		}
		text := string(data)
		rawBytesRead += len(text)

		// Scrub PEM private keys BEFORE folding/pruning so base64 key material
		// never receives high Shannon-entropy retention scores.
		if pemPrivateKeyRe.MatchString(text) {
			n := len(pemPrivateKeyRe.FindAllStringIndex(text, -1))
			text = pemPrivateKeyRe.ReplaceAllString(text, "[REDACTED_PRIVATE_KEY]")
			redactedCount += n
		}
		if redactAll {
			scrubbed, n := scrubSecretsWithCount(text)
			text = scrubbed
			redactedCount += n
		}

		// Account for per-file framing header so CleanContent never exceeds maxTotalBytes,
		// and split overrideTotalBudget fairly across remaining files for multi-file compression.
		fileHdr := fmt.Sprintf("\n--- FILE: %s ---\n", clean)
		frameBytes := len(fileHdr) + 1
		if len(loaded) == 0 {
			frameBytes-- // leading newline trimmed by CleanContent
		}
		remainingPrefix := maxTotalBytes - prefixBytes - frameBytes
		if remainingPrefix <= 0 {
			return attachedFilesResult{}, fmt.Errorf("attached files exceeded total byte budget (%d bytes)", maxTotalBytes)
		}
		fileBudget := maxBytes
		if overrideTotalBudget > 0 {
			remainingFiles := max(1, len(canonPaths)-fileIdx)
			if remainingFiles > 1 {
				// Reserve framing room for the remaining files so file 1 never starves files 2..N.
				estFutureFrames := (remainingFiles - 1) * 48
				sharePool := remainingPrefix - estFutureFrames
				if sharePool < 256*remainingFiles {
					sharePool = remainingPrefix
				}
				perFileShare := sharePool / remainingFiles
				if perFileShare < 256 {
					perFileShare = min(256, remainingPrefix)
				}
				if fileBudget > perFileShare {
					fileBudget = perFileShare
				}
			}
		}
		if fileBudget > remainingPrefix {
			fileBudget = remainingPrefix
		}
		fileMode := "raw"
		// Fast path for high-redundancy structured logs (>=8 KiB, >=3x collapse):
		// only triggers below fileBudget for log/text files (never alters code/data tables).
		if isBelowBudgetLogCandidate(clean) {
			if compLog, _, compressed := muxalgo.TryCompressRepetitiveLog(text, fileBudget); compressed {
				text = compLog
				fileMode = "log_compress"
			}
		}
		if len(text) > fileBudget {
			// Two-zone prefix-stable code folding: Zone 1 (frozen skeleton) stays in
			// the token-0 file prefix so parallel tasks share MLX/vLLM KV caches;
			// Zone 2 (submodular query-relevant function bodies) is packed AFTER the
			// Zone 1 loop so prefixBytes + focusedBytes strictly obeys maxTotalBytes.
			if fr := muxalgo.FoldCodeTwoZone(clean, text, prompt, fileBudget); fr.UsedFolding {
				text = fr.PrefixSkeleton
				fileMode = "code_fold"
				if fr.FocusedBlocks != "" {
					pendingFocused = append(pendingFocused, pendingFocus{clean: clean, blocks: fr.FocusedBlocks})
				}
			} else {
				text, _ = muxalgo.PruneByInformationDensity(text, fileBudget)
				fileMode = "entropy_prune"
			}
		}
		if len(text) > remainingPrefix {
			cut := remainingPrefix
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut]
		}
		modesUsed[fileMode] = true
		prefixBytes += frameBytes + len(text)
		loaded = append(loaded, clean)
		b.WriteString(fileHdr)
		b.WriteString(text)
		b.WriteByte('\n')
	}

	// Pack Zone 2 focused expansions strictly inside remaining maxTotalBytes headroom.
	focusedBytes := 0
	if len(pendingFocused) > 0 && prefixBytes < maxTotalBytes {
		remainingFocus := maxTotalBytes - prefixBytes
		for _, pf := range pendingFocused {
			hdr := fmt.Sprintf("\n--- FOCUSED BLOCKS: %s ---\n", pf.clean)
			avail := remainingFocus - len(hdr) - 1
			if avail < 128 {
				break
			}
			blocks := trimExpandedBlocksToBudget(pf.blocks, avail)
			if blocks == "" {
				continue
			}
			b.WriteString(hdr)
			b.WriteString(blocks)
			b.WriteByte('\n')
			used := len(hdr) + len(blocks) + 1
			focusedBytes += used
			remainingFocus -= used
		}
	}

	cleanContent := strings.TrimSpace(b.String())
	userPrompt := "Attached local files:\n" + cleanContent + "\n\n--- TASK ---\n" + prompt

	modeSummary := "raw"
	switch {
	case len(modesUsed) == 1:
		for k := range modesUsed {
			modeSummary = k
		}
	case len(modesUsed) > 1:
		for _, pref := range []string{"log_compress", "code_fold", "entropy_prune"} {
			if modesUsed[pref] {
				modeSummary = "mixed:" + pref
				break
			}
		}
	}

	return attachedFilesResult{
		UserPrompt:      userPrompt,
		CleanContent:    cleanContent,
		FilesLoaded:     loaded,
		RawBytesRead:    rawBytesRead,
		BytesLoaded:     prefixBytes + focusedBytes,
		CompressionMode: modeSummary,
		RedactedSecrets: redactedCount,
	}, nil
}

// CompressFiles runs ionmux's zero-GPU deterministic compression pipeline
// (log template folding, two-zone code folding, or entropy pruning) under a
// strict cloud-safe byte cap (16 KiB default, 64 KiB max) with secret redaction
// so a frontier cloud orchestrator can inspect large local files or logs without
// paying for raw boilerplate or calling a local LLM.
func (o *Orchestrator) CompressFiles(_ context.Context, paths []string, focus string, maxBytes int) (LocalSubtaskResult, error) {
	if len(paths) == 0 {
		return LocalSubtaskResult{}, fmt.Errorf("file_paths is required")
	}
	budget := maxBytes
	if budget <= 0 {
		budget = defaultCompressMaxBytes
	}
	if budget < 1024 {
		budget = 1024
	}
	if budget > hardCompressMaxBytes {
		budget = hardCompressMaxBytes
	}

	start := time.Now()
	att, err := attachLocalFilesBudgeted(strings.TrimSpace(focus), paths, o.Config(), budget, true)
	if err != nil {
		return LocalSubtaskResult{}, err
	}
	savedTokens := 0
	if att.RawBytesRead > len(att.CleanContent) {
		savedTokens = (att.RawBytesRead - len(att.CleanContent)) / 4
	}
	return LocalSubtaskResult{
		Model:               "ionmux:compress",
		Tier:                "compress",
		WorkerPool:          "cpu-compress",
		Content:             att.CleanContent,
		FinishReason:        "stop",
		LatencyMs:           time.Since(start).Milliseconds(),
		FilesLoaded:         att.FilesLoaded,
		BytesLoaded:         len(att.CleanContent),
		RawBytesRead:        att.RawBytesRead,
		CompressionMode:     att.CompressionMode,
		RedactedSecrets:     att.RedactedSecrets,
		EstCloudTokensSaved: savedTokens,
	}, nil
}
