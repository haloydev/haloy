package haloy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		json.NewEncoder(w).Encode(apitypes.VersionResponse{Capabilities: []string{constants.CapabilityClientAuth}})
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
	require.Equal(t, want, deploy.TargetConfig.Domains)
	require.Equal(t, want, deploy.RollbackDeployConfig.Domains)

	require.NoError(t, os.Remove(cert))
	cmd = RollbackAppCmd(&path, &appCmdFlags{})
	cmd.SetArgs([]string{deploy.DeploymentID, "--targets", "app", "--no-logs"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.Equal(t, want, rollback.NewTargetConfig.Domains)
}
