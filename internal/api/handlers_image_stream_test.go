package api

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/stretchr/testify/require"
)

func serveDockerLoad(t *testing.T, load http.HandlerFunc) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("API-Version", "1.45")
	})
	mux.HandleFunc("POST /v1.45/images/load", load)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
}

func TestHandleImageUploadStreamsBeforeUploadFinishes(t *testing.T) {
	s := newTestAPIServerForImages()
	s.uploadDiskSpaceCheck = func(context.Context, int64) error { return nil }
	t.Setenv(constants.EnvVarDataDir, t.TempDir())

	started := make(chan struct{})
	payload := strings.Repeat("image", 16384)
	serveDockerLoad(t, func(w http.ResponseWriter, r *http.Request) {
		first := make([]byte, 5)
		_, err := io.ReadFull(r.Body, first)
		close(started)
		rest, readErr := io.ReadAll(r.Body)
		if err != nil || readErr != nil || string(first)+string(rest) != payload {
			t.Errorf("unexpected image data, read errors: %v, %v", err, readErr)
		}
		fmt.Fprintln(w, `{"stream":"Loaded image: app:123\n"}`)
	})

	reader, writer := io.Pipe()
	defer reader.Close()
	form := multipart.NewWriter(writer)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/upload", reader)
	req.Header.Set("Content-Type", form.FormDataContentType())
	go func() {
		defer writer.Close()
		part, err := form.CreateFormFile("image", "image.tar")
		if err != nil {
			return
		}
		io.WriteString(part, payload)
		// Withhold the multipart boundary until Docker sees the first bytes.
		select {
		case <-started:
			form.Close()
		case <-time.After(5 * time.Second):
			writer.CloseWithError(fmt.Errorf("Docker did not start reading during upload"))
		}
	}()

	rr := httptest.NewRecorder()
	s.handleImageUpload().ServeHTTP(rr, req)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), "image.tar")
	require.NoDirExists(t, filepath.Join(os.Getenv(constants.EnvVarDataDir), constants.TempDir))
}

type countingReader struct {
	io.Reader
	n atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n.Add(int64(n))
	return n, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestHandleImageUploadStopsWhenDockerRejectsStream(t *testing.T) {
	s := newTestAPIServerForImages()
	s.uploadDiskSpaceCheck = func(context.Context, int64) error { return nil }
	serveDockerLoad(t, func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		if _, err := io.ReadFull(r.Body, make([]byte, 5)); err != nil {
			t.Errorf("reading start of image: %v", err)
		}
		w.Header().Set("Connection", "close")
		fmt.Fprintln(w, `{"errorDetail":{"message":"load rejected"}}`)
	})

	var framing bytes.Buffer
	form := multipart.NewWriter(&framing)
	_, err := form.CreateFormFile("image", "image.tar")
	require.NoError(t, err)
	// Larger than the socket buffers, so the upload cannot finish unread.
	const size = 64 << 20
	image := &countingReader{Reader: io.LimitReader(zeroReader{}, size)}
	body := io.MultiReader(&framing, image, strings.NewReader("\r\n--"+form.Boundary()+"--\r\n"))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/images/upload", body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	rr := httptest.NewRecorder()
	s.handleImageUpload().ServeHTTP(rr, req)
	require.NoError(t, ctx.Err())
	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Contains(t, rr.Body.String(), "load rejected")
	require.Less(t, image.n.Load(), int64(size))
}

func TestHandleImageAssembleStreamsCachedLayer(t *testing.T) {
	s := newTestAPIServerWithDB(t)
	s.assembleDiskSpaceCheck = func(context.Context, apitypes.ImageAssembleRequest) error { return nil }
	content := "cached layer"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	rr := httptest.NewRecorder()
	s.handleLayerUpload().ServeHTTP(rr, newLayerUploadRequest("sha256:"+hash, content))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	req := apitypes.ImageAssembleRequest{
		ImageRef: "app:123",
		Config:   []byte(`{"rootfs":{"diff_ids":["sha256:uncompressed"]}}`),
		Manifest: apitypes.ImageManifestEntry{
			Config: "config.json", RepoTags: []string{"app:123"}, Layers: []string{"blobs/sha256/" + hash},
		},
	}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	manifest, err := json.Marshal([]apitypes.ImageManifestEntry{req.Manifest})
	require.NoError(t, err)
	serveDockerLoad(t, func(w http.ResponseWriter, r *http.Request) {
		tr := tar.NewReader(r.Body)
		for _, entry := range []struct{ name, data string }{
			{"manifest.json", string(manifest)},
			{req.Manifest.Config, string(req.Config)},
			{req.Manifest.Layers[0], content},
		} {
			h, err := tr.Next()
			if err != nil {
				t.Errorf("reading %s: %v", entry.name, err)
				return
			}
			data, err := io.ReadAll(tr)
			if err != nil || h.Name != entry.name || string(data) != entry.data {
				t.Errorf("got %s = %q, %v, want %s = %q", h.Name, data, err, entry.name, entry.data)
			}
		}
		if _, err := tr.Next(); err != io.EOF {
			t.Errorf("expected end of archive, got %v", err)
		}
		fmt.Fprintln(w, `{"stream":"Loaded image: app:123\n"}`)
	})

	rr = httptest.NewRecorder()
	s.handleImageAssemble().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.NoDirExists(t, filepath.Join(os.Getenv(constants.EnvVarDataDir), constants.TempDir))
	layers, err := s.db.ListAllLayers()
	require.NoError(t, err)
	require.Len(t, layers, 1)
	require.Equal(t, "sha256:uncompressed", layers[0].DiffID)
}

func TestHandleImageAssembleReportsMissingLayerDuringStream(t *testing.T) {
	s := newTestAPIServerWithDB(t)
	// Simulate a layer disappearing after the disk check.
	s.assembleDiskSpaceCheck = func(context.Context, apitypes.ImageAssembleRequest) error { return nil }
	serveDockerLoad(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		http.Error(w, "incomplete archive", http.StatusBadRequest)
	})
	body := `{"imageRef":"app:123","manifest":{"Config":"config.json","Layers":["blobs/sha256/` + strings.Repeat("a", 64) + `"]}}`
	rr := httptest.NewRecorder()
	s.handleImageAssemble().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Contains(t, rr.Body.String(), "layer not found")
}

func TestHandleImageAssembleStopsWhenDockerRejectsStream(t *testing.T) {
	s := newTestAPIServerWithDB(t)
	s.assembleDiskSpaceCheck = func(context.Context, apitypes.ImageAssembleRequest) error { return nil }
	serveDockerLoad(t, func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Connection", "close")
		fmt.Fprintln(w, `{"errorDetail":{"message":"load rejected"}}`)
	})

	// The assembled image exceeds the transport buffers, so the producer is still
	// writing when Docker rejects it.
	content := strings.Repeat("x", 1<<20)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	rr := httptest.NewRecorder()
	s.handleLayerUpload().ServeHTTP(rr, newLayerUploadRequest("sha256:"+hash, content))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	req := apitypes.ImageAssembleRequest{ImageRef: "app:123", Manifest: apitypes.ImageManifestEntry{Config: "config.json"}}
	for range 32 {
		req.Manifest.Layers = append(req.Manifest.Layers, "blobs/sha256/"+hash)
	}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	rr = httptest.NewRecorder()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s.handleImageAssemble().ServeHTTP(rr, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body)))
	require.NoError(t, ctx.Err())
	require.Equal(t, http.StatusInternalServerError, rr.Code)
	require.Contains(t, rr.Body.String(), "load rejected")
}
