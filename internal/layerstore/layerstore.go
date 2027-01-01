package layerstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/storage"
)

// ErrDigestMismatch is returned when uploaded layer content does not hash to the claimed digest.
var ErrDigestMismatch = errors.New("layer digest mismatch")

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ValidateDigest checks the SHA-256 digest format before the hex portion becomes a
// path component.
func ValidateDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return fmt.Errorf("invalid digest %q: expected sha256:<64 lowercase hex chars>", digest)
	}
	return nil
}

const (
	layerFileName     = "layer.tar"
	layerTempFileGlob = "layer-*.tar.tmp"
)

// storeMu coordinates pruning across per-request stores sharing one directory. Holding
// it during transfers would block unrelated layer operations.
var storeMu sync.Mutex

// LayerStore manages content-addressed layers on disk.
type LayerStore struct {
	basePath string
	db       *storage.DB
}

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

// HasLayers marks intact layers as used to defer pruning and reports absent or
// incorrectly sized layers as missing.
func (s *LayerStore) HasLayers(digests []string) (missing, exists []string, err error) {
	storeMu.Lock()
	defer storeMu.Unlock()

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
	if err := s.db.TouchLayers(exists); err != nil {
		slog.Warn("Failed to mark cached layers as used", "error", err)
	}
	return missing, exists, nil
}

func layerFileIntact(root *os.Root, digest string, size int64) bool {
	info, err := root.Stat(filepath.Join(strings.TrimPrefix(digest, "sha256:"), layerFileName))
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

// StoreLayer verifies the supplied SHA-256 digest before publishing the layer.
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

	layerRel := filepath.Join(expectedHash, layerFileName)
	tempRel := filepath.Join(expectedHash, strings.Replace(layerTempFileGlob, "*", rand.Text(), 1))

	tempFile, err := createLayerTempFile(root, expectedHash, tempRel)
	if err != nil {
		return 0, err
	}
	defer func() {
		tempFile.Close()
		root.Remove(tempRel)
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

	// Syncing the layer before recording it prevents a power loss from leaving a
	// record for a partial file.
	if err := tempFile.Sync(); err != nil {
		return 0, fmt.Errorf("failed to sync layer: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		return 0, fmt.Errorf("failed to close temporary file: %w", err)
	}

	storeMu.Lock()
	defer storeMu.Unlock()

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

// createLayerTempFile creates the layer directory and a temporary file in it. The
// file keeps the directory from being removed by a concurrent prune.
func createLayerTempFile(root *os.Root, dir, name string) (*os.File, error) {
	storeMu.Lock()
	defer storeMu.Unlock()

	if err := root.MkdirAll(dir, constants.ModeDirPrivate); err != nil {
		return nil, fmt.Errorf("failed to create layer directory: %w", err)
	}
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary file: %w", err)
	}
	return file, nil
}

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
	layerRel := filepath.Join(hash, layerFileName)

	if _, err := root.Stat(layerRel); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("layer not found: %s", digest)
		}
		return "", fmt.Errorf("failed to stat layer %s: %w", digest, err)
	}

	return filepath.Join(s.basePath, layerRel), nil
}

// TouchImageLayers marks the layers of an image manifest as used, so they are not
// pruned while the image is assembled. Invalid paths are ignored here and
// rejected during assembly.
func (s *LayerStore) TouchImageLayers(layerPaths []string) error {
	digests := make([]string, 0, len(layerPaths))
	for _, layerPath := range layerPaths {
		if digest, err := extractDigestFromLayerPath(layerPath); err == nil {
			digests = append(digests, digest)
		}
	}

	storeMu.Lock()
	defer storeMu.Unlock()
	return s.db.TouchLayers(digests)
}

// deleteLayerIfUnused removes a layer from storage and database unless it was
// used after cutoff. It reports whether the layer was deleted.
func (s *LayerStore) deleteLayerIfUnused(digest string, cutoff time.Time) (bool, error) {
	if err := ValidateDigest(digest); err != nil {
		return false, err
	}

	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return false, fmt.Errorf("failed to open layers directory: %w", err)
	}
	defer root.Close()

	storeMu.Lock()
	defer storeMu.Unlock()

	// The caller's list of layers may be outdated by now.
	lastUsed, found, err := s.db.LayerLastUsed(digest)
	if err != nil {
		return false, err
	}
	if !found || lastUsed.After(cutoff) {
		return false, nil
	}

	// Deleting the file first leaves a record for the next prune to retry on failure.
	// HasLayers treats the missing file as a cache miss.
	hash := strings.TrimPrefix(digest, "sha256:")
	if err := root.Remove(filepath.Join(hash, layerFileName)); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to remove layer file: %w", err)
	}
	// A concurrent upload's temporary file can keep the directory in use.
	_ = root.Remove(hash)

	if err := s.db.DeleteLayer(digest); err != nil {
		return false, fmt.Errorf("failed to remove layer from database: %w", err)
	}
	return true, nil
}
