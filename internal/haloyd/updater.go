package haloyd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/haloydev/haloy/internal/proxyclient"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

type certRefresher interface {
	Refresh(*slog.Logger, []CertificatesDomain)
	RefreshSync(*slog.Logger, []CertificatesDomain) error
	CleanupExpiredCertificates(*slog.Logger, []CertificatesDomain)
}

type Updater struct {
	runtime           containerRuntime
	deploymentManager *DeploymentManager
	certManager       certRefresher
	publisher         *routePublisher
	// mu prevents slower updates from overwriting newer routes.
	mu sync.Mutex
}

type UpdaterConfig struct {
	Cli               *client.Client
	DeploymentManager *DeploymentManager
	CertManager       *CertificatesManager
	ProxyPusher       ProxyPusher
	APIDomain         string
	// Logger keeps server-wide messages out of deployment logs.
	Logger *slog.Logger
}

func NewUpdater(config UpdaterConfig) *Updater {
	return &Updater{
		runtime:           dockerRuntime{config.Cli},
		deploymentManager: config.DeploymentManager,
		certManager:       config.CertManager,
		publisher:         &routePublisher{dm: config.DeploymentManager, pusher: config.ProxyPusher, apiDomain: config.APIDomain, logger: config.Logger},
	}
}

type TriggeredByApp struct {
	startedSelected   bool
	appName           string
	domains           []config.Domain
	deploymentID      string
	dockerEventAction events.Action
}

func (tba *TriggeredByApp) Validate() error {
	if tba.appName == "" {
		return fmt.Errorf("triggered by app: app name cannot be empty")
	}

	if len(tba.domains) > 0 {
		for i, domain := range tba.domains {
			if domain.Canonical == "" {
				return fmt.Errorf("triggered by app: Canonical name cannot be empty in index %d", i)
			}
		}
	}

	if tba.deploymentID == "" {
		return fmt.Errorf("triggered by app: latest deployment ID cannot be empty")
	}
	if tba.dockerEventAction == "" {
		return fmt.Errorf("triggered by app: docker event action cannot be empty")
	}
	return nil
}

type TriggerReason int

const (
	TriggerReasonInitial    TriggerReason = iota
	TriggerReasonAppUpdated               // An app container was stopped, killed or removed
	TriggerPeriodicRefresh
)

type UpdateResult struct {
	// FailedContainers covers both discovery and health check failures.
	FailedContainers []FailedContainer
}

func (u *Updater) Update(ctx context.Context, logger *slog.Logger, reason TriggerReason, app *TriggeredByApp) (UpdateResult, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	result := UpdateResult{}

	discovered, discoveryFailed, err := u.deploymentManager.DiscoverContainers(ctx, logger)
	if err != nil {
		return result, fmt.Errorf("failed to discover containers: %w", err)
	}

	logFailedContainers(discoveryFailed, logger, "discovery")

	healthy, healthCheckFailed := u.deploymentManager.HealthCheckContainers(ctx, logger, discovered)

	logFailedContainers(healthCheckFailed, logger, "health check")

	result.FailedContainers = append(result.FailedContainers, discoveryFailed...)
	result.FailedContainers = append(result.FailedContainers, healthCheckFailed...)

	logPartialReplicaFailures(healthy, healthCheckFailed, logger)

	return result, u.reconcile(ctx, logger, reason, app, healthy)
}

