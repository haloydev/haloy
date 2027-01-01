package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/haloydev/haloy/internal/constants"
)

// expandPath handles tilde expansion for paths
func expandPath(path string) (string, error) {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	return path, nil
}

// DataDir returns the Haloy data directory.
// Uses HALOY_DATA_DIR env var if set, otherwise defaults to /var/lib/haloy.
func DataDir() (string, error) {
	if envPath, ok := os.LookupEnv(constants.EnvVarDataDir); ok && envPath != "" {
		return expandPath(envPath)
	}
	return constants.SystemDataDir, nil
}

// Name patterns of the files haloyd creates in the image temp directory. Files
// matching them are deleted when haloyd starts.
const (
	UploadedImageTempGlob  = "haloy-image-*.tar"
	AssembledImageTempGlob = "haloy-assembled-*.tar"
)

// ImageTempDirPath returns the directory used for temporary image tar files on the daemon.
// It is placed under the haloy data directory so large uploads/assembly don't depend on /tmp.
func ImageTempDirPath() (string, error) {
	dataDir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, constants.TempDir), nil
}

// EnsureImageTempDir creates the daemon image temp directory if needed.
func EnsureImageTempDir() (string, error) {
	tempDir, err := ImageTempDirPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(tempDir, constants.ModeDirPrivate); err != nil {
		return "", err
	}
	return tempDir, nil
}

// HaloydConfigDir returns the configuration directory for haloyd (daemon).
// Uses HALOY_CONFIG_DIR env var if set, otherwise defaults to /etc/haloy.
func HaloydConfigDir() (string, error) {
	if envPath, ok := os.LookupEnv(constants.EnvVarConfigDir); ok && envPath != "" {
		return expandPath(envPath)
	}
	return constants.DefaultHaloydConfigDir, nil
}

// HaloyConfigDir returns the configuration directory for haloy (client CLI).
// Uses HALOY_CONFIG_DIR env var if set, otherwise defaults to ~/.config/haloy.
func HaloyConfigDir() (string, error) {
	if envPath, ok := os.LookupEnv(constants.EnvVarConfigDir); ok && envPath != "" {
		return expandPath(envPath)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, constants.DefaultHaloyConfigDir), nil
}
