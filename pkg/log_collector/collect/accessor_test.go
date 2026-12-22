package collect_test

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/collect"
	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
)

func TestLogCollectorAccessor(t *testing.T) {
	accessor, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:        "/",
		Destination: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []collect.Collector{
		&collect.Instance{},
		&collect.Region{},
		&collect.Containerd{},
		&collect.CRIO{},
		&collect.CNI{},
		&collect.Kernel{},
		&collect.Disk{},
		&collect.SELinux{},
		&collect.Nvidia{},
		&collect.IPTables{},
		&collect.IPAMD{},
		&collect.System{},
		&collect.Nodeadm{},
		&collect.Throttles{},
		&collect.Pressure{},
		&collect.Pstore{},
		&collect.Sandbox{},
		&collect.Kubernetes{},
		&collect.Networking{},
	} {
		// these are not expected to succeed on the build host, but running
		// them for unit test coverage because they are non-destructive.
		c.Collect(accessor)
	}

	// CommonLogs with no lists set collects the default /var/log files and pod
	// logs, so it runs against an empty root rather than the build host's.
	commonLogsAccessor, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:        t.TempDir(),
		Destination: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	(&collect.CommonLogs{}).Collect(commonLogsAccessor)
}

// Regression test for issue #219: a collector command that blocks must fail with
// a timeout so that the existing per collector error handling can report it,
// instead of hanging the whole capture with no error to report.
func TestAccessorCommandTimeout(t *testing.T) {
	acc, err := collect.NewAccessor(context.Background(), collect.Config{
		Root:           "/",
		Destination:    t.TempDir(),
		CommandTimeout: 100 * time.Millisecond,
	})
	require.NoError(t, err)

	t.Run("CombinedOutput", func(t *testing.T) {
		start := time.Now()
		_, err := acc.CombinedOutput("sleep", "30")

		require.ErrorIs(t, err, osext.ErrTimeout)
		assert.Less(t, time.Since(start), 5*time.Second, "must return at the deadline")
	})

	t.Run("Output", func(t *testing.T) {
		_, err := acc.Output("sleep", "30")
		require.ErrorIs(t, err, osext.ErrTimeout)
	})

	// CommandOutput is what the collectors use, and its error is what ends up in
	// log-capture-errors.log and in the failed task count.
	t.Run("CommandOutput", func(t *testing.T) {
		err := acc.CommandOutput([]string{"sleep", "30"}, "slow.txt", collect.CommandOptionsNone)
		require.Error(t, err)
		// the message is what lands in log-capture-errors.log, and the wrapped
		// error is what lets a caller tell a timeout from a failed command.
		assert.Contains(t, err.Error(), "executing command \"sleep 30\"")
		assert.Contains(t, err.Error(), "timed out")
		assert.ErrorIs(t, err, osext.ErrTimeout)
	})

	t.Run("IgnoredFailureStillReturnsNil", func(t *testing.T) {
		err := acc.CommandOutput([]string{"sleep", "30"}, "slow.txt", collect.CommandOptionsIgnoreFailure)
		assert.NoError(t, err)
	})
}

func TestAccessorCommandTimeoutDefault(t *testing.T) {
	dst := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{Root: "/", Destination: dst})
	require.NoError(t, err)

	// a command well within the default bound still succeeds.
	require.NoError(t, acc.CommandOutput([]string{"echo", "hello"}, "echo.txt", collect.CommandOptionsNone))
	assert.FileExists(t, filepath.Join(dst, "echo.txt"))
}

// Cancelling the collection context stops in-flight commands, which is what lets
// the controller give up on a capture.
func TestAccessorContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	acc, err := collect.NewAccessor(ctx, collect.Config{Root: "/", Destination: t.TempDir()})
	require.NoError(t, err)
	cancel()

	_, err = acc.CombinedOutput("sleep", "30")
	require.ErrorIs(t, err, context.Canceled)
}

