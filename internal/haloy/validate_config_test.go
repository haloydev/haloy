package haloy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateConfigNamedImageWithoutDockerfile(t *testing.T) {
	for name, selection := range map[string]string{
		"single": "name: live\nimage_key: web",
		"multi":  "targets:\n  live:\n    image_key: web",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "haloy.yaml")
			contents := "server: haloy.example.com\nimages:\n  web: nginx:alpine\n" + selection
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			cmd := ValidateDeployConfigCmd(&path)
			cmd.SetArgs([]string{})
			require.NoError(t, cmd.ExecuteContext(t.Context()))
		})
	}
}
