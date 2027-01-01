package haloy

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/ui"
)

func TestSaveImageTar_UsesDirectArgsForWindowsStyleTempPath(t *testing.T) {
	previous := runCLICommandInDir
	t.Cleanup(func() {
		runCLICommandInDir = previous
	})

	var (
		gotWorkDir string
		gotName    string
		gotArgs    []string
	)

	runCLICommandInDir = func(_ context.Context, workDir, name string, args ...string) error {
		gotWorkDir = workDir
		gotName = name
		gotArgs = append([]string(nil), args...)
		return nil
	}

	tarPath := `C:\Users\Familia\AppData\Local\Temp\haloy-upload-normaagro-dev-latest-123.tar`
	imageRef := "normaagro-dev:latest"

	if err := saveImageTar(context.Background(), imageRef, tarPath); err != nil {
		t.Fatalf("saveImageTar() unexpected error: %v", err)
	}

	if gotWorkDir != "." {
		t.Fatalf("workDir = %q, want %q", gotWorkDir, ".")
	}
	if gotName != "docker" {
		t.Fatalf("name = %q, want %q", gotName, "docker")
	}

	wantArgs := []string{"save", "-o", tarPath, imageRef}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %#v, want %#v", gotArgs, wantArgs)
	}
}

func TestUploadSingleLayer_SendsContentLength(t *testing.T) {
	const layerPath, content = "blobs/sha256/abc", "layer data"

	tarPath := filepath.Join(t.TempDir(), "image.tar")
	file, err := os.Create(tarPath)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	defer file.Close()
	tw := tar.NewWriter(file)
	if err := tw.WriteHeader(&tar.Header{Name: layerPath, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatalf("WriteHeader() error = %v", err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	var gotLength int64
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLength = r.ContentLength
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	api, err := apiclient.New(srv.URL, "token")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	info := layerInfo{digest: "sha256:abc", tarPath: layerPath, size: int64(len(content))}
	progress := ui.NewProgressBar(ui.ProgressBarConfig{TotalBytes: info.size, TotalItems: 1})
	if err := uploadSingleLayer(context.Background(), api, tarPath, info, info.digest, progress); err != nil {
		t.Fatalf("uploadSingleLayer() error = %v", err)
	}

	if gotLength != info.size {
		t.Errorf("Content-Length = %d, want %d", gotLength, info.size)
	}
	if string(gotBody) != content {
		t.Errorf("body = %q, want %q", gotBody, content)
	}
}

// setupImageUpload replaces docker save with a one-layer image, shortens the
// retry wait, and returns the directory that temporary files are created in.
func setupImageUpload(t *testing.T) string {
	t.Helper()
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	t.Setenv("TMP", tempDir) // Windows

	previousRun, previousBackoff := runCLICommandInDir, layerUploadInitialBackoff
	t.Cleanup(func() { runCLICommandInDir, layerUploadInitialBackoff = previousRun, previousBackoff })
	layerUploadInitialBackoff = time.Millisecond
	runCLICommandInDir = func(_ context.Context, _, _ string, args ...string) error {
		file, err := os.Create(args[2]) // save -o <path> <image>
		if err != nil {
			return err
		}
		defer file.Close()
		tw := tar.NewWriter(file)
		for _, entry := range [][2]string{
			{"blobs/sha256/abc", "layer data"},
			{"blobs/sha256/def", "{}"},
			{"manifest.json", `[{"Config":"blobs/sha256/def","Layers":["blobs/sha256/abc"]}]`},
		} {
			if err := tw.WriteHeader(&tar.Header{Name: entry[0], Mode: 0o644, Size: int64(len(entry[1]))}); err != nil {
				return err
			}
			if _, err := io.WriteString(tw, entry[1]); err != nil {
				return err
			}
		}
		return tw.Close()
	}
	return tempDir
}

func TestUploadImage_LayerRejections(t *testing.T) {
	tests := []struct {
		name             string
		status           int
		wantLayerUploads int32
		wantFullUploads  int32
	}{
		{"rate limited is retried", http.StatusTooManyRequests, 2, 0},
		{"server error is retried", http.StatusInternalServerError, 2, 0},
		{"full disk is not retried", http.StatusInsufficientStorage, 1, 1},
		{"bad request is not retried", http.StatusBadRequest, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := setupImageUpload(t)
			var layerUploads, fullUploads atomic.Int32
			server := newImageUploadServer(t, &fullUploads, func(w http.ResponseWriter, r *http.Request) {
				if layerUploads.Add(1) == 1 {
					http.Error(w, "rejected", tt.status)
				}
			})

			if err := UploadImage(t.Context(), "app:test", imageUploadTargets(server)); err != nil {
				t.Fatalf("UploadImage() error = %v", err)
			}
			if got := layerUploads.Load(); got != tt.wantLayerUploads {
				t.Errorf("layer uploads = %d, want %d", got, tt.wantLayerUploads)
			}
			if got := fullUploads.Load(); got != tt.wantFullUploads {
				t.Errorf("full uploads = %d, want %d", got, tt.wantFullUploads)
			}
			expectEmptyDir(t, tempDir)
		})
	}
}

func TestUploadImage_InterruptRemovesTemporaryFiles(t *testing.T) {
	t.Run("during upload", func(t *testing.T) {
		tempDir := setupImageUpload(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var fullUploads atomic.Int32
		server := newImageUploadServer(t, &fullUploads, func(_ http.ResponseWriter, r *http.Request) {
			if entries, _ := os.ReadDir(tempDir); len(entries) != 1 {
				t.Errorf("temporary entries during the upload = %d, want 1", len(entries))
			}
			io.Copy(io.Discard, r.Body)
			cancel()
			<-r.Context().Done()
		})

		err := UploadImage(ctx, "app:test", imageUploadTargets(server))
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted") {
			t.Errorf("UploadImage() error = %v, want interrupted", err)
		}
		if got := fullUploads.Load(); got != 0 {
			t.Errorf("full uploads = %d, want 0", got)
		}
		expectEmptyDir(t, tempDir)
	})

	t.Run("during docker save", func(t *testing.T) {
		tempDir := setupImageUpload(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runCLICommandInDir = func(ctx context.Context, _, _ string, args ...string) error {
			// Docker writes to its own file and is killed before renaming it.
			if err := os.WriteFile(filepath.Join(filepath.Dir(args[2]), ".docker-temp"), []byte("partial"), 0o600); err != nil {
				t.Error(err)
			}
			cancel()
			return ctx.Err()
		}

		err := UploadImage(ctx, "app:test", nil)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("UploadImage() error = %v, want canceled", err)
		}
		expectEmptyDir(t, tempDir)
	})
}

// newImageUploadServer starts a server that has no layers yet. uploadLayer
// handles layer uploads.
func newImageUploadServer(t *testing.T, fullUploads *atomic.Int32, uploadLayer http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(apitypes.VersionResponse{Capabilities: []string{constants.CapabilityLayerUpload}})
	})
	mux.HandleFunc("/v1/images/layers/check", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(apitypes.LayerCheckResponse{Missing: []string{"sha256:abc"}})
	})
	mux.HandleFunc("/v1/images/layers", uploadLayer)
	mux.HandleFunc("/v1/images/layers/assemble", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(apitypes.ImageAssembleResponse{Success: true})
	})
	mux.HandleFunc("/v1/images/upload", func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fullUploads.Add(1)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func imageUploadTargets(server *httptest.Server) []*config.TargetConfig {
	return []*config.TargetConfig{{Server: server.URL, APIToken: &config.ValueSource{Value: "token"}}}
}

func expectEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary files left behind: %v", entries)
	}
}
