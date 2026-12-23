package haloyd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/api"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/logging"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func healthy(addr string) bool {
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// The VPN interface can come up after haloyd. An occupied port stands in for
// the missing address: both make the bind fail until it becomes available.
func TestServePrivateAPIRetriesAndShutsDownWithLoopback(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	privateAddr := blocker.Addr().String()

	loopback, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	loopbackAddr := loopback.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := api.NewServer("token", nil, logging.NewLogBroker(), slog.LevelError)
	var wg sync.WaitGroup
	wg.Go(func() { _ = server.Serve(loopback) })

	logs := &syncBuffer{}
	wg.Go(func() {
		servePrivateAPI(ctx, server.Serve, privateAddr, 10*time.Millisecond, slog.New(slog.NewTextHandler(logs, nil)))
	})

	waitFor(t, "first bind failure", func() bool { return strings.Contains(logs.String(), "level=WARN") })
	if !healthy(loopbackAddr) {
		t.Fatal("loopback API must keep working while the private address is unavailable")
	}
	time.Sleep(100 * time.Millisecond) // several retries
	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("logged %d warnings while retrying, want 1", got)
	}

	blocker.Close()
	waitFor(t, "private API", func() bool { return healthy(privateAddr) })
	if !healthy(loopbackAddr) {
		t.Fatal("loopback API stopped after the private listener started")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	wg.Wait() // both listeners returned, without cancelling ctx
	if healthy(privateAddr) || healthy(loopbackAddr) {
		t.Fatal("API still reachable after shutdown")
	}
}

func TestServePrivateAPIStopsRetryingOnCancel(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		servePrivateAPI(ctx, nil, blocker.Addr().String(), time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("servePrivateAPI did not return after cancel")
	}
}

func TestLocalhostAPIDomainIsNotPublished(t *testing.T) {
	for _, domain := range []string{"", "localhost"} {
		cfg := &config.HaloydConfig{API: config.HaloydAPIConfig{Domain: domain}}

		snap, _ := buildSnapshot(nil, nil, cfg.PublicAPIDomain(), nil)
		if snap.APIDomain != "" {
			t.Errorf("domain %q: snapshot API domain = %q, want empty", domain, snap.APIDomain)
		}
		if snap.APIBackend == nil {
			t.Errorf("domain %q: snapshot has no API backend, on-server access needs it", domain)
		}

		domains, err := NewDeploymentManager(nil, cfg).GetCertificateDomains()
		if err != nil {
			t.Fatal(err)
		}
		if len(domains) != 0 {
			t.Errorf("domain %q: certificate domains = %v, want none", domain, domains)
		}
	}
}
