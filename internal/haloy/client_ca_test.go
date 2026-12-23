package haloy

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/deploytypes"
	"github.com/stretchr/testify/require"
)

func testClientCA(t *testing.T, name string, notBefore, notAfter time.Time) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func mtlsDomain(bundle, host string, aliases ...string) config.Domain {
	return config.Domain{Canonical: host, Aliases: aliases, ClientAuth: &config.ClientAuth{CAPEM: bundle}}
}

func TestClientCAExpiryWarnings(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	past := now.Add(-365 * day)
	healthy := testClientCA(t, "healthy", past, now.Add(31*day))
	soon := testClientCA(t, "soon", past, now.Add(29*day))
	expired := testClientCA(t, "expired", past, now.Add(-day))
	future := testClientCA(t, "future", now.Add(day), now.Add(365*day))

	require.Empty(t, clientCAExpiryWarnings([]config.Domain{{Canonical: "public.example.com"}, mtlsDomain(healthy, "a.example.com")}, now))

	domain := mtlsDomain(healthy+soon+expired+future, "a.example.com")
	warnings := clientCAExpiryWarnings([]config.Domain{domain, domain}, now)
	require.Len(t, warnings, 3)
	require.Contains(t, warnings[0], `a.example.com: client CA "CN=soon" (expires 2027-01-30) expires soon`)
	require.Contains(t, warnings[1], `"CN=expired" (expires 2026-12-31) has expired`)
	require.Contains(t, warnings[2], `"CN=future" (expires 2028-01-01) cannot verify client certificates until 2027-01-02T12:00:00Z`)

	require.Len(t, clientCASummary([]config.Domain{domain, domain}), 4)
}

func TestClientCAChangeWarnings(t *testing.T) {
	now := time.Now()
	// Rotation commonly reuses the subject, so only the contents differ.
	oldCA := testClientCA(t, "ca", now, now.Add(time.Hour))
	newCA := testClientCA(t, "ca", now, now.Add(1000*time.Hour))
	current := []config.Domain{mtlsDomain(newCA, "app.example.com", "www.example.com")}

	warnings := clientCAChangeWarnings(current, []config.Domain{mtlsDomain(oldCA, "APP.example.com", "www.example.com")})
	require.Len(t, warnings, 4)
	require.Contains(t, warnings[0], "APP.example.com: this rollback stops trusting")
	require.Contains(t, warnings[1], "APP.example.com: this rollback trusts")
	require.Contains(t, warnings[2], "www.example.com: this rollback stops trusting")

	both := []config.Domain{mtlsDomain(oldCA+newCA, "app.example.com")}
	warnings = clientCAChangeWarnings(current, both)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "this rollback trusts")

	require.Empty(t, clientCAChangeWarnings(both, []config.Domain{mtlsDomain(newCA+oldCA, "app.example.com")}), "order does not matter")
	require.Empty(t, clientCAChangeWarnings(current, []config.Domain{{Canonical: "app.example.com"}}))
	require.Empty(t, clientCAChangeWarnings(current, []config.Domain{mtlsDomain(oldCA, "other.example.com")}))
}

func TestClientCACommandWarnings(t *testing.T) {
	now := time.Now()
	oldCA := testClientCA(t, "old", now.Add(-time.Hour), now.Add(time.Hour))
	newCA := testClientCA(t, "new", now.Add(-time.Hour), now.Add(1000*time.Hour))

	for _, statusCode := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(fmt.Sprint(statusCode), func(t *testing.T) {
			var rollbacks int
			mux := http.NewServeMux()
			mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
			mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, _ *http.Request) {
				json.NewEncoder(w).Encode(apitypes.VersionResponse{Capabilities: []string{constants.CapabilityClientAuth, constants.CapabilityDomainPolicy}})
			})
			mux.HandleFunc("GET /v1/status/app", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(statusCode)
				json.NewEncoder(w).Encode(apitypes.AppStatusResponse{State: "running", Domains: []config.Domain{mtlsDomain(newCA, "app.example.com")}})
			})
			mux.HandleFunc("GET /v1/rollback/app", func(w http.ResponseWriter, _ *http.Request) {
				raw := &config.DeployConfig{TargetConfig: config.TargetConfig{
					Name: "app", Image: &config.Image{Repository: "nginx"}, Domains: []config.Domain{mtlsDomain(oldCA, "app.example.com")},
				}}
				json.NewEncoder(w).Encode(apitypes.RollbackTargetsResponse{Targets: []deploytypes.RollbackTarget{{DeploymentID: "old", RawDeployConfig: raw}}})
			})
			mux.HandleFunc("POST /v1/rollback", func(w http.ResponseWriter, _ *http.Request) {
				rollbacks++
				w.WriteHeader(http.StatusAccepted)
			})
			mux.HandleFunc("GET /v1/deploy/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `data: {"deploymentID":%q,"isDeploymentComplete":true,"isDeploymentSuccess":true}`+"\n\n", r.PathValue("id"))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			dir := t.TempDir()
			path := filepath.Join(dir, "haloy.yaml")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.pem"), []byte(oldCA), 0o600))
			require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, `name: app
server: %s
api_token:
  value: test
image: nginx
domains:
  - domain: app.example.com
    client_auth:
      ca_file: ./ca.pem
`, srv.URL), 0o600))

			run := func(fn func() error) string {
				stdout, stderr := captureVersionOutput(t, func() { require.NoError(t, fn()) })
				return stdout + stderr
			}

			validate := ValidateDeployConfigCmd(&path)
			validate.SetArgs([]string{})
			require.Contains(t, run(func() error { return validate.ExecuteContext(t.Context()) }), "expires soon")

			rollback := RollbackAppCmd(&path, &appCmdFlags{})
			rollback.SetArgs([]string{"old", "--no-logs"})
			output := run(func() error { return rollback.ExecuteContext(t.Context()) })
			require.Equal(t, 1, rollbacks, "warnings must not block the rollback")
			require.Contains(t, output, "expires soon")
			if statusCode != http.StatusOK {
				require.Contains(t, output, "Unable to check")
				return
			}
			require.Contains(t, output, "stops trusting client CA")

			status := StatusAppCmd(&path, &appCmdFlags{})
			status.SetArgs([]string{})
			output = run(func() error { return status.ExecuteContext(t.Context()) })
			require.Contains(t, output, `Client CA for app.example.com: "CN=new"`)
			require.NotContains(t, output, "expires soon")
		})
	}
}
