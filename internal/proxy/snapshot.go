package proxy

import (
	"fmt"
	"strings"

	"github.com/haloydev/haloy/internal/helpers"
	"github.com/haloydev/haloy/internal/origin"
	"github.com/haloydev/haloy/internal/proxywire"
)

// ConfigFromSnapshot validates and converts a wire snapshot into an immutable
// routing Config, applying the same duplicate-domain validation as
// RouteBuilder. The round-robin state of each route starts fresh.
func ConfigFromSnapshot(snap *proxywire.Snapshot) (*Config, error) {
	if snap == nil {
		return nil, fmt.Errorf("snapshot is nil")
	}
	if err := snap.CheckSchemaVersion(); err != nil {
		return nil, err
	}

	rb := NewRouteBuilder()
	rb.SetAPIDomain(snap.APIDomain)
	if snap.APIBackend != nil {
		rb.SetAPIBackend(snap.APIBackend.IP, snap.APIBackend.Port)
	}

	for _, route := range snap.Routes {
		if err := origin.ValidateTrustedProxy(route.TrustedProxy, route.ClientCAPEM != ""); err != nil {
			return nil, fmt.Errorf("route %q: %w", route.Canonical, err)
		}
		if route.Canonical == "" && route.ClientCAPEM == "" {
			continue
		}
		var backends []Backend
		for _, b := range route.Backends {
			backends = append(backends, Backend{IP: b.IP, Port: b.Port})
		}
		canonical := strings.ToLower(route.Canonical)
		// Preserve legacy last-wins behavior for public routes, but never
		// let a duplicate silently replace or change an mTLS policy.
		if prev := rb.routes[canonical]; prev != nil && (prev.clientCAs != nil || route.ClientCAPEM != "") {
			return nil, fmt.Errorf("duplicate client-authenticated domain %q", canonical)
		}
		rb.AddRoute(canonical, route.Aliases, backends)
		if route.ClientCAPEM == "" {
			continue
		}
		r := rb.routes[canonical]
		for _, host := range append([]string{r.Canonical}, r.Aliases...) {
			if host == rb.apiDomain {
				return nil, fmt.Errorf("client authentication conflicts with API domain %q", host)
			}
			if err := helpers.IsValidDomain(host); err != nil {
				return nil, fmt.Errorf("invalid client-authenticated domain %q: %w", host, err)
			}
		}
		roots, err := origin.ParseClientCAs(route.ClientCAPEM)
		if err != nil {
			return nil, fmt.Errorf("route %q: %w", route.Canonical, err)
		}
		r.clientCAs = roots
		r.cloudflare = route.TrustedProxy == origin.TrustedProxyCloudflare
	}

	return rb.Build()
}
