package haloyd

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/moby/moby/api/types/container"
)

type routePublisher struct {
	mu        sync.Mutex
	policy    *domainPolicy
	blocked   map[string][]string
	dm        *DeploymentManager
	pusher    ProxyPusher
	apiDomain string
	unhealthy map[string]bool
	// nil until the latest publication has been acknowledged.
	accepted map[string]Deployment
	// starved holds the apps that had no healthy backends at the last
	// acknowledged publication, so the warning is logged once per transition
	// instead of on every publication.
	starved map[string]bool
	// logger is the daemon logger. Publications are triggered by deployments
	// of unrelated apps and by the health monitor, so messages about an app's
	// backends must not go to the caller's log stream.
	logger *slog.Logger
}

func (p *routePublisher) log() *slog.Logger {
	if p.logger != nil {
		return p.logger
	}
	return slog.Default()
}

func (p *routePublisher) confirmed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accepted != nil
}

func (p *routePublisher) publish(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.publishLocked(ctx)
}

func (p *routePublisher) publishLocked(ctx context.Context) error {
	active, failed := p.dm.Snapshot()
	included := func(i DeploymentInstance) bool { return !p.unhealthy[i.ContainerID] }
	p.accepted = nil
	p.blocked = make(map[string][]string)
	if p.policy == nil {
		p.policy = newMemoryPolicy()
	}
	if err := p.policy.protect(active); err != nil {
		return fmt.Errorf("save protected domains: %w", err)
	}
	snap, conflicts := p.policy.buildSnapshot(active, failed, p.apiDomain, included)
	for host, apps := range conflicts {
		p.log().Warn("Excluded routes with conflicting client authentication", "host", host, "apps", apps, "api_domain", strings.EqualFold(host, p.apiDomain))
		for _, app := range apps {
			p.blocked[app] = append(p.blocked[app], host)
		}
	}
	if err := p.pusher.Push(ctx, snap); err != nil {
		return err
	}
	var released []string
	claims := make(map[string]int)
	for _, route := range snap.Routes {
		claims[strings.ToLower(route.Canonical)]++
		if route.ClientCAPEM == "" && len(route.Backends) > 0 {
			for _, host := range hostnames(config.Domain{Canonical: route.Canonical, Aliases: route.Aliases}) {
				if _, held := p.policy.owners[host]; held {
					released = append(released, host)
				}
			}
		}
	}
	if err := p.policy.update(nil, released); err != nil {
		return fmt.Errorf("record public domains: %w", err)
	}
	accepted := make(map[string]Deployment)
	starved := make(map[string]bool)
	for app, d := range active {
		var instances []DeploymentInstance
		for _, i := range d.Instances {
			if included(i) {
				instances = append(instances, i)
			}
		}
		if len(instances) == 0 {
			starved[app] = true
			if !p.starved[app] {
				p.log().Warn("App has no healthy backends", "app", app, "total_instances", len(d.Instances))
			}
			continue
		}
		if p.starved[app] {
			p.log().Info("App has healthy backends again", "app", app, "healthy_instances", len(instances))
		}
		// An unrelated route may still be serving this app. Don't retire
		// its old containers while any protected host is in conflict.
		if len(p.blocked[app]) != 0 {
			continue
		}
		for _, domain := range d.Labels.Domains {
			host := strings.ToLower(domain.Canonical)
			if claims[host] == 1 && !strings.EqualFold(host, p.apiDomain) {
				d.Instances = instances
				accepted[app] = d
				break
			}
		}
	}
	p.accepted = accepted
	p.starved = starved
	return nil
}

func (p *routePublisher) serving(app, id string, containers []container.Summary) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.accepted[app]
	if !ok || d.Labels.DeploymentID != id {
		return false
	}
	for _, c := range containers {
		if c.State != "running" || c.Labels[config.LabelAppName] != app || c.Labels[config.LabelDeploymentID] != id || c.NetworkSettings == nil {
			continue
		}
		net := c.NetworkSettings.Networks[constants.DockerNetwork]
		if net == nil || !net.IPAddress.IsValid() {
			continue
		}
		for _, i := range d.Instances {
			if i.ContainerID == c.ID && i.IP == net.IPAddress.String() {
				return true
			}
		}
	}
	return false
}

// deploymentResult checks the acknowledged snapshot, not just Docker health.
// The snapshot builder excludes an entire route if any protected name conflicts.
func (p *routePublisher) deploymentResult(app, id string, domains []config.Domain) error {
	if len(domains) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if blocked := slices.Sorted(slices.Values(p.blocked[app])); len(blocked) > 0 {
		return fmt.Errorf("domain policy blocked %s: check ownership, aliases and the API domain", strings.Join(blocked, ", "))
	}
	if d, ok := p.accepted[app]; ok && d.Labels.DeploymentID == id && len(d.Instances) > 0 && samePolicies(d.Labels.Domains, domains) {
		return nil
	}
	var hosts []string
	for _, d := range domains {
		hosts = append(hosts, hostnames(d)...)
	}
	return fmt.Errorf("proxy has not confirmed a healthy backend for %s (deployment %s); check haloyd and haloy-proxy logs", strings.Join(hosts, ", "), id)
}

func samePolicies(a, b []config.Domain) bool {
	if len(a) != len(b) {
		return false
	}
	for i, d := range a {
		// Public alias order varies with Docker's label map iteration.
		if d.Canonical != b[i].Canonical || d.TrustedProxy != b[i].TrustedProxy || !reflect.DeepEqual(d.ClientAuth, b[i].ClientAuth) ||
			!slices.Equal(slices.Sorted(slices.Values(d.Aliases)), slices.Sorted(slices.Values(b[i].Aliases))) {
			return false
		}
	}
	return true
}
