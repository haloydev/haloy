package layerstore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
)

// RemoveLeftoverTempFiles removes interrupted uploads before serving requests. Active
// uploads are indistinguishable from leftovers. Counts include successful removals
// even on partial failure.
func RemoveLeftoverTempFiles() (count int, bytes int64, err error) {
	dataDir, err := config.DataDir()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get data directory: %w", err)
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to open data directory: %w", err)
	}
	defer root.Close()

	var errs []error
	for _, pattern := range []string{
		// Older versions staged full and assembled images here before loading.
		path.Join(constants.TempDir, "haloy-image-*.tar"),
		path.Join(constants.TempDir, "haloy-assembled-*.tar"),
		path.Join(constants.LayersDir, "*", layerTempFileGlob),
	} {
		names, err := fs.Glob(root.FS(), pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, name := range names {
			info, err := root.Lstat(name)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if err := root.Remove(name); err != nil {
				errs = append(errs, err)
				continue
			}
			count++
			bytes += info.Size()
		}
	}
	return count, bytes, errors.Join(errs...)
}
