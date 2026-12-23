package haloydcli

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/haloydev/haloy/internal/proxyclient"
	"github.com/haloydev/haloy/internal/proxywire"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/spf13/cobra"
)

func verifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify Haloy installation and configuration",
		Long: `Run diagnostic checks to verify Haloy is properly installed and configured.

Checks performed:
  - Configuration files exist and are valid
  - Data directories have correct permissions
  - Docker daemon is accessible
  - Docker network exists
  - API is responding (if service is running)
  - API is responding on the private address (if api-listen is set)
  - haloy-proxy uses the current API domain setting and routes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runVerify()
		},
	}
	return cmd
}

type checkResult struct {
	name    string
	passed  bool
	message string
}

func runVerify() error {
	ui.Info("Running Haloy verification checks...\n")

	checks := []func() checkResult{
		checkConfigDir,
		checkDataDir,
		checkConfigFiles,
		checkDocker,
		checkDockerNetwork,
		checkAPIHealth,
		checkProxyConfig,
	}
	if addr := configuredPrivateAPIAddr(); addr != "" {
		checks = append(checks, func() checkResult { return checkPrivateAPIHealth(addr) })
	}

	passed := 0
	failed := 0

	for _, check := range checks {
		result := check()
		if result.passed {
			ui.Success("%s: %s", result.name, result.message)
			passed++
		} else {
			ui.Error("%s: %s", result.name, result.message)
			failed++
		}
	}

	ui.Info("\nResults: %d passed, %d failed", passed, failed)

	if failed > 0 {
		return fmt.Errorf("%d checks failed", failed)
	}
	return nil
}

func checkConfigDir() checkResult {
	configDir, err := config.HaloydConfigDir()
	if err != nil {
		return checkResult{
			name:    "Config directory",
			passed:  false,
			message: fmt.Sprintf("failed to determine path: %v", err),
		}
	}

	info, err := os.Stat(configDir)
	if os.IsNotExist(err) {
		return checkResult{
			name:    "Config directory",
			passed:  false,
			message: fmt.Sprintf("does not exist: %s", configDir),
		}
	}
	if err != nil {
		return checkResult{
			name:    "Config directory",
			passed:  false,
			message: fmt.Sprintf("cannot access: %v", err),
		}
	}
	if !info.IsDir() {
		return checkResult{
			name:    "Config directory",
			passed:  false,
			message: fmt.Sprintf("not a directory: %s", configDir),
		}
	}

	return checkResult{
		name:    "Config directory",
		passed:  true,
		message: configDir,
	}
}

func checkDataDir() checkResult {
	dataDir, err := config.DataDir()
	if err != nil {
		return checkResult{
			name:    "Data directory",
			passed:  false,
			message: fmt.Sprintf("failed to determine path: %v", err),
		}
	}

	info, err := os.Stat(dataDir)
	if os.IsNotExist(err) {
		return checkResult{
			name:    "Data directory",
			passed:  false,
			message: fmt.Sprintf("does not exist: %s", dataDir),
		}
	}
	if err != nil {
		return checkResult{
			name:    "Data directory",
			passed:  false,
			message: fmt.Sprintf("cannot access: %v", err),
		}
	}
	if !info.IsDir() {
		return checkResult{
			name:    "Data directory",
			passed:  false,
			message: fmt.Sprintf("not a directory: %s", dataDir),
		}
	}

	// Check permissions
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok {
		mode := info.Mode().Perm()
		if mode != 0o700 {
			return checkResult{
				name:    "Data directory",
				passed:  false,
				message: fmt.Sprintf("incorrect permissions %o (expected 700): %s", mode, dataDir),
			}
		}
		// Check owner is haloy user or root
		if stat.Uid != 0 {
			return checkResult{
				name:    "Data directory",
				passed:  true,
				message: fmt.Sprintf("%s (uid=%d)", dataDir, stat.Uid),
			}
		}
	}

	return checkResult{
		name:    "Data directory",
		passed:  true,
		message: dataDir,
	}
}

func checkConfigFiles() checkResult {
	configDir, err := config.HaloydConfigDir()
	if err != nil {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("failed to determine config dir: %v", err),
		}
	}

	// Check .env file
	envPath := filepath.Join(configDir, constants.ConfigEnvFileName)
	if _, err := os.Stat(envPath); os.IsNotExist(err) {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("missing: %s", envPath),
		}
	}

	// Check haloyd.yaml
	yamlPath := filepath.Join(configDir, constants.HaloydConfigFileName)
	if _, err := os.Stat(yamlPath); os.IsNotExist(err) {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("missing: %s", yamlPath),
		}
	}

	// Try to load and validate config
	cfg, err := config.LoadHaloydConfig(yamlPath)
	if err != nil {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("invalid config: %v", err),
		}
	}

	if cfg == nil {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("could not load: %s", yamlPath),
		}
	}

	if err := cfg.Validate(); err != nil {
		return checkResult{
			name:    "Config files",
			passed:  false,
			message: fmt.Sprintf("validation failed: %v", err),
		}
	}

	return checkResult{
		name:    "Config files",
		passed:  true,
		message: "valid",
	}
}

func checkDocker() checkResult {
	// Check if docker command exists
	if _, err := exec.LookPath("docker"); err != nil {
		return checkResult{
			name:    "Docker",
			passed:  false,
			message: "docker command not found",
		}
	}

	// Check if Docker daemon is running
	cmd := exec.Command("docker", "info")
	if err := cmd.Run(); err != nil {
		return checkResult{
			name:    "Docker",
			passed:  false,
			message: "daemon not running or not accessible",
		}
	}

	// Get Docker version
	versionCmd := exec.Command("docker", "--version")
	output, err := versionCmd.Output()
	if err != nil {
		return checkResult{
			name:    "Docker",
			passed:  true,
			message: "running",
		}
	}

	return checkResult{
		name:    "Docker",
		passed:  true,
		message: string(output[:len(output)-1]), // trim newline
	}
}

func checkDockerNetwork() checkResult {
	cmd := exec.Command("docker", "network", "inspect", constants.DockerNetwork)
	if err := cmd.Run(); err != nil {
		return checkResult{
			name:    "Docker network",
			passed:  false,
			message: fmt.Sprintf("'%s' network does not exist", constants.DockerNetwork),
		}
	}

	return checkResult{
		name:    "Docker network",
		passed:  true,
		message: fmt.Sprintf("'%s' exists", constants.DockerNetwork),
	}
}

const apiHealthCheckTimeout = 2 * time.Second

func checkAPIHealth() checkResult {
	client, req, err := apiHealthCheckRequest()
	if err != nil {
		return checkResult{
			name:    "API health",
			passed:  false,
			message: fmt.Sprintf("failed to prepare check: %v", err),
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return checkResult{
			name:    "API health",
			passed:  false,
			message: fmt.Sprintf("not responding (service may not be running): %v", err),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return checkResult{
			name:    "API health",
			passed:  false,
			message: fmt.Sprintf("unhealthy (status %d at %s; if the API domain changed, restart haloyd)", resp.StatusCode, req.URL),
		}
	}

	return checkResult{
		name:    "API health",
		passed:  true,
		message: fmt.Sprintf("responding at %s", req.URL),
	}
}

func apiHealthCheckRequest() (*http.Client, *http.Request, error) {
	apiDomain, err := configuredAPIDomain()
	if err != nil {
		return nil, nil, err
	}

	endpoint := helpers.BuildServerURL(apiDomain) + "/health"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}

	client := &http.Client{Timeout: apiHealthCheckTimeout}
	if !helpers.IsLocalhost(apiDomain) {
		// Connect to the proxy on loopback while keeping the configured domain
		// as request host, so the check works without DNS for the domain.
		dialer := &net.Dialer{Timeout: apiHealthCheckTimeout}
		client.Transport = &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", "443"))
			},
			TLSClientConfig: &tls.Config{
				// This is a local service health check. Certificate validity is
				// covered by the daemon's certificate manager and external clients.
				InsecureSkipVerify: true,
			},
		}
	}

	return client, req, nil
}

// configuredPrivateAPIAddr returns "" on config errors too, because
// checkConfigFiles already reports those.
func configuredPrivateAPIAddr() string {
	configDir, err := config.HaloydConfigDir()
	if err != nil {
		return ""
	}
	cfg, err := loadHaloydConfig(configDir)
	if err != nil || cfg.Validate() != nil {
		return ""
	}
	return cfg.PrivateAPIAddr()
}

func checkPrivateAPIHealth(addr string) checkResult {
	const name = "Private API"
	endpoint := "http://" + addr + "/health"

	client := &http.Client{Timeout: apiHealthCheckTimeout}
	resp, err := client.Get(endpoint)
	if err != nil {
		return checkResult{
			name:    name,
			passed:  false,
			message: fmt.Sprintf("not responding (is the VPN interface up, and was haloyd restarted after setting api-listen?): %v", err),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return checkResult{
			name:    name,
			passed:  false,
			message: fmt.Sprintf("unhealthy (status %d at %s)", resp.StatusCode, endpoint),
		}
	}

	return checkResult{
		name:    name,
		passed:  true,
		message: fmt.Sprintf("responding at %s", endpoint),
	}
}

// checkProxyConfig confirms that the proxy applied haloyd's latest routing
// snapshot and that the snapshot matches the configured API domain. The proxy
// keeps its last config when an update fails, so a removed API domain could
// otherwise stay public unnoticed.
func checkProxyConfig() checkResult {
	const name = "Proxy config"
	fail := func(format string, args ...any) checkResult {
		return checkResult{name: name, passed: false, message: fmt.Sprintf(format, args...)}
	}

	configDir, err := config.HaloydConfigDir()
	if err != nil {
		return fail("failed to determine config dir: %v", err)
	}
	cfg, err := loadHaloydConfig(configDir)
	if err != nil {
		return fail("%v", err)
	}
	dataDir, err := config.DataDir()
	if err != nil {
		return fail("failed to determine data dir: %v", err)
	}

	snapshot, err := proxywire.ReadSnapshotFile(filepath.Join(dataDir, constants.ProxyDir, constants.ProxySnapshotFileName))
	if err != nil {
		return fail("no routing snapshot from haloyd (service may not be running): %v", err)
	}
	if !strings.EqualFold(snapshot.APIDomain, cfg.PublicAPIDomain()) {
		return fail("haloyd still uses API domain %q, but %q is configured; restart haloyd: %s",
			snapshot.APIDomain, cfg.PublicAPIDomain(), helpers.RestartCommand())
	}

	ctx, cancel := context.WithTimeout(context.Background(), apiHealthCheckTimeout)
	defer cancel()
	status, err := proxyclient.New(dataDir, slog.New(slog.DiscardHandler)).Status(ctx)
	if err != nil {
		return fail("could not get haloy-proxy status: %v", err)
	}
	if status.ConfigHash != snapshot.Hash() {
		return fail("haloy-proxy has not applied the latest routes, so old routes may still be active; check the haloyd and haloy-proxy logs, and that haloy-proxy is up to date")
	}

	message := "up to date, no public API domain"
	if snapshot.APIDomain != "" {
		message = "up to date, API domain " + snapshot.APIDomain
	}
	return checkResult{name: name, passed: true, message: message}
}

func configuredAPIDomain() (string, error) {
	configDir, err := config.HaloydConfigDir()
	if err != nil {
		return "", err
	}

	cfg, err := loadHaloydConfig(configDir)
	if err != nil {
		return "", err
	}

	domain := strings.TrimSpace(strings.ToLower(cfg.API.Domain))
	if domain == "" {
		return "localhost", nil
	}

	return helpers.NormalizeServerURL(domain)
}
