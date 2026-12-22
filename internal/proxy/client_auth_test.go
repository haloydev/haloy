package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/proxywire"
)

func testClientIdentity(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	caKey, leafKey := key(), key()
	ca := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	client := &x509.Certificate{
		NotBefore:   ca.NotBefore,
		NotAfter:    ca.NotAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leaf, err := x509.CreateCertificate(rand.Reader, client, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root})),
		tls.Certificate{Certificate: [][]byte{leaf}, PrivateKey: leafKey}
}

func TestClientAuthSnapshotValidation(t *testing.T) {
	pemCA, _ := testClientIdentity(t)
	protected := proxywire.Route{Canonical: "example.com", ClientCAPEM: pemCA}
	public := proxywire.Route{Canonical: "EXAMPLE.COM"}
	for name, routes := range map[string][]proxywire.Route{
		"bad PEM":               {{Canonical: "example.com", ClientCAPEM: "not a CA"}},
		"unknown proxy":         {{Canonical: "example.com", ClientCAPEM: pemCA, TrustedProxy: "other"}},
		"missing CA":            {{Canonical: "example.com", TrustedProxy: "cloudflare"}},
		"missing host":          {{ClientCAPEM: pemCA}},
		"invalid alias":         {{Canonical: "example.com", Aliases: []string{"bad:port"}, ClientCAPEM: pemCA}},
		"API canonical":         {{Canonical: "API.example.com", ClientCAPEM: pemCA}},
		"API alias":             {{Canonical: "example.com", Aliases: []string{"API.example.com"}, ClientCAPEM: pemCA}},
		"protected then public": {protected, public},
		"public then protected": {public, protected},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ConfigFromSnapshot(&proxywire.Snapshot{APIDomain: "api.example.com", Routes: routes}); err == nil {
				t.Fatal("accepted unsafe snapshot")
			}
		})
	}
}

