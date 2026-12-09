package collect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/pkg/config"
)

// IPAMD keeps one datastore per network card in the state directory; all its
// regular files are collected, while sockets, symlinks and subdirectories must
// be skipped.
func TestIPAMDDatastores(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "var/run/aws-node")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "ipam.json"), []byte(`{"allocations":[]}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "ipam-nic-1.json"), []byte(`{"allocations":["nic1"]}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(stateDir, "subdir"), 0o755))

	// a symlink must not be followed: it could point anywhere on the host
	secret := filepath.Join(root, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("not for the bundle"), 0o600))
	require.NoError(t, os.Symlink(secret, filepath.Join(stateDir, "link.json")))

	// the directory also holds the ipamd unix sockets; a FIFO stands in for
	// them here as the non-regular file that must be skipped
	require.NoError(t, syscall.Mkfifo(filepath.Join(stateDir, "ipamd.sock"), 0o644))

	dst := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: dst})
	require.NoError(t, err)

	require.NoError(t, ipamdDatastores(acc))

	for file, want := range map[string]string{
		"ipamd/ipam.json":       `{"allocations":[]}`,
		"ipamd/ipam-nic-1.json": `{"allocations":["nic1"]}`,
	} {
		got, err := os.ReadFile(filepath.Join(dst, file))
		require.NoError(t, err, file)
		assert.Equal(t, want, string(got), file)
	}
	for _, absent := range []string{"ipamd/ipamd.sock", "ipamd/subdir", "ipamd/link.json", ipamdDatastoreNote} {
		_, err := os.Stat(filepath.Join(dst, absent))
		assert.True(t, os.IsNotExist(err), "%s must not be collected", absent)
	}
}

func TestIPAMDDatastoresMissingDirectory(t *testing.T) {
	dst := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dst})
	require.NoError(t, err)

	// no VPC CNI on the node: not an error, but the bundle says why there are
	// no datastore files
	require.NoError(t, ipamdDatastores(acc))
	got, err := os.ReadFile(filepath.Join(dst, ipamdDatastoreNote))
	require.NoError(t, err)
	assert.Contains(t, string(got), "/var/run/aws-node is not present")
}

// The VPC CNI is installed but IPAMD hasn't written its checkpoint yet (for
// example, it is crashing or still starting): the note must say so.
func TestIPAMDDatastoresNoCheckpoint(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "var/run/aws-node")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(stateDir, "ipamd.sock"), 0o644))

	dst := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: dst})
	require.NoError(t, err)

	require.NoError(t, ipamdDatastores(acc))
	got, err := os.ReadFile(filepath.Join(dst, ipamdDatastoreNote))
	require.NoError(t, err)
	assert.Contains(t, string(got), "ipam.json is not present in /var/run/aws-node")
}

func TestIPAMDDatastoresBottlerocket(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "run/aws-node")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, "ipam.json"), []byte(`{"allocations":[]}`), 0o644))

	dst := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: dst, Tags: []string{TagBottlerocket}})
	require.NoError(t, err)

	require.NoError(t, ipamdDatastores(acc))
	got, err := os.ReadFile(filepath.Join(dst, "ipamd/ipam.json"))
	require.NoError(t, err)
	assert.Equal(t, `{"allocations":[]}`, string(got))
}

func TestIPAMDCollectUsesIntrospectionOverride(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.URL.Path))
	}))
	defer server.Close()
	t.Setenv(config.IPAMD_INTROSPECTION_ADDRESS_ENV, strings.TrimPrefix(server.URL, "http://"))

	dst := t.TempDir()
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dst})
	require.NoError(t, err)

	err = IPAMD{}.Collect(acc)
	require.Error(t, err)
	for _, line := range strings.Split(err.Error(), "\n") {
		assert.Contains(t, line, "localhost:61678", "only the metrics endpoint may fail")
	}

	for _, entry := range introspectionDataPoints {
		got, err := os.ReadFile(filepath.Join(dst, "ipamd", entry+".json"))
		require.NoError(t, err, entry)
		assert.Equal(t, "/v1/"+entry, string(got), entry)
	}
}
