package haloyd

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/proxywire"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
)

func policyFixture(t *testing.T) (*storage.DB, string, HealthyContainer) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	db := &storage.DB{DB: sqlDB}
	require.NoError(t, db.Migrate())
	require.NoError(t, db.Migrate())
	ca, err := os.ReadFile("../configloader/testdata/client-ca.pem")
	require.NoError(t, err)
	a := healthyContainerFor("app", "001", "first")
	a.Labels.Domains[0].ClientAuth = &config.ClientAuth{CAPEM: string(ca)}
	a.Labels.Domains[0].Aliases = []string{"Alias.Example.com"}
	return db, filepath.Join(t.TempDir(), "snapshot.json"), a
}

func TestProtectionSurvivesFailureAndRestart(t *testing.T) {
	db, path, a := policyFixture(t)
	dm := NewDeploymentManager(nil, nil)
	policy, err := loadDomainPolicy(db, nil, path)
	require.NoError(t, err)
	var last *proxywire.Snapshot
	p := routePublisher{dm: dm, policy: policy, logger: discardLogger(), pusher: pushFunc(func(_ context.Context, s *proxywire.Snapshot) error { last = s; return nil })}
	publish := func(cs ...HealthyContainer) {
		t.Helper()
		dm.UpdateDeployments(cs)
		require.NoError(t, p.publish(t.Context()))
	}
	publish(a)
	require.NoError(t, p.deploymentResult("app", "001", a.Labels.Domains))
	b := healthyContainerFor("public", "002", "public")
	b.Labels.Domains = []config.Domain{{Canonical: "alias.example.com"}}
	c := healthyContainerFor("other", "001", "other")
	publish(b, c)
	require.Contains(t, dm.FailedDeployments(), "app")
	require.Len(t, last.Routes, 1)
	require.Equal(t, "other.example.com", last.Routes[0].Canonical)
	require.ErrorContains(t, p.deploymentResult("public", "002", b.Labels.Domains), "alias.example.com")
	require.NoError(t, p.deploymentResult("other", "001", c.Labels.Domains))

	// No containers, snapshot or image history to recover from.
	dm = NewDeploymentManager(nil, nil)
	p.dm = dm
	p.policy, err = loadDomainPolicy(db, nil, path)
	require.NoError(t, err)
	publish(b, c)
	require.Len(t, last.Routes, 1)
	require.ErrorContains(t, p.admitDomains(config.TargetConfig{Name: "public", Domains: b.Labels.Domains}, "003", nil), "--allow-public-host")
	// An older public container for the original application is also unsafe.
	publish(healthyContainerFor("app", "000", "old"))
	require.Len(t, last.Routes, 1)
	require.Equal(t, "other.example.com", last.Routes[0].Canonical)
}

