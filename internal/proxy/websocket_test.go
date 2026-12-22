package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsWebSocketUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		headers    map[string]string
		wantResult bool
	}{
		{
			name: "valid websocket upgrade",
			headers: map[string]string{
				"Upgrade":    "websocket",
				"Connection": "upgrade",
			},
			wantResult: true,
		},
		{
			name: "valid websocket upgrade with keep-alive",
			headers: map[string]string{
				"Upgrade":    "websocket",
				"Connection": "keep-alive, upgrade",
			},
			wantResult: true,
		},
		{
			name: "case insensitive upgrade header",
			headers: map[string]string{
				"Upgrade":    "WebSocket",
				"Connection": "Upgrade",
			},
			wantResult: true,
		},
		{
			name: "case insensitive connection header",
			headers: map[string]string{
				"Upgrade":    "websocket",
				"Connection": "UPGRADE",
			},
			wantResult: true,
		},
		{
			name: "missing upgrade header",
			headers: map[string]string{
				"Connection": "upgrade",
			},
			wantResult: false,
		},
		{
			name: "missing connection header",
			headers: map[string]string{
				"Upgrade": "websocket",
			},
			wantResult: false,
		},
		{
			name: "wrong upgrade value",
			headers: map[string]string{
				"Upgrade":    "h2c",
				"Connection": "upgrade",
			},
			wantResult: false,
		},
		{
			name: "connection without upgrade",
			headers: map[string]string{
				"Upgrade":    "websocket",
				"Connection": "keep-alive",
			},
			wantResult: false,
		},
		{
			name:       "no headers",
			headers:    map[string]string{},
			wantResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest("GET", "http://example.com/ws", nil)
			if err != nil {
				t.Fatalf("failed to create request: %v", err)
			}

			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}

			got := isWebSocketUpgrade(req)
			if got != tt.wantResult {
				t.Errorf("isWebSocketUpgrade() = %v, want %v", got, tt.wantResult)
			}
		})
	}
}

const upgradeResponse = "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"

func webSocketProxy(t *testing.T, backend net.Addr) *Proxy {
	t.Helper()
	host, port, err := net.SplitHostPort(backend.String())
	if err != nil {
		t.Fatal(err)
	}
	rb := NewRouteBuilder()
	rb.AddRoute("example.com", nil, []Backend{{IP: host, Port: port}})
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p := newTestProxy()
	p.UpdateConfig(cfg)
	t.Cleanup(p.transport.CloseIdleConnections)
	return p
}

type webSocketTunnel struct {
	proxy   *Proxy
	client  net.Conn
	backend net.Conn
	done    <-chan struct{}
}

// Send the 101 response but leave it unread so tests can disconnect the
// backend immediately, before waiting for the handshake at the client.
func newWebSocketTunnel(t *testing.T, useTLS bool) webSocketTunnel {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	p := webSocketProxy(t, listener.Addr())
	proxyHandler := p.httpsHandler()
	done := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		proxyHandler.ServeHTTP(w, r)
	})
	newServer := httptest.NewServer
	if useTLS {
		newServer = httptest.NewTLSServer
	}
	front := newServer(handler)
	t.Cleanup(front.Close)

	client, err := net.DialTimeout("tcp", front.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if useTLS {
		config := front.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		config.ServerName = "example.com"
		client = tls.Client(client, config)
	}
	t.Cleanup(func() { client.Close() })

	deadline := time.Now().Add(5 * time.Second)
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	handshake := "GET / HTTP/1.1\r\n" +
		"Host: example.com\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"\r\n"
	if _, err := io.WriteString(client, handshake); err != nil {
		t.Fatal(err)
	}

	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	backend, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backend.Close() })
	if err := backend.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := http.ReadRequest(bufio.NewReader(backend)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(backend, upgradeResponse); err != nil {
		t.Fatal(err)
	}
	return webSocketTunnel{proxy: p, client: client, backend: backend, done: done}
}

func (tunnel webSocketTunnel) readHandshake(t *testing.T) {
	t.Helper()
	assertWebSocketHandshake(t, tunnel.client)
}

func assertWebSocketHandshake(t *testing.T, conn net.Conn) {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != "websocket" || resp.Header.Get("Connection") != "Upgrade" {
		t.Fatalf("unexpected handshake: %s %v", resp.Status, resp.Header)
	}
}

