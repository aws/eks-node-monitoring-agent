package collect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNetworkdUnitFiles(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{
		"etc/systemd/network/10-eth0.network.d", // drop-in directory: read by systemd-analyze, not listed
		"run/systemd/network",
		"usr/lib/systemd/network",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	for _, f := range []string{
		"etc/systemd/network/10-eth0.network",
		"run/systemd/network/70-eth1.network",
		"usr/lib/systemd/network/99-default.link",
		"usr/lib/systemd/network/README",          // not a unit: ignored
		"usr/lib/systemd/network/80-old.network~", // editor backup: ignored
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, f), []byte("[Match]\n"), 0o644))
	}
	// an absolute symlink target doesn't resolve inside the test (or the
	// agent's container), but the unit must still be listed
	require.NoError(t, os.Symlink("/usr/lib/systemd/network/99-default.link", filepath.Join(root, "etc/systemd/network/50-custom.link")))

	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: t.TempDir()})
	require.NoError(t, err)

	units, err := networkdUnitFiles(acc)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/etc/systemd/network/10-eth0.network",
		"/etc/systemd/network/50-custom.link",
		"/run/systemd/network/70-eth1.network",
		"/usr/lib/systemd/network/99-default.link",
	}, units)
}

func TestNetworkdUnitFilesNoConfig(t *testing.T) {
	acc, err := NewAccessor(context.Background(), Config{Root: t.TempDir(), Destination: t.TempDir()})
	require.NoError(t, err)

	units, err := networkdUnitFiles(acc)
	require.NoError(t, err)
	assert.Empty(t, units)
}

