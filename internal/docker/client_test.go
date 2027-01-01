package docker

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func setDockerHost(t *testing.T, handler http.Handler) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
}

// Use the production constructor so requests must use the daemon's negotiated version.
func fakeDockerClient(t *testing.T, api http.Handler) *client.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.45")
	})
	mux.Handle("/v1.45/", http.StripPrefix("/v1.45", api))
	setDockerHost(t, mux)
	cli, err := NewClient(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { cli.Close() })
	return cli
}

func TestNewClientAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		name, daemon, override, want string
	}{
		{"minimum supported daemon", "1.40", "", "1.40"},
		{"explicit API version", "1.45", "1.42", "1.42"},
		{"unsupported daemon", "1.39", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setDockerHost(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("API-Version", tc.daemon)
			}))
			t.Setenv("DOCKER_API_VERSION", tc.override)
			cli, err := NewClient(t.Context())
			if tc.want == "" {
				require.ErrorContains(t, err, tc.daemon)
				return
			}
			require.NoError(t, err)
			defer cli.Close()
			require.Equal(t, tc.want, cli.ClientVersion())
		})
	}
}

func TestNewClientConnectionFailure(t *testing.T) {
	setDockerHost(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		// Drop the connection without sending a ping response.
		panic(http.ErrAbortHandler)
	}))

	_, err := NewClient(t.Context())
	require.ErrorContains(t, err, "failed to connect to Docker daemon")
}

func TestRunContainerRemovesFailedStart(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/example:one/json", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Architecture":"amd64"}`)
	})
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Architecture":"x86_64"}`)
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Image      string
			HostConfig struct {
				PortBindings map[string][]struct{ HostIP, HostPort string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bindings := body.HostConfig.PortBindings["3000/tcp"]
		if body.Image != "example:one" || r.URL.Query().Get("name") != "example-one" ||
			len(bindings) != 1 || bindings[0].HostIP != "127.0.0.1" || bindings[0].HostPort != "9000" {
			t.Errorf("unexpected create request %s %+v", r.URL, body)
		}
		io.WriteString(w, `{"Id":"created"}`)
	})
	mux.HandleFunc("POST /containers/created/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"message":"cannot start"}`)
	})
	var removed atomic.Bool
	mux.HandleFunc("DELETE /containers/created", func(w http.ResponseWriter, r *http.Request) {
		removed.Store(r.URL.Query().Get("force") == "1")
		w.WriteHeader(http.StatusNoContent)
	})
	cli := fakeDockerClient(t, mux)
	created, err := RunContainer(t.Context(), cli, "one", "example:one", config.TargetConfig{
		Name:            "example",
		Replicas:        new(1),
		MinReadySeconds: new(0),
		Ports:           []string{"127.0.0.1:9000:3000"},
	})
	require.ErrorContains(t, err, "cannot start")
	require.Empty(t, created)
	require.True(t, removed.Load())
}

func TestRegistryLoginAndPullStreamFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth", func(w http.ResponseWriter, r *http.Request) {
		var auth registry.AuthConfig
		if err := json.NewDecoder(r.Body).Decode(&auth); err != nil || auth.Username != "user" || auth.Password != "token" || auth.ServerAddress != "registry.example.com" {
			t.Error("incorrect registry login request")
		}
		io.WriteString(w, `{"Status":"Login Succeeded"}`)
	})
	mux.HandleFunc("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		auth, err := authconfig.Decode(r.Header.Get("X-Registry-Auth"))
		if err != nil || auth.ServerAddress != "registry.example.com" || auth.Username != "user" || auth.Password != "token" {
			t.Error("missing or incorrect registry credentials")
		}
		fmt.Fprintln(w, `{"status":"pulling"}`)
		fmt.Fprintln(w, `{"errorDetail":{"message":"no space left on device"}}`)
	})
	cli := fakeDockerClient(t, mux)
	auth := config.RegistryAuth{
		Server:   "registry.example.com",
		Username: config.ValueSource{Value: "user"},
		Password: config.ValueSource{Value: "token"},
	}
	require.NoError(t, VerifyRegistryLogin(t.Context(), auth))
	err := EnsureImageUpToDate(t.Context(), cli, slog.Default(), config.Image{
		Repository: "registry.example.com/app", Tag: "latest", RegistryAuth: &auth,
	})
	require.ErrorContains(t, err, "no space left on device")
	require.ErrorContains(t, err, "haloy prune-images")
}

