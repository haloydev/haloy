package haloy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/deploytypes"
	"github.com/stretchr/testify/require"
)

func TestDeploySnapshotsClientCAForRollback(t *testing.T) {
	ca, err := os.ReadFile("../configloader/testdata/client-ca.pem")
	require.NoError(t, err)
	var deploy apitypes.DeployRequest
	var rollback apitypes.RollbackRequest
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(apitypes.VersionResponse{Capabilities: []string{constants.CapabilityClientAuth, constants.CapabilityDomainPolicy}})
	})
	mux.HandleFunc("GET /v1/deploy/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `data: {"deploymentID":%q,"isDeploymentComplete":true,"isDeploymentSuccess":true}`+"\n\n", r.PathValue("id"))
	})
	mux.HandleFunc("POST /v1/deploy", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&deploy); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /v1/rollback/app", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(apitypes.RollbackTargetsResponse{Targets: []deploytypes.RollbackTarget{{
			DeploymentID: deploy.DeploymentID, RawDeployConfig: &deploy.RollbackDeployConfig,
		}}})
	})
	mux.HandleFunc("POST /v1/rollback", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&rollback); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	cert := filepath.Join(dir, "app.pem")
	path := filepath.Join(dir, "haloy.staging.yaml")
	require.NoError(t, os.WriteFile(cert, ca, 0o600))
	contents := fmt.Sprintf(`server: %s
api_token:
  value: test
image: nginx
targets:
  app:
    domains:
      - domain: app.example.com
        client_auth:
          ca_file: ./app.pem
        trusted_proxy: cloudflare
  other:
    domains:
      - domain: other.example.com
        client_auth:
          ca_file: ./missing.pem
`, srv.URL)
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	cmd := DeployAppCmd(&path, &appCmdFlags{})
	cmd.SetArgs([]string{"--targets", "app", "--no-logs"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	want := []config.Domain{{Canonical: "app.example.com", ClientAuth: &config.ClientAuth{CAPEM: string(ca)}, TrustedProxy: "cloudflare"}}
	require.Equal(t, constants.DomainPolicyVersion, deploy.DomainPolicyVersion)
	require.Equal(t, want, deploy.TargetConfig.Domains)
	require.Equal(t, want, deploy.RollbackDeployConfig.Domains)

	require.NoError(t, os.Remove(cert))
	cmd = RollbackAppCmd(&path, &appCmdFlags{})
	cmd.SetArgs([]string{deploy.DeploymentID, "--targets", "app", "--no-logs"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.Equal(t, constants.DomainPolicyVersion, rollback.DomainPolicyVersion)
	require.Equal(t, want, rollback.NewTargetConfig.Domains)
}

func TestDeployClientAuthPreflightBeforeSideEffects(t *testing.T) {
	ca, err := os.ReadFile("../configloader/testdata/client-ca.pem")
	require.NoError(t, err)
	for _, build := range []bool{true, false} {
		t.Run(fmt.Sprintf("build=%t", build), func(t *testing.T) {
			var versions atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {})
			mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
				versions.Add(1)
				json.NewEncoder(w).Encode(apitypes.VersionResponse{})
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected preflight request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			dir := t.TempDir()
			path := filepath.Join(dir, "haloy.yaml")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "app.pem"), ca, 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("HALOY_TEST_MARKER", filepath.Join(dir, "ran"))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho docker >> \"$HALOY_TEST_MARKER\"\n"), 0o700))
			contents := fmt.Sprintf(`server: %s
api_token:
  value: test
image:
  repository: app
  build: %t
global_pre_deploy:
  - echo global >> "$HALOY_TEST_MARKER"
targets:
  public:
    domains:
      - domain: public.example.com
  private:
    domains:
      - domain: private.example.com
        client_auth:
          ca_file: ./app.pem
    pre_deploy:
      - echo target >> "$HALOY_TEST_MARKER"
`, srv.URL, build)
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			cmd := DeployAppCmd(&path, &appCmdFlags{})
			cmd.SetArgs([]string{"--all", "--no-logs"})
			require.ErrorContains(t, cmd.ExecuteContext(t.Context()), "cannot confirm domain client authentication")
			require.Equal(t, int32(1), versions.Load())
			require.NoFileExists(t, filepath.Join(dir, "ran"))
		})
	}
}
