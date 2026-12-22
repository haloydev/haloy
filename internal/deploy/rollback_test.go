package deploy

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func TestRollbackTargetsExcludeRunningAndMissingImages(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	store := &storage.DB{DB: db}
	require.NoError(t, store.Migrate())
	for _, id := range []string{"001", "002", "003"} {
		raw := config.DeployConfig{TargetConfig: config.TargetConfig{
			Name: "web", Image: &config.Image{
				Repository: "example", Tag: "latest",
				History: &config.ImageHistory{Strategy: config.HistoryStrategyLocal, Count: new(3)},
			},
		}}
		raw.Domains = []config.Domain{{Canonical: "app.example.com", ClientAuth: &config.ClientAuth{CAPEM: "stored CA"}}}
		require.NoError(t, writeDeployConfigHistory(store, raw, id, "web:"+id))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1.45/containers/json", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"Id":"running","Labels":{"dev.haloy.deployment-id":"003"}}]`)
	})
	mux.HandleFunc("GET /v1.45/images/web:001/json", http.NotFound)
	mux.HandleFunc("GET /v1.45/images/web:002/json", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"Id":"available"}`) })
	mux.HandleFunc("GET /v1.45/images/web:003/json", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"Id":"current"}`) })
	server := httptest.NewServer(mux)
	defer server.Close()
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithAPIVersion("1.45"))
	require.NoError(t, err)
	defer cli.Close()
	targets, err := GetRollbackTargets(t.Context(), cli, store, "web")
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "002", targets[0].DeploymentID)
	require.Equal(t, "web:002", targets[0].RawDeployConfig.Image.ImageRef())

	// A legacy CLI can read the deployment but silently omit clientAuth.
	legacy := targets[0].RawDeployConfig.TargetConfig
	legacy.Domains = []config.Domain{{Canonical: "app.example.com"}}
	err = RollbackApp(t.Context(), cli, store, legacy, "002", "004", nil)
	require.ErrorContains(t, err, "client authentication settings differ")
}