// A declined upgrade must leave the next request on the same connection
// subject to host routing and the protected domain's TLS policy.
func TestDeclinedPublicWebSocketUpgrade(t *testing.T) {
	ca, _ := testClientIdentity(t)
	const public = "public.example.com"
	var calls atomic.Int32
	server, update := testOriginProxy(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host != public || !isWebSocketUpgrade(r) {
			t.Errorf("unexpected backend request for %q", r.Host)
		}
		w.WriteHeader(http.StatusOK)
	}, "")
	update(ca, "")

	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), originTransport(t, public).TLSClientConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	for _, tc := range []struct {
		host string
		want int
	}{
		{public, http.StatusOK},
		{"app.example.com", http.StatusMisdirectedRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		if tc.host == public {
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Connection", "Upgrade")
		}
		if err := req.Write(conn); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != tc.want {
			t.Fatalf("%s: got %d, want %d", tc.host, resp.StatusCode, tc.want)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("backend received %d requests, want 1", got)
	}
}

func (tunnel webSocketTunnel) assertClosed(t *testing.T) {
	t.Helper()
	select {
	case <-tunnel.done:
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket handler did not return after disconnect")
	}
	p := tunnel.proxy
	p.hijackMu.Lock()
	defer p.hijackMu.Unlock()
	if p.hijackGroups != 0 || len(p.hijackConns) != 0 {
		t.Fatalf("still tracking %d groups and %d connections", p.hijackGroups, len(p.hijackConns))
	}
}

func TestWebSocketDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		useTLS bool
	}{
		{"BackendTLS", true},
		{"BackendTCP", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tunnel := newWebSocketTunnel(t, tc.useTLS)
			tunnel.backend.Close()
			tunnel.readHandshake(t)
			if _, err := tunnel.client.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("client read after backend disconnect = %v, want EOF", err)
			}
			tunnel.assertClosed(t)
		})
	}

	t.Run("Client", func(t *testing.T) {
		tunnel := newWebSocketTunnel(t, true)
		tunnel.readHandshake(t)
		tunnel.client.Close()
		if _, err := tunnel.backend.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("backend read after client disconnect = %v, want EOF", err)
		}
		tunnel.assertClosed(t)
	})

	t.Run("Simultaneous", func(t *testing.T) {
		tunnel := newWebSocketTunnel(t, true)
		tunnel.readHandshake(t)
		var wg sync.WaitGroup
		wg.Go(func() { tunnel.client.Close() })
		wg.Go(func() { tunnel.backend.Close() })
		wg.Wait()
		tunnel.assertClosed(t)
	})
}

func TestShutdown_ForceClosesWebSocketTunnels(t *testing.T) {
	tunnel := newWebSocketTunnel(t, false)
	tunnel.readHandshake(t)
	p, clientConn := tunnel.proxy, tunnel.client

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- p.Shutdown(ctx) }()

	select {
	case err := <-shutdownDone:
		if err == nil || !strings.Contains(err.Error(), "websocket") {
			t.Errorf("Shutdown() error = %v, want websocket drain error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown() did not return after force-closing websocket tunnels")
	}

	// The tunnel must be closed now: draining the client connection should
	// end in EOF or a reset, not a read timeout.
	clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	rest := make([]byte, 256)
	for {
		if _, err := clientConn.Read(rest); err != nil {
			if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
				t.Error("client connection still open after Shutdown()")
			}
			break
		}
	}

	assertNoPackageGoroutineLeaks(t, "github.com/haloydev/haloy/internal/proxy")
}

func assertNoPackageGoroutineLeaks(t *testing.T, pkgPath string) {
	t.Helper()
	prof := pprof.Lookup("goroutineleak")
	if prof == nil {
		t.Fatal("goroutineleak profile unavailable")
	}
	runtime.GC()
	var buf bytes.Buffer
	if err := prof.WriteTo(&buf, 1); err != nil {
		t.Fatalf("goroutineleak WriteTo() error = %v", err)
	}
	if strings.Contains(buf.String(), pkgPath) {
		t.Fatalf("detected leaked goroutine in %s:\n%s", pkgPath, buf.String())
	}
}
