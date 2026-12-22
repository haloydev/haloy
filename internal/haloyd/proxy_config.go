package haloyd

import (
	"slices"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/proxywire"
)

// buildSnapshot converts deployments into a proxy routing snapshot.
// includeInstance filters which instances become backends; nil includes all.
// Apps in failedDeployments that are no longer deployed keep their routes with
// no backends, so the proxy serves 502 instead of 404 for them.
// The second result maps conflicting protected hosts to the affected apps.
func buildSnapshot(
	deployments map[string]Deployment,
	failedDeployments map[string]Deployment,
	apiDomain string,
	includeInstance func(DeploymentInstance) bool,
) (*proxywire.Snapshot, map[string][]string) {
	type hostClaims struct {
		apps      []string
		protected bool
	}
	claims := make(map[string]hostClaims)
	var routes []proxywire.Route
	addRoutes := func(app string, domains []config.Domain, backends []proxywire.Backend) {
		for _, domain := range domains {
			if domain.Canonical == "" {
				continue
			}
			route := proxywire.Route{
				Canonical:    domain.Canonical,
				Aliases:      domain.Aliases,
				Backends:     backends,
				TrustedProxy: domain.TrustedProxy,
			}
			if domain.ClientAuth != nil {
				route.ClientCAPEM = domain.ClientAuth.CAPEM
			}
			routes = append(routes, route)
			for _, name := range append([]string{domain.Canonical}, domain.Aliases...) {
				host := strings.ToLower(name)
				c := claims[host]
				c.apps = append(c.apps, app)
				c.protected = c.protected || domain.ClientAuth != nil
				claims[host] = c
			}
		}
	}

	for appName, d := range deployments {
		var backends []proxywire.Backend
		for _, inst := range d.Instances {
			if includeInstance != nil && !includeInstance(inst) {
				continue
			}
			backends = append(backends, proxywire.Backend{IP: inst.IP, Port: inst.Port})
		}
		addRoutes(appName, d.Labels.Domains, backends)
	}

	for appName, d := range failedDeployments {
		if _, exists := deployments[appName]; exists {
			continue
		}
		addRoutes(appName, d.Labels.Domains, nil)
	}

	// Resolve all claims together, including failed deployments. Never let
	// a public claimant inherit a protected host because of iteration order.
	conflicts := make(map[string][]string)
	for host, c := range claims {
		if c.protected && (len(c.apps) > 1 || strings.EqualFold(host, apiDomain)) {
			slices.Sort(c.apps)
			conflicts[host] = slices.Compact(c.apps)
		}
	}
	if len(conflicts) > 0 {
		conflicted := func(name string) bool { return len(conflicts[strings.ToLower(name)]) > 0 }
		routes = slices.DeleteFunc(routes, func(route proxywire.Route) bool {
			return conflicted(route.Canonical) || slices.ContainsFunc(route.Aliases, conflicted)
		})
	}

	// Deterministic order keeps the snapshot file diff-friendly.
	slices.SortFunc(routes, func(a, b proxywire.Route) int {
		return strings.Compare(a.Canonical, b.Canonical)
	})

	return &proxywire.Snapshot{
		SchemaVersion: proxywire.SchemaVersion,
		GeneratedAt:   time.Now().UTC(),
		APIDomain:     apiDomain,
		APIBackend:    &proxywire.Backend{IP: constants.HaloydAPIHost, Port: constants.HaloydAPIPort},
		Routes:        routes,
	}, conflicts
}
