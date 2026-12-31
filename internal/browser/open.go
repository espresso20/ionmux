package browser

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// NormalizeLoopbackAddr validates addr and normalizes wildcard binds (":7777",
// "0.0.0.0:7777", "[::]:7777") to "127.0.0.1:<port>" so the Swarm Monitor NEVER
// binds a non-loopback LAN interface. Non-loopback IPs/hosts are rejected.
func NormalizeLoopbackAddr(addr string) (string, error) {
	a := strings.TrimSpace(addr)
	if a == "" {
		return "127.0.0.1:7777", nil
	}
	host, portStr, err := net.SplitHostPort(a)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid port in %q", addr)
	}
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if h == "" || h == "0.0.0.0" || h == "::" || h == "*" {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
	}
	if h == "localhost" {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
	}
	if ip, ierr := netip.ParseAddr(h); ierr == nil {
		u := ip.Unmap().WithZone("")
		if u.IsUnspecified() {
			return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
		}
		if u.IsLoopback() {
			return net.JoinHostPort(u.String(), strconv.Itoa(port)), nil
		}
	}
	return "", fmt.Errorf("non-loopback listen address %q is not allowed (must be 127.0.0.1, ::1, or localhost)", addr)
}

// LoopbackURL builds a strictly loopback http://127.0.0.1:<port><path> URL from
// a listen address, rejecting non-loopback hosts so browser launches and probes
// can never target external or cloud-metadata hosts.
func LoopbackURL(addr, path string) (string, error) {
	norm, err := NormalizeLoopbackAddr(addr)
	if err != nil {
		return "", err
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return "http://" + norm + path, nil
}

// ValidateOpenURL ensures rawURL is a clean http/https URL with no control
// characters or whitespace before passing it to an OS browser launcher.
func ValidateOpenURL(rawURL string) (string, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "", fmt.Errorf("empty URL")
	}
	if strings.ContainsAny(s, "\r\n\t\x00 ") {
		return "", fmt.Errorf("URL contains disallowed whitespace or control characters")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("disallowed URL scheme %q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("URL missing hostname")
	}
	return u.String(), nil
}
