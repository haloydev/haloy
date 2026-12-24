package proxy

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// closedAfterEOFBody mimics an HTTP/1 server request body whose response has
// started: net/http has closed it, so reads after EOF fail.
type closedAfterEOFBody struct {
	data            *bytes.Reader
	responseStarted chan struct{}
}

func (b *closedAfterEOFBody) Read(p []byte) (int, error) {
	if b.data.Len() == 0 {
		<-b.responseStarted
		return 0, http.ErrBodyReadAfterClose
	}
	n, _ := b.data.Read(p)
	if b.data.Len() == 0 {
		return n, io.EOF
	}
	return n, nil
}

func (b *closedAfterEOFBody) Close() error { return nil }

type signalingRecorder struct {
	*httptest.ResponseRecorder
	started chan struct{}
}

func (r *signalingRecorder) WriteHeader(code int) {
	r.ResponseRecorder.WriteHeader(code)
	close(r.started)
}

// A backend may start responding before the transport has finished its trailing
// read of the request body. That read must not tear down the connection and
// truncate the response.
func TestResponseNotTruncatedWhenRequestBodyClosesAfterEOF(t *testing.T) {
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, "second")
	}))
	defer backendSrv.Close()
	host, port, err := net.SplitHostPort(backendSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	backend := Backend{IP: host, Port: port}

	for _, tc := range []struct {
		name, host string
		backends   []Backend
	}{
		{"single backend", "app.example.com", []Backend{backend}},
		{"multiple backends", "app.example.com", []Backend{backend, backend}},
		{"API backend", "api.example.com", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestProxy()
			defer p.transport.CloseIdleConnections()
			defer p.apiTransport.CloseIdleConnections()
			rb := NewRouteBuilder()
			rb.AddRoute("app.example.com", nil, tc.backends)
			rb.SetAPIDomain("api.example.com")
			rb.SetAPIBackend(host, port)
			cfg, err := rb.Build()
			if err != nil {
				t.Fatal(err)
			}
			p.UpdateConfig(cfg)

			started := make(chan struct{})
			r := httptest.NewRequest(http.MethodPost, "https://"+tc.host+"/", nil)
			r.ContentLength = 5
			r.Body = &closedAfterEOFBody{data: bytes.NewReader([]byte("hello")), responseStarted: started}
			rec := &signalingRecorder{httptest.NewRecorder(), started}
			p.httpsHandler().ServeHTTP(rec, r)
			if got := rec.Body.String(); got != "first second" {
				t.Fatalf("body = %q, want %q", got, "first second")
			}
		})
	}
}
