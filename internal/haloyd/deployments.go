package haloyd

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/healthcheck"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type DeploymentInstance struct {
	ContainerID string
	IP          string
	Port        string
}

type Deployment struct {
	Labels    *config.ContainerLabels
	Instances []DeploymentInstance
}

// DiscoveredContainer represents a container found with haloy labels
// but not yet validated as healthy/routable.
type DiscoveredContainer struct {
	ContainerID   string
	Labels        *config.ContainerLabels
	ContainerInfo container.InspectResponse
	Port          string
}

// HealthyContainer is a container that passed health checks and is ready to receive traffic.
type HealthyContainer struct {
	ContainerID string
	Labels      *config.ContainerLabels
	IP          string
	Port        string
}

// FailedContainer represents a container that failed discovery or health check.
type FailedContainer struct {
	ContainerID string
	Labels      *config.ContainerLabels // May be nil if label parsing failed
	Reason      string
	Err         error
}

type DeploymentManager struct {
	cli         *client.Client
	deployments map[string]Deployment
	// failedDeployments retains routes for apps that lost all healthy containers so
	// the proxy returns 502 instead of 404.
	failedDeployments map[string]Deployment
	deploymentsMutex  sync.RWMutex
	haloydConfig      *config.HaloydConfig
}

func NewDeploymentManager(cli *client.Client, haloydConfig *config.HaloydConfig) *DeploymentManager {
	return &DeploymentManager{
		cli:               cli,
		deployments:       make(map[string]Deployment),
		failedDeployments: make(map[string]Deployment),
		haloydConfig:      haloydConfig,
	}
}

// DiscoverContainers separates Haloy containers eligible for health checks from those
// with invalid configuration.
func (dm *DeploymentManager) DiscoverContainers(ctx context.Context, logger *slog.Logger) (discovered []DiscoveredContainer, failed []FailedContainer, err error) {
	containers, err := docker.GetAppContainers(ctx, dm.cli, false, "")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get containers: %w", err)
	}

	for _, containerSummary := range containers {
		containerInfo, err := docker.InspectContainer(ctx, dm.cli, containerSummary.ID)
		if err != nil {
			logger.Debug("Failed to inspect container", "container_id", containerSummary.ID, "error", err)
			failed = append(failed, FailedContainer{
				ContainerID: containerSummary.ID,
				Labels:      nil,
				Reason:      "container inspection failed",
				Err:         err,
			})
			continue
		}

		labels, err := config.ParseContainerLabels(containerInfo.Config.Labels)
		if err != nil {
			logger.Debug("Error parsing labels for container", "container_id", containerInfo.ID, "error", err)
			failed = append(failed, FailedContainer{
				ContainerID: containerInfo.ID,
				Labels:      nil,
				Reason:      "label parsing failed",
				Err:         err,
			})
			continue
		}

		_, isOnNetwork := containerInfo.NetworkSettings.Networks[constants.DockerNetwork]
		if !isOnNetwork {
			logger.Debug("Container not on haloy network, skipping",
				"container_id", helpers.SafeIDPrefix(containerInfo.ID),
				"app", labels.AppName)
			continue
		}

		// Containers without domains have no HTTP route to validate.
		if len(labels.Domains) == 0 {
			logger.Debug("Container has no domains configured, skipping",
				"container_id", helpers.SafeIDPrefix(containerInfo.ID),
				"app", labels.AppName)
			continue
		}

		labelPortString := labels.Port.String()
		if !validateContainerPort(containerInfo.Config.ExposedPorts, containerInfo.HostConfig.PortBindings, labelPortString) {
			exposedPortsStr := exposedPortsAsString(declaredExposedPorts(containerInfo.Config.ExposedPorts, containerInfo.HostConfig.PortBindings))
			failed = append(failed, FailedContainer{
				ContainerID: containerInfo.ID,
				Labels:      labels,
				Reason:      "port mismatch",
				Err:         fmt.Errorf("configured port %s does not match exposed ports %s", labelPortString, exposedPortsStr),
			})
			continue
		}

		var port string
		if labels.Port != "" {
			port = labels.Port.String()
		} else {
			port = constants.DefaultContainerPort
		}

		discovered = append(discovered, DiscoveredContainer{
			ContainerID:   containerInfo.ID,
			Labels:        labels,
			ContainerInfo: containerInfo,
			Port:          port,
		})
	}

	return discovered, failed, nil
}

