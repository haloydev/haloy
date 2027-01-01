package haloyd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/haloydev/haloy/internal/api"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/healthcheck"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/haloydev/haloy/internal/layerstore"
	"github.com/haloydev/haloy/internal/logging"
	"github.com/haloydev/haloy/internal/proxyclient"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const (
	maintenanceInterval  = 12 * time.Hour
	eventDebounceDelay   = 5 * time.Second
	eventDebounceMaxWait = 30 * time.Second // Max debounce postponement while events keep arriving
	eventsReconnectDelay = 5 * time.Second
	updateTimeout        = 15 * time.Minute
	apiShutdownTimeout   = 30 * time.Second
)

type ContainerEvent struct {
	Event  events.Message
	Labels *config.ContainerLabels
}

func Run(debug bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logLevel := slog.LevelInfo
	if debug {
		logLevel = slog.LevelDebug
	}

	logBroker := logging.NewLogBroker()
	logger := logging.NewLogger(logLevel, logBroker)

	logger.Info("haloyd started",
		"version", constants.Version,
		"network", constants.DockerNetwork,
		"debug", debug)

	if debug {
		logger.Info("Debug mode enabled: Staging certificates will be used for all domains.")
	}

	db, err := storage.New()
	if err != nil {
		logging.LogFatal(logger, "Failed to initialize database", "error", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		logging.LogFatal(logger, "Failed to run database migrations", "error", err)
	}
	logger.Info("Database initialized successfully")

	dataDir, err := config.DataDir()
	if err != nil {
		logging.LogFatal(logger, "Failed to get data directory", "error", err)
	}
	configDir, err := config.HaloydConfigDir()
	if err != nil {
		logging.LogFatal(logger, "Failed to get haloyd config directory", "error", err)
	}
	configFilePath := filepath.Join(configDir, constants.HaloydConfigFileName)
	haloydConfig, err := config.LoadHaloydConfig(configFilePath)
	if err != nil {
		logging.LogFatal(logger, "Failed to load configuration file", "error", err)
	}
	if haloydConfig != nil {
		if err := haloydConfig.Validate(); err != nil {
			logging.LogFatal(logger, "Invalid configuration file", "error", err)
		}
	}

	cli, err := docker.NewClient(ctx)
	if err != nil {
		logging.LogFatal(logger, "Failed to create Docker client", "error", err)
	}
	defer cli.Close()

	apiToken := os.Getenv(constants.EnvVarAPIToken)
	if apiToken == "" {
		logging.LogFatal(logger, "%s environment variable not set", constants.EnvVarAPIToken)
	}

	tunnelPolicy := api.DefaultTunnelPolicy()
	if haloydConfig != nil {
		tunnelPolicy.MaxOpen = haloydConfig.API.MaxTunnels
		tunnelPolicy.MaxOpenPerClient = haloydConfig.API.MaxTunnelsPerClient
		tunnelPolicy.AllowHostNetworkPortOverride = haloydConfig.API.AllowHostNetworkPortOverride
	}
	apiServer := api.NewServer(apiToken, db, logBroker, logLevel, tunnelPolicy)

	// API handlers read these dependencies without locking once serving begins.
	proxyClient := proxyclient.New(dataDir, logger)
	proxyClient.Start(ctx)
	apiServer.SetProxyStatusFunc(proxyClient.Status)

	// Using localhost as a fallback HTTPS domain would expose the API to remote
	// requests with a spoofed Host header. Local CLI traffic uses loopback-only HTTP.
	apiDomain := haloydConfig.PublicAPIDomain()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	certUpdateSignal := make(chan string, 5)

	deploymentManager := NewDeploymentManager(cli, haloydConfig)
	certManagerConfig := CertificatesManagerConfig{
		CertDir:          filepath.Join(dataDir, constants.CertStorageDir),
		HTTPProviderPort: constants.CertificatesHTTPProviderPort,
		TlsStaging:       debug,
	}
	certManager, err := NewCertificatesManager(certManagerConfig, certUpdateSignal)
	if err != nil {
		logging.LogFatal(logger, "Failed to create certificate manager", "error", err)
	}

	updaterConfig := UpdaterConfig{
		Cli:               cli,
		DeploymentManager: deploymentManager,
		CertManager:       certManager,
		ProxyPusher:       proxyClient,
		APIDomain:         apiDomain,
		Logger:            logger,
	}

	updater := NewUpdater(updaterConfig)

	// Deployments can start while proxy readiness and initial health checks delay
	// event processing.
	eventsChan := make(chan ContainerEvent, 100)
	errorsChan := make(chan error)
	// Events missed during a disconnect require a full resync.
	resyncChan := make(chan struct{}, 1)
	go listenForDockerEvents(ctx, cli, eventsChan, errorsChan, resyncChan, logger)

	containers, err := docker.GetAppContainers(ctx, cli, true, "")
	if err != nil {
		logging.LogFatal(logger, "Failed to read domain ownership", "error", err)
	}
	policy, err := loadDomainPolicy(db, containers, filepath.Join(dataDir, constants.ProxyDir, constants.ProxySnapshotFileName))
	if err != nil {
		logging.LogFatal(logger, "Failed to initialize domain protection", "error", err)
	}
	updater.publisher.policy = policy
	apiServer.SetDomainPolicyFunc(updater.publisher.admitDomains)

	// The API is served on a loopback listener; the proxy forwards API-domain
	// and localhost API traffic to it.
	apiListenAddr := net.JoinHostPort(constants.HaloydAPIHost, constants.HaloydAPIPort)
	apiListener, err := net.Listen("tcp", apiListenAddr)
	if err != nil {
		logging.LogFatal(logger, "API listener failed", "addr", apiListenAddr, "error", err)
	}

	// Holding the port means no other haloyd is using these files, and no
	// requests are served yet.
	removed, freed, err := layerstore.RemoveLeftoverTempFiles()
	if err != nil {
		logger.Warn("Failed to remove some leftover temporary files", "error", err)
	}
	if removed > 0 {
		logger.Info("Removed leftover temporary files", "count", removed, "bytes_freed", freed)
	}

	go func() {
		if err := apiServer.Serve(apiListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logging.LogFatal(logger, "API listener failed", "addr", apiListenAddr, "error", err)
		}
	}()

	if addr := haloydConfig.PrivateAPIAddr(); addr != "" {
		go servePrivateAPI(ctx, apiServer.Serve, addr, privateAPIRetryDelay, logger)
	}

	if err := proxyClient.WaitReady(ctx, 30*time.Second); err != nil {
		logger.Error("haloy-proxy is not responding; no traffic is being served. "+
			"Make sure the haloy-proxy service is installed and running "+
			"(re-run the server install/upgrade script if it is missing). "+
			"haloyd keeps retrying in the background.",
			"error", err)
	}

	// Publishing API routes first keeps the control plane reachable if discovery or
	// certificate renewal fails.
	initialSnapshot, _ := buildSnapshot(nil, nil, apiDomain, nil)
	if err := proxyClient.Push(ctx, initialSnapshot); err != nil {
		logger.Warn("Failed to push initial proxy config", "error", err)
	}

	debouncedEventsChan := make(chan debouncedAppEvent)

	appDebouncer := newAppDebouncer(eventDebounceDelay, eventDebounceMaxWait, debouncedEventsChan, logger)
	defer appDebouncer.stop()

	if _, err := updater.Update(ctx, logger, TriggerReasonInitial, nil); err != nil {
		logger.Error("Initial update failed", "error", err)
	}

	logger.Info(
		"haloyd successfully initialized",
		logging.AttrHaloydInitComplete, true, // signal that the initialization is complete (haloyd init), used for logs.
	)

	var healthMonitor *healthcheck.HealthMonitor
	if haloydConfig == nil || haloydConfig.HealthMonitor.IsEnabled() {
		var healthConfig healthcheck.Config
		if haloydConfig != nil {
			healthConfig = healthcheck.Config{
				Enabled:  true,
				Interval: haloydConfig.HealthMonitor.GetInterval(),
				Fall:     haloydConfig.HealthMonitor.GetFall(),
				Rise:     haloydConfig.HealthMonitor.GetRise(),
				Timeout:  haloydConfig.HealthMonitor.GetTimeout(),
			}
		} else {
			healthConfig = healthcheck.DefaultConfig()
		}

		healthUpdater := &HealthConfigUpdater{publisher: updater.publisher, logger: logger}
		healthMonitor = healthcheck.NewHealthMonitor(healthConfig, deploymentManager, healthUpdater, logger)
		healthMonitor.Start()
	}

	maintenanceTicker := time.NewTicker(maintenanceInterval)
	defer maintenanceTicker.Stop()

	for {
		select {
		case e := <-eventsChan:
			appDebouncer.captureEvent(e.Labels.AppName, e)

		case de := <-debouncedEventsChan:
			go func() {
				deploymentLogger := logging.NewDeploymentLogger(de.DeploymentID, logLevel, logBroker)

				updateCtx, cancelUpdate := context.WithTimeout(ctx, updateTimeout)
				defer cancelUpdate()

				app := &TriggeredByApp{
					appName:           de.AppName,
					domains:           de.Domains,
					deploymentID:      de.DeploymentID,
					startedSelected:   de.StartedSelected,
					dockerEventAction: de.EventAction,
				}

				if err := app.Validate(); err != nil {
					// The CLI waits for a terminal deployment event.
					logging.LogDeploymentFailed(deploymentLogger, de.DeploymentID, de.AppName,
						"Deployment failed", fmt.Errorf("app data not valid: %w", err))
					return
				}

				result, err := updater.Update(updateCtx, deploymentLogger, TriggerReasonAppUpdated, app)
				if err != nil {
					logging.LogDeploymentFailed(deploymentLogger, de.DeploymentID, de.AppName,
						"Deployment failed", err)
					return
				}

				if de.CapturedStartEvent {
					appFailures := result.GetAppFailures(de.AppName)

					deployments := updater.deploymentManager.Deployments()
					appDeployment, appHasHealthyInstances := deployments[de.AppName]

					// Old instances can mask a failed rollout.
					newDeploymentSucceeded := appHasHealthyInstances && appDeployment.Labels.DeploymentID == de.DeploymentID

					if len(appFailures) > 0 && !newDeploymentSucceeded {
						cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 2*time.Minute)
						defer cleanupCancel()

						logContainerFailureLogs(cleanupCtx, cli, deploymentLogger, appFailures)

						if _, err := docker.StopContainersByDeploymentID(cleanupCtx, cli, deploymentLogger, de.AppName, de.DeploymentID); err != nil {
							deploymentLogger.Warn("Failed to stop containers during cleanup", "error", err)
						}
						if _, err := docker.RemoveContainersByDeploymentID(cleanupCtx, cli, deploymentLogger, de.AppName, de.DeploymentID); err != nil {
							deploymentLogger.Warn("Failed to remove containers during cleanup", "error", err)
						}
						var failureReasons []string
						for _, f := range appFailures {
							failureReasons = append(failureReasons, fmt.Sprintf("%s: %v", f.Reason, f.Err))
						}
						logging.LogDeploymentFailed(deploymentLogger, de.DeploymentID, de.AppName,
							"Deployment failed", fmt.Errorf("%s", strings.Join(failureReasons, "; ")))
						return
					}

					if err := updater.publisher.deploymentResult(de.AppName, de.DeploymentID, de.Domains); err != nil {
						logging.LogDeploymentFailed(deploymentLogger, de.DeploymentID, de.AppName, "Deployment failed", err)
						return
					}
					canonicalDomains := make([]string, 0, len(de.Domains))
					if newDeploymentSucceeded {
						for _, domain := range appDeployment.Labels.Domains {
							canonicalDomains = append(canonicalDomains, domain.Canonical)
						}
					} else {
						for _, domain := range de.Domains {
							canonicalDomains = append(canonicalDomains, domain.Canonical)
						}
					}
					logging.LogDeploymentComplete(deploymentLogger, canonicalDomains, de.DeploymentID, de.AppName,
						fmt.Sprintf("Deployed %s", de.AppName))
				} else {
					appFailures := result.GetAppFailures(de.AppName)
					deployments := updater.deploymentManager.Deployments()
					_, hasHealthy := deployments[de.AppName]

					if len(appFailures) > 0 && !hasHealthy {
						logCtx, logCancel := context.WithTimeout(ctx, 30*time.Second)
						defer logCancel()
						logContainerFailureLogs(logCtx, cli, deploymentLogger, appFailures)
						deploymentLogger.Error(fmt.Sprintf("Container died after deployment for %s, app has no healthy instances", de.AppName))
					}
				}
			}()

		case domainUpdated := <-certUpdateSignal:
			logger.Info("Received cert update signal", "domain", domainUpdated)
			reloadCtx, cancelReload := context.WithTimeout(ctx, 30*time.Second)
			if err := proxyClient.ReloadCerts(reloadCtx); err != nil {
				logger.Error("Failed to reload certificates",
					"reason", "cert update",
					"domain", domainUpdated,
					"error", err)
			}
			cancelReload()

		case <-resyncChan:
			logger.Info("Docker event stream re-established, resyncing deployments")
			go func() {
				resyncCtx, cancelResync := context.WithTimeout(ctx, updateTimeout)
				defer cancelResync()

				if _, err := updater.Update(resyncCtx, logger, TriggerPeriodicRefresh, nil); err != nil {
					logger.Error("Resync update failed", "error", err)
				}
			}()

		case <-maintenanceTicker.C:
			logger.Info("Performing periodic maintenance...")
			_, err := docker.PruneImages(ctx, cli, logger)
			if err != nil {
				logger.Warn("Failed to prune images", "error", err)
			}
			if pruned, freed, pruneErr := layerstore.PruneUnusedLayers(ctx, db, logger); pruneErr != nil {
				logger.Warn("Failed to prune unused layers", "error", pruneErr)
			} else if pruned > 0 {
				logger.Info("Pruned unused layers", "count", pruned, "bytes_freed", freed)
			}
			go func() {
				deploymentCtx, cancelDeployment := context.WithTimeout(ctx, updateTimeout)
				defer cancelDeployment()

				if _, err := updater.Update(deploymentCtx, logger, TriggerPeriodicRefresh, nil); err != nil {
					logger.Error("Background update failed", "error", err)
				}
			}()

		case err := <-errorsChan:
			logger.Error("Error from docker events", "error", err)

		case <-sigChan:
			logger.Info("Received shutdown signal, stopping haloyd...")
			if healthMonitor != nil {
				healthMonitor.Stop()
			}
			if certManager != nil {
				certManager.Stop()
			}
			cancel()
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), apiShutdownTimeout)
			if err := apiServer.Shutdown(shutdownCtx); err != nil {
				logger.Error("API shutdown failed", "error", err)
			}
			shutdownCancel()
			return
		}
	}
}

