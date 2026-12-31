package storage

type AutoUpdate struct {
	Request []byte
	// AttemptedImage is the image ID that auto-update last deployed.
	AttemptedImage string
}

// SaveAutoUpdate stores the last deploy request of an app with image.auto_update and clears its attempted image.
// The request holds resolved secrets, which the app's containers already expose on this server.
func (db *DB) SaveAutoUpdate(app string, request []byte) error {
	_, err := db.Exec("INSERT OR REPLACE INTO auto_updates(app, request) VALUES(?, ?)", app, request)
	return err
}

// SetAutoUpdateAttempt records the image ID that auto-update is deploying for app.
func (db *DB) SetAutoUpdateAttempt(app, imageID string) error {
	_, err := db.Exec("UPDATE auto_updates SET attempted_image = ? WHERE app = ?", imageID, app)
	return err
}

// DeleteAutoUpdate stops auto-updating app.
func (db *DB) DeleteAutoUpdate(app string) error {
	_, err := db.Exec("DELETE FROM auto_updates WHERE app = ?", app)
	return err
}

// AutoUpdates returns all auto-updated apps.
func (db *DB) AutoUpdates() ([]AutoUpdate, error) {
	rows, err := db.Query("SELECT request, attempted_image FROM auto_updates")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var updates []AutoUpdate
	for rows.Next() {
		var update AutoUpdate
		if err := rows.Scan(&update.Request, &update.AttemptedImage); err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	return updates, rows.Err()
}