func (u *Updater) reconcile(ctx context.Context, logger *slog.Logger, reason TriggerReason, app *TriggeredByApp, healthy []HealthyContainer) error {
	deploymentsHasChanged := u.deploymentManager.UpdateDeployments(healthy)

	// Certificates can expire or need another attempt after a DNS failure even when
	// deployments are unchanged.
	certDomains, err := u.deploymentManager.GetCertificateDomains()
	if err != nil {
		return fmt.Errorf("failed to get certificate domains: %w", err)
	}

	deployments := u.deploymentManager.Deployments()
	eligible := reason == TriggerReasonAppUpdated && shouldCleanupOldContainers(deployments, app)
	publish := deploymentsHasChanged || reason == TriggerReasonInitial || !u.publisher.confirmed()
	if !publish {
		logger.Debug("Deployments unchanged, refreshing certificates")
		u.certManager.Refresh(logger, certDomains)
		if reason == TriggerPeriodicRefresh {
			u.certManager.CleanupExpiredCertificates(logger, certDomains)
		}
		if !eligible {
			return nil
		}
	}

	if len(healthy) > 0 {
		apps := make(map[string]struct{})
		for _, c := range healthy {
			if app != nil && c.Labels.AppName != app.appName {
				continue
			}
			apps[c.Labels.AppName] = struct{}{}
		}
		for appName := range apps {
			logger.Info(fmt.Sprintf("Health check passed for %s", appName))
		}
	}

	// Publishing routes first lets existing certificates serve traffic during ACME
	// failures. Challenge forwarding is independent of the route table.
	unreachable := false
	if publish {
		if err := u.publisher.publish(ctx); err != nil {
			if !errors.Is(err, proxyclient.ErrUnreachable) {
				// Repeated push failures bypass normal renewal.
				if reason != TriggerReasonInitial {
					u.certManager.Refresh(logger, certDomains)
				}
				return fmt.Errorf("failed to push proxy config: %w", err)
			}
			unreachable = true
			if eligible {
				logger.Warn("Proxy unreachable during config push. Skipped cleanup for this deployment. Older containers may still be running.",
					"app", app.appName, "deployment_id", app.deploymentID, "error", err)
			} else {
				logger.Warn("Proxy unreachable during config push", "error", err)
			}
		}
	}

	// App deployments wait for certificate results for their own domains.
	var domains []config.Domain
	if eligible {
		domains = deployments[app.appName].Labels.Domains
	} else if app != nil {
		domains = app.domains
	}
	if len(domains) > 0 {
		appCanonicalDomains := make(map[string]struct{}, len(domains))
		for _, domain := range domains {
			appCanonicalDomains[domain.Canonical] = struct{}{}
		}

		var appCertDomains []CertificatesDomain
		for _, certDomain := range certDomains {
			if _, ok := appCanonicalDomains[certDomain.Canonical]; ok {
				appCertDomains = append(appCertDomains, certDomain)
			}
		}
		if err := u.certManager.RefreshSync(logger, appCertDomains); err != nil {
			return fmt.Errorf("failed to refresh certificates for app %s: %w", app.appName, err)
		}
	} else if reason == TriggerReasonInitial {
		// Startup waits for certificate results to report API domain setup.
		if err := u.certManager.RefreshSync(logger, certDomains); err != nil {
			return err
		}
	} else {
		u.certManager.Refresh(logger, certDomains)
	}

	if reason == TriggerPeriodicRefresh {
		u.certManager.CleanupExpiredCertificates(logger, certDomains)
	}

	if eligible && !unreachable {
		return u.retire(ctx, logger, app)
	}
	return nil
}

// Cleanup is safe only for the current healthy deployment. A stop event can carry an
// old ID, and a failed rollout can leave the old deployment serving traffic.
func shouldCleanupOldContainers(deployments map[string]Deployment, app *TriggeredByApp) bool {
	if app == nil || !app.startedSelected {
		return false
	}
	current, ok := deployments[app.appName]
	return ok && current.Labels != nil && current.Labels.DeploymentID == app.deploymentID
}

func logFailedContainers(failed []FailedContainer, logger *slog.Logger, phase string) {
	for _, f := range failed {
		if f.Labels != nil {
			logger.Warn(fmt.Sprintf("Container failed %s: %s", phase, f.Reason),
				"container_id", helpers.SafeIDPrefix(f.ContainerID),
				"app", f.Labels.AppName,
				"deployment_id", f.Labels.DeploymentID,
				"error", f.Err)
		} else {
			logger.Warn(fmt.Sprintf("Container failed %s: %s", phase, f.Reason),
				"container_id", helpers.SafeIDPrefix(f.ContainerID),
				"error", f.Err)
		}
	}
}

// logPartialReplicaFailures groups results by deployment ID so an older healthy
// deployment cannot mask a failed rollout.
func logPartialReplicaFailures(healthy []HealthyContainer, failed []FailedContainer, logger *slog.Logger) {
	healthyApps := make(map[string]map[string]int)
	for _, c := range healthy {
		if healthyApps[c.Labels.AppName] == nil {
			healthyApps[c.Labels.AppName] = make(map[string]int)
		}
		healthyApps[c.Labels.AppName][c.Labels.DeploymentID]++
	}

	failedApps := make(map[string]map[string]int)
	for _, f := range failed {
		if f.Labels != nil {
			if failedApps[f.Labels.AppName] == nil {
				failedApps[f.Labels.AppName] = make(map[string]int)
			}
			failedApps[f.Labels.AppName][f.Labels.DeploymentID]++
		}
	}

	for appName, failedDeployments := range failedApps {
		healthyDeployments, hasHealthy := healthyApps[appName]
		if hasHealthy {
			for deploymentID, failedCount := range failedDeployments {
				if healthyCount, sameDeployment := healthyDeployments[deploymentID]; sameDeployment {
					logger.Warn("Partial replica failure: some containers of the same deployment failed health check but deployment continues with healthy instances",
						"app", appName,
						"deployment_id", deploymentID,
						"healthy_count", healthyCount,
						"failed_count", failedCount)
				}
			}
		}
	}
}

func (r *UpdateResult) GetAppFailures(appName string) []FailedContainer {
	var failures []FailedContainer
	for _, f := range r.FailedContainers {
		if f.Labels != nil && f.Labels.AppName == appName {
			failures = append(failures, f)
		}
	}
	return failures
}
