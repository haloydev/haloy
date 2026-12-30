package layerstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/storage"
)

// ErrDigestMismatch is returned when uploaded layer content does not hash to the claimed digest.
var ErrDigestMismatch = errors.New("layer digest mismatch")

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ValidateDigest checks that a digest is a well-formed sha256 content digest.
// The hex part is used as a filesystem path segment, so anything else must be rejected.
func ValidateDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return fmt.Errorf("invalid digest %q: expected sha256:<64 lowercase hex chars>", digest)
	}
	return nil
}

// LayerStore manages content-addressable layer storage on the filesystem
type LayerStore struct {
	basePath string
	db       *storage.DB
}

// New creates a new LayerStore
func New(db *storage.DB) (*LayerStore, error) {
	dataDir, err := config.DataDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get data directory: %w", err)
	}

	basePath := filepath.Join(dataDir, constants.LayersDir)
	if err := os.MkdirAll(basePath, constants.ModeDirPrivate); err != nil {
		return nil, fmt.Errorf("failed to create layers directory: %w", err)
	}

	return &LayerStore{
		basePath: basePath,
		db:       db,
	}, nil
}

// HasLayers checks multiple digests and returns which exist and which are missing.
// A layer whose file is gone or has the wrong size counts as missing, so clients
// upload it again and replace the damaged copy.
func (s *LayerStore) HasLayers(digests []string) (missing, exists []string, err error) {
	sizes, err := s.db.LayerSizes(digests)
	if err != nil {
		return nil, nil, err
	}

	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open layers directory: %w", err)
	}
	defer root.Close()

	for _, digest := range digests {
		size, recorded := sizes[digest]
		if recorded && layerFileIntact(root, digest, size) {
			exists = append(exists, digest)
		} else {
			missing = append(missing, digest)
		}
	}
	return missing, exists, nil
}

// layerFileIntact reports whether the stored file for digest is a regular file
// of the recorded size. It does not read the content.
func layerFileIntact(root *os.Root, digest string, size int64) bool {
	info, err := root.Stat(filepath.Join(strings.TrimPrefix(digest, "sha256:"), "layer.tar"))
	return err == nil && info.Mode().IsRegular() && info.Size() == size
}

// syncDir flushes a directory so entries created in it survive a power loss.
func syncDir(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// StoreLayer saves a layer from a reader and verifies its digest
// The digest should be in the format "sha256:hexstring"
func (s *LayerStore) StoreLayer(digest string, reader io.Reader) (int64, error) {
	if err := ValidateDigest(digest); err != nil {
		return 0, err
	}

	expectedHash := strings.TrimPrefix(digest, "sha256:")

	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return 0, fmt.Errorf("failed to open layers directory: %w", err)
	}
	defer root.Close()

	if err := root.MkdirAll(expectedHash, constants.ModeDirPrivate); err != nil {
		return 0, fmt.Errorf("failed to create layer directory: %w", err)
	}

	layerRel := filepath.Join(expectedHash, "layer.tar")
	tempRel := filepath.Join(expectedHash, "layer-"+rand.Text()+".tar.tmp")

	tempFile, err := root.OpenFile(tempRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("failed to create temporary file: %w", err)
	}
	defer func() {
		tempFile.Close()
		root.Remove(tempRel) // Clean up temp file if we fail
	}()

	hasher := sha256.New()
	writer := io.MultiWriter(tempFile, hasher)

	size, err := io.Copy(writer, reader)
	if err != nil {
		return 0, fmt.Errorf("failed to write layer: %w", err)
	}

	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedHash {
		return 0, fmt.Errorf("%w: expected %s, got %s", ErrDigestMismatch, expectedHash, actualHash)
	}

	// The layer must be on disk before the database says it exists. Otherwise a
	// power loss can leave a record pointing at an empty or partial file.
	if err := tempFile.Sync(); err != nil {
		return 0, fmt.Errorf("failed to sync layer: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return 0, fmt.Errorf("failed to close temporary file: %w", err)
	}

	if err := root.Rename(tempRel, layerRel); err != nil {
		return 0, fmt.Errorf("failed to rename layer file: %w", err)
	}
	for _, dir := range []string{expectedHash, "."} {
		if err := syncDir(root, dir); err != nil {
			return 0, fmt.Errorf("failed to sync layer directory: %w", err)
		}
	}

	now := time.Now()
	layer := storage.Layer{
		Digest:     digest,
		Size:       size,
		CreatedAt:  now,
		LastUsedAt: now,
	}
	if err := s.db.SaveLayer(layer); err != nil {
		root.Remove(layerRel)
		return 0, fmt.Errorf("failed to save layer to database: %w", err)
	}

	return size, nil
}

// GetLayerPath returns the filesystem path for a layer
func (s *LayerStore) GetLayerPath(digest string) (string, error) {
	if err := ValidateDigest(digest); err != nil {
		return "", err
	}

	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return "", fmt.Errorf("failed to open layers directory: %w", err)
	}
	defer root.Close()

	hash := strings.TrimPrefix(digest, "sha256:")
	layerRel := filepath.Join(hash, "layer.tar")

	if _, err := root.Stat(layerRel); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("layer not found: %s", digest)
		}
		return "", fmt.Errorf("failed to stat layer %s: %w", digest, err)
	}

	return filepath.Join(s.basePath, layerRel), nil
}

// TouchLayers updates the last_used_at timestamp for multiple layers
func (s *LayerStore) TouchLayers(digests []string) error {
	return s.db.TouchLayers(digests)
}

// DeleteLayer removes a layer from storage and database
func (s *LayerStore) DeleteLayer(digest string) error {
	if err := ValidateDigest(digest); err != nil {
		return err
	}

	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return fmt.Errorf("failed to open layers directory: %w", err)
	}
	defer root.Close()

	hash := strings.TrimPrefix(digest, "sha256:")

	// Remove the files first: if either step fails, the remaining record lets the
	// next prune retry, and HasLayers reports the layer as missing meanwhile.
	if err := root.RemoveAll(hash); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove layer directory: %w", err)
	}

	if err := s.db.DeleteLayer(digest); err != nil {
		return fmt.Errorf("failed to remove layer from database: %w", err)
	}

	return nil
}
