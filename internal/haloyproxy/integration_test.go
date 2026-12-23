package haloyproxy

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/proxy"
	"github.com/haloydev/haloy/internal/proxyclient"
	"github.com/haloydev/haloy/internal/proxywire"
)

// TestClientAgainstRealControlServer wires the haloyd-side client to a real
// control server, verifying the two packages agree on socket path, wire
// format and endpoints.
func TestClientAgainstRealControlServer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Short base dir: the unix socket path must stay under ~104 bytes.
	dataDir, err := os.MkdirTemp("", "haloy-int")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dataDir) })
	proxyDir := filepath.Join(dataDir, constants.ProxyDir)
	if err := os.MkdirAll(proxyDir, constants.ModeDirPrivate); err != nil {
		t.Fatal(err)
	}

	certManager, err := proxy.NewCertManager(filepath.Join(dataDir, constants.CertStorageDir), logger)
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := proxy.New(logger, certManager)
	control := newControlServer(proxyServer, certManager, logger)
	if err := control.Start(filepath.Join(proxyDir, constants.ProxySocketFileName)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		control.Shutdown(ctx)
	})

	client := proxyclient.New(dataDir, logger)
	ctx := context.Background()

	if err := client.WaitReady(ctx, 2*time.Second); err != nil {
		t.Fatalf("WaitReady() error = %v", err)
	}

	snap := &proxywire.Snapshot{
		SchemaVersion: proxywire.SchemaVersion,
		GeneratedAt:   time.Now().UTC(),
		APIDomain:     "api.example.com",
		APIBackend:    &proxywire.Backend{IP: constants.HaloydAPIHost, Port: constants.HaloydAPIPort},
		Routes: []proxywire.Route{
			{Canonical: "app.example.com", Backends: []proxywire.Backend{{IP: "10.0.0.2", Port: "8080"}}},
		},
	}
	if err := client.Push(ctx, snap); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	if proxyServer.GetConfig().FindRoute("app.example.com") == nil {
		t.Fatal("route not applied to the proxy")
	}

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.ConfigHash != snap.Hash() || status.LoadedFrom != "socket" || status.Routes != 1 {
		t.Fatalf("status = %+v", status)
	}

	// A policy-only change must reach both the live proxy and the file
	// used on restart. An invalid replacement must leave both intact.
	ca, err := os.ReadFile("../configloader/testdata/client-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	protected := *snap
	protected.Routes = slices.Clone(snap.Routes)
	protected.Routes[0].ClientCAPEM = string(ca)
	protected.Routes[0].TrustedProxy = "cloudflare"
	if err := client.Push(ctx, &protected); err != nil {
		t.Fatal(err)
	}
	invalid := protected
	invalid.Routes = slices.Clone(protected.Routes)
	invalid.Routes[0].ClientCAPEM = ""
	if err := client.Push(ctx, &invalid); err == nil {
		t.Fatal("accepted trusted proxy without a CA")
	}
	loaded, err := proxywire.ReadSnapshotFile(filepath.Join(proxyDir, constants.ProxySnapshotFileName))
	if err != nil {
		t.Fatal(err)
	}
	status, err = client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.ConfigHash != protected.Hash() || loaded.Hash() != protected.Hash() {
		t.Fatal("client authentication policy lost on control socket or disk")
	}

	if err := client.ReloadCerts(ctx); err != nil {
		t.Fatalf("ReloadCerts() error = %v", err)
	}
}

// Moving from a public API domain to private access: the proxy starts with the
// persisted public route and must drop it once haloyd pushes the new config,
// while the CLI on the server keeps working through localhost.
func TestRemovingAPIDomainDropsPersistedPublicRoute(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "api")
	}))
	defer api.Close()
	apiHost, apiPort, err := net.SplitHostPort(api.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// Short base dir: the unix socket path must stay under ~104 bytes.
	dataDir, err := os.MkdirTemp("", "haloy-int")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dataDir) })
	proxyDir := filepath.Join(dataDir, constants.ProxyDir)
	if err := os.MkdirAll(proxyDir, constants.ModeDirPrivate); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(proxyDir, constants.ProxySnapshotFileName)
	backend := &proxywire.Backend{IP: apiHost, Port: apiPort}
	public := &proxywire.Snapshot{SchemaVersion: proxywire.SchemaVersion, APIDomain: "api.example.com", APIBackend: backend}
	if err := proxywire.WriteSnapshotFile(snapshotPath, public); err != nil {
		t.Fatal(err)
	}

	// Start the proxy the way haloy-proxy boots: from the snapshot file.
	certManager, err := proxy.NewCertManager(filepath.Join(dataDir, constants.CertStorageDir), logger)
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := proxy.New(logger, certManager)
	control := newControlServer(proxyServer, certManager, logger)
	persisted, err := proxywire.ReadSnapshotFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proxy.ConfigFromSnapshot(persisted)
	if err != nil {
		t.Fatal(err)
	}
	proxyServer.UpdateConfig(cfg)
	control.recordApplied(persisted, "snapshot-file")

	httpAddr, httpsAddr := freeAddrs(t)
	if err := proxyServer.Start(httpAddr, httpsAddr); err != nil {
		t.Fatal(err)
	}
	if err := control.Start(filepath.Join(proxyDir, constants.ProxySocketFileName)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		control.Shutdown(ctx)
		proxyServer.Shutdown(ctx)
	})

	get := func(url, addr string) (int, string) {
		t.Helper()
		client := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var dialer net.Dialer
					return dialer.DialContext(ctx, network, addr)
				},
			},
		}
		resp, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}
	checkLocalhost := func() {
		t.Helper()
		if status, body := get("http://localhost/v1/version", httpAddr); status != http.StatusOK || body != "api" {
			t.Errorf("on-server localhost access: status = %d body = %q, want the API", status, body)
		}
	}

	if status, body := get("https://api.example.com/v1/version", httpsAddr); status != http.StatusOK || body != "api" {
		t.Fatalf("public route before removal: status = %d body = %q, want the API", status, body)
	}
	checkLocalhost()

	private := &proxywire.Snapshot{SchemaVersion: proxywire.SchemaVersion, APIBackend: backend}
	if err := proxyclient.New(dataDir, logger).Push(context.Background(), private); err != nil {
		t.Fatal(err)
	}

	if status, _ := get("https://api.example.com/v1/version", httpsAddr); status != http.StatusNotFound {
		t.Errorf("public route after removal: status = %d, want %d", status, http.StatusNotFound)
	}
	checkLocalhost()

	// A proxy restart must not bring the route back.
	persisted, err = proxywire.ReadSnapshotFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.APIDomain != "" {
		t.Errorf("persisted API domain = %q, want none", persisted.APIDomain)
	}
}

// freeAddrs returns two different free loopback addresses.
func freeAddrs(t *testing.T) (string, string) {
	t.Helper()
	var addrs [2]string
	for i := range addrs {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		addrs[i] = listener.Addr().String()
	}
	return addrs[0], addrs[1]
}
