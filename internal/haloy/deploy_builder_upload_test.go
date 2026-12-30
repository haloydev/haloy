package haloy

import (
	"archive/tar"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/haloydev/haloy/internal/apiclient"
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
