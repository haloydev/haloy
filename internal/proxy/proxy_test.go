package proxy

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/proxywire"
)

func TestConfigFindRoute(t *testing.T) {
	rb := NewRouteBuilder()
	rb.AddRoute("example.com", []string{"www.example.com", "alias.example.com"}, []Backend{{IP: "10.0.0.1", Port: "8080"}})
	rb.AddRoute("other.com", nil, []Backend{{IP: "10.0.0.2", Port: "8080"}})

	config, err := rb.Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}

	tests := []struct {
		name      string
		host      string
		wantNil   bool
		wantCanon string
	}{
		{
			name:      "find by canonical domain",
			host:      "example.com",
			wantNil:   false,
			wantCanon: "example.com",
		},
		{
			name:      "find by alias",
			host:      "www.example.com",
			wantNil:   false,
			wantCanon: "example.com",
		},
		{
			name:      "find by second alias",
			host:      "alias.example.com",
			wantNil:   false,
			wantCanon: "example.com",
		},
		{
			name:      "case insensitive canonical",
			host:      "ExAmPlE.CoM",
			wantNil:   false,
			wantCanon: "example.com",
		},
		{
			name:    "unknown domain returns nil",
			host:    "unknown.com",
			wantNil: true,
		},
		{
			name:      "find other route",
			host:      "other.com",
			wantNil:   false,
			wantCanon: "other.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route := config.FindRoute(tt.host)

			if tt.wantNil {
				if route != nil {
					t.Errorf("FindRoute() = %v, want nil", route)
				}
				return
			}

			if route == nil {
				t.Fatal("FindRoute() = nil, want non-nil")
			}

			if route.Canonical != tt.wantCanon {
				t.Errorf("FindRoute().Canonical = %q, want %q", route.Canonical, tt.wantCanon)
			}
		})
	}
}

func TestNextBackend_SingleBackend(t *testing.T) {
	route := &Route{
		Canonical: "example.com",
		Backends:  []Backend{{IP: "10.0.0.1", Port: "8080"}},
	}

	// Call multiple times - should always return the same backend
	for range 5 {
		backend := route.nextBackend()
		if backend.IP != "10.0.0.1" || backend.Port != "8080" {
			t.Errorf("nextBackend() = %v, want {10.0.0.1 8080}", backend)
		}
	}
}

func TestNextBackend_RoundRobin(t *testing.T) {
	route := &Route{
		Canonical: "example.com",
		Backends: []Backend{
			{IP: "10.0.0.1", Port: "8080"},
			{IP: "10.0.0.2", Port: "8080"},
			{IP: "10.0.0.3", Port: "8080"},
		},
	}

	// Expect round-robin order: 1, 2, 3, 1, 2, 3, ...
	expected := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.1", "10.0.0.2", "10.0.0.3"}

	for i, expectedIP := range expected {
		backend := route.nextBackend()
		if backend.IP != expectedIP {
			t.Errorf("nextBackend() call %d: got IP %s, want %s", i, backend.IP, expectedIP)
		}
	}
}

func TestNextBackend_IndependentRoutes(t *testing.T) {
	route1 := &Route{
		Canonical: "example1.com",
		Backends: []Backend{
			{IP: "10.0.0.1", Port: "8080"},
			{IP: "10.0.0.2", Port: "8080"},
		},
	}

	route2 := &Route{
		Canonical: "example2.com",
		Backends: []Backend{
			{IP: "10.0.1.1", Port: "8080"},
			{IP: "10.0.1.2", Port: "8080"},
		},
	}

	// First call to route1
	b1 := route1.nextBackend()
	if b1.IP != "10.0.0.1" {
		t.Errorf("route1 first call: got %s, want 10.0.0.1", b1.IP)
	}

	// First call to route2 - should still start at index 0
	b2 := route2.nextBackend()
	if b2.IP != "10.0.1.1" {
		t.Errorf("route2 first call: got %s, want 10.0.1.1", b2.IP)
	}

	// Second call to route1 - should continue its own sequence
	b1 = route1.nextBackend()
	if b1.IP != "10.0.0.2" {
		t.Errorf("route1 second call: got %s, want 10.0.0.2", b1.IP)
	}

	// Second call to route2 - should continue its own sequence
	b2 = route2.nextBackend()
	if b2.IP != "10.0.1.2" {
		t.Errorf("route2 second call: got %s, want 10.0.1.2", b2.IP)
	}
}

