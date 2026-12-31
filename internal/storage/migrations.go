package storage

func (db *DB) Migrate() error {
	if err := createDeploymentsTable(db); err != nil {
		return err
	}

	if err := createLayersTable(db); err != nil {
		return err
	}

	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS protected_hosts (
		host TEXT PRIMARY KEY, app TEXT NOT NULL, deployment_id TEXT NOT NULL, released INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		return err
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS auto_updates (
		app TEXT PRIMARY KEY, request JSON NOT NULL, attempted_image TEXT NOT NULL DEFAULT ''
	)`)
	return err
}