// listenForDockerEvents resubscribes until cancellation because the Docker client
// closes the stream on any error.
func listenForDockerEvents(ctx context.Context, cli *client.Client, eventsChan chan ContainerEvent, errorsChan chan error, resyncChan chan struct{}, logger *slog.Logger) {
	filterArgs := make(client.Filters)
	filterArgs.Add("type", "container")
	filterArgs.Add("label", config.LabelAppName)

	allowedActions := map[string]struct{}{
		"start":   {},
		"restart": {},
		"die":     {},
		"stop":    {},
		"kill":    {},
	}

	eventOptions := client.EventsListOptions{
		Filters: filterArgs,
	}

	stream := cli.Events(ctx, eventOptions)

	for {
		select {
		case <-ctx.Done():
			return
		case event := <-stream.Messages:
			if _, ok := allowedActions[string(event.Action)]; !ok {
				continue
			}

			labels := labelsForEvent(ctx, cli, event, logger)
			if labels == nil {
				continue
			}

			logger.Debug("Container is eligible",
				"event", string(event.Action),
				"containerID", helpers.SafeIDPrefix(event.Actor.ID),
				"deploymentID", labels.DeploymentID)

			eventsChan <- ContainerEvent{
				Event:  event,
				Labels: labels,
			}
		case err := <-stream.Err:
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				errorsChan <- err
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(eventsReconnectDelay):
			}
			stream = cli.Events(ctx, eventOptions)

			// A disconnect can leave gaps in the event stream.
			select {
			case resyncChan <- struct{}{}:
			default:
			}
		}
	}
}

