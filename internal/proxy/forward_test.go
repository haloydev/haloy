package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startForwardTestProxy(t *testing.T, backendHandler http.HandlerFunc) (*Proxy, http.Handler) {
	t.Helper()
	backend := httptest.NewTestServer(t, backendHandler)
	backend.Start()
	host, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	p := newTestProxy()
	t.Cleanup(p.transport.CloseIdleConnections)

	rb := NewRouteBuilder()
	rb.AddRoute("example.com", nil, []Backend{{IP: host, Port: port}})
	cfg, err := rb.Build()
	if err != nil {
		t.Fatal(err)
	}
	p.UpdateConfig(cfg)
	return p, p.httpsHandler()
}

func TestForwardHTTP_StripsHopByHopAndPreservesTETrailers(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		gotHeaders <- r.Header.Clone()
		w.Header().Set("Connection", "X-Resp-Hop")
		w.Header().Set("X-Resp-Hop", "secret-hop")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("X-App-Header", "kept")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok")
	})

	r := httptest.NewRequest(http.MethodGet, "https://example.com/check", nil)
	r.Header.Set("Connection", "keep-alive, X-Custom-Hop")
	r.Header.Set("X-Custom-Hop", "drop-me")
	r.Header.Set("Keep-Alive", "timeout=5")
	r.Header.Set("Proxy-Authorization", "Basic secret")
	r.Header.Set("TE", "trailers")
	r.Header.Set("X-Normal", "value")

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	reqHeaders := <-gotHeaders
	if got := reqHeaders.Get("X-Custom-Hop"); got != "" {
		t.Errorf("X-Custom-Hop = %q, want stripped", got)
	}
	if got := reqHeaders.Get("Proxy-Authorization"); got != "" {
		t.Errorf("Proxy-Authorization = %q, want stripped", got)
	}
	if got := reqHeaders.Get("Te"); got != "trailers" {
		t.Errorf("Te = %q, want trailers", got)
	}
	if got := reqHeaders.Get("X-Normal"); got != "value" {
		t.Errorf("X-Normal = %q, want value", got)
	}
	if got := reqHeaders.Get("User-Agent"); got != "" {
		t.Errorf("User-Agent = %q, want empty (no default Go-http-client)", got)
	}

	if got := w.Header().Get("X-Resp-Hop"); got != "" {
		t.Errorf("response X-Resp-Hop = %q, want stripped", got)
	}
	if got := w.Header().Get("Keep-Alive"); got != "" {
		t.Errorf("response Keep-Alive = %q, want stripped", got)
	}
	if got := w.Header().Get("X-App-Header"); got != "kept" {
		t.Errorf("response X-App-Header = %q, want kept", got)
	}
}

func TestForwardHTTP_SanitizesQueryParams(t *testing.T) {
	for _, tt := range []struct {
		name, query, limit, want string
	}{
		{"semicolon", "a=1;b=2&c=3", "", "c=3"},
		{"custom parameter limit", "a=1&b=2&c=3", "2", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.limit != "" {
				t.Setenv("GODEBUG", "urlmaxqueryparams="+tt.limit)
			}
			_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.RawQuery; got != tt.want {
					t.Errorf("forwarded query = %q, want %q", got, tt.want)
				}
			})
			r := httptest.NewRequest(http.MethodGet, "https://example.com/search?"+tt.query, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", w.Code)
			}
		})
	}
}

func TestForwardHTTP_EarlyRejectionWhileWritingHeaders(t *testing.T) {
	// A backend can reject even a bodyless request while the transport is
	// still writing headers. Under -race this catches premature request reuse.
	p := newTestProxy()
	defer p.transport.CloseIdleConnections()
	p.transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			server.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.CopyN(io.Discard, server, 4096); err != nil {
				return
			}
			io.WriteString(server, "HTTP/1.1 431 Request Header Fields Too Large\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			io.Copy(io.Discard, server)
		}()
		return client, nil
	}

	route := &Route{Backends: []Backend{{IP: "127.0.0.1", Port: "8080"}}}
	value := strings.Repeat("x", 96<<10)
	for range 10 {
		r := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		r.Header.Set("X-Large", value)
		w := httptest.NewRecorder()
		p.proxyToBackend(w, r, route, time.Now())
		if w.Code != http.StatusRequestHeaderFieldsTooLarge {
			t.Fatalf("status = %d, want 431", w.Code)
		}
	}
}

