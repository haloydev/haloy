package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/containerd/errdefs"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/healthcheck"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type ContainerRunResult struct {
	ID           string
	DeploymentID string
	ReplicaID    int
}

func RunContainer(ctx context.Context, cli *client.Client, deploymentID, imageRef string, targetConfig config.TargetConfig) ([]ContainerRunResult, error) {
	result := make([]ContainerRunResult, 0, *targetConfig.Replicas)

	if err := checkImagePlatformCompatibility(ctx, cli, imageRef); err != nil {
		return result, err
	}
	cl := config.ContainerLabels{
		AppName:         targetConfig.Name,
		DeploymentID:    deploymentID,
		Port:            targetConfig.Port,
		HealthCheckPath: targetConfig.HealthCheckPath,
		MinReadySeconds: *targetConfig.MinReadySeconds,
		Domains:         targetConfig.Domains,
	}
	labels := cl.ToLabels()

	var envVars []string

	for _, envVar := range targetConfig.Env {
		envVars = append(envVars, fmt.Sprintf("%s=%s", envVar.Name, envVar.Value))
	}

	network := container.NetworkMode(constants.DockerNetwork)
	if targetConfig.Network != "" {
		network = container.NetworkMode(targetConfig.Network)
	}
	exposedPorts, portMap, err := portBindings(targetConfig)
	if err != nil {
		return result, err
	}
	hostConfig := &container.HostConfig{
		NetworkMode:   network,
		RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
		Binds:         targetConfig.Volumes,
		PortBindings:  portMap,
	}

	for i := range make([]struct{}, *targetConfig.Replicas) {
		envVars := append(envVars, fmt.Sprintf("%s=%d", constants.EnvVarReplicaID, i+1))
		containerConfig := &container.Config{
			Image:        imageRef,
			Labels:       labels,
			Env:          envVars,
			ExposedPorts: exposedPorts,
		}

		var containerName string
		if targetConfig.NamingStrategy == config.NamingStrategyStatic {
			containerName = targetConfig.Name
		} else {
			containerName = fmt.Sprintf("%s-%s", targetConfig.Name, deploymentID)
		}

		if *targetConfig.Replicas > 1 {
			containerName += fmt.Sprintf("-r%d", i+1)
		}

		createResponse, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name:       containerName,
			Config:     containerConfig,
			HostConfig: hostConfig,
		})
		if err != nil {
			return result, fmt.Errorf("failed to create container: %w", err)
		}

		if _, err := cli.ContainerStart(ctx, createResponse.ID, client.ContainerStartOptions{}); err != nil {
			// Remove the container so it is not left in the created state.
			if _, removeErr := cli.ContainerRemove(ctx, createResponse.ID, client.ContainerRemoveOptions{Force: true}); removeErr != nil {
				return result, fmt.Errorf("failed to start container: %w (and failed to remove it: %v)", err, removeErr)
			}
			return result, fmt.Errorf("failed to start container: %w", err)
		}

		result = append(result, ContainerRunResult{
			ID:           createResponse.ID,
			DeploymentID: deploymentID,
			ReplicaID:    i + 1,
		})

	}

	return result, nil
}

func StopContainers(ctx context.Context, cli *client.Client, logger *slog.Logger, appName, ignoreDeploymentID string) (stoppedIDs []string, err error) {
	containerList, err := GetAppContainers(ctx, cli, true, appName)
	if err != nil {
		return stoppedIDs, err
	}

	var containersToStop []container.Summary
	for _, containerInfo := range containerList {
		deploymentID := containerInfo.Labels[config.LabelDeploymentID]
		if deploymentID != ignoreDeploymentID {
			containersToStop = append(containersToStop, containerInfo)
		}
	}

	return stopContainerList(ctx, cli, logger, containersToStop)
}

