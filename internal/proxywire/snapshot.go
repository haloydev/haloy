// Package proxywire defines the routing snapshot shared by haloyd and the proxy.
// Unknown optional JSON fields are ignored. A newer schema version causes the
// proxy to reject the snapshot and retain its active routes.
package proxywire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// SchemaVersion is the highest snapshot schema version this build understands.
	// A v1 proxy would ignore a route's authentication policy and serve it publicly.
	SchemaVersion = 2

	// ProxyGeneration is the minimum proxy generation required by haloyd. It tracks
	// required proxy updates independently of snapshot schema compatibility.
	ProxyGeneration = 6

	// LegacyProxyGeneration is assigned to split-proxy builds released before
	// generation metadata was added.
	LegacyProxyGeneration = 1
)

// NormalizeProxyGeneration maps missing generation metadata from legacy
// proxies to the initial generation.
func NormalizeProxyGeneration(generation int) int {
	if generation == 0 {
		return LegacyProxyGeneration
	}
	return generation
}

// IsProxyCompatible reports whether a proxy can satisfy this haloyd build.
func IsProxyCompatible(generation, schemaVersion int) bool {
	return NormalizeProxyGeneration(generation) >= ProxyGeneration && schemaVersion >= SchemaVersion
}

// ErrSchemaTooNew indicates a snapshot beyond the supported schema version.
var ErrSchemaTooNew = errors.New("snapshot schema version is newer than supported")

// Snapshot is a complete routing configuration for the proxy.
type Snapshot struct {
	SchemaVersion int       `json:"schema_version"`
	GeneratedAt   time.Time `json:"generated_at,omitzero"`
	APIDomain     string    `json:"api_domain,omitempty"`
	// APIBackend is haloyd's loopback API listener; the proxy forwards
	// API-domain and localhost API traffic to it.
	APIBackend *Backend `json:"api_backend,omitempty"`
	Routes     []Route  `json:"routes"`
}

// Route maps a canonical domain (plus aliases) to its backends. A route with
// no backends is valid: the proxy serves 502 instead of 404 for it.
type Route struct {
	Canonical    string    `json:"canonical"`
	Aliases      []string  `json:"aliases,omitempty"`
	Backends     []Backend `json:"backends,omitempty"`
	ClientCAPEM  string    `json:"client_ca_pem,omitempty"`
	TrustedProxy string    `json:"trusted_proxy,omitempty"`
}

type Backend struct {
	IP   string `json:"ip"`
	Port string `json:"port"`
}

// CheckSchemaVersion returns ErrSchemaTooNew if the snapshot was produced by a
// newer haloyd than this build understands.
func (s *Snapshot) CheckSchemaVersion() error {
	if s.SchemaVersion > SchemaVersion {
		return fmt.Errorf("%w: snapshot has version %d, max supported is %d",
			ErrSchemaTooNew, s.SchemaVersion, SchemaVersion)
	}
	return nil
}

// Hash returns a stable sha256 hex digest of the snapshot's routing content.
// Routes, aliases and backends are sorted before hashing and GeneratedAt is
// excluded, so two snapshots describing the same routing hash identically.
func (s *Snapshot) Hash() string {
	routes := make([]Route, len(s.Routes))
	for i, r := range s.Routes {
		routes[i] = r
		routes[i].Aliases = slices.Sorted(slices.Values(r.Aliases))
		routes[i].Backends = slices.Clone(r.Backends)
		slices.SortFunc(routes[i].Backends, func(a, b Backend) int {
			return strings.Compare(a.IP+":"+a.Port, b.IP+":"+b.Port)
		})
	}
	slices.SortFunc(routes, func(a, b Route) int {
		return strings.Compare(a.Canonical, b.Canonical)
	})

	content := Snapshot{
		SchemaVersion: s.SchemaVersion,
		APIDomain:     s.APIDomain,
		APIBackend:    s.APIBackend,
		Routes:        routes,
	}
	data, err := json.Marshal(content)
	if err != nil {
		panic(fmt.Sprintf("proxywire: marshal snapshot for hashing: %v", err))
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Status is the payload of the proxy control API's status endpoint.
type Status struct {
	Version string `json:"version"`
	// Generation controls required proxy rollouts that do not change the wire schema.
	Generation int `json:"generation"`
	// SchemaVersion is the highest snapshot schema the proxy supports.
	SchemaVersion int `json:"schema_version"`
	// ConfigHash is the Hash() of the currently applied snapshot.
	ConfigHash string `json:"config_hash,omitempty"`
	// Routes is the number of canonical domains currently routed.
	Routes int `json:"routes"`
	// LoadedFrom reports where the current config came from:
	// "socket", "snapshot-file" or "empty".
	LoadedFrom   string    `json:"loaded_from"`
	LastUpdateAt time.Time `json:"last_update_at,omitzero"`
	CertsLoaded  int       `json:"certs_loaded"`
}
