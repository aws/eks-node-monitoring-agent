package collect

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests that run commands use Root "/": a non-root Root makes osext chroot
// the command, which an unprivileged test cannot do. PATH holds only the stubs,
// so the stubs use shell builtins only.

func TestSociUnitActiveOrFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		stub string
		want bool
	}{
		{
			name: "active",
			stub: `echo active`,
			want: true,
		},
		{
			// like systemctl, the stub prints the state and exits 3 for a
			// unit that is not active
			name: "failed",
			stub: `echo failed
exit 3`,
			want: true,
		},
		{
			// an inactive or never-started unit
			name: "inactive",
			stub: `echo inactive
exit 3`,
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\n"+tc.stub+"\n"), 0o755))
			t.Setenv("PATH", bin)

			acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: t.TempDir()})
			require.NoError(t, err)

			assert.Equal(t, tc.want, sociUnitActiveOrFailed(acc))
		})
	}
}

func TestSociSnapshotterSkips(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags []string
		// wantSystemctl is whether systemctl must have been run
		wantSystemctl bool
	}{
		{name: "not bottlerocket", wantSystemctl: true},
		{name: "bottlerocket", tags: []string{TagBottlerocket}, wantSystemctl: false},
		{name: "bottlerocket eks auto", tags: []string{TagBottlerocket, TagEKSAuto}, wantSystemctl: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// the stub records that it ran, then reports the unit as inactive,
			// so that sociSnapshotter returns before sociConfig reads /etc of
			// the machine running the test.
			bin := t.TempDir()
			marker := filepath.Join(t.TempDir(), "systemctl-ran")
			require.NoError(t, os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\n: > '"+marker+"'\necho inactive\nexit 3\n"), 0o755))
			t.Setenv("PATH", bin)

			dst := t.TempDir()
			acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dst, Tags: tc.tags})
			require.NoError(t, err)

			require.NoError(t, sociSnapshotter(acc))

			_, err = os.Stat(marker)
			assert.Equal(t, tc.wantSystemctl, err == nil, "systemctl run")
			_, err = os.Stat(filepath.Join(dst, "containerd/soci-snapshotter"))
			assert.True(t, os.IsNotExist(err), "no output expected")
		})
	}
}

func TestSociUnit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusStub string
		wantErr    bool
		wantStatus string
	}{
		{
			name:       "active unit",
			statusStub: `echo "soci-snapshotter active (running)"`,
			wantStatus: "soci-snapshotter active (running)\n",
		},
		{
			// like systemctl, the stub exits 3 for a unit that is not active
			name: "failed unit",
			statusStub: `echo "soci-snapshotter failed (Result: exit-code)"
exit 3`,
			wantStatus: "soci-snapshotter failed (Result: exit-code)\n",
		},
		{
			// systemctl exits 4 for a unit that does not exist
			name: "other exit code is an error",
			statusStub: `echo "Unit soci-snapshotter.service could not be found."
exit 4`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\n"+tc.statusStub+"\n"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "journalctl"), []byte("#!/bin/sh\necho \"soci journal\"\n"), 0o755))
			t.Setenv("PATH", bin)

			dst := t.TempDir()
			acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dst})
			require.NoError(t, err)

			err = sociUnit(acc)
			statusPath := filepath.Join(dst, "containerd/soci-snapshotter/soci-snapshotter-status.txt")
			if tc.wantErr {
				assert.Error(t, err)
				_, err := os.Stat(statusPath)
				assert.True(t, os.IsNotExist(err), "no status expected")
			} else {
				require.NoError(t, err)
				status, err := os.ReadFile(statusPath)
				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, string(status))
			}

			// the journal is collected whatever the status command returned
			journal, err := os.ReadFile(filepath.Join(dst, "containerd/soci-snapshotter/soci-snapshotter-log.txt"))
			require.NoError(t, err)
			assert.Equal(t, "soci journal\n", string(journal))
		})
	}
}

func TestSociConfig(t *testing.T) {
	t.Run("present is copied", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "etc/soci-snapshotter-grpc"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "etc/soci-snapshotter-grpc/config.toml"), []byte("[pull_modes]\n"), 0o644))

		dst := t.TempDir()
		acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: dst})
		require.NoError(t, err)

		require.NoError(t, sociConfig(acc))
		got, err := os.ReadFile(filepath.Join(dst, "containerd/soci-snapshotter/config.toml"))
		require.NoError(t, err)
		assert.Equal(t, "[pull_modes]\n", string(got))
	})

	t.Run("absent is skipped without error", func(t *testing.T) {
		dst := t.TempDir()
		acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: dst})
		require.NoError(t, err)

		require.NoError(t, sociConfig(acc))
		_, err = os.Stat(filepath.Join(dst, "containerd/soci-snapshotter"))
		assert.True(t, os.IsNotExist(err), "no output expected")
	})
}
