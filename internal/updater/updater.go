package updater

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/espresso20/ionmux/internal/config"
)

// Version is stamped at build time via -ldflags. For `go install ...@latest`,
// CurrentVersion() automatically falls back to runtime/debug.ReadBuildInfo().
var Version = "dev"

// LatestReleaseAPI is the GitHub Releases endpoint queried on explicit user request.
var LatestReleaseAPI = "https://api.github.com/repos/espresso20/ionmux/releases/latest"

var apiMu sync.RWMutex

const (
	defaultReleasesURL = "https://github.com/espresso20/ionmux/releases/latest"
	upgradeCommand     = "go install github.com/espresso20/ionmux/cmd/ionmux@latest"
)

var (
	validReleasePathRe = regexp.MustCompile(`^/espresso20/ionmux/releases(?:/tag/[A-Za-z0-9._-]+|/latest)?$`)
	gitDescribeRe      = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)-(\d+)-g[0-9a-f]{4,}(?:-dirty)?$`)
	updaterHTTPClient  = &http.Client{
		Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			IdleConnTimeout: 30 * time.Second,
			DialContext: (&net.Dialer{
				Timeout: 3 * time.Second,
				Control: config.SafeDialControl,
			}).DialContext,
		},
	}
)

// SetVersion updates the build version in a race-free way.
func SetVersion(v string) {
	apiMu.Lock()
	Version = v
	apiMu.Unlock()
}

// CurrentVersion resolves the running binary version from -ldflags first, then
// Go module build metadata (`go install ...@latest`), falling back to "dev".
func CurrentVersion() string {
	apiMu.RLock()
	v := strings.TrimSpace(Version)
	apiMu.RUnlock()
	if v != "" && v != "dev" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		mv := strings.TrimSpace(info.Main.Version)
		if mv != "" && mv != "(devel)" {
			return mv
		}
	}
	return "dev"
}

// CheckResult summarizes an on-demand GitHub Releases version check.
type CheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	AheadOfRelease  bool   `json:"ahead_of_release,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	Summary         string `json:"summary"`
	UpgradeCommand  string `json:"upgrade_command"`
}

// Check queries GitHub Releases for the latest ionmux tag and compares it against current.
// Only invoked on explicit user action (Config "Check Updates" or `ionmux update`).
func Check(ctx context.Context, current string) (CheckResult, error) {
	apiMu.RLock()
	endpoint := LatestReleaseAPI
	apiMu.RUnlock()
	return CheckEndpoint(ctx, current, endpoint)
}

// CheckEndpoint queries a specific GitHub-compatible releases JSON endpoint.
func CheckEndpoint(ctx context.Context, current, endpoint string) (CheckResult, error) {
	cur := strings.TrimSpace(current)
	if cur == "" || cur == "dev" {
		cur = CurrentVersion()
	}

	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CheckResult{CurrentVersion: cur}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ionmux/"+cur)

	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		return CheckResult{CurrentVersion: cur}, fmt.Errorf("could not reach GitHub Releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return CheckResult{
			CurrentVersion: cur,
			ReleaseURL:     defaultReleasesURL,
			Summary:        fmt.Sprintf("No published GitHub releases yet (running %s)", cur),
			UpgradeCommand: upgradeCommand,
		}, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		return CheckResult{CurrentVersion: cur}, fmt.Errorf("GitHub API rate limit reached (HTTP %d); try again shortly", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CheckResult{CurrentVersion: cur}, fmt.Errorf("GitHub Releases returned HTTP %d", resp.StatusCode)
	}

	var payload struct {
		TagName     string `json:"tag_name"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return CheckResult{CurrentVersion: cur}, fmt.Errorf("decode GitHub release response: %w", err)
	}

	latest := strings.TrimSpace(payload.TagName)
	if latest == "" {
		return CheckResult{CurrentVersion: cur}, fmt.Errorf("GitHub release response missing tag_name")
	}

	res := CheckResult{
		CurrentVersion: cur,
		LatestVersion:  latest,
		ReleaseURL:     sanitizeReleaseURL(payload.HTMLURL),
		PublishedAt:    strings.TrimSpace(payload.PublishedAt),
		UpgradeCommand: upgradeCommand,
	}

	cmpRes, ok := compareSemver(cur, latest)
	switch {
	case !ok:
		res.Summary = fmt.Sprintf("Running %s (latest release: %s)", cur, latest)
	case cmpRes < 0:
		res.UpdateAvailable = true
		res.Summary = fmt.Sprintf("Update available: %s -> %s", cur, latest)
	case cmpRes == 0:
		res.Summary = fmt.Sprintf("Up to date (%s)", cur)
	default:
		res.AheadOfRelease = true
		res.Summary = fmt.Sprintf("Up to date (%s, ahead of %s)", cur, latest)
	}
	return res, nil
}

// sanitizeReleaseURL strictly validates that the release URL points to
// https://github.com/espresso20/ionmux/releases/... with no query, fragment,
// or shell metacharacters.
func sanitizeReleaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\r\n\t\x00 &|^%<>\"'?#") {
		return defaultReleasesURL
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return defaultReleasesURL
	}
	if strings.Contains(u.Path, "..") || !validReleasePathRe.MatchString(u.Path) {
		return defaultReleasesURL
	}
	return u.String()
}

type semver struct {
	major       int
	minor       int
	patch       int
	pre         []string
	commitsPost int // >0 for `git describe` strings like v0.7.0-3-g9ab38e5
}

func parseSemver(v string) (semver, bool) {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if s == "" {
		return semver{}, false
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}

	var commitsPost int
	var preParts []string
	if m := gitDescribeRe.FindStringSubmatch(s); len(m) == 3 {
		s = m[1]
		commitsPost, _ = strconv.Atoi(m[2])
	} else {
		s = strings.TrimSuffix(s, "-dirty")
		if idx := strings.IndexByte(s, '-'); idx >= 0 {
			preStr := s[idx+1:]
			s = s[:idx]
			if preStr != "" {
				preParts = strings.Split(preStr, ".")
			}
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat := 0
	var err3 error
	if len(parts) == 3 {
		pat, err3 = strconv.Atoi(parts[2])
	}
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semver{}, false
	}
	return semver{major: maj, minor: min, patch: pat, pre: preParts, commitsPost: commitsPost}, true
}

func comparePrerelease(a, b []string) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	if len(a) == 0 {
		return 1 // final release > prerelease
	}
	if len(b) == 0 {
		return -1
	}
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] == b[i] {
			continue
		}
		ai, errA := strconv.Atoi(a[i])
		bi, errB := strconv.Atoi(b[i])
		switch {
		case errA == nil && errB == nil:
			return cmp.Compare(ai, bi)
		case errA == nil:
			return -1 // numeric identifiers have lower precedence than non-numeric
		case errB == nil:
			return 1
		default:
			return cmp.Compare(a[i], b[i])
		}
	}
	return cmp.Compare(len(a), len(b))
}

// compareSemver returns -1 if a < b, 0 if a == b, +1 if a > b.
func compareSemver(a, b string) (int, bool) {
	sa, okA := parseSemver(a)
	sb, okB := parseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	res := cmp.Or(
		cmp.Compare(sa.major, sb.major),
		cmp.Compare(sa.minor, sb.minor),
		cmp.Compare(sa.patch, sb.patch),
		comparePrerelease(sa.pre, sb.pre),
		cmp.Compare(sa.commitsPost, sb.commitsPost),
	)
	return res, true
}
