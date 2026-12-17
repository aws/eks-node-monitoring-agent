package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateRuntimeContextCRIOTag(t *testing.T) {
	t.Run("CRIOSocket", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv(HOST_ROOT_ENV, root)
		socket := filepath.Join(root, "/run/crio/crio.sock")
		require.NoError(t, os.MkdirAll(filepath.Dir(socket), 0o755))
		require.NoError(t, os.WriteFile(socket, nil, 0o644))

		rc, err := generateRuntimeContext()
		require.NoError(t, err)
		assert.Contains(t, rc.Tags(), CRIO)
	})

	t.Run("NoCRIOSocket", func(t *testing.T) {
		t.Setenv(HOST_ROOT_ENV, t.TempDir())

		rc, err := generateRuntimeContext()
		require.NoError(t, err)
		assert.NotContains(t, rc.Tags(), CRIO)
	})
}