// HealthCheckContainers returns healthy containers with their IPs and failures with
// diagnostics.
func (dm *DeploymentManager) HealthCheckContainers(ctx context.Context, logger *slog.Logger, discovered []DiscoveredContainer) (healthy []HealthyContainer, failed []FailedContainer) {
	for _, container := range discovered {
		result := docker.HealthCheckContainer(ctx, dm.cli, logger, container.ContainerID, container.ContainerInfo)
		if result.Err != nil {
			logger.Debug("Container failed health check",
				"container_id", helpers.SafeIDPrefix(container.ContainerID),
				"app", container.Labels.AppName,
				"error", result.Err)
			failed = append(failed, FailedContainer{
				ContainerID: container.ContainerID,
				Labels:      container.Labels,
				Reason:      "health check failed",
				Err:         result.Err,
			})
			continue
		}

		healthy = append(healthy, HealthyContainer{
			ContainerID: container.ContainerID,
			Labels:      container.Labels,
			IP:          result.IP,
			Port:        container.Port,
		})
	}

	return healthy, failed
}

// UpdateDeployments rebuilds the deployment map from healthy containers and reports
// whether it changed.
func (dm *DeploymentManager) UpdateDeployments(healthy []HealthyContainer) (hasChanged bool) {
	newDeployments := make(map[string]Deployment)

	for _, container := range healthy {
		instance := DeploymentInstance{
			ContainerID: container.ContainerID,
			IP:          container.IP,
			Port:        container.Port,
		}

		if deployment, exists := newDeployments[container.Labels.AppName]; exists {
			if deployment.Labels.DeploymentID == container.Labels.DeploymentID {
				deployment.Instances = append(deployment.Instances, instance)
				newDeployments[container.Labels.AppName] = deployment
			} else {
				if deployment.Labels.DeploymentID < container.Labels.DeploymentID {
					newDeployments[container.Labels.AppName] = Deployment{
						Labels:    container.Labels,
						Instances: []DeploymentInstance{instance},
					}
				}
			}
		} else {
			newDeployments[container.Labels.AppName] = Deployment{
				Labels:    container.Labels,
				Instances: []DeploymentInstance{instance},
			}
		}
	}

	dm.deploymentsMutex.Lock()
	defer dm.deploymentsMutex.Unlock()

	oldDeployments := dm.deployments
	dm.deployments = newDeployments

	compareResult := compareDeployments(oldDeployments, newDeployments)
	deploymentsChanged := len(compareResult.AddedDeployments) > 0 ||
		len(compareResult.RemovedDeployments) > 0 ||
		len(compareResult.UpdatedDeployments) > 0

	failedDeploymentsChanged := dm.updateFailedDeployments(compareResult, newDeployments)

	hasChanged = deploymentsChanged || failedDeploymentsChanged
	return hasChanged
}

func (dm *DeploymentManager) updateFailedDeployments(compareResult compareResult, activeDeployments map[string]Deployment) (hasChanged bool) {
	activeDomains := deploymentDomainSet(activeDeployments)

	for appName, deployment := range compareResult.RemovedDeployments {
		dm.failedDeployments[appName] = deployment
		hasChanged = true
	}

	for appName, deployment := range dm.failedDeployments {
		if _, exists := activeDeployments[appName]; exists {
			delete(dm.failedDeployments, appName)
			hasChanged = true
			continue
		}
		if !deploymentOverlapsDomains(deployment, activeDomains) {
			continue
		}
		// A renamed app can inherit a public route. Protected names still participate
		// in conflict detection when another app is healthy.
		labels := *deployment.Labels
		labels.Domains = nil
		for _, domain := range deployment.Labels.Domains {
			if domain.ClientAuth != nil {
				labels.Domains = append(labels.Domains, domain)
			}
		}
		if len(labels.Domains) == len(deployment.Labels.Domains) {
			continue
		}
		hasChanged = true
		if len(labels.Domains) == 0 {
			delete(dm.failedDeployments, appName)
		} else {
			deployment.Labels = &labels
			dm.failedDeployments[appName] = deployment
		}
	}

	return hasChanged
}

func (dm *DeploymentManager) Snapshot() (map[string]Deployment, map[string]Deployment) {
	dm.deploymentsMutex.RLock()
	defer dm.deploymentsMutex.RUnlock()
	return maps.Clone(dm.deployments), maps.Clone(dm.failedDeployments)
}

func (dm *DeploymentManager) Deployments() map[string]Deployment {
	dm.deploymentsMutex.RLock()
	defer dm.deploymentsMutex.RUnlock()

	// Readers can use the copied map after the lock is released.
	deploymentsCopy := make(map[string]Deployment, len(dm.deployments))
	maps.Copy(deploymentsCopy, dm.deployments)
	return deploymentsCopy
}

func (dm *DeploymentManager) FailedDeployments() map[string]Deployment {
	dm.deploymentsMutex.RLock()
	defer dm.deploymentsMutex.RUnlock()

	copy := make(map[string]Deployment, len(dm.failedDeployments))
	maps.Copy(copy, dm.failedDeployments)
	return copy
}