// labelsForEvent resolves the haloy labels for a container event. It prefers a
// fresh inspect, but falls back to the labels embedded in the event itself when
// the container is already gone (e.g. autoremove after die), so those events
// are not lost.
func labelsForEvent(ctx context.Context, cli *client.Client, event events.Message, logger *slog.Logger) *config.ContainerLabels {
	labelSource := event.Actor.Attributes
	if container, err := docker.InspectContainer(ctx, cli, event.Actor.ID); err == nil {
		labelSource = container.Config.Labels
	} else {
		logger.Debug("Could not inspect container for event, using event labels",
			"containerID", helpers.SafeIDPrefix(event.Actor.ID),
			"error", err)
	}

	if labelSource[config.LabelAppName] == "" {
		logger.Debug("Container not eligible for haloy management",
			"containerID", helpers.SafeIDPrefix(event.Actor.ID))
		return nil
	}

	labels, err := config.ParseContainerLabels(labelSource)
	if err != nil {
		logger.Error("Error parsing container labels",
			"containerID", helpers.SafeIDPrefix(event.Actor.ID),
			"error", err)
		return nil
	}
	return labels
}

// logContainerFailureLogs deduplicates identical output across failed replicas.
func logContainerFailureLogs(ctx context.Context, cli *client.Client, logger *slog.Logger, failures []FailedContainer) {
	if len(failures) == 0 {
		return
	}

	seenLogs := make(map[string]bool)
	const maxLogLines = 50

	for _, failure := range failures {
		if failure.ContainerID == "" {
			continue
		}

		logs, err := docker.GetContainerLogs(ctx, cli, failure.ContainerID, maxLogLines)
		if err != nil {
			logger.Debug("Could not retrieve container logs",
				"container_id", helpers.SafeIDPrefix(failure.ContainerID),
				"error", err)
			continue
		}

		logs = strings.TrimSpace(logs)
		if logs == "" {
			continue
		}

		if seenLogs[logs] {
			continue
		}
		seenLogs[logs] = true

		logger.Error("Container logs from failed instance",
			"container_id", helpers.SafeIDPrefix(failure.ContainerID),
			"logs", "\n"+logs)
	}
}
