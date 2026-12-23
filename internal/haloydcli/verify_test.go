package haloydcli

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/proxywire"
)

func TestAPIHealthCheckRequestDefaultsToLocalhost(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(constants.EnvVarConfigDir, configDir)

	client, req, err := apiHealthCheckRequest()
	if err != nil {
		t.Fatalf("apiHealthCheckRequest() error = %v", err)
	}

	if req.URL.String() != "http://localhost/health" {
		t.Fatalf("request URL = %q, want http://localhost/health", req.URL.String())
	}
	if req.Method != http.MethodGet {
		t.Fatalf("method = %q, want GET", req.Method)
	}
	if client.Transport != nil {
		t.Fatalf("client.Transport = %T, want default transport", client.Transport)
	}
}

func TestAPIHealthCheckRequestUsesConfiguredAPIDomainViaLoopbackHTTPS(t *testing.T) {
	tests := []struct {
		name    string
		domain  string
		wantURL string
	}{
		{name: "domain", domain: "api.example.com", wantURL: "https://api.example.com/health"},
		{name: "uppercase domain", domain: "API.Example.COM", wantURL: "https://api.example.com/health"},
		{name: "scheme prefix stripped", domain: "https://api.example.com", wantURL: "https://api.example.com/health"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(constants.EnvVarConfigDir, configDir)

			cfg := &config.HaloydConfig{
				API: config.HaloydAPIConfig{Domain: tt.domain},
			}
			if err := config.SaveHaloydConfig(cfg, filepath.Join(configDir, constants.HaloydConfigFileName)); err != nil {
				t.Fatalf("SaveHaloydConfig() error = %v", err)
			}

			client, req, err := apiHealthCheckRequest()
			if err != nil {
				t.Fatalf("apiHealthCheckRequest() error = %v", err)
			}

			if req.URL.String() != tt.wantURL {
				t.Fatalf("request URL = %q, want %q", req.URL.String(), tt.wantURL)
			}
			if _, ok := client.Transport.(*http.Transport); !ok {
				t.Fatalf("client.Transport = %T, want *http.Transport", client.Transport)
			}
		})
	}
}

func TestAPIHealthCheckRequestTreatsLocalDomainsAsLocalhost(t *testing.T) {
	tests := []struct {
		name   string
		domain string
	}{
		{name: "localhost", domain: "localhost"},
		{name: "uppercase localhost", domain: "LOCALHOST"},
		{name: "ipv4 loopback", domain: "127.0.0.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(constants.EnvVarConfigDir, configDir)

			cfg := &config.HaloydConfig{
				API: config.HaloydAPIConfig{Domain: tt.domain},
			}
			if err := config.SaveHaloydConfig(cfg, filepath.Join(configDir, constants.HaloydConfigFileName)); err != nil {
				t.Fatalf("SaveHaloydConfig() error = %v", err)
			}

			client, req, err := apiHealthCheckRequest()
			if err != nil {
				t.Fatalf("apiHealthCheckRequest() error = %v", err)
			}

			if req.URL.Scheme != "http" {
				t.Fatalf("request URL = %q, want http scheme", req.URL.String())
			}
			if client.Transport != nil {
				t.Fatalf("client.Transport = %T, want default transport", client.Transport)
			}
		})
	}
}

func TestCheckProxyConfig(t *testing.T) {
	public := &proxywire.Snapshot{SchemaVersion: proxywire.SchemaVersion, APIDomain: "api.example.com"}
	private := &proxywire.Snapshot{SchemaVersion: proxywire.SchemaVersion}

	tests := []struct {
		name       string
		configured string
		written    *proxywire.Snapshot
		applied    *proxywire.Snapshot // nil means the proxy is down
		want       string
		passed     bool
	}{
		{"public domain applied", "API.example.com", public, public, "API domain api.example.com", true},
		{"domain removed and applied", "", private, private, "no public API domain", true},
		{"localhost is not a public domain", "localhost", private, private, "no public API domain", true},
		{"haloyd not restarted", "", public, public, "restart haloyd", false},
		{"proxy keeps the old route", "", private, public, "old routes may still be active", false},
		{"proxy down", "", private, nil, "could not get haloy-proxy status", false},
		{"no snapshot", "", nil, private, "no routing snapshot", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(constants.EnvVarConfigDir, configDir)
			cfg := &config.HaloydConfig{API: config.HaloydAPIConfig{Domain: tt.configured}}
			if err := config.SaveHaloydConfig(cfg, filepath.Join(configDir, constants.HaloydConfigFileName)); err != nil {
				t.Fatal(err)
			}

			// Short base dir: the unix socket path must stay under ~104 bytes.
			dataDir, err := os.MkdirTemp("", "haloy-v")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dataDir) })
			t.Setenv(constants.EnvVarDataDir, dataDir)
			proxyDir := filepath.Join(dataDir, constants.ProxyDir)
			if err := os.MkdirAll(proxyDir, constants.ModeDirPrivate); err != nil {
				t.Fatal(err)
			}
			if tt.written != nil {
				if err := proxywire.WriteSnapshotFile(filepath.Join(proxyDir, constants.ProxySnapshotFileName), tt.written); err != nil {
					t.Fatal(err)
				}
			}
			if tt.applied != nil {
				listener, err := net.Listen("unix", filepath.Join(proxyDir, constants.ProxySocketFileName))
				if err != nil {
					t.Fatal(err)
				}
				server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(proxywire.Status{ConfigHash: tt.applied.Hash()})
				})}
				go server.Serve(listener)
				t.Cleanup(func() { server.Close() })
			}

			got := checkProxyConfig()
			if got.passed != tt.passed || !strings.Contains(got.message, tt.want) {
				t.Errorf("checkProxyConfig() = %+v, want passed=%v and %q", got, tt.passed, tt.want)
			}
		})
	}
}