func StopContainersByDeploymentID(ctx context.Context, cli *client.Client, logger *slog.Logger, appName, deploymentID string) (stoppedIDs []string, err error) {
	containerList, err := GetAppContainers(ctx, cli, true, appName)
	if err != nil {
		return stoppedIDs, err
	}

	var containersToStop []container.Summary
	for _, containerInfo := range containerList {
		if containerInfo.Labels[config.LabelDeploymentID] == deploymentID {
			containersToStop = append(containersToStop, containerInfo)
		}
	}

	return stopContainerList(ctx, cli, logger, containersToStop)
}

func summariesByID(ids []string) []container.Summary {
	summaries := make([]container.Summary, len(ids))
	for i, id := range ids {
		summaries[i].ID = id
	}
	return summaries
}

func StopContainersByID(ctx context.Context, cli *client.Client, logger *slog.Logger, ids []string) error {
	_, err := stopContainerList(ctx, cli, logger, summariesByID(ids))
	return err
}

func RemoveContainersByID(ctx context.Context, cli *client.Client, logger *slog.Logger, ids []string) error {
	_, err := removeContainerList(ctx, cli, logger, summariesByID(ids))
	return err
}

func stopContainerList(ctx context.Context, cli *client.Client, logger *slog.Logger, containersToStop []container.Summary) (stoppedIDs []string, err error) {
	if len(containersToStop) == 0 {
		return stoppedIDs, nil
	}

	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	if len(containersToStop) <= 3 {
		stoppedIDs, err = stopContainersSequential(stopCtx, cli, logger, containersToStop)
	} else {
		logger.Info(fmt.Sprintf("Stopping %d containers. This might take a moment...", len(containersToStop)))
		stoppedIDs, err = stopContainersConcurrent(stopCtx, cli, logger, containersToStop)
	}

	if err != nil {
		return stoppedIDs, err
	}

	for _, containerID := range stoppedIDs {
		if err := waitForContainerExited(ctx, cli, containerID, 10*time.Second); err != nil {
			return stoppedIDs, fmt.Errorf("failed to verify container stopped: %w", err)
		}
	}
	return stoppedIDs, nil
}

func stopContainersSequential(ctx context.Context, cli *client.Client, logger *slog.Logger, containers []container.Summary) ([]string, error) {
	var stoppedIDs []string
	var errors []error

	for _, containerInfo := range containers {
		if err := stopSingleContainer(ctx, cli, logger, containerInfo.ID); err != nil {
			errors = append(errors, err)
		} else {
			stoppedIDs = append(stoppedIDs, containerInfo.ID)
		}
	}

	var err error
	if len(errors) > 0 {
		err = fmt.Errorf("failed to stop %d out of %d containers", len(errors), len(containers))
	}

	return stoppedIDs, err
}

func stopContainersConcurrent(ctx context.Context, cli *client.Client, logger *slog.Logger, containers []container.Summary) ([]string, error) {
	type result struct {
		containerID string
		error       error
	}

	resultChan := make(chan result, len(containers))
	semaphore := make(chan struct{}, 3)

	for _, containerInfo := range containers {
		go func(container container.Summary) {
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			err := stopSingleContainer(ctx, cli, logger, container.ID)
			resultChan <- result{containerID: container.ID, error: err}
		}(containerInfo)
	}

	var stoppedIDs []string
	var errors []error

	for range len(containers) {
		res := <-resultChan
		if res.error != nil {
			errors = append(errors, res.error)
		} else {
			stoppedIDs = append(stoppedIDs, res.containerID)
		}
	}

	var err error
	if len(errors) > 0 {
		err = fmt.Errorf("failed to stop %d out of %d containers", len(errors), len(containers))
	}

	return stoppedIDs, err
}

func stopSingleContainer(ctx context.Context, cli *client.Client, logger *slog.Logger, containerID string) error {
	stopOptions := client.ContainerStopOptions{Timeout: new(20)}

	_, err := cli.ContainerStop(ctx, containerID, stopOptions)
	if err == nil || errdefs.IsNotFound(err) {
		return nil
	}

	logger.Warn("Graceful stop failed, attempting force kill", "container_id", helpers.SafeIDPrefix(containerID), "error", err)

	_, killErr := cli.ContainerKill(ctx, containerID, client.ContainerKillOptions{Signal: "SIGKILL"})
	if killErr != nil && !errdefs.IsNotFound(killErr) {
		return fmt.Errorf("both stop and kill failed - stop: %v, kill: %v", err, killErr)
	}

	return nil
}

