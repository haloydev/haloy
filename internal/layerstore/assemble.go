package layerstore

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/haloydev/haloy/internal/apitypes"
)

// WriteImageTar streams cached layers in Docker's tar format. TouchImageLayers
// protects the layers from pruning before assembly.
func (s *LayerStore) WriteImageTar(w io.Writer, req apitypes.ImageAssembleRequest) error {
	tw := tar.NewWriter(w)

	// Wrap the single manifest entry in an array (docker save format)
	manifestJSON, err := json.Marshal([]apitypes.ImageManifestEntry{req.Manifest})
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	if err := writeToTar(tw, "manifest.json", manifestJSON); err != nil {
		return fmt.Errorf("failed to write manifest.json: %w", err)
	}

	configPath := req.Manifest.Config
	if err := writeToTar(tw, configPath, req.Config); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}

	for _, layerPath := range req.Manifest.Layers {
		digest, err := extractDigestFromLayerPath(layerPath)
		if err != nil {
			return fmt.Errorf("failed to parse layer path %s: %w", layerPath, err)
		}
		if err := ValidateDigest(digest); err != nil {
			return fmt.Errorf("invalid layer path %s: %w", layerPath, err)
		}

		storedLayerPath, err := s.GetLayerPath(digest)
		if err != nil {
			return fmt.Errorf("layer not found: %s: %w", digest, err)
		}

		if err := copyFileToTar(tw, layerPath, storedLayerPath); err != nil {
			return fmt.Errorf("failed to copy layer %s: %w", digest, err)
		}

		// Legacy-format layer directories need VERSION and json companion files.
		// OCI-style blobs/ paths don't; emitting them there would create duplicate
		// junk entries in the shared blobs/sha256 directory.
		if !strings.HasPrefix(layerPath, "blobs/") {
			layerDir := filepath.Dir(layerPath)
			versionPath := filepath.Join(layerDir, "VERSION")
			if err := writeToTar(tw, versionPath, []byte("1.0")); err != nil {
				return fmt.Errorf("failed to write VERSION for layer %s: %w", digest, err)
			}

			layerJSONPath := filepath.Join(layerDir, "json")
			layerJSON := fmt.Sprintf(`{"id":"%s"}`, strings.TrimSuffix(filepath.Base(layerDir), "/"))
			if err := writeToTar(tw, layerJSONPath, []byte(layerJSON)); err != nil {
				return fmt.Errorf("failed to write json for layer %s: %w", digest, err)
			}
		}
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("failed to close tar writer: %w", err)
	}

	// Record diff IDs so prune can match stored blobs against live images even
	// when blob digests differ from diff IDs (compressed docker save output).
	if diffIDs := diffIDsByDigest(req.Config, req.Manifest.Layers); len(diffIDs) > 0 {
		if err := s.db.SetLayerDiffIDs(diffIDs); err != nil {
			fmt.Printf("Warning: failed to record layer diff IDs: %v\n", err)
		}
	}

	return nil
}

// diffIDsByDigest maps each layer's blob digest to its diff ID using the image
// config's rootfs.diff_ids, which is positionally aligned with manifest layers.
// Returns nil when the config cannot be parsed or the counts do not line up.
func diffIDsByDigest(configJSON []byte, layerPaths []string) map[string]string {
	var config struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(configJSON, &config); err != nil {
		return nil
	}
	if len(config.RootFS.DiffIDs) != len(layerPaths) {
		return nil
	}

	diffIDs := make(map[string]string, len(layerPaths))
	for i, layerPath := range layerPaths {
		digest, err := extractDigestFromLayerPath(layerPath)
		if err != nil {
			continue
		}
		diffIDs[digest] = config.RootFS.DiffIDs[i]
	}
	return diffIDs
}

// Layer paths can identify an OCI blob directly or a directory containing layer.tar.
func extractDigestFromLayerPath(layerPath string) (string, error) {
	dir := filepath.Dir(layerPath)

	if dir == "blobs/sha256" {
		hash := filepath.Base(layerPath)
		return "sha256:" + hash, nil
	}

	if after, ok := strings.CutPrefix(dir, "blobs/sha256/"); ok {
		hash := after
		return "sha256:" + hash, nil
	}

	if strings.HasPrefix(dir, "sha256:") {
		return dir, nil
	}

	return "sha256:" + dir, nil
}

func writeToTar(tw *tar.Writer, name string, data []byte) error {
	header := &tar.Header{
		Name: name,
		Mode: 0o644,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func copyFileToTar(tw *tar.Writer, tarPath string, filePath string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}

	header := &tar.Header{
		Name: tarPath,
		Mode: 0o644,
		Size: stat.Size(),
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}

	_, err = io.Copy(tw, file)
	return err
}