func TestNextBackend_Concurrent(t *testing.T) {
	route := &Route{
		Canonical: "example.com",
		Backends: []Backend{
			{IP: "10.0.0.1", Port: "8080"},
			{IP: "10.0.0.2", Port: "8080"},
		},
	}

	var wg sync.WaitGroup
	results := make(chan string, 100)

	// Spawn many goroutines to test concurrent access
	for range 100 {
		wg.Go(func() {
			backend := route.nextBackend()
			results <- backend.IP
		})
	}

	wg.Wait()
	close(results)

	// Count results - should be roughly 50/50 split
	counts := make(map[string]int)
	for ip := range results {
		counts[ip]++
	}

	// Just verify we got results for both backends (no crashes)
	if counts["10.0.0.1"] == 0 || counts["10.0.0.2"] == 0 {
		t.Errorf("Expected both backends to be selected, got: %v", counts)
	}
}

func TestExtractHost(t *testing.T) {
	tests := []struct {
		name     string
		hostPort string
		want     string
	}{
		{
			name:     "host without port",
			hostPort: "example.com",
			want:     "example.com",
		},
		{
			name:     "host with port",
			hostPort: "example.com:8080",
			want:     "example.com",
		},
		{
			name:     "host with standard https port",
			hostPort: "example.com:443",
			want:     "example.com",
		},
		{
			name:     "uppercase host normalized",
			hostPort: "EXAMPLE.COM",
			want:     "example.com",
		},
		{
			name:     "uppercase host with port normalized",
			hostPort: "EXAMPLE.COM:8080",
			want:     "example.com",
		},
		{
			name:     "ipv4 address",
			hostPort: "192.168.1.1:8080",
			want:     "192.168.1.1",
		},
		{
			name:     "ipv6 address with port",
			hostPort: "[::1]:8080",
			want:     "::1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractHost(tt.hostPort)
			if got != tt.want {
				t.Errorf("extractHost(%q) = %q, want %q", tt.hostPort, got, tt.want)
			}
		})
	}
}

func TestNew(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := New(logger, nil)

	if p == nil {
		t.Fatal("New() returned nil")
	}

	config := p.GetConfig()
	if config == nil {
		t.Fatal("GetConfig() returned nil")
	}

	if config.RouteCount() != 0 {
		t.Errorf("initial RouteCount() = %d, want 0", config.RouteCount())
	}
}

type routeTableRecorder struct {
	config *Config
}

func (r *routeTableRecorder) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return nil, nil
}

func (r *routeTableRecorder) SetRouteTable(config *Config) {
	r.config = config
}

func TestUpdateConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := &routeTableRecorder{}
	p := New(logger, recorder)

	rb := NewRouteBuilder()
	rb.SetAPIDomain("api.example.com")
	rb.AddRoute("example.com", nil, []Backend{{IP: "10.0.0.1", Port: "8080"}})
	newConfig, err := rb.Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}

	p.UpdateConfig(newConfig)

	got := p.GetConfig()
	if got != newConfig {
		t.Error("GetConfig() did not return the updated config")
	}

	if got.RouteCount() != 1 {
		t.Errorf("RouteCount() = %d, want 1", got.RouteCount())
	}

	if got.APIDomain() != "api.example.com" {
		t.Errorf("APIDomain() = %q, want %q", got.APIDomain(), "api.example.com")
	}

	// The route table must be forwarded to the cert loader.
	if recorder.config != newConfig {
		t.Error("UpdateConfig() did not forward the route table to the cert loader")
	}
}

