package layerstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/client"
)

func PruneUnusedLayers(ctx context.Context, db *storage.DB, logger *slog.Logger) (int, int64, error) {
	cli, err := docker.NewClient(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer cli.Close()

	store, err := New(db)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create layer store: %w", err)
	}

	appNames, err := db.ListDistinctAppNames()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to list app names: %w", err)
	}

	neededDigests := make(map[string]struct{})
	for _, appName := range appNames {
		images, err := cli.ImageList(ctx, client.ImageListOptions{
			Filters: make(client.Filters).Add("reference", appName+":*"),
		})
		if err != nil {
			return 0, 0, fmt.Errorf("failed to list images for %s: %w", appName, err)
		}

		for _, img := range images.Items {
			inspect, err := cli.ImageInspect(ctx, img.ID)
			if err != nil {
				logger.Warn("Failed to inspect image, skipping", "imageID", img.ID, "error", err)
				continue
			}
			for _, diffID := range inspect.RootFS.Layers {
				neededDigests[diffID] = struct{}{}
			}
		}
	}

	allLayers, err := db.ListAllLayers()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to list layers: %w", err)
	}

	cutoff := time.Now().Add(-1 * time.Hour)
	var pruned int
	var freed int64
	for _, layer := range allLayers {
		// Stored digests match diff IDs directly for uncompressed blobs; for
		// compressed blobs (containerd image store) the recorded diff_id links
		// the blob to the diff IDs reported by image inspect.
		if _, needed := neededDigests[layer.Digest]; needed {
			continue
		}
		if _, needed := neededDigests[layer.DiffID]; needed {
			continue
		}
		if layer.LastUsedAt.After(cutoff) {
			continue
		}
		deleted, err := store.deleteLayerIfUnused(layer.Digest, cutoff)
		if err != nil {
			logger.Warn("Failed to delete layer", "digest", layer.Digest, "error", err)
			continue
		}
		if !deleted {
			continue
		}
		pruned++
		freed += layer.Size
	}

	return pruned, freed, nil
}
