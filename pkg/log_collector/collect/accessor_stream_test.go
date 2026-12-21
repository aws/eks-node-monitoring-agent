package collect_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/collect"
	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
)

func newStreamAccessor(t *testing.T) (*collect.Accessor, string) {
	dst := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:           "/",
		Destination:    dst,
		CommandTimeout: 10 * time.Second,
	})
	require.NoError(t, err)
	return acc, dst
}

func readFile(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestCommandOutput_WritesOutputToFile(t *testing.T) {
	acc, dst := newStreamAccessor(t)
	out := filepath.Join(dst, "sub", "out.txt")

	t.Run("truncates and includes stderr", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput([]string{"sh", "-c", "echo old"}, "sub/out.txt", collect.CommandOptionsNone))
		require.NoError(t, acc.CommandOutput([]string{"sh", "-c", "echo out; echo err >&2"}, "sub/out.txt", collect.CommandOptionsNone))
		got := readFile(t, out)
		assert.Contains(t, got, "out\n")
		assert.Contains(t, got, "err\n")
		assert.NotContains(t, got, "old")
	})
	t.Run("append", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput([]string{"echo", "one"}, "app.txt", collect.CommandOptionsAppend))
		require.NoError(t, acc.CommandOutput([]string{"echo", "two"}, "app.txt", collect.CommandOptionsAppend))
		assert.Equal(t, "one\ntwo\n", readFile(t, filepath.Join(dst, "app.txt")))
	})
	t.Run("no stderr", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput([]string{"sh", "-c", "echo out; echo err >&2"}, "nostderr.txt", collect.CommandOptionsNoStderr))
		assert.Equal(t, "out\n", readFile(t, filepath.Join(dst, "nostderr.txt")))
	})
}

func TestCommandOutput_FailureLeavesNoOutput(t *testing.T) {
	acc, dst := newStreamAccessor(t)
	failing := []string{"sh", "-c", "echo partial; echo bad news >&2; exit 2"}

	t.Run("truncate removes the file and reports the tail", func(t *testing.T) {
		err := acc.CommandOutput(failing, "f.txt", collect.CommandOptionsNone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "executing command")
		assert.Contains(t, err.Error(), "partial")
		assert.Contains(t, err.Error(), "bad news")
		assert.NoFileExists(t, filepath.Join(dst, "f.txt"))
	})
	t.Run("append keeps the earlier content", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput([]string{"echo", "earlier"}, "a.txt", collect.CommandOptionsAppend))
		err := acc.CommandOutput(failing, "a.txt", collect.CommandOptionsAppend)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "partial")
		assert.NotContains(t, err.Error(), "earlier", "the tail is this command's output only")
		assert.Equal(t, "earlier\n", readFile(t, filepath.Join(dst, "a.txt")))
	})
	t.Run("a failed command keeps what an earlier command wrote", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput([]string{"echo", "earlier"}, "k.txt", collect.CommandOptionsNone))
		require.Error(t, acc.CommandOutput(failing, "k.txt", collect.CommandOptionsNone))
		assert.Equal(t, "earlier\n", readFile(t, filepath.Join(dst, "k.txt")))
	})
	t.Run("no stderr reports the stderr tail", func(t *testing.T) {
		err := acc.CommandOutput(failing, "n.txt", collect.CommandOptionsNoStderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bad news")
		assert.NoFileExists(t, filepath.Join(dst, "n.txt"))
	})
	t.Run("ignore failure returns nil and leaves no output", func(t *testing.T) {
		require.NoError(t, acc.CommandOutput(failing, "i.txt", collect.CommandOptionsIgnoreFailure))
		assert.NoFileExists(t, filepath.Join(dst, "i.txt"))
	})
	t.Run("error tail is bounded", func(t *testing.T) {
		err := acc.CommandOutput([]string{"sh", "-c", "head -c 100000 /dev/zero | tr '\\0' x; exit 1"}, "big.txt", collect.CommandOptionsNone)
		require.Error(t, err)
		assert.Less(t, len(err.Error()), 5000)
	})
}

// A command like journalctl -u containerd can print a very long log. The
// output must go to the file, not through the agent's memory.
func TestCommandOutput_DoesNotBufferOutput(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs head -c /dev/zero on linux")
	}
	const size = 64 << 20
	acc, dst := newStreamAccessor(t)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, acc.CommandOutput([]string{"head", "-c", "67108864", "/dev/zero"}, "big.bin", collect.CommandOptionsNone))
	runtime.ReadMemStats(&after)

	info, err := os.Stat(filepath.Join(dst, "big.bin"))
	require.NoError(t, err)
	assert.Equal(t, int64(size), info.Size())
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(16<<20), "the output must not be held in memory")
}

func TestCommandOutput_TimeoutKeepsEarlierOutput(t *testing.T) {
	dst := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:           "/",
		Destination:    dst,
		CommandTimeout: time.Second,
	})
	require.NoError(t, err)

	require.NoError(t, acc.CommandOutput([]string{"echo", "earlier"}, "t.txt", collect.CommandOptionsNone))
	require.ErrorIs(t, acc.CommandOutput([]string{"sleep", "30"}, "t.txt", collect.CommandOptionsNone), osext.ErrTimeout)
	assert.Equal(t, "earlier\n", readFile(t, filepath.Join(dst, "t.txt")))
	entries, err := os.ReadDir(dst)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "t.txt", entries[0].Name())
}

func TestCommandOutput_FailureCreatesNoFolder(t *testing.T) {
	for _, opts := range []collect.CommandOptions{collect.CommandOptionsNone, collect.CommandOptionsAppend} {
		acc, dst := newStreamAccessor(t)
		require.Error(t, acc.CommandOutput([]string{"sh", "-c", "echo partial; exit 1"}, "gpu/deep/x.log", opts))
		entries, err := os.ReadDir(dst)
		require.NoError(t, err)
		assert.Empty(t, entries, "options %d", opts)
	}
}

func TestCommandOutput_LeavesOnlyTheDestination(t *testing.T) {
	acc, dst := newStreamAccessor(t)

	require.NoError(t, acc.CommandOutput([]string{"echo", "ok"}, "ok.txt", collect.CommandOptionsNone))
	require.NoError(t, acc.CommandOutput([]string{"echo", "more"}, "ok.txt", collect.CommandOptionsAppend))
	require.Error(t, acc.CommandOutput([]string{"sh", "-c", "exit 1"}, "bad.txt", collect.CommandOptionsNone))

	entries, err := os.ReadDir(dst)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"ok.txt"}, names)

	info, err := os.Stat(filepath.Join(dst, "ok.txt"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestCommandOutput_AppendTimeoutKillsLeftoverChildren(t *testing.T) {
	dst := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:           "/",
		Destination:    dst,
		CommandTimeout: time.Second,
	})
	require.NoError(t, err)

	require.NoError(t, acc.CommandOutput([]string{"echo", "earlier"}, "a.txt", collect.CommandOptionsAppend))
	late := []string{"sh", "-c", "(sleep 2; echo late) & sleep 30"}
	require.ErrorIs(t, acc.CommandOutput(late, "a.txt", collect.CommandOptionsAppend), osext.ErrTimeout)
	time.Sleep(2500 * time.Millisecond)

	assert.Equal(t, "earlier\n", readFile(t, filepath.Join(dst, "a.txt")))
}
