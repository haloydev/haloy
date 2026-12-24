package proxy

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testBodyTimeout = 300 * time.Millisecond

// startBodyTimeoutProxy serves the HTTPS handler over real connections, with
// one backend for the app and API domains.
func startBodyTimeoutProxy(t *testing.T, backend http.HandlerFunc) *httptest.Server {
	t.Helper()
	backendSrv := httptest.NewServer(backend)
	t.Cleanup(backendSrv.Close)
	host, port, err := net.SplitHostPort(backendSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	p := newTestProxy()
	p.bodyIdleTimeout = testBodyTimeout
	rb := NewRouteBuilder()
	rb.AddRoute("app.test", nil, []Backend{{IP: host, Port: port}})
	rb.AddRoute("multi.test", nil, []Backend{{IP: host, Port: port}, {IP: host, Port: port}})
	rb.SetAPIDomain("api.test")
	rb.SetAPIBackend(host, port)
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)

	srv := httptest.NewUnstartedServer(p.httpsHandler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		p.transport.CloseIdleConnections()
		p.apiTransport.CloseIdleConnections()
	})
	return srv
}

func echoBackend(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	_, _ = w.Write(body)
}

func dialH1(t *testing.T, srv *httptest.Server) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn, bufio.NewReader(conn)
}

func TestStalledRequestBodyTimesOut(t *testing.T) {
	srv := startBodyTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/early" {
			// Otherwise net/http waits for the body before responding.
			_ = http.NewResponseController(w).EnableFullDuplex()
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		echoBackend(w, r)
	})
	for _, tc := range []struct {
		name, host, path string
		want             int
	}{
		{"app", "app.test", "/", http.StatusRequestTimeout},
		{"multiple backends", "multi.test", "/", http.StatusRequestTimeout},
		{"API", "api.test", "/", http.StatusRequestTimeout},
		{"backend responds without reading", "app.test", "/early", http.StatusMethodNotAllowed},
		{"unknown host", "unknown.test", "/", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, br := dialH1(t, srv)
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\npartial", tc.path, tc.host)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			if _, err := br.ReadByte(); err == nil {
				t.Error("connection still open")
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Error("connection was not closed")
			}
		})
	}
}

func TestStalledHTTP2RequestBodyTimesOut(t *testing.T) {
	srv := startBodyTimeoutProxy(t, echoBackend)
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = io.WriteString(pw, "partial") }()
	resp := h2Request(t, srv, pr)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
}

// The timeout is about idleness: neither a slow but steady upload nor a slow
// response may be cut off, and the connection must stay reusable.
func TestBodyTimeoutAllowsSlowTraffic(t *testing.T) {
	srv := startBodyTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		time.Sleep(2 * testBodyTimeout)
		if r.Context().Err() != nil {
			t.Error("request canceled while the backend was working")
		}
		_, _ = w.Write(body)
	})
	for _, host := range []string{"app.test", "multi.test", "api.test"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			conn, br := dialH1(t, srv)
			for range 2 {
				fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: 8\r\n\r\n", host)
				for range 8 {
					time.Sleep(testBodyTimeout / 4)
					_, _ = io.WriteString(conn, "x")
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK || string(body) != "xxxxxxxx" {
					t.Fatalf("status = %d, body = %q, err = %v", resp.StatusCode, body, err)
				}
			}
		})
	}
}

// An HTTP/2 client may idle its request stream while the response is flowing.
func TestBodyTimeoutAllowsIdleHTTP2Stream(t *testing.T) {
	srv := startBodyTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		_, _ = io.Copy(w, r.Body)
	})
	pr, pw := io.Pipe()
	resp := h2Request(t, srv, pr)
	defer resp.Body.Close()
	go func() {
		time.Sleep(3 * testBodyTimeout)
		_, _ = io.WriteString(pw, "late")
		pw.Close()
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "late" {
		t.Fatalf("body = %q, err = %v, want late", body, err)
	}
}

func TestBodyTimeoutIgnoresWebSockets(t *testing.T) {
	srv := startBodyTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_, _ = io.Copy(conn, brw)
	})
	conn, br := dialH1(t, srv)
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: app.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	time.Sleep(3 * testBodyTimeout)
	_, _ = io.WriteString(conn, "ping")
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "ping" {
		t.Fatalf("got %q, err = %v", got, err)
	}
}

func h2Request(t *testing.T, srv *httptest.Server, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "app.test"
	client := srv.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Proto, "HTTP/2") {
		t.Fatalf("proto = %s, want HTTP/2", resp.Proto)
	}
	return resp
}
