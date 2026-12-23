package haloy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/joho/godotenv"
)

func TestAddServerThenLookUpToken(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(constants.EnvVarConfigDir, configDir)
	t.Setenv(constants.EnvVarAPIToken, "")

	// Added address -> the same server as written in haloy.yaml.
	servers := map[string]string{
		"haloy.example.com":        "https://haloy.example.com",
		"box.tailnet.ts.net:8443":  "https://box.tailnet.ts.net:8443",
		"http://10.0.0.1:9922":     "http://10.0.0.1:9922",
		"http://[fd00::1]:9922":    "http://[fd00::1]:9922/",
		"localhost":                "http://localhost",
		"192.168.1.100":            "192.168.1.100",
		"http://vpn.example.com:1": "http://vpn.example.com:1",
	}
	for added := range servers {
		if err := addServerURL(added, "token for "+added, false); err != nil {
			t.Fatalf("addServerURL(%q) error = %v", added, err)
		}
	}

	env, err := godotenv.Read(filepath.Join(configDir, constants.ConfigEnvFileName))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range env {
		t.Setenv(name, value)
	}

	for added, configured := range servers {
		token, err := getToken(&config.TargetConfig{}, configured)
		if err != nil {
			t.Errorf("getToken(%q) error = %v", configured, err)
			continue
		}
		if want := "token for " + added; token != want {
			t.Errorf("getToken(%q) = %q, want %q", configured, token, want)
		}
	}
}

func TestAddServerRejectsInvalidAddress(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(constants.EnvVarConfigDir, configDir)

	for _, address := range []string{"example", "haloy.example.com:99999", "http://203.0.113.10", "ftp://haloy.example.com"} {
		if err := addServerURL(address, "token", false); err == nil {
			t.Errorf("addServerURL(%q) = nil, want error", address)
		}
	}
	entries, err := os.ReadDir(configDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("rejected servers left files behind: %v", entries)
	}
}

func readStoredServers(t *testing.T, configDir string) (map[string]config.ServerConfig, map[string]string) {
	t.Helper()
	clientConfig, err := config.LoadClientConfig(filepath.Join(configDir, constants.ClientConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	env, err := godotenv.Read(filepath.Join(configDir, constants.ConfigEnvFileName))
	if err != nil {
		t.Fatal(err)
	}
	return clientConfig.Servers, env
}

func TestAddServerKeepsTokensSeparate(t *testing.T) {
	for _, pair := range [][2]string{
		{"my-app.example.com", "my.app.example.com"},
		{"http://[fd00::1:2]:9922", "http://[fd00:1::2]:9922"},
	} {
		t.Run(pair[0], func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv(constants.EnvVarConfigDir, configDir)
			for _, url := range pair {
				if err := addServerURL(url, "token for "+url, false); err != nil {
					t.Fatal(err)
				}
			}

			servers, env := readStoredServers(t, configDir)
			if got, want := servers[pair[0]].TokenEnv, generateTokenEnvName(pair[0]); got != want {
				t.Errorf("first server's name = %q, want the plain name %q", got, want)
			}
			for _, url := range pair {
				if got := env[servers[url].TokenEnv]; got != "token for "+url {
					t.Errorf("token for %s = %q", url, got)
				}
			}

			// Replacing a token keeps the name and leaves the other server alone.
			before := servers[pair[1]].TokenEnv
			if err := addServerURL(pair[1], "new token", true); err != nil {
				t.Fatal(err)
			}
			servers, env = readStoredServers(t, configDir)
			if servers[pair[1]].TokenEnv != before || env[before] != "new token" {
				t.Errorf("after --force: name = %q token = %q", servers[pair[1]].TokenEnv, env[servers[pair[1]].TokenEnv])
			}
			if got := env[servers[pair[0]].TokenEnv]; got != "token for "+pair[0] {
				t.Errorf("other server's token changed to %q", got)
			}
		})
	}
}

func TestAddServerDuplicateKeepsStoredToken(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv(constants.EnvVarConfigDir, configDir)
	if err := addServerURL("haloy.example.com", "good", false); err != nil {
		t.Fatal(err)
	}
	if err := addServerURL("haloy.example.com", "typo", false); err == nil {
		t.Fatal("adding a duplicate without --force succeeded")
	}
	servers, env := readStoredServers(t, configDir)
	if got := env[servers["haloy.example.com"].TokenEnv]; got != "good" {
		t.Errorf("stored token = %q, want the original", got)
	}
}

// Older versions could store one name for two servers.
func TestServersSharingATokenNameCanBeSeparated(t *testing.T) {
	const first, second, shared = "my-app.example.com", "my.app.example.com", "HALOY_API_TOKEN_MY_APP_EXAMPLE_COM"
	setup := func(t *testing.T) string {
		configDir := t.TempDir()
		t.Setenv(constants.EnvVarConfigDir, configDir)
		clientConfig := &config.ClientConfig{Servers: map[string]config.ServerConfig{
			first: {TokenEnv: shared}, second: {TokenEnv: shared},
		}}
		if err := config.SaveClientConfig(clientConfig, filepath.Join(configDir, constants.ClientConfigFileName)); err != nil {
			t.Fatal(err)
		}
		if err := godotenv.Write(map[string]string{shared: "second"}, filepath.Join(configDir, constants.ConfigEnvFileName)); err != nil {
			t.Fatal(err)
		}
		return configDir
	}

	t.Run("add with force", func(t *testing.T) {
		configDir := setup(t)
		if err := addServerURL(first, "first", true); err != nil {
			t.Fatal(err)
		}
		servers, env := readStoredServers(t, configDir)
		if env[servers[first].TokenEnv] != "first" || env[servers[second].TokenEnv] != "second" {
			t.Errorf("servers = %v env = %v", servers, env)
		}
	})

	t.Run("delete", func(t *testing.T) {
		configDir := setup(t)
		cmd := ServerDeleteCmd()
		cmd.SetArgs([]string{first})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		servers, env := readStoredServers(t, configDir)
		if _, exists := servers[first]; exists || env[servers[second].TokenEnv] != "second" {
			t.Errorf("servers = %v env = %v", servers, env)
		}
	})
}