func TestPolicyRecoveryAndExplicitRelease(t *testing.T) {
	db, path, a := policyFixture(t)
	snap := &proxywire.Snapshot{SchemaVersion: proxywire.SchemaVersion, Routes: []proxywire.Route{
		{Canonical: "snapshot.example.com", ClientCAPEM: a.Labels.Domains[0].ClientAuth.CAPEM},
	}}
	require.NoError(t, proxywire.WriteSnapshotFile(path, snap))
	policy, err := loadDomainPolicy(db, []container.Summary{{Labels: a.Labels.ToLabels()}}, path)
	require.NoError(t, err)
	require.Len(t, policy.owners, 3)
	dm := NewDeploymentManager(nil, nil)
	var last *proxywire.Snapshot
	var pushErr error
	p := routePublisher{dm: dm, policy: policy, logger: discardLogger(), pusher: pushFunc(func(_ context.Context, s *proxywire.Snapshot) error { last = s; return pushErr })}
	app := config.TargetConfig{Name: "app", Domains: a.Labels.Domains}
	require.NoError(t, p.admitDomains(app, "002", nil))
	require.Error(t, p.admitDomains(app, "002", []string{"app.example.com"}))
	pub := healthyContainerFor("app", "003", "current")
	pub.Labels.Domains[0].Aliases = []string{"alias.example.com"}
	app.Domains = pub.Labels.Domains
	for _, grants := range [][]string{nil, {"*.example.com"}, {"app.example.com"}, {"app.example.com", "alias.example.com", "unknown.example.com"}} {
		require.Error(t, p.admitDomains(app, "003", grants))
		require.Empty(t, policy.grants)
	}
	require.NoError(t, p.admitDomains(app, "003", []string{"APP.example.com", "alias.example.com"}))
	dm.UpdateDeployments([]HealthyContainer{healthyContainerFor("app", "002", "wrong")})
	require.NoError(t, p.publish(t.Context()))
	require.Empty(t, last.Routes)
	dm.UpdateDeployments([]HealthyContainer{pub})
	p.unhealthy = map[string]bool{"current": true}
	require.NoError(t, p.publish(t.Context()))
	require.Empty(t, last.Routes)
	p.unhealthy = nil
	pushErr = errors.New("unreachable")
	require.Error(t, p.publish(t.Context()))
	require.Error(t, p.deploymentResult("app", "003", app.Domains))
	stored, _, err := db.HostPolicies()
	require.NoError(t, err)
	require.Len(t, stored, 3)
	pushErr = nil
	require.NoError(t, p.publish(t.Context()))
	require.NoError(t, p.deploymentResult("app", "003", app.Domains))
	require.Len(t, last.Routes, 1)
	require.Empty(t, last.Routes[0].ClientCAPEM)
	require.Empty(t, policy.grants)
	stored, _, err = db.HostPolicies()
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Contains(t, stored, "snapshot.example.com")
	// Stopped containers can still advertise the previous protection.
	after, err := loadDomainPolicy(db, []container.Summary{{Labels: a.Labels.ToLabels()}}, path)
	require.NoError(t, err)
	require.Equal(t, stored, after.owners)
	require.Empty(t, after.grants)
}

func TestReleaseAfterOwnerStopsIsScopedToOneHost(t *testing.T) {
	db, path, a := policyFixture(t)
	policy, err := loadDomainPolicy(db, nil, path)
	require.NoError(t, err)
	dm := NewDeploymentManager(nil, nil)
	var last *proxywire.Snapshot
	p := routePublisher{dm: dm, policy: policy, logger: discardLogger(), pusher: pushFunc(func(_ context.Context, s *proxywire.Snapshot) error { last = s; return nil })}
	dm.UpdateDeployments([]HealthyContainer{a})
	require.NoError(t, p.publish(t.Context()))

	host := "alias.example.com"
	b := healthyContainerFor("renamed", "002", "new")
	b.Labels.Domains = []config.Domain{{Canonical: host}}
	target := config.TargetConfig{Name: "renamed", Domains: b.Labels.Domains}
	require.ErrorContains(t, p.admitDomains(target, "002", []string{host}), "another application")
	require.Empty(t, p.policy.grants)
	dm.UpdateDeployments(nil)
	require.NoError(t, p.publish(t.Context()))
	require.NoError(t, p.admitDomains(target, "002", []string{host}))

	// An unconfirmed authorization cannot survive a restart.
	p.policy, err = loadDomainPolicy(db, nil, path)
	require.NoError(t, err)
	dm.UpdateDeployments([]HealthyContainer{b})
	require.NoError(t, p.publish(t.Context()))
	require.Empty(t, last.Routes)
	require.ErrorContains(t, p.deploymentResult("renamed", "002", target.Domains), host)

	require.NoError(t, p.admitDomains(target, "002", []string{host}))
	require.NoError(t, p.publish(t.Context()))
	require.NoError(t, p.deploymentResult("renamed", "002", target.Domains))
	require.Len(t, last.Routes, 1)
	require.Equal(t, host, last.Routes[0].Canonical)
	require.Empty(t, last.Routes[0].ClientCAPEM)
	owners, released, err := db.HostPolicies()
	require.NoError(t, err)
	require.Equal(t, "app", owners["app.example.com"].App)
	require.True(t, released[host])
}
