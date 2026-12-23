package config

import (
	"path/filepath"
	"testing"
)

func TestPublicAPIDomain(t *testing.T) {
	var missing *HaloydConfig
	if got := missing.PublicAPIDomain(); got != "" {
		t.Errorf("nil config: PublicAPIDomain() = %q, want empty", got)
	}
	for domain, want := range map[string]string{
		"":                "",
		"localhost":       "",
		"LOCALHOST":       "",
		"127.0.0.1":       "",
		"api.example.com": "api.example.com",
	} {
		cfg := &HaloydConfig{API: HaloydAPIConfig{Domain: domain}}
		if got := cfg.PublicAPIDomain(); got != want {
			t.Errorf("PublicAPIDomain() with domain %q = %q, want %q", domain, got, want)
		}
	}
}

func TestAPIListenValidation(t *testing.T) {
	for listen, wantAddr := range map[string]string{
		"":              "",
		"10.0.0.1":      "10.0.0.1:9922",
		"100.101.102.3": "100.101.102.3:9922",
		"fd00::1":       "[fd00::1]:9922",
	} {
		cfg := &HaloydConfig{API: HaloydAPIConfig{Listen: listen}}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate() with listen %q error = %v", listen, err)
		}
		if got := cfg.PrivateAPIAddr(); got != wantAddr {
			t.Errorf("PrivateAPIAddr() with listen %q = %q, want %q", listen, got, wantAddr)
		}
	}
	for _, listen := range []string{
		"0.0.0.0", "::", "127.0.0.1", "::1", "203.0.113.10", "2001:db8::1",
		"169.254.1.1", "fe80::1", "10.0.0.1:9922", "vpn.example.com",
	} {
		cfg := &HaloydConfig{API: HaloydAPIConfig{Listen: listen}}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate() with listen %q = nil, want error", listen)
		}
	}
}

func TestAPIListenRoundTrip(t *testing.T) {
	for _, listen := range []string{"10.0.0.1", "fd00::1"} {
		path := filepath.Join(t.TempDir(), "haloyd.yaml")
		if err := SaveHaloydConfig(&HaloydConfig{API: HaloydAPIConfig{Listen: listen}}, path); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadHaloydConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.API.Listen != listen {
			t.Errorf("Listen = %q, want %q", loaded.API.Listen, listen)
		}
	}
}
