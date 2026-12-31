package updater

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"v0.6.1", "v0.7.0", -1, true},
		{"v0.7.0", "v0.7.0", 0, true},
		{"v0.7.0", "v0.6.1", 1, true},
		{"v0.7.0-rc1", "v0.7.0", -1, true},
		{"v0.7.0-rc1", "v0.7.0-rc2", -1, true},
		{"v0.7.0-3-g9ab38e5", "v0.7.0", 1, true},
		{"v0.7.0-3-g9ab38e5-dirty", "v0.7.0", 1, true},
		{"v0.7.0-dirty", "v0.7.0", 0, true},
		{"v0.10.0", "v0.9.9", 1, true},
		{"dev", "v0.7.0", 0, false},
	}
	for _, tc := range cases {
		got, ok := compareSemver(tc.a, tc.b)
		if ok != tc.ok || got != tc.want {
			t.Errorf("compareSemver(%q, %q) = (%d, %v), want (%d, %v)", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckUpdateSanitizesSpoofedAndShellInjectionURLs(t *testing.T) {
	for _, badURL := range []string{
		"https://evil.example/phish",
		"https://github.com/espresso20/ionmux/releases/tag/v0.8.0&calc.exe",
		"https://github.com/espresso20/ionmux/releases/tag/v0.8.0?x=1",
		"https://github.com/espresso20/ionmux/releases/tag/..evil",
		"javascript:alert(1)",
	} {
		if got := sanitizeReleaseURL(badURL); got != defaultReleasesURL {
			t.Fatalf("sanitizeReleaseURL(%q) = %q, want %q", badURL, got, defaultReleasesURL)
		}
	}
	good := "https://github.com/espresso20/ionmux/releases/tag/v0.8.0"
	if got := sanitizeReleaseURL(good); got != good {
		t.Fatalf("sanitizeReleaseURL(%q) = %q, want unchanged", good, got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v0.8.0","html_url":"https://github.com/espresso20/ionmux/releases/tag/v0.8.0&calc.exe","published_at":"2026-12-30T00:00:00Z"}`)
	}))
	defer srv.Close()

	res, err := CheckEndpoint(context.Background(), "v0.7.0", srv.URL)
	if err != nil {
		t.Fatalf("CheckEndpoint failed: %v", err)
	}
	if !res.UpdateAvailable || res.LatestVersion != "v0.8.0" {
		t.Fatalf("expected update available v0.8.0, got %+v", res)
	}
	if res.ReleaseURL != defaultReleasesURL {
		t.Fatalf("expected shell-metacharacter URL sanitized to defaultReleasesURL, got %q", res.ReleaseURL)
	}

	ahead, err := CheckEndpoint(context.Background(), "v0.9.0", srv.URL)
	if err != nil || ahead.UpdateAvailable || !ahead.AheadOfRelease || !strings.Contains(ahead.Summary, "ahead") {
		t.Fatalf("expected ahead_of_release=true, got %+v err=%v", ahead, err)
	}
}