func TestHTTPHandler_LocalhostAPIRequiresLoopback(t *testing.T) {
	apiBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "api")
	}))
	defer apiBackend.Close()

	backendURL, err := url.Parse(apiBackend.URL)
	if err != nil {
		t.Fatal(err)
	}
	backendHost, backendPort, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := New(logger, nil)

	rb := NewRouteBuilder()
	rb.SetAPIBackend(backendHost, backendPort)
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)

	handler := p.httpHandler()

	// A remote client spoofing Host: localhost must not reach the API.
	r := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	r.RemoteAddr = "203.0.113.9:44321"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusMovedPermanently {
		t.Errorf("remote request with Host localhost: status = %d, want %d (redirect, not API)", w.Code, http.StatusMovedPermanently)
	}

	// A genuine loopback connection gets the API.
	r = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	r.RemoteAddr = "127.0.0.1:53422"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "api" {
		t.Errorf("loopback request with Host localhost: status = %d body = %q, want API response", w.Code, w.Body.String())
	}

	// IPv6 loopback works too.
	r = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	r.RemoteAddr = "[::1]:53423"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("IPv6 loopback request: status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHTTPSHandler_APIDomainForwardsToBackend(t *testing.T) {
	var gotForwardedFor string
	apiBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForwardedFor = r.Header.Get("X-Forwarded-For")
		io.WriteString(w, "api")
	}))
	defer apiBackend.Close()

	backendURL, err := url.Parse(apiBackend.URL)
	if err != nil {
		t.Fatal(err)
	}
	backendHost, backendPort, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	p := newTestProxy()
	rb := NewRouteBuilder()
	rb.SetAPIDomain("api.example.com")
	rb.SetAPIBackend(backendHost, backendPort)
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)

	handler := p.httpsHandler()

	r := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/version", nil)
	r.RemoteAddr = "203.0.113.9:44321"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK || w.Body.String() != "api" {
		t.Fatalf("status = %d body = %q, want API backend response", w.Code, w.Body.String())
	}
	if gotForwardedFor != "203.0.113.9" {
		t.Errorf("X-Forwarded-For = %q, want %q (rate limiting needs the real client IP)", gotForwardedFor, "203.0.113.9")
	}
}

func TestHTTPSHandler_APIDomainWithoutBackendIs503(t *testing.T) {
	p := newTestProxy()
	rb := NewRouteBuilder()
	rb.SetAPIDomain("api.example.com")
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)

	r := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/version", nil)
	w := httptest.NewRecorder()
	p.httpsHandler().ServeHTTP(w, r)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d when no control plane backend is configured", w.Code, http.StatusServiceUnavailable)
	}
}

func failoverBackends(t *testing.T, handler http.HandlerFunc) (dead, live Backend) {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)

	liveHost, livePort, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// Reserve a port and close it so dialing it fails.
	deadListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadHost, deadPort, err := net.SplitHostPort(deadListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	deadListener.Close()

	return Backend{IP: deadHost, Port: deadPort}, Backend{IP: liveHost, Port: livePort}
}

func countBackendDials(p *Proxy) func() uint32 {
	// Force each attempt to open a connection so we can count retries.
	p.transport.DisableKeepAlives = true
	dial := p.transport.DialContext
	var dials atomic.Uint32
	p.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return dial(ctx, network, addr)
	}
	return dials.Load
}

