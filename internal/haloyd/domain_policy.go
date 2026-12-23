package haloyd

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/proxywire"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/api/types/container"
)

// All access after startup is under routePublisher.mu, including admission
// and publication. Grants are scoped to one deployment and fail closed on restart.
type domainPolicy struct {
	db       *storage.DB
	released map[string]bool
	owners   map[string]storage.HostOwner
	grants   map[string]storage.HostOwner
}

func newMemoryPolicy() *domainPolicy {
	return &domainPolicy{released: make(map[string]bool), owners: make(map[string]storage.HostOwner), grants: make(map[string]storage.HostOwner)}
}

func hostnames(d config.Domain) []string {
	names := append([]string{d.Canonical}, d.Aliases...)
	for i := range names {
		names[i] = strings.ToLower(names[i])
	}
	return names
}

// Recover protections before the API starts or the initial snapshot replaces
// the previous one. A snapshot alone does not identify the owning application.
func loadDomainPolicy(db *storage.DB, containers []container.Summary, snapshotPath string) (*domainPolicy, error) {
	owners, released, err := db.HostPolicies()
	if err != nil {
		return nil, err
	}
	p := &domainPolicy{db: db, released: released, owners: owners, grants: make(map[string]storage.HostOwner)}
	// A newer container may have failed before it ever served traffic.
	// Recover the latest protected claim per name across all replicas.
	seed := make(map[string]storage.HostOwner)
	for _, c := range containers {
		labels, err := config.ParseContainerLabels(c.Labels)
		if err != nil {
			for key := range c.Labels {
				if strings.HasPrefix(key, config.LabelAuthenticatedDomainPrefix) {
					return nil, err
				}
			}
			continue
		}
		for _, d := range labels.Domains {
			if d.ClientAuth == nil {
				continue
			}
			for _, host := range hostnames(d) {
				if _, exists := owners[host]; exists || released[host] {
					continue
				}
				owner := storage.HostOwner{App: labels.AppName, DeploymentID: labels.DeploymentID}
				if prev, exists := seed[host]; exists {
					if prev.App != owner.App {
						owner = storage.HostOwner{}
					} else if prev.DeploymentID >= owner.DeploymentID {
						continue
					}
				}
				seed[host] = owner
			}
		}
	}
	snap, err := proxywire.ReadSnapshotFile(snapshotPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if snap != nil {
		if err := snap.CheckSchemaVersion(); err != nil {
			return nil, err
		}
		for _, r := range snap.Routes {
			if r.ClientCAPEM == "" {
				continue
			}
			for _, host := range hostnames(config.Domain{Canonical: r.Canonical, Aliases: r.Aliases}) {
				_, known := owners[host]
				if _, found := seed[host]; !known && !found {
					seed[host] = storage.HostOwner{}
				}
			}
		}
	}
	return p, p.update(seed, nil)
}

func (p *domainPolicy) update(add map[string]storage.HostOwner, remove []string) error {
	if len(add)+len(remove) == 0 {
		return nil
	}
	if p.db != nil {
		if err := p.db.UpdateProtectedHosts(add, remove); err != nil {
			return err
		}
	}
	maps.Copy(p.owners, add)
	for h := range add {
		delete(p.released, h)
		delete(p.grants, h)
	}
	for _, h := range remove {
		p.released[h] = true
		delete(p.owners, h)
		delete(p.grants, h)
	}
	return nil
}

func (p *routePublisher) admitDomains(target config.TargetConfig, id string, allow []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	allowed := make(map[string]bool)
	for _, name := range allow {
		allowed[strings.ToLower(name)] = true
	}
	active, _ := p.dm.Snapshot()
	delete(active, target.Name)
	otherHosts := deploymentDomainSet(active)
	request := storage.HostOwner{App: target.Name, DeploymentID: id}
	var releases []string
	for _, domain := range target.Domains {
		for _, host := range hostnames(domain) {
			owner, protected := p.policy.owners[host]
			if (protected || domain.ClientAuth != nil) && domainInSet(host, otherHosts) {
				return fmt.Errorf("%s is already in use by another application", host)
			}
			if strings.EqualFold(host, p.apiDomain) && (protected || domain.ClientAuth != nil) {
				return fmt.Errorf("%s conflicts with the Haloy API domain", host)
			}
			if !protected {
				continue
			}
			if domain.ClientAuth != nil {
				if owner.App != "" && owner.App != target.Name {
					return fmt.Errorf("%s is protected by application %s", host, owner.App)
				}
				continue
			}
			if !allowed[host] {
				return fmt.Errorf("%s requires mTLS; to make it public explicitly pass --allow-public-host %s", host, host)
			}
			delete(allowed, host)
			releases = append(releases, host)
		}
	}
	for host := range allowed {
		return fmt.Errorf("--allow-public-host %q must name a protected hostname becoming public", host)
	}
	for _, host := range releases {
		p.policy.grants[host] = request
	}
	return nil
}

// Persist new claims before pushing a snapshot. A later fallback to a public
// container of the same application must not undo a protection.
func (p *domainPolicy) protect(active map[string]Deployment) error {
	add := make(map[string]storage.HostOwner)
	for app, d := range active {
		owner := storage.HostOwner{App: app, DeploymentID: d.Labels.DeploymentID}
		for _, domain := range d.Labels.Domains {
			if domain.ClientAuth == nil {
				continue
			}
			for _, host := range hostnames(domain) {
				prev, exists := p.owners[host]
				if exists && (prev == owner || prev.App != "" && prev.App != app) {
					continue
				}
				if other, ok := add[host]; ok && other != owner {
					add[host] = storage.HostOwner{}
					continue
				}
				add[host] = owner
			}
		}
	}
	return p.update(add, nil)
}

// A failed deployment should keep its route until an authorized replacement
// takes over. The other protected names remain reserved independently.
func (p domainPolicy) superseded(names []string, active map[string]Deployment) bool {
	for _, host := range names {
		if p.released[host] {
			return true
		}
		if grant, ok := p.grants[host]; ok {
			if d, found := active[grant.App]; found && d.Labels.DeploymentID == grant.DeploymentID {
				return true
			}
		}
	}
	return false
}
