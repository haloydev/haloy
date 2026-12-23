package haloy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/deploytypes"
	"github.com/haloydev/haloy/internal/logging"
	"github.com/stretchr/testify/require"
)

func TestDeploymentStreamResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry logging.LogEntry
		want  string
	}{
		{"success", logging.LogEntry{DeploymentID: "abc", IsDeploymentComplete: true, IsDeploymentSuccess: true}, ""},
		{"failure", logging.LogEntry{DeploymentID: "abc", IsDeploymentComplete: true, IsDeploymentFailed: true, Fields: map[string]any{"error": "conflict"}}, "conflict"},
		{"interrupted", logging.LogEntry{DeploymentID: "abc"}, "stream closed"},
		{"wrong ID", logging.LogEntry{DeploymentID: "def", IsDeploymentComplete: true, IsDeploymentSuccess: true}, "unexpected deployment ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, "data: ")
				json.NewEncoder(w).Encode(tc.entry)
			}))
			defer srv.Close()
			api, err := apiclient.New(srv.URL, "token")
			require.NoError(t, err)
			for _, quiet := range []bool{true, false} {
				err = waitForDeployment(t.Context(), api, "abc", "", quiet)
				if tc.want == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.want)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, waitForDeployment(ctx, api, "abc", "", true), context.Canceled)
		})
	}
}

func TestQuietDeploymentFailureSkipsHooks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("POST /v1/deploy", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })
	mux.HandleFunc("GET /v1/deploy/abc/logs", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `data: {"deploymentID":"abc","isDeploymentComplete":true,"isDeploymentFailed":true,"message":"certificate failure"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	target := targetWithServer(srv.URL)
	dir := t.TempDir()
	target.PostDeploy = []string{"touch marker"}
	err := deployTarget(t.Context(), target, config.DeployConfig{}, dir, "abc", "", true, apitypes.DomainPolicy{})
	require.ErrorContains(t, err, "certificate failure")
	require.NoFileExists(t, filepath.Join(dir, "marker"))
}

func TestRollbackPublicHostsPerTarget(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(apitypes.VersionResponse{Capabilities: []string{constants.CapabilityDomainPolicy}})
	})
	mux.HandleFunc("GET /v1/rollback/{app}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("app")
		target := config.TargetConfig{Name: name, Domains: []config.Domain{{Canonical: name + ".example.com"}}}
		json.NewEncoder(w).Encode(apitypes.RollbackTargetsResponse{Targets: []deploytypes.RollbackTarget{{DeploymentID: "old", RawDeployConfig: &config.DeployConfig{TargetConfig: target}}}})
	})
	requests := make(chan apitypes.RollbackRequest, 2)
	mux.HandleFunc("POST /v1/rollback", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.RollbackRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests <- req
		w.WriteHeader(202)
	})
	mux.HandleFunc("GET /v1/deploy/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: ")
		json.NewEncoder(w).Encode(logging.LogEntry{DeploymentID: r.PathValue("id"), IsDeploymentComplete: true, IsDeploymentSuccess: true})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "haloy.yaml")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "server: %s\napi_token: {value: token}\ntargets:\n  a: {image: nginx}\n  b: {image: nginx}\n", srv.URL), 0o600))
	cmd := RollbackAppCmd(&path, &appCmdFlags{})
	cmd.SetArgs([]string{"old", "--all", "--no-logs", "--allow-public-host", "A.example.com", "--allow-public-host", "b.example.com"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.Len(t, requests, 2)
	first, second := <-requests, <-requests
	require.NotEqual(t, first.NewDeploymentID, second.NewDeploymentID)
	for _, req := range []apitypes.RollbackRequest{first, second} {
		require.Equal(t, constants.DomainPolicyVersion, req.DomainPolicyVersion)
		require.Equal(t, []string{req.NewTargetConfig.Name + ".example.com"}, req.AllowPublicHosts)
	}
}