func TestProxyToBackend_DialFailover(t *testing.T) {
	dead, live := failoverBackends(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	p := newTestProxy()
	defer p.transport.CloseIdleConnections()
	dials := countBackendDials(p)
	route := &Route{Canonical: "example.com", Backends: []Backend{live, dead}}

	// The second request wraps around to live on retry. The third starts there.
	for i, wantDials := range []uint32{1, 2, 1} {
		before := dials()
		r := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		w := httptest.NewRecorder()
		p.proxyToBackend(w, r, route, time.Now())

		if w.Code != http.StatusOK || w.Body.String() != "ok" {
			t.Errorf("request %d: status = %d body = %q, want 200 and ok", i, w.Code, w.Body.String())
		}
		if got := dials() - before; got != wantDials {
			t.Errorf("request %d: dials = %d, want %d", i, got, wantDials)
		}
	}
}

func TestProxyToBackend_ConcurrentDialFailover(t *testing.T) {
	dead, live := failoverBackends(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	route := &Route{Canonical: "example.com", Backends: []Backend{dead, live}}
	p := newTestProxy()
	defer p.transport.CloseIdleConnections()

	// Hold A's first dial until B has used the next round-robin slot.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	dial := p.transport.DialContext
	var first sync.Once
	p.transport.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		if addr != net.JoinHostPort(dead.IP, dead.Port) {
			return dial(dialCtx, network, addr)
		}
		first.Do(func() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return nil, &net.OpError{Op: "dial", Net: network, Err: net.ErrClosed}
	}

	request := func() int {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/", nil)
		w := httptest.NewRecorder()
		p.proxyToBackend(w, r, route, time.Now())
		return w.Code
	}
	done := make(chan int, 1)
	go func() { done <- request() }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("timed out waiting for A to dial the first backend")
	}
	if status := request(); status != http.StatusOK {
		t.Errorf("request B: status = %d, want 200", status)
	}
	close(release)
	select {
	case status := <-done:
		if status != http.StatusOK {
			t.Errorf("request A: status = %d, want 200 after failover", status)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for A to retry")
	}
	if got := route.next.Load(); got != 2 {
		t.Errorf("round-robin counter = %d, want 2", got)
	}
}

func TestProxyToBackend_RequestBody(t *testing.T) {
	dead, live := failoverBackends(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
			return
		}
		if r.URL.Path == "/abort" {
			panic(http.ErrAbortHandler)
		}
		w.Write(body)
	})

	const (
		fixed   = "Content-Length: 5\r\n\r\nhello"
		chunked = "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n"
	)
	for _, tt := range []struct {
		name       string
		backends   []Backend
		body       string
		path       string
		cancel     bool
		wantStatus int
		wantDials  uint32
	}{
		{"first succeeds", []Backend{live, dead}, fixed, "/", false, http.StatusOK, 1},
		{"fixed length failover", []Backend{dead, live}, fixed, "/", false, http.StatusOK, 2},
		{"chunked failover", []Backend{dead, live}, chunked, "/", false, http.StatusOK, 2},
		{"both unavailable", []Backend{dead, dead}, fixed, "/", false, http.StatusBadGateway, 2},
		{"canceled", []Backend{dead, live}, fixed, "/", true, http.StatusBadGateway, 0},
		{"backend aborts after read", []Backend{live, live}, fixed, "/abort", false, http.StatusBadGateway, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestProxy()
			defer p.transport.CloseIdleConnections()
			dials := countBackendDials(p)

			// Parse a real HTTP body so reads after Close fail.
			raw := "POST " + tt.path + " HTTP/1.1\r\nHost: example.com\r\n" + tt.body
			r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if tt.cancel {
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				r = r.WithContext(ctx)
			}
			route := &Route{Canonical: "example.com", Backends: tt.backends}
			w := httptest.NewRecorder()
			p.proxyToBackend(w, r, route, time.Now())

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if w.Code == http.StatusOK && w.Body.String() != "hello" {
				t.Errorf("echoed body = %q, want hello", w.Body.String())
			}
			if got := dials(); got != tt.wantDials {
				t.Errorf("dials = %d, want %d", got, tt.wantDials)
			}
			if _, err := r.Body.Read(make([]byte, 1)); err != http.ErrBodyReadAfterClose {
				t.Errorf("read after proxy returned: %v, want closed body", err)
			}
		})
	}
}

func TestProxyToBackend_StreamsBodyAfterDialFailover(t *testing.T) {
	started := make(chan struct{})
	dead, live := failoverBackends(t, func(w http.ResponseWriter, r *http.Request) {
		prefix := make([]byte, 5)
		if _, err := io.ReadFull(r.Body, prefix); err != nil {
			t.Errorf("reading prefix: %v", err)
			return
		}
		close(started)
		rest, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading rest: %v", err)
			return
		}
		w.Write(append(prefix, rest...))
	})
	p := newTestProxy()
	defer p.transport.CloseIdleConnections()
	route := &Route{Canonical: "example.com", Backends: []Backend{dead, live}}
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() {
		defer writer.Close()
		if _, err := io.WriteString(writer, "hello"); err != nil {
			return
		}
		// Withhold the rest until the backend sees the first chunk.
		select {
		case <-started:
			io.WriteString(writer, " world")
		case <-time.After(5 * time.Second):
			writer.CloseWithError(io.ErrNoProgress)
		}
	}()

	r := httptest.NewRequest(http.MethodPut, "https://example.com/", reader)
	w := httptest.NewRecorder()
	p.proxyToBackend(w, r, route, time.Now())
	if w.Code != http.StatusOK || w.Body.String() != "hello world" {
		t.Errorf("status = %d body = %q, want streamed upload to reach the live backend", w.Code, w.Body.String())
	}
}

func TestProxyToBackend_DoesNotNegotiateCompression(t *testing.T) {
	received := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			io.WriteString(gz, "hello")
			gz.Close()
			return
		}
		io.WriteString(w, "hello")
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	backendHost, backendPort, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	p := newTestProxy()
	route := &Route{
		Canonical: "example.com",
		Backends:  []Backend{{IP: backendHost, Port: backendPort}},
	}

	// httptest.NewRequest sends no Accept-Encoding, unlike Go's default client.
	r := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	w := httptest.NewRecorder()
	p.proxyToBackend(w, r, route, time.Now())

	if got := <-received; got != "" {
		t.Errorf("backend saw Accept-Encoding %q, want none", got)
	}
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want none", got)
	}
	if got := w.Body.String(); got != "hello" {
		t.Errorf("body = %q, want %q", got, "hello")
	}
}

