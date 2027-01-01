package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Layer represents a cached image layer in the database.
// Digest is the sha256 of the stored blob; DiffID is the sha256 of the
// uncompressed layer content as referenced by Docker image configs. They
// differ when docker save emits compressed blobs (containerd image store).
type Layer struct {
	Digest     string    `db:"digest" json:"digest"`
	Size       int64     `db:"size" json:"size"`
	DiffID     string    `db:"diff_id" json:"diffId"`
	CreatedAt  time.Time `db:"created_at" json:"createdAt"`
	LastUsedAt time.Time `db:"last_used_at" json:"lastUsedAt"`
}

func createLayersTable(db *DB) error {
	schema := `
CREATE TABLE IF NOT EXISTS layers (
    digest TEXT PRIMARY KEY,
    size INTEGER NOT NULL,
    diff_id TEXT NOT NULL DEFAULT '',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    last_used_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_layers_last_used ON layers(last_used_at);
`
	_, err := db.Exec(schema)
	if err != nil {
		return fmt.Errorf("failed to create layers table: %w", err)
	}

	return addLayerDiffIDColumn(db)
}

// addLayerDiffIDColumn adds the diff_id column to layers tables created before it existed.
func addLayerDiffIDColumn(db *DB) error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('layers') WHERE name = 'diff_id'`).Scan(&count); err != nil {
		return fmt.Errorf("failed to inspect layers table: %w", err)
	}
	if count > 0 {
		return nil
	}

	if _, err := db.Exec(`ALTER TABLE layers ADD COLUMN diff_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("failed to add diff_id column: %w", err)
	}
	return nil
}

// SaveLayer saves or updates a layer record
func (db *DB) SaveLayer(layer Layer) error {
	query := `INSERT OR REPLACE INTO layers (digest, size, diff_id, created_at, last_used_at)
              VALUES (?, ?, ?, ?, ?)`
	_, err := db.Exec(query, layer.Digest, layer.Size, layer.DiffID, layer.CreatedAt, layer.LastUsedAt)
	return err
}

// SetLayerDiffIDs records the diff ID for each digest so prune can match
// layers against the diff IDs reported by docker image inspect.
func (db *DB) SetLayerDiffIDs(diffIDs map[string]string) error {
	for digest, diffID := range diffIDs {
		if _, err := db.Exec(`UPDATE layers SET diff_id = ? WHERE digest = ?`, diffID, digest); err != nil {
			return fmt.Errorf("failed to set diff_id for %s: %w", digest, err)
		}
	}
	return nil
}

// HasLayer checks if a layer exists by digest
func (db *DB) HasLayer(digest string) (bool, error) {
	var count int
	query := `SELECT COUNT(*) FROM layers WHERE digest = ?`
	err := db.QueryRow(query, digest).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("failed to check layer: %w", err)
	}
	return count > 0, nil
}

// LayerSizes returns the recorded size of each digest that has a layer record.
// Digests without a record are absent from the result.
func (db *DB) LayerSizes(digests []string) (map[string]int64, error) {
	sizes := make(map[string]int64, len(digests))
	if len(digests) == 0 {
		return sizes, nil
	}

	placeholders := strings.Repeat("?,", len(digests)-1) + "?"
	args := make([]any, len(digests))
	for i, digest := range digests {
		args[i] = digest
	}

	rows, err := db.Query(`SELECT digest, size FROM layers WHERE digest IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to check layers: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var digest string
		var size int64
		if err := rows.Scan(&digest, &size); err != nil {
			return nil, fmt.Errorf("failed to scan layer: %w", err)
		}
		sizes[digest] = size
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to check layers: %w", err)
	}
	return sizes, nil
}

// LayerLastUsed returns when a layer was last used and whether it has a record.
func (db *DB) LayerLastUsed(digest string) (lastUsed time.Time, found bool, err error) {
	err = db.QueryRow(`SELECT last_used_at FROM layers WHERE digest = ?`, digest).Scan(&lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("failed to read layer usage: %w", err)
	}
	return lastUsed, true, nil
}

// TouchLayer updates the last_used_at timestamp
func (db *DB) TouchLayer(digest string) error {
	query := `UPDATE layers SET last_used_at = ? WHERE digest = ?`
	_, err := db.Exec(query, time.Now(), digest)
	return err
}

// TouchLayers updates the last_used_at timestamp for multiple layers
func (db *DB) TouchLayers(digests []string) error {
	for _, digest := range digests {
		if err := db.TouchLayer(digest); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) ListAllLayers() ([]Layer, error) {
	query := `SELECT digest, size, diff_id, created_at, last_used_at FROM layers`
	rows, err := db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to query layers: %w", err)
	}
	defer rows.Close()

	var layers []Layer
	for rows.Next() {
		var l Layer
		if err := rows.Scan(&l.Digest, &l.Size, &l.DiffID, &l.CreatedAt, &l.LastUsedAt); err != nil {
			return nil, fmt.Errorf("failed to scan layer: %w", err)
		}
		layers = append(layers, l)
	}
	return layers, nil
}

// DeleteLayer removes a layer record
func (db *DB) DeleteLayer(digest string) error {
	query := `DELETE FROM layers WHERE digest = ?`
	_, err := db.Exec(query, digest)
	return err
}
