package collect

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertNothingCollected(t *testing.T, dest string) {
	t.Helper()
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestCRIOSkippedWithoutTag(t *testing.T) {
	dest := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dest})
	require.NoError(t, err)
	assert.NoError(t, (&CRIO{}).Collect(acc))
	assertNothingCollected(t, dest)
}

func TestContainerdSkippedOnCRIO(t *testing.T) {
	dest := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dest, Tags: []string{TagCRIO}})
	require.NoError(t, err)
	assert.NoError(t, (&Containerd{}).Collect(acc))
	assertNothingCollected(t, dest)
}

// TestCRIOCollectsConfig checks that /etc/crio is copied even though the
// commands, absent from the test root, fail and are reported.
func TestCRIOCollectsConfig(t *testing.T) {
	root := t.TempDir()
	dropIn := filepath.Join(root, "/etc/crio/crio.conf.d/10-crio.conf")
	require.NoError(t, os.MkdirAll(filepath.Dir(dropIn), 0o755))
	require.NoError(t, os.WriteFile(dropIn, []byte("[crio]\n"), 0o644))
	dest := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: dest, Tags: []string{TagCRIO}})
	require.NoError(t, err)

	assert.Error(t, (&CRIO{}).Collect(acc))
	assert.FileExists(t, filepath.Join(dest, "crio/etc/crio.conf.d/10-crio.conf"))
}

func TestCNIVariablesCRIOBestEffort(t *testing.T) {
	dest := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dest, Tags: []string{TagCRIO}})
	require.NoError(t, err)
	assert.NoError(t, cniVariables(acc))
	assert.NoFileExists(t, filepath.Join(dest, "cni/cni-configuration-variables-crio.json"))
}
