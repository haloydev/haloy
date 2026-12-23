package storage

import "fmt"

// HostOwner identifies the deployment which established a hostname's policy.
// An empty app is a protected hostname recovered only from a proxy snapshot.
type HostOwner struct {
	App, DeploymentID string
}

func (db *DB) HostPolicies() (map[string]HostOwner, map[string]bool, error) {
	rows, err := db.Query("SELECT host, app, deployment_id, released FROM protected_hosts")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	hosts := make(map[string]HostOwner)
	released := make(map[string]bool)
	for rows.Next() {
		var public bool
		var host string
		var owner HostOwner
		if err := rows.Scan(&host, &owner.App, &owner.DeploymentID, &public); err != nil {
			return nil, nil, err
		}
		if public {
			released[host] = true
		} else {
			hosts[host] = owner
		}
	}
	return hosts, released, rows.Err()
}

// UpdateProtectedHosts applies one publication's changes atomically. These
// records outlive image pruning and deployments with history disabled.
func (db *DB) UpdateProtectedHosts(protect map[string]HostOwner, release []string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for host, owner := range protect {
		if _, err := tx.Exec("INSERT OR REPLACE INTO protected_hosts(host, app, deployment_id) VALUES(?, ?, ?)", host, owner.App, owner.DeploymentID); err != nil {
			return fmt.Errorf("protect %s: %w", host, err)
		}
	}
	// A stopped container may retain its old labels after a transfer.
	// Remember the release so bootstrap cannot reinstate that stale claim.
	for _, host := range release {
		if _, err := tx.Exec("UPDATE protected_hosts SET released = 1 WHERE host = ?", host); err != nil {
			return err
		}
	}
	return tx.Commit()
}
