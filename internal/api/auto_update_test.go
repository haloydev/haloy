package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestDeployStoresAutoUpdateRequest(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	s := newTestAPIServerForDeploy()
	s.db = &storage.DB{DB: db}
	require.NoError(t, s.db.Migrate())

	deployImage := func(image config.Image) int {
		body, err := json.Marshal(apitypes.DeployRequest{
			DeploymentID: "1",
			TargetConfig: config.TargetConfig{Name: "app", Server: "example.com", Image: &image},
		})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		s.handleDeploy().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		return w.Code
	}

	require.Equal(t, http.StatusAccepted, deployImage(config.Image{Repository: "nginx", AutoUpdate: true}))
	requests, err := s.db.AutoUpdates()
	require.NoError(t, err)
	require.Len(t, requests, 1)
	require.Contains(t, string(requests[0]), `"autoUpdate":true`)

	require.Equal(t, http.StatusAccepted, deployImage(config.Image{Repository: "nginx"}))
	requests, err = s.db.AutoUpdates()
	require.NoError(t, err)
	require.Empty(t, requests)

	require.Equal(t, http.StatusBadRequest, deployImage(config.Image{Repository: "nginx", AutoUpdate: true, PullPolicy: config.PullPolicyNever}))
}