type RemoveContainersResult struct {
	ID           string
	DeploymentID string
}

// HealthCheckResult contains the result of a container health check.
type HealthCheckResult struct {
	IP  string // Container IP address on the haloy network (only set on success)
	Err error  // nil if healthy
}

func RemoveContainers(ctx context.Context, cli *client.Client, logger *slog.Logger, appName, ignoreDeploymentID string) (removedIDs []string, err error) {
	containerList, err := GetAppContainers(ctx, cli, true, appName)
	if err != nil {
		return removedIDs, err
	}

	var containersToRemove []container.Summary
	for _, containerInfo := range containerList {
		deploymentID := containerInfo.Labels[config.LabelDeploymentID]
		if deploymentID != ignoreDeploymentID {
			containersToRemove = append(containersToRemove, containerInfo)
		}
	}

	return removeContainerList(ctx, cli, logger, containersToRemove)
}

func RemoveContainersByDeploymentID(ctx context.Context, cli *client.Client, logger *slog.Logger, appName, deploymentID string) (removedIDs []string, err error) {
	containerList, err := GetAppContainers(ctx, cli, true, appName)
	if err != nil {
		return removedIDs, err
	}

	var containersToRemove []container.Summary
	for _, containerInfo := range containerList {
		if containerInfo.Labels[config.LabelDeploymentID] == deploymentID {
			containersToRemove = append(containersToRemove, containerInfo)
		}
	}

	return removeContainerList(ctx, cli, logger, containersToRemove)
}

func removeContainerList(ctx context.Context, cli *client.Client, logger *slog.Logger, containers []container.Summary) (removedIDs []string, err error) {
	for _, containerInfo := range containers {
		_, err := cli.ContainerRemove(ctx, containerInfo.ID, client.ContainerRemoveOptions{Force: true})
		if err != nil {
			if errdefs.IsNotFound(err) {
				continue
			}
			return removedIDs, fmt.Errorf("failed to remove container %s: %w", helpers.SafeIDPrefix(containerInfo.ID), err)
		}
		if err := verifyContainerRemoved(ctx, cli, containerInfo.ID, 10*time.Second); err != nil {
			return removedIDs, err
		}
		removedIDs = append(removedIDs, containerInfo.ID)
	}
	return removedIDs, nil
}

// InspectContainer returns the decoded container details without the raw API response.
func InspectContainer(ctx context.Context, cli *client.Client, id string) (container.InspectResponse, error) {
	result, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	return result.Container, err
}

