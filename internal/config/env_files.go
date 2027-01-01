package config

import (
	"fmt"
	"path/filepath"

	"github.com/haloydev/haloy/internal/constants"
	"github.com/joho/godotenv"
)

// LoadHaloydEnvFiles reads the current directory and daemon config directory. Values
// in .env.local override existing variables.
func LoadHaloydEnvFiles() {
	_ = godotenv.Load(constants.ConfigEnvFileName)
	if configDir, err := HaloydConfigDir(); err == nil {
		_ = godotenv.Load(filepath.Join(configDir, constants.ConfigEnvFileName))
	}

	_ = godotenv.Overload(constants.ConfigEnvLocalFileName)
	if configDir, err := HaloydConfigDir(); err == nil {
		_ = godotenv.Overload(filepath.Join(configDir, constants.ConfigEnvLocalFileName))
	}
}

// LoadHaloyEnvFiles reads the current directory and CLI config directory. Values in
// .env.local override existing variables.
func LoadHaloyEnvFiles() {
	_ = godotenv.Load(constants.ConfigEnvFileName)
	if configDir, err := HaloyConfigDir(); err == nil {
		_ = godotenv.Load(filepath.Join(configDir, constants.ConfigEnvFileName))
	}

	_ = godotenv.Overload(constants.ConfigEnvLocalFileName)
	if configDir, err := HaloyConfigDir(); err == nil {
		_ = godotenv.Overload(filepath.Join(configDir, constants.ConfigEnvLocalFileName))
	}
}

func LoadEnvFilesForTargets(targets []string) {
	for _, target := range targets {
		_ = godotenv.Load(fmt.Sprintf(".env.%s", target))
	}
}

// LoadEnvFilesFromDir loads .env and applies overrides from .env.local.
func LoadEnvFilesFromDir(dir string) {
	if dir == "" || dir == "." {
		return // Already loaded from current directory in LoadHaloyEnvFiles
	}

	_ = godotenv.Load(filepath.Join(dir, constants.ConfigEnvFileName))

	_ = godotenv.Overload(filepath.Join(dir, constants.ConfigEnvLocalFileName))
}