type stubCertLoader struct{}

func (stubCertLoader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return nil, nil
}

func TestStart_BindErrorIsReturned(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	p := New(slog.New(slog.NewTextHandler(io.Discard, nil)), stubCertLoader{})
	if err := p.Start(occupied.Addr().String(), "127.0.0.1:0"); err == nil {
		p.Shutdown(t.Context())
		t.Fatal("Start() on an occupied port should return an error")
	}
}

func TestStartAndShutdown(t *testing.T) {
	p := New(slog.New(slog.NewTextHandler(io.Discard, nil)), stubCertLoader{})
	if err := p.Start("127.0.0.1:0", "127.0.0.1:0"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	select {
	case err := <-p.Err():
		t.Fatalf("unexpected fatal listener error: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := p.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

// The control plane can spend minutes loading an uploaded image before it
// writes a response, so API traffic must not share the application backend's
// response header timeout.
func TestProxyToAPIBackend_NotBoundByAppResponseHeaderTimeout(t *testing.T) {
	const backendDelay = 200 * time.Millisecond
	slowBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(backendDelay)
		io.WriteString(w, "done")
	}))
	defer slowBackend.Close()

	backendURL, err := url.Parse(slowBackend.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	p := newTestProxy()
	// Shrink the app timeout far below the backend delay so the test proves the
	// API path uses a different transport, not just a longer timeout.
	p.transport.ResponseHeaderTimeout = backendDelay / 4

	// imageLoadTimeout in internal/api is 10 minutes; the API transport must
	// wait at least that long or image uploads fail at the proxy.
	if p.apiTransport.ResponseHeaderTimeout < 10*time.Minute {
		t.Fatalf("apiTransport.ResponseHeaderTimeout = %s, want >= 10m to cover image loads", p.apiTransport.ResponseHeaderTimeout)
	}

	rb := NewRouteBuilder()
	rb.SetAPIDomain("api.example.com")
	rb.SetAPIBackend(host, port)
	rb.AddRoute("app.example.com", nil, []Backend{{IP: host, Port: port}})
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)
	handler := p.httpsHandler()

	r := httptest.NewRequest(http.MethodPost, "https://api.example.com/v1/images/upload", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "done" {
		t.Fatalf("API request: status = %d body = %q, want slow control-plane response to be delivered", w.Code, w.Body.String())
	}

	// The same slow backend behind an app route still trips the app timeout.
	r = httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Errorf("app request: status = %d, want %d from the app response header timeout", w.Code, http.StatusBadGateway)
	}
}

// newRedirectTestProxy builds a proxy with one route: example.com canonical,
// www.example.com alias, and no backends (redirects happen before backend
// selection, so none are needed).
func newRedirectTestProxy(t *testing.T) *Proxy {
	t.Helper()
	p := newTestProxy()
	rb := NewRouteBuilder()
	rb.AddRoute("example.com", []string{"www.example.com"}, nil)
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)
	return p
}

func TestHTTPHandler_RedirectsAliasToCanonicalHTTPS(t *testing.T) {
	p := newRedirectTestProxy(t)
	handler := p.httpHandler()

	tests := []struct {
		name         string
		url          string
		wantLocation string
	}{
		{
			name:         "alias redirects straight to canonical in one hop",
			url:          "http://www.example.com/path?q=1",
			wantLocation: "https://example.com/path?q=1",
		},
		{
			name:         "canonical keeps host",
			url:          "http://example.com/path?q=1",
			wantLocation: "https://example.com/path?q=1",
		},
		{
			name:         "canonical preserves encoded slash",
			url:          "http://example.com/items/a%2Fb?q=1",
			wantLocation: "https://example.com/items/a%2Fb?q=1",
		},
		{
			name:         "alias preserves encoded slash",
			url:          "http://www.example.com/items/a%2Fb?q=1",
			wantLocation: "https://example.com/items/a%2Fb?q=1",
		},
		{
			name:         "alias host is case-insensitive and port is stripped",
			url:          "http://WWW.Example.com:80/",
			wantLocation: "https://example.com/",
		},
		{
			name:         "unknown host keeps host",
			url:          "http://unknown.test/x",
			wantLocation: "https://unknown.test/x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tt.url, nil)
			r.RemoteAddr = "203.0.113.9:44321"
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			if w.Code != http.StatusMovedPermanently {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusMovedPermanently)
			}
			if got := w.Header().Get("Location"); got != tt.wantLocation {
				t.Errorf("Location = %q, want %q", got, tt.wantLocation)
			}
		})
	}

	t.Run("ACME challenge on alias is not redirected", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "http://www.example.com/.well-known/acme-challenge/token", nil)
		r.RemoteAddr = "203.0.113.9:44321"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		if w.Code == http.StatusMovedPermanently {
			t.Errorf("ACME challenge was redirected (Location = %q), want it forwarded to the challenge server", w.Header().Get("Location"))
		}
	})
}