func TestDumpNetworkdUnits(t *testing.T) {
	bin := t.TempDir()
	// echo the unit argument so the output file records which unit was dumped
	script := `#!/bin/sh
echo "config of $2"
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "systemd-analyze"), []byte(script), 0o755))
	t.Setenv("PATH", bin)

	dst := t.TempDir()
	// Root must be "/" here: a non-root Root makes osext chroot the command,
	// which an unprivileged test cannot do.
	acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dst})
	require.NoError(t, err)

	// 99-default.link was already dumped by the per-interface view, and
	// 10-eth0.network exists in /etc and /usr/lib: it is dumped once.
	dumped := map[string]bool{"99-default.link": true}
	units := []string{
		"/etc/systemd/network/10-eth0.network",
		"/run/systemd/network/70-eth1.network",
		"/usr/lib/systemd/network/10-eth0.network",
		"/usr/lib/systemd/network/99-default.link",
	}
	require.NoError(t, dumpNetworkdUnits(acc, units, dumped))

	for name, want := range map[string]string{
		"10-eth0.network": "config of /etc/systemd/network/10-eth0.network\n",
		"70-eth1.network": "config of /run/systemd/network/70-eth1.network\n",
	} {
		got, err := os.ReadFile(filepath.Join(dst, "networking/systemd-network", name))
		require.NoError(t, err, name)
		assert.Equal(t, want, string(got), name)
	}
	// already dumped by the per-interface view: not dumped again
	_, err = os.Stat(filepath.Join(dst, "networking/systemd-network/99-default.link"))
	assert.True(t, os.IsNotExist(err), "99-default.link must not be dumped twice")
}

// A directory that can't be read is reported, and the other directories are
// still listed.
func TestNetworkdUnitFilesReadDirError(t *testing.T) {
	root := t.TempDir()
	// a file where /etc/systemd/network should be a directory
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc/systemd"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/systemd/network"), []byte("not a directory"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run/systemd/network"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "run/systemd/network/70-eth1.network"), []byte("[Match]\n"), 0o644))

	acc, err := NewAccessor(context.Background(), Config{Root: root, Destination: t.TempDir()})
	require.NoError(t, err)

	units, err := networkdUnitFiles(acc)
	assert.Error(t, err)
	assert.Equal(t, []string{"/run/systemd/network/70-eth1.network"}, units)
}

// One unit that systemd-analyze can't read must not fail the capture or stop
// the units after it from being dumped.
func TestDumpNetworkdUnitsToleratesFailingUnit(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$2" in
  *bad*) exit 1 ;;
  *) echo "config of $2" ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "systemd-analyze"), []byte(script), 0o755))
	t.Setenv("PATH", bin)

	dst := t.TempDir()
	// Root must be "/" here: a non-root Root makes osext chroot the command,
	// which an unprivileged test cannot do.
	acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dst})
	require.NoError(t, err)

	units := []string{
		"/etc/systemd/network/10-bad.network",
		"/etc/systemd/network/20-good.network",
	}
	require.NoError(t, dumpNetworkdUnits(acc, units, map[string]bool{}))

	got, err := os.ReadFile(filepath.Join(dst, "networking/systemd-network/20-good.network"))
	require.NoError(t, err)
	assert.Equal(t, "config of /etc/systemd/network/20-good.network\n", string(got))
	_, err = os.Stat(filepath.Join(dst, "networking/systemd-network/10-bad.network"))
	assert.True(t, os.IsNotExist(err), "a failed unit must not leave an output file")
}

// systemdNetworkConfig must keep going when networkctl fails: it records the
// failure and still dumps the unit files.
func TestSystemdNetworkConfigNetworkctlFails(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		"networkctl": "#!/bin/sh\nexit 1\n",
		// echo the unit argument so the output file records which unit was dumped
		"systemd-analyze": "#!/bin/sh\necho \"config of $2\"\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", bin)

	// point the unit directories at temp dirs so the build host's are not read
	etcDir, libDir := t.TempDir(), t.TempDir()
	oldDirs := networkdConfigDirs
	networkdConfigDirs = []string{etcDir, libDir}
	t.Cleanup(func() { networkdConfigDirs = oldDirs })
	for _, f := range []string{
		filepath.Join(etcDir, "10-eth0.network"),
		filepath.Join(etcDir, "20-bond0.netdev"),
		filepath.Join(libDir, "99-default.link"),
	} {
		require.NoError(t, os.WriteFile(f, []byte("[Match]\n"), 0o644))
	}

	dst := t.TempDir()
	// Root must be "/" here: a non-root Root makes osext chroot the command,
	// which an unprivileged test cannot do.
	acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dst})
	require.NoError(t, err)

	require.NoError(t, systemdNetworkConfig(acc))

	got, err := os.ReadFile(filepath.Join(dst, "networking/CheckMacAddressPolicy.log"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "Failed to get network interfaces")
	for name, unit := range map[string]string{
		"10-eth0.network": filepath.Join(etcDir, "10-eth0.network"),
		"20-bond0.netdev": filepath.Join(etcDir, "20-bond0.netdev"),
		"99-default.link": filepath.Join(libDir, "99-default.link"),
	} {
		got, err := os.ReadFile(filepath.Join(dst, "networking/systemd-network", name))
		require.NoError(t, err, name)
		assert.Equal(t, "config of "+unit+"\n", string(got), name)
	}
}

// Each unit name is dumped once across the per-interface view and the
// directory scan, even when several interfaces share a link file.
func TestSystemdNetworkConfigDumpsEachUnitOnce(t *testing.T) {
	etcDir, libDir := t.TempDir(), t.TempDir()
	oldDirs := networkdConfigDirs
	networkdConfigDirs = []string{etcDir, libDir}
	t.Cleanup(func() { networkdConfigDirs = oldDirs })
	for _, f := range []string{
		filepath.Join(etcDir, "10-eth0.network"),
		filepath.Join(libDir, "99-default.link"),
	} {
		require.NoError(t, os.WriteFile(f, []byte("[Match]\n"), 0o644))
	}

	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("CALLS", calls)
	defaultLink := filepath.Join(libDir, "99-default.link")
	for name, script := range map[string]string{
		"networkctl": `#!/bin/sh
echo '{"Interfaces":[{"Name":"eth0","LinkFile":"` + defaultLink + `"},{"Name":"eth1","LinkFile":"` + defaultLink + `"}]}'
`,
		"systemd-analyze": "#!/bin/sh\necho \"$2\" >> \"$CALLS\"\necho \"config of $2\"\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", bin)

	// Root must be "/" here: a non-root Root makes osext chroot the command,
	// which an unprivileged test cannot do.
	acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: t.TempDir()})
	require.NoError(t, err)

	require.NoError(t, systemdNetworkConfig(acc))

	got, err := os.ReadFile(calls)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{defaultLink, filepath.Join(etcDir, "10-eth0.network")},
		strings.Fields(string(got)), "each unit must be dumped exactly once")
}
