package layerstore

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/storage"
	_ "modernc.org/sqlite"
)

func newTestStore(t *testing.T) (*LayerStore, string) {
	t.Helper()

	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	t.Setenv(constants.EnvVarDataDir, dataDir)

	rawDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = rawDB.Close()
	})

	db := &storage.DB{DB: rawDB}
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}

	store, err := New(db)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return store, dataDir
}

func digestFor(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestValidateDigest(t *testing.T) {
	valid := digestFor([]byte("content"))
	if err := ValidateDigest(valid); err != nil {
		t.Errorf("ValidateDigest(%q) = %v, want nil", valid, err)
	}

	invalid := []string{
		"",
		"sha256:",
		"abc123",
		"sha256:../../etc",
		"sha256:..%2f..%2fetc",
		"sha512:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("a", 63),
		"sha256:" + strings.Repeat("a", 65),
		"sha256:" + strings.Repeat("A", 64),
		"sha256:" + strings.Repeat("a", 63) + "/",
	}
	for _, digest := range invalid {
		if err := ValidateDigest(digest); err == nil {
			t.Errorf("ValidateDigest(%q) = nil, want error", digest)
		}
	}
}

func TestStoreLayerRoundTrip(t *testing.T) {
	store, _ := newTestStore(t)

	content := []byte("layer content")
	digest := digestFor(content)

	size, err := store.StoreLayer(digest, strings.NewReader(string(content)))
	if err != nil {
		t.Fatalf("StoreLayer() error = %v", err)
	}
	if size != int64(len(content)) {
		t.Errorf("StoreLayer() size = %d, want %d", size, len(content))
	}

	path, err := store.GetLayerPath(digest)
	if err != nil {
		t.Fatalf("GetLayerPath() error = %v", err)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(stored) != string(content) {
		t.Errorf("stored layer content = %q, want %q", stored, content)
	}

	absent := digestFor([]byte("not stored"))
	missing, exists, err := store.HasLayers([]string{digest, absent})
	if err != nil {
		t.Fatalf("HasLayers() error = %v", err)
	}
	if len(exists) != 1 || exists[0] != digest {
		t.Errorf("HasLayers() exists = %v, want [%s]", exists, digest)
	}
	if len(missing) != 1 || missing[0] != absent {
		t.Errorf("HasLayers() missing = %v, want [%s]", missing, absent)
	}
}

func TestDamagedLayerIsReportedMissingAndRecovers(t *testing.T) {
	const content = "layer content"
	digest := digestFor([]byte(content))

	tests := map[string]func(path string) error{
		"file deleted":   os.Remove,
		"file truncated": func(path string) error { return os.Truncate(path, 0) },
		"dir deleted":    func(path string) error { return os.RemoveAll(filepath.Dir(path)) },
	}
	for name, damage := range tests {
		t.Run(name, func(t *testing.T) {
			store, _ := newTestStore(t)
			storeAndCheck := func() string {
				t.Helper()
				if _, err := store.StoreLayer(digest, strings.NewReader(content)); err != nil {
					t.Fatalf("StoreLayer() error = %v", err)
				}
				missing, exists, err := store.HasLayers([]string{digest})
				if err != nil || len(missing) != 0 || len(exists) != 1 {
					t.Fatalf("HasLayers() after store = %v, %v, %v, want layer to exist", missing, exists, err)
				}
				path, err := store.GetLayerPath(digest)
				if err != nil {
					t.Fatalf("GetLayerPath() error = %v", err)
				}
				return path
			}

			if err := damage(storeAndCheck()); err != nil {
				t.Fatalf("damage layer: %v", err)
			}
			missing, exists, err := store.HasLayers([]string{digest})
			if err != nil || len(missing) != 1 || len(exists) != 0 {
				t.Fatalf("HasLayers() after damage = %v, %v, %v, want layer to be missing", missing, exists, err)
			}

			// Uploading again replaces the damaged copy.
			stored, err := os.ReadFile(storeAndCheck())
			if err != nil || string(stored) != content {
				t.Errorf("stored content = %q, %v, want %q", stored, err, content)
			}
		})
	}
}

func TestDiffIDsByDigest(t *testing.T) {
	blobDigest := digestFor([]byte("compressed blob"))
	diffID := digestFor([]byte("uncompressed layer"))
	layerPaths := []string{"blobs/sha256/" + strings.TrimPrefix(blobDigest, "sha256:")}

	config := []byte(`{"rootfs":{"type":"layers","diff_ids":["` + diffID + `"]}}`)
	diffIDs := diffIDsByDigest(config, layerPaths)
	if got := diffIDs[blobDigest]; got != diffID {
		t.Errorf("diffIDsByDigest()[%s] = %q, want %q", blobDigest, got, diffID)
	}

	// Count mismatch between diff_ids and layers must be ignored.
	if diffIDs := diffIDsByDigest(config, append(layerPaths, "blobs/sha256/other")); diffIDs != nil {
		t.Errorf("diffIDsByDigest() with count mismatch = %v, want nil", diffIDs)
	}

	// Unparseable config must be ignored.
	if diffIDs := diffIDsByDigest([]byte("not json"), layerPaths); diffIDs != nil {
		t.Errorf("diffIDsByDigest() with bad config = %v, want nil", diffIDs)
	}
}

func TestStoreLayerRejectsDigestMismatch(t *testing.T) {
	store, _ := newTestStore(t)

	digest := digestFor([]byte("expected content"))
	_, err := store.StoreLayer(digest, strings.NewReader("different content"))
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("StoreLayer() error = %v, want ErrDigestMismatch", err)
	}

	if _, err := store.GetLayerPath(digest); err == nil {
		t.Error("GetLayerPath() after failed store = nil, want error")
	}
}

func TestStoreLayerRejectsTraversalDigest(t *testing.T) {
	store, dataDir := newTestStore(t)

	escaped := filepath.Join(filepath.Dir(dataDir), "evil")
	_, err := store.StoreLayer("sha256:../../evil", strings.NewReader("payload"))
	if err == nil {
		t.Fatal("StoreLayer() with traversal digest = nil, want error")
	}
	if _, statErr := os.Stat(escaped); !os.IsNotExist(statErr) {
		t.Errorf("traversal digest created path outside the store: %s", escaped)
	}
}

func TestGetLayerPathRejectsTraversalDigest(t *testing.T) {
	store, dataDir := newTestStore(t)

	// Plant a file outside the layer store that a traversal digest would reach.
	outsideDir := filepath.Join(filepath.Dir(dataDir), "secret")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "layer.tar"), []byte("secret"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if _, err := store.GetLayerPath("sha256:../../secret"); err == nil {
		t.Error("GetLayerPath() with traversal digest = nil, want error")
	}
}

func TestDeleteLayerIfUnusedRejectsTraversalDigest(t *testing.T) {
	store, dataDir := newTestStore(t)

	outsideDir := filepath.Join(filepath.Dir(dataDir), "precious")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	if _, err := store.deleteLayerIfUnused("sha256:../../precious", time.Now()); err == nil {
		t.Error("deleteLayerIfUnused() with traversal digest = nil, want error")
	}
	if _, err := os.Stat(outsideDir); err != nil {
		t.Errorf("traversal digest deleted path outside the store: %v", err)
	}
}

func TestAssembleImageTarRejectsTraversalLayerPath(t *testing.T) {
	store, dataDir := newTestStore(t)

	outsideDir := filepath.Join(filepath.Dir(dataDir), "loot")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "layer.tar"), []byte("loot"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	req := apitypes.ImageAssembleRequest{
		ImageRef: "app:latest",
		Config:   []byte(`{}`),
		Manifest: apitypes.ImageManifestEntry{
			Config: "config.json",
			Layers: []string{"../../loot/layer.tar"},
		},
	}

	if _, err := store.AssembleImageTar(req); err == nil {
		t.Error("AssembleImageTar() with traversal layer path = nil, want error")
	}
}

func TestGetLayerPathRejectsEscapingSymlink(t *testing.T) {
	store, dataDir := newTestStore(t)

	outsideFile := filepath.Join(filepath.Dir(dataDir), "outside-secret.tar")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	digest := digestFor([]byte("secret"))
	hash := strings.TrimPrefix(digest, "sha256:")
	layerDir := filepath.Join(store.basePath, hash)
	if err := os.MkdirAll(layerDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(layerDir, "layer.tar")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	if _, err := store.GetLayerPath(digest); err == nil {
		t.Fatal("GetLayerPath() followed symlink escaping layerstore root, want error")
	}
}

func TestDeleteLayerIfUnused(t *testing.T) {
	const content = "layer content"
	digest := digestFor([]byte(content))
	layerPath := "blobs/sha256/" + strings.TrimPrefix(digest, "sha256:")

	tests := map[string]struct {
		use         func(*LayerStore) error
		wantDeleted bool
	}{
		"unused":             {use: func(*LayerStore) error { return nil }, wantDeleted: true},
		"reported as cached": {use: func(s *LayerStore) error { _, _, err := s.HasLayers([]string{digest}); return err }},
		"being assembled":    {use: func(s *LayerStore) error { return s.TouchImageLayers([]string{layerPath}) }},
		"uploaded again": {use: func(s *LayerStore) error {
			_, err := s.StoreLayer(digest, strings.NewReader(content))
			return err
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			store, _ := newTestStore(t)
			if _, err := store.StoreLayer(digest, strings.NewReader(content)); err != nil {
				t.Fatalf("StoreLayer() error = %v", err)
			}
			if _, err := store.db.Exec(`UPDATE layers SET last_used_at = ?`, time.Now().Add(-2*time.Hour)); err != nil {
				t.Fatalf("backdate layer: %v", err)
			}

			// The layer is used after prune listed it as stale.
			if err := tt.use(store); err != nil {
				t.Fatalf("use layer: %v", err)
			}
			deleted, err := store.deleteLayerIfUnused(digest, time.Now().Add(-time.Hour))
			if err != nil || deleted != tt.wantDeleted {
				t.Fatalf("deleteLayerIfUnused() = %v, %v, want %v", deleted, err, tt.wantDeleted)
			}
			if _, err := store.GetLayerPath(digest); (err != nil) != tt.wantDeleted {
				t.Errorf("GetLayerPath() error = %v, want deleted %v", err, tt.wantDeleted)
			}
		})
	}
}

// readerFunc runs a hook in the middle of an upload.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestPruneDuringUploadKeepsUpload(t *testing.T) {
	const content = "layer content"
	digest := digestFor([]byte(content))
	store, _ := newTestStore(t)
	if _, err := store.StoreLayer(digest, strings.NewReader(content)); err != nil {
		t.Fatalf("StoreLayer() error = %v", err)
	}

	pruneOnce := readerFunc(func([]byte) (int, error) {
		deleted, err := store.deleteLayerIfUnused(digest, time.Now().Add(time.Hour))
		if err != nil || !deleted {
			t.Errorf("deleteLayerIfUnused() = %v, %v, want true", deleted, err)
		}
		return 0, io.EOF
	})
	if _, err := store.StoreLayer(digest, io.MultiReader(pruneOnce, strings.NewReader(content))); err != nil {
		t.Fatalf("StoreLayer() during prune error = %v", err)
	}
	if _, exists, err := store.HasLayers([]string{digest}); err != nil || len(exists) != 1 {
		t.Errorf("HasLayers() exists = %v, %v, want the uploaded layer", exists, err)
	}
}

func TestRemoveLeftoverTempFiles(t *testing.T) {
	store, dataDir := newTestStore(t)
	const content = "layer content"
	digest := digestFor([]byte(content))
	if _, err := store.StoreLayer(digest, strings.NewReader(content)); err != nil {
		t.Fatalf("StoreLayer() error = %v", err)
	}

	layerDir := filepath.Join(constants.LayersDir, strings.TrimPrefix(digest, "sha256:"))
	files := map[string]bool{ // path to whether it should be removed
		filepath.Join(layerDir, "layer-ABC.tar.tmp"):                     true,
		filepath.Join(constants.TempDir, "haloy-image-1.tar"):            true,
		filepath.Join(constants.TempDir, "haloy-assembled-1.tar"):        true,
		filepath.Join(constants.TempDir, "something-else.tar"):           false,
		filepath.Join(constants.LayersDir, "layer-not-in-a-dir.tar.tmp"): false,
	}
	if err := os.MkdirAll(filepath.Join(dataDir, constants.TempDir), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte("12345"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	count, bytes, err := RemoveLeftoverTempFiles()
	if err != nil || count != 3 || bytes != 15 {
		t.Errorf("RemoveLeftoverTempFiles() = %d, %d, %v, want 3, 15, nil", count, bytes, err)
	}
	for name, wantRemoved := range files {
		if _, err := os.Stat(filepath.Join(dataDir, name)); os.IsNotExist(err) != wantRemoved {
			t.Errorf("%s: removed = %v, want %v", name, os.IsNotExist(err), wantRemoved)
		}
	}
	if _, exists, err := store.HasLayers([]string{digest}); err != nil || len(exists) != 1 {
		t.Errorf("HasLayers() exists = %v, %v, want stored layer kept", exists, err)
	}

	// A fresh server has no temp directory yet.
	if err := os.RemoveAll(filepath.Join(dataDir, constants.TempDir)); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	if count, _, err := RemoveLeftoverTempFiles(); err != nil || count != 0 {
		t.Errorf("RemoveLeftoverTempFiles() without temp dir = %d, %v, want 0, nil", count, err)
	}
}
