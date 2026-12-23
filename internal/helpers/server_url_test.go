package helpers

import "testing"

func TestServerURLNormalizeAndBuild(t *testing.T) {
	tests := []struct {
		raw        string
		normalized string
		built      string
		localhost  bool
	}{
		{"haloy.example.com", "haloy.example.com", "https://haloy.example.com", false},
		{"https://haloy.example.com", "haloy.example.com", "https://haloy.example.com", false},
		{"https://haloy.example.com/path", "haloy.example.com", "https://haloy.example.com", false},
		{"box.tailnet.ts.net:8443", "box.tailnet.ts.net:8443", "https://box.tailnet.ts.net:8443", false},
		{"10.0.0.1:9922", "10.0.0.1:9922", "https://10.0.0.1:9922", false},
		{"http://10.0.0.1:9922", "http://10.0.0.1:9922", "http://10.0.0.1:9922", false},
		{"HTTP://10.0.0.1:9922/", "http://10.0.0.1:9922", "http://10.0.0.1:9922", false},
		{"http://[fd00::1]:9922", "http://[fd00::1]:9922", "http://[fd00::1]:9922", false},
		{"localhost", "localhost", "http://localhost", true},
		{"http://localhost", "localhost", "http://localhost", true},
		{"https://localhost", "localhost", "http://localhost", true},
		{"localhost:9922", "localhost:9922", "http://localhost:9922", true},
		{"http://127.0.0.1:9922", "127.0.0.1:9922", "http://127.0.0.1:9922", true},
		{"http://[::1]:9922", "[::1]:9922", "http://[::1]:9922", true},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := NormalizeServerURL(tt.raw)
			if err != nil {
				t.Fatalf("NormalizeServerURL() error = %v", err)
			}
			if got != tt.normalized {
				t.Errorf("NormalizeServerURL() = %q, want %q", got, tt.normalized)
			}
			if again, err := NormalizeServerURL(got); err != nil || again != got {
				t.Errorf("normalizing twice = %q, %v; want %q", again, err, got)
			}
			if built := BuildServerURL(got); built != tt.built {
				t.Errorf("BuildServerURL() = %q, want %q", built, tt.built)
			}
			if local := IsLocalhost(tt.raw); local != tt.localhost {
				t.Errorf("IsLocalhost() = %v, want %v", local, tt.localhost)
			}
		})
	}

	for _, raw := range []string{"ftp://haloy.example.com", "ssh://haloy.example.com"} {
		if got, err := NormalizeServerURL(raw); err == nil {
			t.Errorf("NormalizeServerURL(%q) = %q, want error", raw, got)
		}
	}
}

func TestValidateServerAddress(t *testing.T) {
	valid := []string{
		"haloy.example.com",
		"box.tailnet.ts.net:8443",
		"localhost",
		"localhost:9922",
		"127.0.0.1",
		"192.168.1.100",
		"203.0.113.10:8443",
		"[fd00::1]",
		"[fd00::1]:9922",
		"http://10.0.0.1:9922",
		"http://100.101.102.103:9922",
		"http://[fd00::1]:9922",
		"http://box.internal.example.com:9922",
	}
	for _, address := range valid {
		if err := ValidateServerAddress(address); err != nil {
			t.Errorf("ValidateServerAddress(%q) error = %v", address, err)
		}
	}

	invalid := []string{
		"",
		"http://",
		"example",
		"haloy.example.com:",
		"haloy.example.com:0",
		"haloy.example.com:70000",
		"haloy.example.com:http",
		"fd00::1",
		"http://203.0.113.10:9922",
		"http://0.0.0.0:9922",
		"http://[2001:db8::1]:9922",
	}
	for _, address := range invalid {
		if err := ValidateServerAddress(address); err == nil {
			t.Errorf("ValidateServerAddress(%q) = nil, want error", address)
		}
	}
}

func TestRequirePrivateAddr(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1:80", "[::1]:80", "10.0.0.1:9922", "172.16.0.1:9922", "192.168.1.1:9922",
		"100.64.0.1:9922", "100.127.255.254:9922", "[fd7a:115c:a1e0::1]:9922", "[::ffff:10.0.0.1]:9922",
	} {
		if err := RequirePrivateAddr("tcp", address, nil); err != nil {
			t.Errorf("RequirePrivateAddr(%q) error = %v", address, err)
		}
	}
	for _, address := range []string{
		"203.0.113.10:80", "100.63.255.255:80", "100.128.0.1:80", "172.32.0.1:80", "0.0.0.0:80",
		"[2001:db8::1]:80", "[::ffff:203.0.113.10]:80", "not-an-address",
	} {
		if err := RequirePrivateAddr("tcp", address, nil); err == nil {
			t.Errorf("RequirePrivateAddr(%q) = nil, want error", address)
		}
	}
}
