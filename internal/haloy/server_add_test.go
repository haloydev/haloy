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