// Use real client-authenticated TLS over loopback. The optional peer override
// simulates the source address of a Cloudflare edge after TLS termination.
func testOriginProxy(t *testing.T, backend http.HandlerFunc, peer string) (*httptest.Server, func(string, string)) {
	t.Helper()
	upstream := httptest.NewTestServer(t, backend)
	upstream.Start()
	ip, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	cm, err := NewCertManager(t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	p := New(logger, cm)
	t.Cleanup(p.transport.CloseIdleConnections)
	handler := p.httpsHandler()
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer != "" {
			r.RemoteAddr = peer
		}
		handler.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.TLS = p.newTLSConfig(nil)
	server.StartTLS()
	return server, func(ca, trustedProxy string) {
		t.Helper()
		backends := []proxywire.Backend{{IP: ip, Port: port}}
		cfg, err := ConfigFromSnapshot(&proxywire.Snapshot{
			SchemaVersion: proxywire.SchemaVersion,
			APIDomain:     "api.example.com",
			APIBackend:    &backends[0],
			Routes: []proxywire.Route{
				{Canonical: "app.example.com", Aliases: []string{"alias.example.com"}, Backends: backends, ClientCAPEM: ca, TrustedProxy: trustedProxy},
				{Canonical: "public.example.com", Backends: backends},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.UpdateConfig(cfg)
	}
}

func originTransport(t *testing.T, sni string, certs ...tls.Certificate) *http.Transport {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			// The loopback proxy intentionally serves its self-signed fallback.
			InsecureSkipVerify: true,
			ServerName:         sni,
			Certificates:       certs,
			ClientSessionCache: tls.NewLRUClientSessionCache(2),
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

// A zero status expects a TLS failure before an HTTP response.
func originRequest(t *testing.T, server *httptest.Server, tr *http.Transport, host string, headers http.Header, want int) *http.Response {
	t.Helper()
	return originRequestWithContext(t.Context(), t, server, tr, host, headers, want)
}

func originRequestWithContext(ctx context.Context, t *testing.T, server *httptest.Server, tr *http.Transport, host string, headers http.Header, want int) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	if headers != nil {
		req.Header = headers.Clone()
	}
	resp, err := tr.RoundTrip(req)
	if want == 0 && err != nil {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
	}
	if resp.StatusCode != want {
		t.Fatalf("SNI %q host %q: got status %d, want %d", tr.TLSClientConfig.ServerName, host, resp.StatusCode, want)
	}
	return resp
}

func TestClientAuthTLS(t *testing.T) {
	ca, client := testClientIdentity(t)
	otherCA, other := testClientIdentity(t)
	server, update := testOriginProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-For") != "127.0.0.1" {
			t.Error("unexpected forwarded address on non-Cloudflare route")
		}
	}, "")
	const host = "app.example.com"
	const alias = "alias.example.com"
	update(ca, "")
	originRequest(t, server, originTransport(t, host), host, nil, 0)
	originRequest(t, server, originTransport(t, host, other), host, nil, 0)
	originRequest(t, server, originTransport(t, alias), alias, nil, 0)
	originRequest(t, server, originTransport(t, alias, client), alias, nil, 301)
	for _, sni := range []string{"", "unknown.example.com", "api.example.com", "public.example.com"} {
		tr := originTransport(t, sni)
		originRequest(t, server, tr, host, nil, 421)
		originRequest(t, server, tr, alias, nil, 421)
		if sni == "api.example.com" || sni == "public.example.com" {
			originRequest(t, server, tr, sni, nil, 200)
		}
	}

	// Use the same transport after the 403. A new transport or manually
	// closing idle connections would mask a stale pooled connection.
	expectFreshConnection := func(tr *http.Transport) {
		t.Helper()
		var fresh atomic.Bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { fresh.Store(!info.Reused) },
		})
		resp := originRequestWithContext(ctx, t, server, tr, host, nil, http.StatusOK)
		if !fresh.Load() || resp.TLS.DidResume {
			t.Fatalf("%s: expected a fresh handshake after 403", resp.Proto)
		}
	}
	for _, h2 := range []bool{false, true} {
		update("", "")
		// A public handshake won't ask for this certificate.
		tr := originTransport(t, host, client)
		tr.ForceAttemptHTTP2 = h2
		originRequest(t, server, tr, host, nil, 200)
		tr.CloseIdleConnections()
		if !originRequest(t, server, tr, host, nil, 200).TLS.DidResume {
			t.Fatal("expected public TLS session to resume")
		}
		update(ca, "")
		originRequest(t, server, tr, host, nil, 403)
		expectFreshConnection(tr)
		anonymous := originTransport(t, host)
		anonymous.ForceAttemptHTTP2 = h2
		originRequest(t, server, anonymous, host, nil, 0)

		auth := originTransport(t, host)
		var current atomic.Pointer[tls.Certificate]
		current.Store(&client)
		auth.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return current.Load(), nil
		}
		auth.ForceAttemptHTTP2 = h2
		headers := http.Header{}
		headers.Set("CF-Connecting-IP", "192.0.2.4")
		resp := originRequest(t, server, auth, "APP.example.com:443", headers, 200)
		if (resp.ProtoMajor == 2) != h2 {
			t.Fatalf("HTTP/2 = %v, negotiated %s", h2, resp.Proto)
		}
		originRequest(t, server, auth, alias, nil, 421)
		update(otherCA, "")
		originRequest(t, server, auth, host, nil, 403)
		current.Store(&other)
		expectFreshConnection(auth)
		// The certificate used before rotation must fail a new handshake.
		removed := originTransport(t, host, client)
		removed.ForceAttemptHTTP2 = h2
		originRequest(t, server, removed, host, nil, 0)
	}
}

func TestClientAuthRejectionLogs(t *testing.T) {
	ca, _ := testClientIdentity(t)
	const host = "app.example.com"
	cfg, err := ConfigFromSnapshot(&proxywire.Snapshot{Routes: []proxywire.Route{{Canonical: host, ClientCAPEM: ca}}})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	p := New(slog.New(slog.NewTextHandler(&logs, nil)), nil)
	p.UpdateConfig(cfg)
	for sni, want := range map[string]int{"other.example.com": 421, host: 403} {
		logs.Reset()
		req := httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil)
		req.TLS.ServerName = sni
		w := httptest.NewRecorder()
		p.httpsHandler().ServeHTTP(w, req)
		if w.Code != want || !strings.Contains(logs.String(), "status="+strconv.Itoa(want)) {
			t.Errorf("expected %d rejection and access log, got %d and %s", want, w.Code, logs.String())
		}
		if (w.Header().Get("Connection") == "close") != (want == http.StatusForbidden) {
			t.Errorf("unexpected connection policy for %d: %v", want, w.Header())
		}
	}
}