func TestHTTPSHandler_RedirectsAliasToCanonical(t *testing.T) {
	p := newRedirectTestProxy(t)
	handler := p.httpsHandler()

	for _, suffix := range []string{"/path?q=1", "/items/a%2Fb?q=1", "/items/a%2fb?q=1"} {
		t.Run("alias redirects to canonical"+suffix, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "https://www.example.com"+suffix, nil)
			r.RemoteAddr = "203.0.113.9:44321"
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			if w.Code != http.StatusMovedPermanently {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusMovedPermanently)
			}
			if got, want := w.Header().Get("Location"), "https://example.com"+suffix; got != want {
				t.Errorf("Location = %q, want %q", got, want)
			}
		})
	}

	t.Run("canonical is not redirected to itself", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "https://example.com/path?q=1", nil)
		r.RemoteAddr = "203.0.113.9:44321"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		if w.Code == http.StatusMovedPermanently {
			t.Errorf("canonical host was redirected (Location = %q)", w.Header().Get("Location"))
		}
	})
}

// discardResponseWriter is a ResponseWriter that throws the body away, so
// benchmarks measure the proxy rather than a recorder's growing buffer.
type discardResponseWriter struct {
	header http.Header
}

func (w *discardResponseWriter) Header() http.Header         { return w.header }
func (w *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

func BenchmarkProxyToBackend(b *testing.B) {
	body := make([]byte, 64*1024)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		b.Fatal(err)
	}
	host, port, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		b.Fatal(err)
	}

	p := newTestProxy()
	rb := NewRouteBuilder()
	rb.AddRoute("example.com", nil, []Backend{{IP: host, Port: port}})
	config, err := rb.Build()
	if err != nil {
		b.Fatal(err)
	}
	p.UpdateConfig(config)
	handler := p.httpsHandler()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
			handler.ServeHTTP(&discardResponseWriter{header: http.Header{}}, r)
		}
	})
}

// Running the haloy CLI on the server against localhost must work with and
// without an API domain, while remote clients cannot get to the API by sending
// Host: localhost.
func TestLocalhostAPIAccess(t *testing.T) {
	apiBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "api")
	}))
	defer apiBackend.Close()
	backendHost, backendPort, err := net.SplitHostPort(apiBackend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, apiDomain := range []string{"", "api.example.com"} {
		t.Run("api domain "+apiDomain, func(t *testing.T) {
			cfg, err := ConfigFromSnapshot(&proxywire.Snapshot{
				APIDomain:  apiDomain,
				APIBackend: &proxywire.Backend{IP: backendHost, Port: backendPort},
			})
			if err != nil {
				t.Fatal(err)
			}
			p := newTestProxy()
			p.UpdateConfig(cfg)

			r := httptest.NewRequest(http.MethodGet, "http://localhost/v1/version", nil)
			r.RemoteAddr = "127.0.0.1:53422"
			w := httptest.NewRecorder()
			p.httpHandler().ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.String() != "api" {
				t.Errorf("on-server request: status = %d body = %q, want API response", w.Code, w.Body.String())
			}

			r = httptest.NewRequest(http.MethodGet, "https://localhost/v1/version", nil)
			r.RemoteAddr = "203.0.113.9:44321"
			w = httptest.NewRecorder()
			p.httpsHandler().ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Errorf("remote HTTPS request with Host localhost: status = %d, want %d", w.Code, http.StatusNotFound)
			}
		})
	}
}
