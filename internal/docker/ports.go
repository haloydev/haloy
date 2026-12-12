package docker

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"

	"github.com/haloydev/haloy/internal/config"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// portBindings builds the exposed ports and host bindings for a target's
// published ports. Docker publishes only exposed ports, so every published
// container port is exposed as well.
func portBindings(targetConfig config.TargetConfig) (network.PortSet, network.PortMap, error) {
	if len(targetConfig.Ports) == 0 {
		return nil, nil, nil
	}

	published, err := config.ParsePortSpecs(targetConfig.Ports)
	if err != nil {
		return nil, nil, err
	}

	exposed := make(network.PortSet, len(published))
	bindings := make(network.PortMap, len(published))

	for _, p := range published {
		containerPort, ok := network.PortFrom(uint16(p.ContainerPort), network.IPProtocol(p.Protocol))
		if !ok {
			return nil, nil, fmt.Errorf("invalid port protocol %q", p.Protocol)
		}
		var hostIP netip.Addr
		if p.HostIP != "" {
			hostIP, err = netip.ParseAddr(p.HostIP)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid binding address: %w", err)
			}
		}
		exposed[containerPort] = struct{}{}
		bindings[containerPort] = append(bindings[containerPort], network.PortBinding{
			HostIP:   hostIP,
			HostPort: strconv.Itoa(p.HostPort),
		})
	}

	return exposed, bindings, nil
}

// CheckPublishedPortConflicts fails when a running container of another app
// already publishes one of the target's host ports, or when a socket on the
// server (a service outside Docker, a host-network container) already holds
// one. It runs before a replace deploy stops the current containers, so a
// conflict leaves them running. The socket check is best effort: when the
// socket tables cannot be read it logs a warning and lets the deploy go on.
func CheckPublishedPortConflicts(ctx context.Context, cli *client.Client, logger *slog.Logger, targetConfig config.TargetConfig) error {
	if len(targetConfig.Ports) == 0 {
		return nil
	}

	published, err := config.ParsePortSpecs(targetConfig.Ports)
	if err != nil {
		return err
	}

	result, err := cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list containers: %w", err)
	}

	running := result.Items
	if err := findPortConflict(published, running, targetConfig.Name); err != nil {
		return err
	}

	if usesHostNetwork(running, targetConfig.Name) {
		logger.Info("Skipping the host port check: the running container uses host networking, so its ports cannot be told apart from other processes'")
		return nil
	}

	sockets, err := hostSockets()
	if err != nil {
		logger.Warn("Could not read every socket on the server; the host port check may miss a conflict", "error", err)
	}
	return findHostSocketConflict(published, sockets, running, targetConfig.Name)
}

// findPortConflict returns an error naming the first container, other than
// the app's own, that publishes a host port overlapping one in published.
func findPortConflict(published []config.PublishedPort, running []container.Summary, appName string) error {
	for _, c := range running {
		if c.Labels[config.LabelAppName] == appName {
			continue
		}
		for _, used := range c.Ports {
			if used.PublicPort == 0 {
				continue
			}
			// Docker can omit the host IP for a binding on all interfaces.
			var hostIP string
			if used.IP.IsValid() {
				hostIP = used.IP.String()
			}
			for _, p := range published {
				if p.Protocol == used.Type && p.HostPort == int(used.PublicPort) && config.HostIPsOverlap(p.HostIP, hostIP) {
					return fmt.Errorf("host port %s from '%s' is already published by container %s", p.HostAddr(), p.Raw, containerDisplayName(c))
				}
			}
		}
	}
	return nil
}

func containerDisplayName(c container.Summary) string {
	if app := c.Labels[config.LabelAppName]; app != "" {
		return fmt.Sprintf("of app '%s'", app)
	}
	if len(c.Names) > 0 {
		return c.Names[0]
	}
	if len(c.ID) > 12 {
		return c.ID[:12]
	}
	return c.ID
}
