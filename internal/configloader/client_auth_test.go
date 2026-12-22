package configloader

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/client-ca.pem
var clientCA string

func TestLoadAuthenticatedDomain(t *testing.T) {
	for ext, contents := range map[string]string{
		"yaml": fmt.Sprintf(`server: server.example.com
image: nginx
targets:
  app:
    domains:
      - domain: public.example.com
      - domain: app.example.com
        aliases: [www.example.com]
        trusted_proxy: cloudflare
        client_auth:
          ca_pem: |
            %s
`, strings.ReplaceAll(strings.TrimSpace(clientCA), "\n", "\n            ")),
		"toml": fmt.Sprintf(`name = "app"
server = "server.example.com"
image = "nginx"
[[domains]]
domain = "public.example.com"
[[domains]]
domain = "app.example.com"
aliases = ["www.example.com"]
trusted_proxy = "cloudflare"
[domains.client_auth]
ca_pem = """
%s"""
`, clientCA),
		"json": fmt.Sprintf(`{"name":"app","server":"server.example.com","image":"nginx","domains":[
			{"domain":"public.example.com"},
			{"domain":"app.example.com","aliases":["www.example.com"],"trustedProxy":"cloudflare","clientAuth":{"caPem":%q}}
		]}`, clientCA),
	} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "haloy."+ext)
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			dc, format, err := LoadRawDeployConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			targets, err := ExtractTargets(dc, format)
			if err != nil {
				t.Fatal(err)
			}
			target := targets["app"]
			want := []config.Domain{
				{Canonical: "public.example.com"},
				{
					Canonical:    "app.example.com",
					Aliases:      []string{"www.example.com"},
					ClientAuth:   &config.ClientAuth{CAPEM: clientCA},
					TrustedProxy: "cloudflare",
				},
			}
			if !target.RequiresClientAuth() || !reflect.DeepEqual(target.Domains, want) {
				t.Fatalf("unexpected domains: %+v", target.Domains)
			}

			cl := config.ContainerLabels{AppName: target.Name, DeploymentID: "test", Port: target.Port, Domains: target.Domains}
			labels := cl.ToLabels()
			if labels["dev.haloy.domain.0"] != "public.example.com" || labels["dev.haloy.domain.1"] != "" || labels["dev.haloy.domain.1.alias.0"] != "" {
				t.Fatal("only the public domain should have legacy route labels")
			}
			parsed, err := config.ParseContainerLabels(labels)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(parsed.Domains, want) {
				t.Fatalf("unexpected restored domains: %+v", parsed.Domains)
			}
			labels["dev.haloy.domain.1"] = "other.example.com"
			if _, err := config.ParseContainerLabels(labels); err == nil {
				t.Fatal("accepted conflicting public and authenticated labels")
			}
		})
	}
}

func TestLoadRejectsInvalidDomainPolicy(t *testing.T) {
	for _, field := range []string{
		"client_auth: null",
		"client_auth: {}",
		"client_auth: {ca_pem: /srv/ca.pem}",
		"client_auth: {ca_file: ''}",
		"client_auth: {ca_file: '   '}",
		"client_auth: {ca_file: null}",
		"client_auth: {ca_file: ca.pem, ca_pem: test}",
		"client_auth: {ca_file: ca.pem, ca_pem: ''}",
		"client_auth: {ca_pem: test, private_key: test}",
		"clientAuth: {caPem: test}",
		"client_auht: {ca_pem: test}",
		"trusted_proxy: cloudflare",
		"trusted_proxy: other",
		"trusted_proxie: cloudflare",
	} {
		t.Run(field, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "haloy.yaml")
			contents := "name: app\nserver: server.example.com\nimage: nginx\ndomains:\n  - domain: app.example.com\n    " + field + "\n"
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			dc, format, err := LoadRawDeployConfig(path)
			if err == nil {
				_, err = ExtractTargets(dc, format)
			}
			if err == nil {
				t.Fatal("invalid domain policy was silently accepted")
			}
		})
	}
}

func TestClientCAFiles(t *testing.T) {
	for ext, contents := range map[string]string{
		"yaml": `server: server.example.com
image: nginx
domains:
  - domain: app.example.com
    client_auth:
      ca_file: ./certs/app.pem
    trusted_proxy: cloudflare
targets:
  app:
    name: app
`,
		"toml": `name = "app"
server = "server.example.com"
image = "nginx"
[[domains]]
domain = "app.example.com"
trusted_proxy = "cloudflare"
[domains.client_auth]
ca_file = "./certs/app.pem"
`,
		"json": `{"name":"app","server":"server.example.com","image":"nginx","domains":[
            {"domain":"app.example.com","clientAuth":{"caFile":"./certs/app.pem"},"trustedProxy":"cloudflare"}
        ]}`,
	} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "certs"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "certs", "app.pem"), []byte(clientCA), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "haloy."+ext), []byte(contents), 0o600))
			dc, format, err := LoadRawDeployConfig(dir)
			require.NoError(t, err)
			targets, err := ExtractTargets(dc, format)
			require.NoError(t, err)
			app := targets["app"]
			require.ErrorContains(t, app.Validate(format), "must be resolved by the CLI")
			require.NoError(t, ResolveClientCAFiles(dir, targets))
			resolved := targets["app"]
			require.NoError(t, resolved.Validate(format))
			require.Equal(t, &config.ClientAuth{CAPEM: clientCA}, resolved.Domains[0].ClientAuth)
			require.Equal(t, "cloudflare", resolved.Domains[0].TrustedProxy)
			require.Equal(t, "./certs/app.pem", dc.Domains[0].ClientAuth.CAFile)
		})
	}
}

func TestClientCAFileValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ca.pem")
	cfg := filepath.Join(dir, "haloy.staging.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("name: app"), 0o600))
	targets := map[string]config.TargetConfig{"app": {Domains: []config.Domain{{
		Canonical: "app.example.com", ClientAuth: &config.ClientAuth{CAFile: path},
	}}}}
	require.ErrorIs(t, ResolveClientCAFiles(cfg, targets), os.ErrNotExist)
	for _, invalid := range []string{"", "invalid", clientCA + "-----BEGIN PRIVATE KEY-----\nprivate contents\n-----END PRIVATE KEY-----\n"} {
		require.NoError(t, os.WriteFile(path, []byte(invalid), 0o600))
		err := ResolveClientCAFiles(cfg, targets)
		require.ErrorContains(t, err, "client_auth.ca_file")
		require.NotContains(t, err.Error(), "private contents")
	}
	require.NoError(t, os.WriteFile(path, []byte(clientCA+clientCA), 0o600))
	require.NoError(t, ResolveClientCAFiles(cfg, targets))
	require.Equal(t, clientCA+clientCA, targets["app"].Domains[0].ClientAuth.CAPEM)
}
