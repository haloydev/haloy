package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestRollbackPolicyMismatchEndsStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /_ping", func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("API-Version", "1.45") })
	mux.HandleFunc("GET /v1.45/containers/json", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("[]")) })
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	s := newTestAPIServerForDeploy()
	s.db = &storage.DB{DB: db}
	require.NoError(t, s.db.Migrate())
	require.NoError(t, s.db.SaveDeployment(storage.Deployment{
		ID: "old", AppName: "app",
		RawDeployConfig: json.RawMessage(`{"name":"app","domains":[{"domain":"app.example.com","clientAuth":{"caPem":"stored CA"}}]}`),
		DeployedImage:   json.RawMessage(`{"repository":"app","tag":"old","history":{"strategy":"registry"}}`),
	}))
	s.SetDomainPolicyFunc(func(config.TargetConfig, string, []string) error { return nil })
	body, err := json.Marshal(apitypes.RollbackRequest{
		DomainPolicy:       apitypes.DomainPolicy{DomainPolicyVersion: constants.DomainPolicyVersion},
		TargetDeploymentID: "old", NewDeploymentID: "new",
		NewTargetConfig: config.TargetConfig{Name: "app", Server: "example.com", Domains: []config.Domain{{Canonical: "app.example.com"}}},
	})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	s.handleRollback().ServeHTTP(w, httptest.NewRequest("POST", "/", bytes.NewReader(body)))
	require.Equal(t, http.StatusAccepted, w.Code)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "GET", "/", nil)
	r.SetPathValue("deploymentID", "new")
	logs := httptest.NewRecorder()
	s.handleDeploymentLogs().ServeHTTP(logs, r)
	require.NoError(t, ctx.Err())
	require.Contains(t, logs.Body.String(), `"isDeploymentFailed":true`)
	require.Contains(t, logs.Body.String(), `"isDeploymentComplete":true`)
	require.Contains(t, logs.Body.String(), "client authentication settings differ")
}