// HealthCheckContainer performs health checks on a container and returns its IP address on success.
// It accepts a pre-fetched container.InspectResponse but will re-inspect if needed.
// The function checks:
// 1. Container is running (and stable, not in restart loop)
// 2. Docker health status (if configured)
// 3. HTTP health check endpoint (if no Docker healthcheck)
// 4. Container has a valid IP on the haloy network
func HealthCheckContainer(ctx context.Context, cli *client.Client, logger *slog.Logger, containerID string, containerInfo container.InspectResponse) HealthCheckResult {
	// Re-inspect container to get fresh state (the passed containerInfo may be stale)
	freshInfo, err := InspectContainer(ctx, cli, containerID)
	if err != nil {
		return HealthCheckResult{Err: fmt.Errorf("failed to inspect container: %w", err)}
	}
	containerInfo = freshInfo

	// Check if container is running
	if containerInfo.State == nil {
		return HealthCheckResult{Err: fmt.Errorf("container state is nil")}
	}

	// Check for restarting state - this indicates the container is crash-looping
	if containerInfo.State.Restarting {
		exitCode := containerInfo.State.ExitCode
		return HealthCheckResult{Err: fmt.Errorf("container is restarting (exit code: %d) - check container logs for details", exitCode)}
	}

	if !containerInfo.State.Running {
		exitCode := containerInfo.State.ExitCode
		return HealthCheckResult{Err: fmt.Errorf("container is not running (status: %s, exit code: %d)", containerInfo.State.Status, exitCode)}
	}

	// Get the container's IP address early - we need it for health checks and as the result
	targetIP, err := ContainerNetworkIP(containerInfo, constants.DockerNetwork)
	if err != nil {
		return HealthCheckResult{Err: fmt.Errorf("failed to get container IP address: %w", err)}
	}

	// Check Docker's built-in health status if available
	if containerInfo.State.Health != nil {
		if containerInfo.State.Health.Status == "healthy" {
			logger.Debug("Container is healthy according to Docker healthcheck", "container_id", helpers.SafeIDPrefix(containerID))
			if err := waitMinReadySeconds(ctx, cli, logger, containerID, containerInfo); err != nil {
				return HealthCheckResult{Err: err}
			}
			return HealthCheckResult{IP: targetIP}
		}

		if containerInfo.State.Health.Status == "starting" {
			healthCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			var latestInfo container.InspectResponse
			for {
				latestInfo, err = InspectContainer(healthCtx, cli, containerID)
				if err != nil {
					return HealthCheckResult{Err: fmt.Errorf("failed to re-inspect container: %w", err)}
				}

				if latestInfo.State.Health.Status != "starting" {
					containerInfo = latestInfo
					break
				}

				select {
				case <-healthCtx.Done():
					return HealthCheckResult{Err: fmt.Errorf("timed out waiting for container health check to complete")}
				case <-time.After(1 * time.Second):
				}
			}
		}

		switch containerInfo.State.Health.Status {
		case "healthy":
			logger.Debug("Container is healthy according to Docker healthcheck", "container_id", helpers.SafeIDPrefix(containerID))
			if err := waitMinReadySeconds(ctx, cli, logger, containerID, containerInfo); err != nil {
				return HealthCheckResult{Err: err}
			}
			return HealthCheckResult{IP: targetIP}
		case "starting":
			logger.Info("Container is still starting, falling back to manual health check", "container_id", helpers.SafeIDPrefix(containerID))
		case "unhealthy":
			if len(containerInfo.State.Health.Log) > 0 {
				lastLog := containerInfo.State.Health.Log[len(containerInfo.State.Health.Log)-1]
				return HealthCheckResult{Err: fmt.Errorf("container is unhealthy: %s", lastLog.Output)}
			}
			return HealthCheckResult{Err: fmt.Errorf("container is unhealthy according to Docker healthcheck")}
		default:
			return HealthCheckResult{Err: fmt.Errorf("container health status unknown: %s", containerInfo.State.Health.Status)}
		}
	}

	// No Docker healthcheck configured, perform manual HTTP health check
	labels, err := config.ParseContainerLabels(containerInfo.Config.Labels)
	if err != nil {
		return HealthCheckResult{Err: fmt.Errorf("failed to parse container labels: %w", err)}
	}

	if labels.Port == "" {
		return HealthCheckResult{Err: fmt.Errorf("container has no port label set")}
	}

	if labels.HealthCheckPath == "" {
		return HealthCheckResult{Err: fmt.Errorf("container has no health check path set")}
	}

	// Use the unified healthcheck package for HTTP health checks
	target := healthcheck.Target{
		ID:              containerID,
		AppName:         labels.AppName,
		IP:              targetIP,
		Port:            labels.Port.String(),
		HealthCheckPath: labels.HealthCheckPath,
	}

	checker := healthcheck.NewHTTPChecker(5 * time.Second)
	retryConfig := healthcheck.DefaultRetryConfig()

	result := checker.CheckWithRetry(ctx, target, retryConfig, func(attempt int, backoff time.Duration) {
		logger.Info("Retrying health check...",
			"backoff", backoff,
			"attempt", attempt+1,
			"max_retries", retryConfig.MaxRetries+1)
	})

	if result.Healthy {
		if err := waitMinReadySeconds(ctx, cli, logger, containerID, containerInfo); err != nil {
			return HealthCheckResult{Err: err}
		}
		return HealthCheckResult{IP: targetIP}
	}

	return HealthCheckResult{Err: result.Err}
}

