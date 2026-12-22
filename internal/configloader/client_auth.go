package configloader

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/origin"
)

// ResolveClientCAFiles replaces CLI-local CA paths on selected targets with
// validated public certificates. Read each bundle once per invocation so
// targets sharing a CA get the same contents even during rotation.
func ResolveClientCAFiles(configPath string, targets map[string]config.TargetConfig) error {
	configFile, err := FindConfigFile(configPath)
	if err != nil {
		return err
	}
	bundles := make(map[string]string)
	for name, target := range targets {
		// Inherited domains may share the original config's backing slice.
		target.Domains = slices.Clone(target.Domains)
		for i, domain := range target.Domains {
			auth := domain.ClientAuth
			if auth == nil || auth.CAFile == "" {
				continue
			}
			path := auth.CAFile
			if !filepath.IsAbs(path) {
				path = filepath.Join(filepath.Dir(configFile), path)
			}
			bundle, ok := bundles[path]
			if !ok {
				bundle, err = readClientCA(path)
				if err != nil {
					return fmt.Errorf("target %q domain %q client_auth.ca_file %q: %w", name, domain.Canonical, path, err)
				}
				bundles[path] = bundle
			}
			target.Domains[i].ClientAuth = &config.ClientAuth{CAPEM: bundle}
		}
		targets[name] = target
	}
	return nil
}

func readClientCA(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected a regular PEM file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	bundle := string(data)
	if _, err := origin.ParseClientCAs(bundle); err != nil {
		return "", err
	}
	return bundle, nil
}