func TestForwardHTTP_EarlyHints(t *testing.T) {
	const link = "</style.css>; rel=preload; as=style"
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", link)
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.WriteHeader(http.StatusOK)
	})
	hints := make(chan string, 1)
	trace := &httptrace.ClientTrace{
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			if code == http.StatusEarlyHints {
				hints <- h.Get("Link")
			}
			return nil
		},
	}
	ctx := httptrace.WithClientTrace(t.Context(), trace)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httptest.NewTestServer(t, handler).Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Link") != "" {
		t.Errorf("unexpected final response: %s %v", resp.Status, resp.Header)
	}
	select {
	case got := <-hints:
		if got != link {
			t.Errorf("early hint = %q, want %q", got, link)
		}
	default:
		t.Error("missing 103 Early Hints")
	}
}

func TestForwardHTTP_RejectsUnrequestedUpgrade(t *testing.T) {
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "example")
		w.WriteHeader(http.StatusSwitchingProtocols)
	})
	r := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", w.Code)
	}
}

func TestForwardHTTP_RejectsConnect(t *testing.T) {
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("backend should not receive CONNECT request")
	})

	r := httptest.NewRequest(http.MethodConnect, "https://example.com/", nil)
	r.Host = "example.com"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusBadGateway {
		t.Errorf("CONNECT status = %d, want %d", w.Code, http.StatusBadGateway)
	}
}

func TestForwardHTTP_EmptyResponse(t *testing.T) {
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	r := httptest.NewRequest(http.MethodDelete, "https://example.com/item/1", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Errorf("body len = %d, want 0", w.Body.Len())
	}
}

func TestForwardHTTP_StreamsHeadersAndBody(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, first, second string
		fixedLength                      bool
	}{
		{"SSE", "text/event-stream", "data: first\n\n", "data: second\n\n", false},
		{"chunked", "application/x-ndjson", "{\"n\":1}\n", "{\"n\":2}\n", false},
		{"fixed length", "text/plain", "hello", " world", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Wait for the client to receive headers, then each chunk in turn.
			next := make(chan struct{}, 1)
			defer close(next)
			_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				if tt.fixedLength {
					w.Header().Set("Content-Length", strconv.Itoa(len(tt.first)+len(tt.second)))
				}
				flusher := w.(http.Flusher)
				flusher.Flush()
				<-next
				io.WriteString(w, tt.first)
				flusher.Flush()
				<-next
				io.WriteString(w, tt.second)
			})

			client := httptest.NewTestServer(t, handler).Client()
			client.Timeout = 5 * time.Second
			resp, err := client.Get("http://example.com/stream")
			if err != nil {
				t.Fatalf("waiting for headers: %v", err)
			}
			defer resp.Body.Close()
			next <- struct{}{}
			first := make([]byte, len(tt.first))
			if _, err := io.ReadFull(resp.Body, first); err != nil {
				t.Fatalf("waiting for first chunk: %v", err)
			}
			if string(first) != tt.first {
				t.Fatalf("first chunk = %q, want %q", first, tt.first)
			}
			next <- struct{}{}
			rest, err := io.ReadAll(resp.Body)
			if err != nil || string(rest) != tt.second {
				t.Errorf("second chunk = %q, %v, want %q", rest, err, tt.second)
			}
		})
	}
}

func TestForwardHTTP_ResponseTrailers(t *testing.T) {
	_, handler := startForwardTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Checksum")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "payload")
		w.Header().Set("X-Checksum", "abc123")
	})

	resp, err := httptest.NewTestServer(t, handler).Client().Get("http://example.com/trailer")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "payload" {
		t.Errorf("body = %q, want payload", string(body))
	}
	if got := resp.Trailer.Get("X-Checksum"); got != "abc123" {
		t.Errorf("Trailer X-Checksum = %q, want abc123", got)
	}
}