// waitMinReadySeconds waits for the configured stabilization period after a container
// passes health checks to verify it doesn't crash shortly after startup.
// If MinReadySeconds is 0 (the default), this is a no-op.
func waitMinReadySeconds(ctx context.Context, cli *client.Client, logger *slog.Logger, containerID string, containerInfo container.InspectResponse) error {
	labels, err := config.ParseContainerLabels(containerInfo.Config.Labels)
	if err != nil {
		return fmt.Errorf("failed to parse container labels: %w", err)
	}

	if labels.MinReadySeconds <= 0 {
		return nil
	}

	requiredDuration := time.Duration(labels.MinReadySeconds) * time.Second

	startedAt, err := time.Parse(time.RFC3339Nano, containerInfo.State.StartedAt)
	if err != nil {
		return fmt.Errorf("failed to parse container start time: %w", err)
	}

	elapsed := time.Since(startedAt)
	if elapsed >= requiredDuration {
		return nil
	}

	remaining := requiredDuration - elapsed
	logger.Info("Waiting for min ready stabilization period",
		"container_id", helpers.SafeIDPrefix(containerID),
		"remaining", remaining.Round(time.Second))

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(remaining):
	}

	freshInfo, err := InspectContainer(ctx, cli, containerID)
	if err != nil {
		return fmt.Errorf("failed to re-inspect container after min ready wait: %w", err)
	}

	if freshInfo.State == nil || !freshInfo.State.Running {
		status := container.ContainerState("unknown")
		exitCode := 0
		if freshInfo.State != nil {
			status = freshInfo.State.Status
			exitCode = freshInfo.State.ExitCode
		}
		return fmt.Errorf("container died during min ready stabilization period (status: %s, exit code: %d)", status, exitCode)
	}

	if freshInfo.State.Restarting {
		return fmt.Errorf("container entered restart loop during min ready stabilization period (exit code: %d)", freshInfo.State.ExitCode)
	}

	if freshInfo.State.Health != nil && freshInfo.State.Health.Status == "unhealthy" {
		return fmt.Errorf("container became unhealthy during min ready stabilization period")
	}

	logger.Debug("Container passed min ready stabilization period", "container_id", helpers.SafeIDPrefix(containerID))
	return nil
}

// GetAppContainers returns a slice of container summaries filtered by labels.
//
// Parameters:
//   - ctx: the context for the Docker API requests.
//   - cli: the Docker client used to interact with the Docker daemon.
//   - listAll: if true, the function returns all containers including stopped ones;
//     if false, only running containers are returned.
//   - appName: if not empty, only containers associated with the given app name are returned.
//
// Returns:
//   - A slice of container summaries.
//   - An error if something went wrong during the container listing.
func GetAppContainers(ctx context.Context, cli *client.Client, listAll bool, appName string) ([]container.Summary, error) {
	filterArgs := make(client.Filters)
	if appName != "" {
		filterArgs.Add("label", fmt.Sprintf("%s=%s", config.LabelAppName, appName))
	} else {
		// Filter by presence of LabelAppName to identify Haloy-managed containers
		filterArgs.Add("label", config.LabelAppName)
	}
	containerList, err := cli.ContainerList(ctx, client.ContainerListOptions{
		Filters: filterArgs,
		All:     listAll,
	})
	if err != nil {
		if appName != "" {
			return nil, fmt.Errorf("failed to list containers for app %s: %w", appName, err)
		} else {
			return nil, fmt.Errorf("failed to list containers: %w", err)
		}
	}

	return containerList.Items, nil
}

