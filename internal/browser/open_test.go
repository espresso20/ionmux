package browser

import "testing"

func TestLoopbackURL(t *testing.T) {
	cases := []struct {
		addr string
		hash string
		want string
	}{
		{"", "", "http://127.0.0.1:7777"},
		{"127.0.0.1:7777", "#swarm", "http://127.0.0.1:7777/#swarm"},
		{":7777", "/#swarm", "http://127.0.0.1:7777/#swarm"},
		{"0.0.0.0:8080", "#swarm", "http://127.0.0.1:8080/#swarm"},
		{"[::]:9000", "", "http://127.0.0.1:9000"},
		{"[::1]:7777", "#swarm", "http://[::1]:7777/#swarm"},
	}
	for _, tc := range cases {
		got, err := LoopbackURL(tc.addr, tc.hash)
		if err != nil {
			t.Fatalf("LoopbackURL(%q, %q) unexpected error: %v", tc.addr, tc.hash, err)
		}
		if got != tc.want {
			t.Fatalf("LoopbackURL(%q, %q) = %q, want %q", tc.addr, tc.hash, got, tc.want)
		}
	}
	for _, bad := range []string{"invalid", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:abc", "192.168.1.5:7777", "evil.com:7777"} {
		if _, err := LoopbackURL(bad, ""); err == nil {
			t.Fatalf("expected error for invalid/non-loopback addr %q", bad)
		}
	}
}

func TestNormalizeLoopbackAddr(t *testing.T) {
	good := []struct {
		in   string
		want string
	}{
		{"", "127.0.0.1:7777"},
		{":7777", "127.0.0.1:7777"},
		{"0.0.0.0:7777", "127.0.0.1:7777"},
		{"[::]:8080", "127.0.0.1:8080"},
		{"localhost:9000", "127.0.0.1:9000"},
		{"[::1]:7777", "[::1]:7777"},
		{"127.0.0.2:7777", "127.0.0.2:7777"},
	}
	for _, tc := range good {
		got, err := NormalizeLoopbackAddr(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeLoopbackAddr(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"192.168.1.5:7777", "10.0.0.1:7777", "example.com:7777", "127.0.0.1:0", "bad"} {
		if got, err := NormalizeLoopbackAddr(bad); err == nil {
			t.Fatalf("NormalizeLoopbackAddr(%q) = %q, expected error", bad, got)
		}
	}
}

func TestValidateOpenURL(t *testing.T) {
	good := []string{
		"http://127.0.0.1:7777",
		"http://127.0.0.1:7777/#swarm",
		"https://github.com/espresso20/ionmux/releases/latest",
	}
	for _, u := range good {
		if _, err := ValidateOpenURL(u); err != nil {
			t.Fatalf("ValidateOpenURL(%q) unexpected error: %v", u, err)
		}
	}
	bad := []string{
		"",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://127.0.0.1:7777 & calc.exe",
		"http://127.0.0.1:7777\r\nX-Inject: 1",
		"http:///no-host",
	}
	for _, u := range bad {
		if _, err := ValidateOpenURL(u); err == nil {
			t.Fatalf("ValidateOpenURL(%q) should fail", u)
		}
	}
}