func TestLoadImageFromTar(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /images/load", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "test archive" {
			t.Error("unexpected load request")
		}
		fmt.Fprintln(w, `{"status":"loading"}`)
		fmt.Fprintln(w, `{"stream":"Loaded image: example:one\n"}`)
	})
	cli := fakeDockerClient(t, mux)
	require.NoError(t, LoadImageFromTar(t.Context(), cli, strings.NewReader("test archive")))
}

func TestLoadImageFromTarReportsStreamError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /images/load", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"stream":"Loaded image: example:one\n"}`)
		fmt.Fprintln(w, `{"errorDetail":{"message":"no space left on device"}}`)
	})
	cli := fakeDockerClient(t, mux)
	require.ErrorContains(t, LoadImageFromTar(t.Context(), cli, strings.NewReader("test archive")), "no space left on device")
}

func TestVolumeLifecycle(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /volumes/data", http.NotFound)
	var created atomic.Bool
	mux.HandleFunc("POST /volumes/create", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Name   string
			Labels map[string]string
		}
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil || v.Name != "data" || v.Labels[config.LabelAppName] != "app" {
			t.Error("missing app volume label")
		}
		created.Store(true)
		io.WriteString(w, `{"Name":"data"}`)
	})
	mux.HandleFunc("GET /volumes", func(w http.ResponseWriter, r *http.Request) {
		var filters client.Filters
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil || !filters["label"][config.LabelAppName+"=app"] {
			t.Error("missing app filter")
		}
		io.WriteString(w, `{"Volumes":[{"Name":"data"}]}`)
	})
	var removed atomic.Bool
	mux.HandleFunc("DELETE /volumes/data", func(w http.ResponseWriter, r *http.Request) {
		removed.Store(true)
		w.WriteHeader(http.StatusNotFound)
	})
	cli := fakeDockerClient(t, mux)
	require.NoError(t, EnsureVolumes(t.Context(), cli, slog.Default(), "app", []string{"data:/var/data"}))
	require.True(t, created.Load())
	require.NoError(t, RemoveVolumes(t.Context(), cli, slog.Default(), "app"))
	require.True(t, removed.Load())
}

func TestExecAndLogStreams(t *testing.T) {
	writeStreams := func(w io.Writer) {
		// Docker frames contain a stream ID, three padding bytes and a big-endian length.
		io.WriteString(w, "\x01\x00\x00\x00\x00\x00\x00\x07output\n")
		io.WriteString(w, "\x02\x00\x00\x00\x00\x00\x00\x08problem\n")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/app/exec", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"Id":"exec-id"}`)
	})
	mux.HandleFunc("POST /exec/exec-id/start", func(w http.ResponseWriter, r *http.Request) {
		// Consume the entire request before taking ownership of the TCP connection.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		writeStreams(buf)
		if err := buf.Flush(); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /exec/exec-id/json", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ExitCode":17}`)
	})
	mux.HandleFunc("GET /containers/app/logs", func(w http.ResponseWriter, r *http.Request) {
		writeStreams(w)
	})
	cli := fakeDockerClient(t, mux)
	out, stderr, code, err := ExecInContainer(t.Context(), cli, "app", []string{"test"})
	require.NoError(t, err)
	require.Equal(t, "output\n", out)
	require.Equal(t, "problem\n", stderr)
	require.Equal(t, 17, code)
	lines, err := StreamContainerLogs(t.Context(), cli, "app", 2, false)
	require.NoError(t, err)
	var got []string
	for line := range lines {
		got = append(got, line.Line)
	}
	require.Equal(t, []string{"output", "problem"}, got)
}

func TestImagePruneKeepsRunningAndLatestDeployment(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/json", func(w http.ResponseWriter, r *http.Request) {
		var filters client.Filters
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil || !filters["reference"]["web:*"] {
			t.Error("missing app image filter")
		}
		io.WriteString(w, `[{"Id":"latest","RepoTags":["web:003"]},{"Id":"old","RepoTags":["web:002","other:003"]},{"Id":"used","RepoTags":["web:001"]}]`)
	})
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		var filters client.Filters
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil || !filters["label"][config.LabelAppName+"=web"] {
			t.Error("missing app container filter")
		}
		io.WriteString(w, `[{"ImageID":"used","Labels":{"dev.haloy.deployment-id":"001"}}]`)
	})
	cli := fakeDockerClient(t, mux)
	plan, err := PlanImagePrune(t.Context(), cli, "web", "", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"001"}, plan.RunningDeploymentIDs)
	require.Equal(t, []ImagePruneTag{{Tag: "web:002", DeploymentID: "002", ImageID: "old"}}, plan.Tags)
}