// ContainerNetworkIP returns the running container's address on the named network.
func ContainerNetworkIP(containerInfo container.InspectResponse, networkName string) (string, error) {
	if containerInfo.State == nil {
		return "", fmt.Errorf("container state is nil")
	}

	if !containerInfo.State.Running {
		exitCode := 0
		if containerInfo.State.ExitCode != 0 {
			exitCode = containerInfo.State.ExitCode
		}
		return "", fmt.Errorf("container is not running (status: %s, exit code: %d)", containerInfo.State.Status, exitCode)
	}

	if containerInfo.NetworkSettings == nil {
		return "", fmt.Errorf("container network settings are missing")
	}
	endpoint := containerInfo.NetworkSettings.Networks[networkName]
	if endpoint == nil {
		var availableNetworks []string
		for netName := range containerInfo.NetworkSettings.Networks {
			availableNetworks = append(availableNetworks, netName)
		}
		return "", fmt.Errorf("container not connected to network '%s'. Container is using: %v", networkName, availableNetworks)
	}

	if !endpoint.IPAddress.IsValid() {
		return "", fmt.Errorf("container has no IP address on network '%s'", networkName)
	}

	return endpoint.IPAddress.String(), nil
}

// checkImagePlatformCompatibility verifies the image platform matches the host
func checkImagePlatformCompatibility(ctx context.Context, cli *client.Client, imageRef string) error {
	imageInspect, err := cli.ImageInspect(ctx, imageRef)
	if err != nil {
		return fmt.Errorf("failed to inspect image %s: %w", imageRef, err)
	}

	hostInfo, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return fmt.Errorf("failed to get host info: %w", err)
	}

	imagePlatform := imageInspect.Architecture
	hostPlatform := hostInfo.Info.Architecture

	platformMap := map[string]string{
		"x86_64":  "amd64",
		"aarch64": "arm64",
		"armv7l":  "arm",
	}

	if normalized, exists := platformMap[imagePlatform]; exists {
		imagePlatform = normalized
	}
	if normalized, exists := platformMap[hostPlatform]; exists {
		hostPlatform = normalized
	}

	if imagePlatform != hostPlatform {
		return fmt.Errorf(
			"image built for %s but host is %s. "+
				"Rebuild the image for the correct platform or use docker buildx with --platform flag",
			imagePlatform, hostPlatform,
		)
	}

	return nil
}

// ExecInContainer executes a command in a running container and returns the output.
func ExecInContainer(ctx context.Context, cli *client.Client, containerID string, cmd []string) (stdout, stderr string, exitCode int, err error) {
	execConfig := client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmd,
	}
	execID, err := cli.ExecCreate(ctx, containerID, execConfig)
	if err != nil {
		return "", "", 1, fmt.Errorf("failed to create exec: %w", err)
	}

	resp, err := cli.ExecAttach(ctx, execID.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", "", 1, fmt.Errorf("failed to attach to exec: %w", err)
	}
	defer resp.Close()
	// Read stdout and stderr using stdcopy to demultiplex the streams
	var stdoutBuf, stderrBuf bytes.Buffer
	_, err = stdcopy.StdCopy(&stdoutBuf, &stderrBuf, resp.Reader)
	if err != nil {
		return "", "", 1, fmt.Errorf("failed to read exec output: %w", err)
	}
	// Get the exit code
	inspectResp, err := cli.ExecInspect(ctx, execID.ID, client.ExecInspectOptions{})
	if err != nil {
		return stdoutBuf.String(), stderrBuf.String(), 1, fmt.Errorf("failed to inspect exec: %w", err)
	}
	return stdoutBuf.String(), stderrBuf.String(), inspectResp.ExitCode, nil
}

type LogLine struct {
	ContainerID string `json:"containerId"`
	Line        string `json:"line"`
}

