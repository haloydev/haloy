package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/proxywire"
)

// A proxy without generation metadata normalizes to the legacy generation;
// whether that satisfies the current build depends on the required
// generation, so the expectation is derived rather than hardcoded.
func TestHandleVersionNormalizesLegacyProxyGeneration(t *testing.T) {
	s := &APIServer{}
	s.SetProxyStatusFunc(func(_ context.Context) (*proxywire.Status, error) {
		return &proxywire.Status{
			Version:       "v0.1.0-beta.66",
			SchemaVersion: proxywire.SchemaVersion,
		}, nil
	})

	rr := httptest.NewRecorder()
	s.handleVersion().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/version", nil))

	var response apitypes.VersionResponse
	if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.ProxyGeneration != proxywire.LegacyProxyGeneration {
		t.Fatalf("proxy generation = %d, want %d", response.ProxyGeneration, proxywire.LegacyProxyGeneration)
	}
	wantCompatible := proxywire.LegacyProxyGeneration >= proxywire.ProxyGeneration
	if response.ProxyCompatible == nil || *response.ProxyCompatible != wantCompatible {
		t.Fatalf("legacy proxy compatibility = %v, want %v", response.ProxyCompatible, wantCompatible)
	}
	if response.RequiredProxyGeneration != proxywire.ProxyGeneration {
		t.Fatalf("required proxy generation = %d, want %d", response.RequiredProxyGeneration, proxywire.ProxyGeneration)
	}
}

func TestHandleVersionReportsIncompatibleSchema(t *testing.T) {
	s := &APIServer{}
	s.SetProxyStatusFunc(func(_ context.Context) (*proxywire.Status, error) {
		return &proxywire.Status{
			Version:       "old",
			Generation:    proxywire.ProxyGeneration,
			SchemaVersion: proxywire.SchemaVersion - 1,
		}, nil
	})

	rr := httptest.NewRecorder()
	s.handleVersion().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/version", nil))

	var response apitypes.VersionResponse
	if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.ProxyCompatible == nil || *response.ProxyCompatible {
		t.Fatalf("proxy compatibility = %v, want false", response.ProxyCompatible)
	}
}

func TestHandleVersionOmitsCompatibilityWhenProxyUnavailable(t *testing.T) {
	s := &APIServer{}
	rr := httptest.NewRecorder()
	s.handleVersion().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/version", nil))

	var response apitypes.VersionResponse
	if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.ProxyCompatible != nil {
		t.Fatalf("proxy compatibility = %v, want nil", response.ProxyCompatible)
	}
	if response.RequiredProxySchemaVersion != proxywire.SchemaVersion {
		t.Fatalf("required schema = %d, want %d", response.RequiredProxySchemaVersion, proxywire.SchemaVersion)
	}
}

func TestClientAuthCapabilityRequiresCompatibleProxy(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status *proxywire.Status
		want   bool
	}{
		{"unavailable", nil, false},
		{"old schema", &proxywire.Status{Generation: proxywire.ProxyGeneration, SchemaVersion: 1}, false},
		{"old generation", &proxywire.Status{Generation: proxywire.ProxyGeneration - 1, SchemaVersion: proxywire.SchemaVersion}, false},
		{"current", &proxywire.Status{Generation: proxywire.ProxyGeneration, SchemaVersion: proxywire.SchemaVersion}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &APIServer{}
			if tt.status != nil {
				s.SetProxyStatusFunc(func(context.Context) (*proxywire.Status, error) { return tt.status, nil })
			}
			rr := httptest.NewRecorder()
			s.handleVersion().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/version", nil))
			var response apitypes.VersionResponse
			if err := json.NewDecoder(rr.Body).Decode(&response); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(response.Capabilities, constants.CapabilityClientAuth) != tt.want {
				t.Fatalf("capabilities = %v, want domain client authentication = %v", response.Capabilities, tt.want)
			}
		})
	}
}