func TestAccessorCopyFileCancelled(t *testing.T) {
	src := filepath.Join(t.TempDir(), "source.log")
	require.NoError(t, os.WriteFile(src, []byte("contents"), 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	dest := t.TempDir()
	acc, err := collect.NewAccessor(ctx, collect.Config{Root: "/", Destination: dest})
	require.NoError(t, err)
	cancel()

	err = acc.CopyFile(src, "copied.log")
	require.ErrorIs(t, err, context.Canceled)
	assert.NoFileExists(t, filepath.Join(dest, "copied.log"),
		"a cancelled copy must not leave a destination file behind")
}

func TestAccessorCopyDirCancelled(t *testing.T) {
	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "a.log"), []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "b.log"), []byte("b"), 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	acc, err := collect.NewAccessor(ctx, collect.Config{Root: "/", Destination: t.TempDir()})
	require.NoError(t, err)
	cancel()

	err = acc.CopyDir(srcDir, "copied")
	require.ErrorIs(t, err, context.Canceled)
}

func TestAccessorCopyFileSucceedsWhenLive(t *testing.T) {
	src := filepath.Join(t.TempDir(), "source.log")
	require.NoError(t, os.WriteFile(src, []byte("contents"), 0o644))

	dest := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{Root: "/", Destination: dest})
	require.NoError(t, err)

	require.NoError(t, acc.CopyFile(src, "copied.log"))
	body, err := os.ReadFile(filepath.Join(dest, "copied.log"))
	require.NoError(t, err)
	assert.Equal(t, "contents", string(body), "bounding the copy must not change what it copies")
}

func TestAccessorCopyDirSucceedsWhenLive(t *testing.T) {
	srcDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "a.log"), []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "nested", "b.log"), []byte("b"), 0o644))

	dest := t.TempDir()
	acc, err := collect.NewAccessor(context.Background(), collect.Config{Root: "/", Destination: dest})
	require.NoError(t, err)

	require.NoError(t, acc.CopyDir(srcDir, "copied"))
	for path, want := range map[string]string{
		filepath.Join(dest, "copied", "a.log"):           "a",
		filepath.Join(dest, "copied", "nested", "b.log"): "b",
	} {
		body, err := os.ReadFile(path)
		require.NoErrorf(t, err, "expected %s to be copied", path)
		assert.Equal(t, want, string(body))
	}
}

// A copy cancelled mid-stream stops at a read boundary rather than running to the
// end of the source. The source is a FIFO the test writes into, so the copy can
// only advance when the test supplies data: the test hands over one chunk, waits
// until that chunk reaches the destination, cancels, and only then writes one
// more byte. The copy is therefore always still in progress when the context
// is cancelled. Watching a regular file's copy from another goroutine instead
// lets a fast or single-CPU host finish the copy before the watcher runs.
func TestAccessorCopyFileCancelledMidStream(t *testing.T) {
	const chunk = 64 << 10
	src := filepath.Join(t.TempDir(), "stream.log")
	require.NoError(t, syscall.Mkfifo(src, 0o644))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dest := t.TempDir()
	dstPath := filepath.Join(dest, "stream.log")
	acc, err := collect.NewAccessor(ctx, collect.Config{Root: "/", Destination: dest})
	require.NoError(t, err)

	copyErr := make(chan error, 1)
	go func() { copyErr <- acc.CopyFile(src, "stream.log") }()

	// opening the write end blocks until CopyFile has opened the read end.
	w, err := os.OpenFile(src, os.O_WRONLY, 0)
	require.NoError(t, err)
	// closing the writer is what would give the copy EOF; it stays open until the
	// copy has returned, so a nil error cannot come from reaching the end.
	defer w.Close()

	_, err = w.Write(make([]byte, chunk))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		info, err := os.Stat(dstPath)
		return err == nil && info.Size() == chunk
	}, 10*time.Second, time.Millisecond, "the first chunk must reach the destination")

	// the copy is now blocked reading the FIFO for more data, or about to. One more
	// byte wakes a blocked read, and the context check before the following read
	// stops the copy. If the copy reached that check first it has already returned
	// and closed the read end, so the write fails with EPIPE, which is also fine.
	cancel()
	if _, err := w.Write([]byte{0}); err != nil {
		require.ErrorIs(t, err, syscall.EPIPE)
	}

	select {
	case err = <-copyErr:
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled copy must return without waiting for the end of the source")
	}
	require.ErrorIs(t, err, context.Canceled, "a cancelled copy must report cancellation")

	info, err := os.Stat(dstPath)
	require.NoError(t, err)
	assert.LessOrEqual(t, info.Size(), int64(chunk+1),
		"a cancelled copy must stop at the next read boundary")
}