// GetHealthCheckTargets returns all deployed instances for monitoring.
func (dm *DeploymentManager) GetHealthCheckTargets() []healthcheck.Target {
	dm.deploymentsMutex.RLock()
	defer dm.deploymentsMutex.RUnlock()

	var targets []healthcheck.Target
	for _, deployment := range dm.deployments {
		healthCheckPath := deployment.Labels.HealthCheckPath
		if healthCheckPath == "" {
			healthCheckPath = constants.DefaultHealthCheckPath
		}

		for _, instance := range deployment.Instances {
			targets = append(targets, healthcheck.Target{
				ID:              instance.ContainerID,
				AppName:         deployment.Labels.AppName,
				IP:              instance.IP,
				Port:            instance.Port,
				HealthCheckPath: healthCheckPath,
			})
		}
	}
	return targets
}

// GetCertificateDomains collects all canonical domains and their aliases for certificate management.
func (dm *DeploymentManager) GetCertificateDomains() ([]CertificatesDomain, error) {
	dm.deploymentsMutex.RLock()
	defer dm.deploymentsMutex.RUnlock()

	certDomains := make([]CertificatesDomain, 0, len(dm.deployments))

	for _, deployment := range dm.deployments {
		if deployment.Labels == nil {
			continue
		}
		for _, domain := range deployment.Labels.Domains {
			if domain.Canonical != "" {
				newDomain := CertificatesDomain{
					Canonical: domain.Canonical,
					Aliases:   domain.Aliases,
				}

				if err := newDomain.Validate(); err != nil {
					return nil, fmt.Errorf("domain not valid '%s': %w", domain.Canonical, err)
				}

				certDomains = append(certDomains, newDomain)
			}
		}
	}

	if domain := dm.haloydConfig.PublicAPIDomain(); domain != "" {
		apiDomain := CertificatesDomain{
			Canonical: domain,
			Aliases:   []string{},
		}
		certDomains = append(certDomains, apiDomain)
	}
	return certDomains, nil
}

type compareResult struct {
	UpdatedDeployments map[string]Deployment
	RemovedDeployments map[string]Deployment
	AddedDeployments   map[string]Deployment
}

func compareDeployments(oldDeployments, newDeployments map[string]Deployment) compareResult {
	updatedDeployments := make(map[string]Deployment)
	removedDeployments := make(map[string]Deployment)
	addedDeployments := make(map[string]Deployment)

	for appName, prevDeployment := range oldDeployments {
		if currentDeployment, exists := newDeployments[appName]; exists {
			if prevDeployment.Labels.DeploymentID != currentDeployment.Labels.DeploymentID {
				updatedDeployments[appName] = currentDeployment
			} else {
				if !instancesEqual(prevDeployment.Instances, currentDeployment.Instances) {
					updatedDeployments[appName] = currentDeployment
				}
			}
		} else {
			removedDeployments[appName] = prevDeployment
		}
	}

	for appName, currentDeployment := range newDeployments {
		if _, exists := oldDeployments[appName]; !exists {
			addedDeployments[appName] = currentDeployment
		}
	}

	result := compareResult{
		UpdatedDeployments: updatedDeployments,
		RemovedDeployments: removedDeployments,
		AddedDeployments:   addedDeployments,
	}

	return result
}

func instancesEqual(a, b []DeploymentInstance) bool {
	if len(a) != len(b) {
		return false
	}

	mapA := make(map[DeploymentInstance]bool)
	for _, instance := range a {
		mapA[instance] = true
	}

	for _, instance := range b {
		if !mapA[instance] {
			return false
		}
	}

	return true
}

// declaredExposedPorts returns the exposed ports that do not come from the
// container's published ports. Docker publishes only exposed ports, so the
// target's published container ports are exposed too, but they say nothing
// about which port serves HTTP.
func declaredExposedPorts(exposedPorts network.PortSet, portBindings network.PortMap) network.PortSet {
	if len(portBindings) == 0 {
		return exposedPorts
	}
	declared := make(network.PortSet, len(exposedPorts))
	for port := range exposedPorts {
		if _, published := portBindings[port]; !published {
			declared[port] = struct{}{}
		}
	}
	return declared
}

// validateContainerPort ignores ports exposed by publishing alone unless they
// match the configured HTTP port over TCP.
func validateContainerPort(exposedPorts network.PortSet, portBindings network.PortMap, labelPort string) bool {
	if labelPort == "" {
		labelPort = constants.DefaultContainerPort
	}

	for exposedPort := range exposedPorts {
		if exposedPort.Port() == labelPort && exposedPort.Proto() == "tcp" {
			return true
		}
	}

	declared := declaredExposedPorts(exposedPorts, portBindings)

	// Without declared ports the health check is the only connectivity test.
	if len(declared) == 0 {
		return true
	}

	for exposedPort := range declared {
		if exposedPort.Port() == labelPort {
			return true
		}
	}

	return false
}

func exposedPortsAsString(exposedPorts network.PortSet) string {
	if len(exposedPorts) == 0 {
		return "none"
	}

	ports := make([]string, 0, len(exposedPorts))
	for port := range exposedPorts {
		ports = append(ports, port.Port())
	}

	return fmt.Sprintf("[%s]", strings.Join(ports, ", "))
}
