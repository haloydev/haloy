package storage

// SaveAutoUpdate stores the last deploy request of an app with image.auto_update.
// The request holds resolved secrets, which the app's containers already expose on this server.
func (db *DB) SaveAutoUpdate(app string, request []byte) error {
	_, err := db.Exec("INSERT OR REPLACE INTO auto_updates(app, request) VALUES(?, ?)", app, request)
	return err
}

// DeleteAutoUpdate stops auto-updating app.
func (db *DB) DeleteAutoUpdate(app string) error {
	_, err := db.Exec("DELETE FROM auto_updates WHERE app = ?", app)
	return err
}

// AutoUpdates returns the stored deploy requests of all auto-updated apps.
func (db *DB) AutoUpdates() ([][]byte, error) {
	rows, err := db.Query("SELECT request FROM auto_updates")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var requests [][]byte
	for rows.Next() {
		var request []byte
		if err := rows.Scan(&request); err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, rows.Err()
}
