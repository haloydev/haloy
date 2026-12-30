package apiclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPostFileStreamsMultipartUpload(t *testing.T) {
	content := bytes.Repeat([]byte("haloy layer data "), 4096)
	filePath := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var received []byte
	var filename string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/v1/images/upload" {
			http.NotFound(w, r)
			return
		}
		// The server's disk space check needs the length up front.
		if r.ContentLength <= int64(len(content)) {
			t.Errorf("Content-Length = %d, want more than the %d byte file", r.ContentLength, len(content))
		}
		file, header, err := r.FormFile("image")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer file.Close()
		filename = header.Filename
		received, err = io.ReadAll(file)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	client, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if err := client.PostFile(context.Background(), "images/upload", "image", filePath); err != nil {
		t.Fatalf("PostFile() error = %v", err)
	}
	if filename != "image.tar" {
		t.Errorf("uploaded filename = %q, want %q", filename, "image.tar")
	}
	if !bytes.Equal(received, content) {
		t.Errorf("uploaded content length = %d, want %d", len(received), len(content))
	}
}

func TestPostFileReturnsServerError(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(filePath, []byte("tar"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "disk full", http.StatusInsufficientStorage)
	}))
	defer srv.Close()

	client, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	err = client.PostFile(context.Background(), "images/upload", "image", filePath)
	if err == nil {
		t.Fatal("PostFile() error = nil, want error")
	}
	want := "file upload failed with status 507: disk full"
	if err.Error() != want {
		t.Fatalf("PostFile() error = %q, want %q", err.Error(), want)
	}
}

func TestStreamReturnsResponseBodyForNonOKStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/logs/postgres" {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "no running containers found for the specified app", http.StatusNotFound)
	}))
	defer srv.Close()

	client, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	err = client.Stream(context.Background(), "logs/postgres", func(data string) bool {
		t.Fatalf("handler called with %q", data)
		return false
	})
	if err == nil {
		t.Fatal("Stream() error = nil, want error")
	}

	want := "stream returned status 404: no running containers found for the specified app"
	if err.Error() != want {
		t.Fatalf("Stream() error = %q, want %q", err.Error(), want)
	}
}

func TestStreamReturnsStatusForNonOKStatusWithoutBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()

	client, err := New(srv.URL, "")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	err = client.Stream(context.Background(), "logs/postgres", func(data string) bool {
		t.Fatalf("handler called with %q", data)
		return false
	})
	if err == nil {
		t.Fatal("Stream() error = nil, want error")
	}

	want := "stream returned status 418"
	if err.Error() != want {
		t.Fatalf("Stream() error = %q, want %q", err.Error(), want)
	}
}

func TestGetJSONAndPostJSON(t *testing.T) {
	type pingReq struct {
		Name string `json:"name"`
	}
	type pingResp struct {
		Greeting string `json:"greeting"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/ping":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(pingResp{Greeting: "hello"})
				return
			}
			var req pingReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(pingResp{Greeting: "hi " + req.Name})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL, "secret")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	gotGet, err := client.GetJSON[pingResp](t.Context(), "ping")
	if err != nil {
		t.Fatalf("GetJSON() error = %v", err)
	}
	if gotGet.Greeting != "hello" {
		t.Fatalf("GetJSON() = %+v, want hello", gotGet)
	}

	gotPost, err := client.PostJSON[pingResp](t.Context(), "ping", pingReq{Name: "haloy"})
	if err != nil {
		t.Fatalf("PostJSON() error = %v", err)
	}
	if gotPost.Greeting != "hi haloy" {
		t.Fatalf("PostJSON() = %+v, want hi haloy", gotPost)
	}
}

func TestPlainHTTPToPublicAddressIsRefused(t *testing.T) {
	client, err := New("http://203.0.113.10:9922", "secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const want = "refusing to send the API token over plain HTTP"
	if err := client.Get(ctx, "version", nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Get() error = %v, want %q", err, want)
	}
	if err := client.Stream(ctx, "logs/app", func(string) bool { return true }); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Stream() error = %v, want %q", err, want)
	}
	req, err := client.NewRequest(ctx, "POST", "images/layers", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(req); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Do() error = %v, want %q", err, want)
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		io.WriteString(w, "{}")
	}))
	defer target.Close()
	redirect := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		// 307 keeps the method and body, and the host stays the same.
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}

	for name, server := range map[string]*httptest.Server{
		"http":  httptest.NewServer(http.HandlerFunc(redirect)),
		"https": httptest.NewTLSServer(http.HandlerFunc(redirect)),
	} {
		t.Run(name, func(t *testing.T) {
			defer server.Close()
			client, err := New(server.URL, "secret")
			if err != nil {
				t.Fatal(err)
			}
			// Loopback addresses normalize to HTTP, so set the test URL directly.
			client.baseURL = server.URL
			client.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

			const want = "refusing redirect to http://"
			var response map[string]any
			if err := client.Get(t.Context(), "version", &response); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Get() error = %v, want %q", err, want)
			}
			if err := client.Post(t.Context(), "deploy", map[string]string{}, &response); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Post() error = %v, want %q", err, want)
			}
			if name == "http" { // the stream transport does not trust the test certificate
				err := client.Stream(t.Context(), "logs/app", func(string) bool { return true })
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("Stream() error = %v, want %q", err, want)
				}
			}
		})
	}
	if got := redirected.Load(); got != 0 {
		t.Errorf("%d requests followed the redirect", got)
	}
}
