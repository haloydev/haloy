package api

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/api/types/container"
	"github.com/oklog/ulid"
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
	require.Contains(t, string(requests[0].Request), `"autoUpdate":true`)

	// a manual deploy clears the attempted image, so a failed auto-update can be retried
	require.NoError(t, s.db.SetAutoUpdateAttempt("app", "sha256:broken"))
	require.Equal(t, http.StatusAccepted, deployImage(config.Image{Repository: "nginx", AutoUpdate: true}))
	requests, err = s.db.AutoUpdates()
	require.NoError(t, err)
	require.Len(t, requests, 1)
	require.Empty(t, requests[0].AttemptedImage)

	require.Equal(t, http.StatusAccepted, deployImage(config.Image{Repository: "nginx"}))
	requests, err = s.db.AutoUpdates()
	require.NoError(t, err)
	require.Empty(t, requests)

	require.Equal(t, http.StatusBadRequest, deployImage(config.Image{Repository: "nginx", AutoUpdate: true, PullPolicy: config.PullPolicyNever}))
}

func TestDeployedWithin(t *testing.T) {
	deployedAgo := func(d time.Duration) container.Summary {
		id := ulid.MustNew(ulid.Timestamp(time.Now().Add(-d)), rand.Reader).String()
		return container.Summary{Labels: map[string]string{config.LabelDeploymentID: strings.ToLower(id)}}
	}
	legacy := container.Summary{Labels: map[string]string{config.LabelDeploymentID: "20260222010101"}}

	require.True(t, deployedWithin([]container.Summary{deployedAgo(2 * time.Hour), deployedAgo(time.Minute)}, time.Hour))
	require.False(t, deployedWithin([]container.Summary{deployedAgo(2 * time.Hour), legacy}, time.Hour))
}
