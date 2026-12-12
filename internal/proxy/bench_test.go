package proxy

import (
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
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func startBenchBackend(b *testing.B, body []byte) (Backend, func()) {
	b.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	u, err := url.Parse(srv.URL)
	if err != nil {
		srv.Close()
		b.Fatal(err)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		srv.Close()
		b.Fatal(err)
	}
	return Backend{IP: host, Port: port}, srv.Close
}

func writeSelfSignedPEM(b *testing.B, dir, domain string) {
	b.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		b.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		b.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		b.Fatal(err)
	}
	var pemBytes []byte
	pemBytes = append(pemBytes, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})...)
	pemBytes = append(pemBytes, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	if err := os.WriteFile(filepath.Join(dir, domain+".pem"), pemBytes, 0o600); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkProxySmallResponse measures per-request proxy overhead for a small
// API-style response (256 bytes) over the handler without TLS framing.
func BenchmarkProxySmallResponse(b *testing.B) {
	body := make([]byte, 256)
	backend, cleanup := startBenchBackend(b, body)
	defer cleanup()

	p := newTestProxy()
	defer p.transport.CloseIdleConnections()

	rb := NewRouteBuilder()
	rb.AddRoute("example.com", []string{"www.example.com"}, []Backend{backend})
	cfg, err := rb.Build()
	if err != nil {
		b.Fatal(err)
	}
	p.UpdateConfig(cfg)
	handler := p.httpsHandler()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := httptest.NewRequest(http.MethodGet, "https://example.com/api/v1/items?page=1", nil)
			handler.ServeHTTP(&discardResponseWriter{header: http.Header{}}, r)
		}
	})
}

// BenchmarkProxyMultiBackend measures round-robin proxying across 2 backends
// (which enables failover support).
func BenchmarkProxyMultiBackend(b *testing.B) {
	body := make([]byte, 256)
	b1, cleanup1 := startBenchBackend(b, body)
	defer cleanup1()
	b2, cleanup2 := startBenchBackend(b, body)
	defer cleanup2()

	p := newTestProxy()
	defer p.transport.CloseIdleConnections()

	rb := NewRouteBuilder()
	rb.AddRoute("example.com", nil, []Backend{b1, b2})
	cfg, err := rb.Build()
	if err != nil {
		b.Fatal(err)
	}
	p.UpdateConfig(cfg)
	handler := p.httpsHandler()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := httptest.NewRequest(http.MethodGet, "https://example.com/api/v1/items", nil)
			handler.ServeHTTP(&discardResponseWriter{header: http.Header{}}, r)
		}
	})
}

// BenchmarkProxyE2E_HTTPS measures full end-to-end TLS termination + routing +
// reverse proxying over real loopback TCP sockets.
func BenchmarkProxyE2E_HTTPS(b *testing.B) {
	for _, tc := range []struct {
		name     string
		size     int
		useHTTP2 bool
	}{
		{name: "H1_256B", size: 256, useHTTP2: false},
		{name: "H1_64KB", size: 64 * 1024, useHTTP2: false},
		{name: "H2_256B", size: 256, useHTTP2: true},
		{name: "H2_64KB", size: 64 * 1024, useHTTP2: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := make([]byte, tc.size)
			backend, cleanupBackend := startBenchBackend(b, body)
			defer cleanupBackend()

			certDir := b.TempDir()
			writeSelfSignedPEM(b, certDir, "example.com")

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			cm, err := NewCertManager(certDir, logger)
			if err != nil {
				b.Fatal(err)
			}

			p := New(logger, cm)
			rb := NewRouteBuilder()
			rb.AddRoute("example.com", []string{"www.example.com"}, []Backend{backend})
			cfg, err := rb.Build()
			if err != nil {
				b.Fatal(err)
			}
			p.UpdateConfig(cfg)

			// Bind an ephemeral TLS listener mirroring Proxy.Start's HTTPS server config.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			srv := &http.Server{
				Handler: p.httpsHandler(),
				TLSConfig: &tls.Config{
					GetCertificate: cm.GetCertificate,
					NextProtos:     []string{"h2", "http/1.1"},
					MinVersion:     tls.VersionTLS12,
				},
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
			}
			go srv.ServeTLS(ln, "", "")
			defer func() {
				srv.Close()
				p.transport.CloseIdleConnections()
			}()

			proxyAddr := ln.Addr().String()
			tlsCfg := &tls.Config{
				InsecureSkipVerify: true,
				ServerName:         "example.com",
			}
			if !tc.useHTTP2 {
				tlsCfg.NextProtos = []string{"http/1.1"}
			}
			tr := &http.Transport{
				TLSClientConfig:     tlsCfg,
				ForceAttemptHTTP2:   tc.useHTTP2,
				MaxIdleConns:        128,
				MaxIdleConnsPerHost: 128,
				DisableCompression:  true,
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, proxyAddr)
				},
			}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr}

			// Warm up one request and verify protocol negotiation.
			resp, err := client.Get("https://example.com/warmup")
			if err != nil {
				b.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if tc.useHTTP2 && resp.ProtoMajor != 2 {
				b.Fatalf("expected HTTP/2, got %s", resp.Proto)
			}
			if !tc.useHTTP2 && resp.ProtoMajor != 1 {
				b.Fatalf("expected HTTP/1.1, got %s", resp.Proto)
			}

			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					resp, err := client.Get("https://example.com/api/v1/items")
					if err != nil {
						b.Error(err)
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						b.Errorf("status = %d, want 200", resp.StatusCode)
						return
					}
				}
			})
		})
	}
}

// BenchmarkHTTPHandlerRedirect measures port 80 -> 443 canonical redirect throughput.
func BenchmarkHTTPHandlerRedirect(b *testing.B) {
	p := newTestProxy()
	rb := NewRouteBuilder()
	rb.AddRoute("example.com", []string{"www.example.com"}, []Backend{{IP: "10.0.0.1", Port: "8080"}})
	cfg, err := rb.Build()
	if err != nil {
		b.Fatal(err)
	}
	p.UpdateConfig(cfg)
	handler := p.httpHandler()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := httptest.NewRequest(http.MethodGet, "http://www.example.com/items/123?ref=nav", nil)
			r.RemoteAddr = "203.0.113.9:44321"
			handler.ServeHTTP(&discardResponseWriter{header: http.Header{}}, r)
		}
	})
}

// BenchmarkCertManagerGetCertificate measures SNI certificate lookup on the TLS handshake path.
func BenchmarkCertManagerGetCertificate(b *testing.B) {
	certDir := b.TempDir()
	writeSelfSignedPEM(b, certDir, "example.com")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cm, err := NewCertManager(certDir, logger)
	if err != nil {
		b.Fatal(err)
	}

	rb := NewRouteBuilder()
	rb.AddRoute("example.com", []string{"www.example.com"}, []Backend{{IP: "10.0.0.1", Port: "8080"}})
	cfg, err := rb.Build()
	if err != nil {
		b.Fatal(err)
	}
	cm.SetRouteTable(cfg)

	b.Run("Canonical", func(b *testing.B) {
		hello := &tls.ClientHelloInfo{ServerName: "example.com"}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := cm.GetCertificate(hello); err != nil {
					b.Error(err)
				}
			}
		})
	})

	b.Run("Alias", func(b *testing.B) {
		hello := &tls.ClientHelloInfo{ServerName: "www.example.com"}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := cm.GetCertificate(hello); err != nil {
					b.Error(err)
				}
			}
		})
	})
}