func StreamContainerLogs(ctx context.Context, cli *client.Client, containerID string, tail int, follow bool) (<-chan LogLine, error) {
	if tail <= 0 {
		tail = 100
	}

	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Tail:       fmt.Sprintf("%d", tail),
		Timestamps: false,
	}

	reader, err := cli.ContainerLogs(ctx, containerID, options)
	if err != nil {
		return nil, fmt.Errorf("failed to stream container logs: %w", err)
	}

	ch := make(chan LogLine, 100)

	go func() {
		defer close(ch)
		defer reader.Close()

		hdr := make([]byte, 8)
		for {
			_, err := io.ReadFull(reader, hdr)
			if err != nil {
				return
			}

			size := int(hdr[4])<<24 | int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
			if size == 0 {
				continue
			}

			payload := make([]byte, size)
			_, err = io.ReadFull(reader, payload)
			if err != nil {
				return
			}

			line := string(bytes.TrimRight(payload, "\n"))
			if line == "" {
				continue
			}

			select {
			case <-ctx.Done():
				return
			case ch <- LogLine{ContainerID: containerID, Line: line}:
			}
		}
	}()

	return ch, nil
}

// GetContainerLogs retrieves the last N lines of logs from a container.
// This works even for stopped containers, making it useful for debugging failed deployments.
func GetContainerLogs(ctx context.Context, cli *client.Client, containerID string, tailLines int) (string, error) {
	if tailLines <= 0 {
		tailLines = 100
	}

	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       fmt.Sprintf("%d", tailLines),
		Timestamps: false,
	}

	reader, err := cli.ContainerLogs(ctx, containerID, options)
	if err != nil {
		return "", fmt.Errorf("failed to get container logs: %w", err)
	}
	defer reader.Close()

	// Docker multiplexes stdout and stderr in the log stream
	// Use stdcopy to demultiplex them into a single buffer
	var outputBuf bytes.Buffer
	_, err = stdcopy.StdCopy(&outputBuf, &outputBuf, reader)
	if err != nil {
		// If stdcopy fails, the container might be using TTY mode
		// In that case, read directly from the reader
		reader, err = cli.ContainerLogs(ctx, containerID, options)
		if err != nil {
			return "", fmt.Errorf("failed to get container logs (retry): %w", err)
		}
		defer reader.Close()
		_, err = io.Copy(&outputBuf, reader)
		if err != nil {
			return "", fmt.Errorf("failed to read container logs: %w", err)
		}
	}

	return outputBuf.String(), nil
}

// waitForContainerExited polls until the container is no longer running or
// timeout. A container that never started (created) or that Docker could not
// remove (dead) counts as stopped. Returns an error on timeout or when
// inspection fails.
func waitForContainerExited(ctx context.Context, cli *client.Client, containerID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lastStatus := container.ContainerState("unknown")
	// Check immediately before starting ticker
	containerInfo, err := InspectContainer(ctx, cli, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect container %s: %w", helpers.SafeIDPrefix(containerID), err)
	}
	if containerInfo.State != nil {
		lastStatus = containerInfo.State.Status
		if isStoppedStatus(lastStatus) {
			return nil
		}
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for container %s to exit (current status: %s)",
				helpers.SafeIDPrefix(containerID), lastStatus)
		case <-ticker.C:
			containerInfo, err = InspectContainer(ctx, cli, containerID)
			if err != nil {
				if errdefs.IsNotFound(err) {
					return nil
				}
				continue
			}
			if containerInfo.State != nil {
				lastStatus = containerInfo.State.Status
				if isStoppedStatus(lastStatus) {
					return nil
				}
			}
		}
	}
}

func isStoppedStatus(status container.ContainerState) bool {
	return status == "exited" || status == "created" || status == "dead"
}

// verifyContainerRemoved polls until the container no longer exists or timeout.
// Returns nil if container is removed, error if timeout or unexpected error.
func verifyContainerRemoved(ctx context.Context, cli *client.Client, containerID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Check immediately before starting ticker
	_, err := InspectContainer(ctx, cli, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect container %s: %w", helpers.SafeIDPrefix(containerID), err)
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for container %s to be removed",
				helpers.SafeIDPrefix(containerID))
		case <-ticker.C:
			_, err := InspectContainer(ctx, cli, containerID)
			if err != nil {
				if errdefs.IsNotFound(err) {
					return nil
				}
				// Transient error, continue polling
				continue
			}
			// Container still exists, keep waiting
		}
	}
}
