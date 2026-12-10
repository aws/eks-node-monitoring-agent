package osext_test

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
)

func TestOutput(t *testing.T) {
	t.Run("ReturnsStdout", func(t *testing.T) {
		out, err := osext.NewExec("/").Output(context.Background(), time.Minute, "echo", "hello")
		require.NoError(t, err)
		assert.Equal(t, "hello\n", string(out))
	})

	t.Run("ReturnsCommandError", func(t *testing.T) {
		_, err := osext.NewExec("/").Output(context.Background(), time.Minute, "false")
		require.Error(t, err)
		// a command that ran and failed is not a timeout.
		assert.NotErrorIs(t, err, osext.ErrTimeout)
	})

	// a command that outlives its bound must release the caller, and must do so
	// at the deadline rather than when the command eventually finishes.
	t.Run("TimeoutReleasesCaller", func(t *testing.T) {
		start := time.Now()
		_, err := osext.NewExec("/").Output(context.Background(), 100*time.Millisecond, "sleep", "30")
		elapsed := time.Since(start)

		require.ErrorIs(t, err, osext.ErrTimeout)
		assert.Contains(t, err.Error(), "sleep")
		assert.Less(t, elapsed, 5*time.Second, "must return at the deadline, not on command completion")
	})

	// a cancelled parent is reported as cancellation, not as a command timeout,
	// so that shutdown is distinguishable from a wedged collector.
	t.Run("ParentCancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := osext.NewExec("/").Output(ctx, time.Minute, "sleep", "30")
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, osext.ErrTimeout)
	})
}

func TestOutputTracked(t *testing.T) {
	// A grandchild holding stdout open outlives the timeout, like a process
	// stuck in the kernel; exited stays open until it is gone.
	t.Run("ExitedOpenWhileCommandOutstanding", func(t *testing.T) {
		_, exited, err := osext.NewExec("/").OutputTracked(context.Background(), 100*time.Millisecond, "sh", "-c", "sleep 2 & wait")
		require.ErrorIs(t, err, osext.ErrTimeout)
		select {
		case <-exited:
			t.Fatal("exited was closed while the command's output was still open")
		default:
		}
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			t.Fatal("exited was not closed after the command ended")
		}
	})
}

func TestCombinedOutput(t *testing.T) {
	t.Run("IncludesStderr", func(t *testing.T) {
		out, err := osext.NewExec("/").CombinedOutput(context.Background(), time.Minute, "sh", "-c", "echo out; echo err >&2")
		require.NoError(t, err)
		assert.Contains(t, string(out), "out")
		assert.Contains(t, string(out), "err")
	})

	t.Run("TimeoutReleasesCaller", func(t *testing.T) {
		start := time.Now()
		_, err := osext.NewExec("/").CombinedOutput(context.Background(), 100*time.Millisecond, "sleep", "30")

		require.ErrorIs(t, err, osext.ErrTimeout)
		assert.Less(t, time.Since(start), 5*time.Second)
	})
}

// the package level helpers give the caller control of the whole command, which
// collectors need in order to set a custom environment.
func TestCommandFuncHelpers(t *testing.T) {
	t.Run("Output", func(t *testing.T) {
		out, err := osext.Output(context.Background(), time.Minute, func(ctx context.Context) *exec.Cmd {
			cmd := exec.CommandContext(ctx, "sh", "-c", "echo $NMA_TEST_VAR")
			cmd.Env = append(cmd.Environ(), "NMA_TEST_VAR=set")
			return cmd
		})
		require.NoError(t, err)
		assert.Equal(t, "set\n", string(out))
	})

	t.Run("Timeout", func(t *testing.T) {
		_, err := osext.CombinedOutput(context.Background(), 100*time.Millisecond, func(ctx context.Context) *exec.Cmd {
			return exec.CommandContext(ctx, "sleep", "30")
		})
		require.ErrorIs(t, err, osext.ErrTimeout)
	})
}

func shell(script string) osext.CommandFunc {
	return func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", script)
	}
}

func TestStream(t *testing.T) {
	t.Run("WritesStdoutAndReturnsStderrTail", func(t *testing.T) {
		var out bytes.Buffer
		tail, err := osext.Stream(context.Background(), time.Minute, shell("echo out; echo err >&2"), &out, false)
		require.NoError(t, err)
		assert.Equal(t, "out\n", out.String())
		assert.Equal(t, "err\n", string(tail))
	})
	t.Run("KeepsOnlyTheLastOfStderr", func(t *testing.T) {
		var out bytes.Buffer
		tail, err := osext.Stream(context.Background(), time.Minute,
			shell("head -c 10000 /dev/zero | tr '\\0' a >&2; printf END >&2"), &out, false)
		require.NoError(t, err)
		require.Len(t, tail, osext.StderrTailSize)
		assert.True(t, strings.HasSuffix(string(tail), "aaaEND"))
	})
	t.Run("CombinedSendsBothToWriter", func(t *testing.T) {
		var out bytes.Buffer
		tail, err := osext.Stream(context.Background(), time.Minute, shell("echo out; echo err >&2"), &out, true)
		require.NoError(t, err)
		assert.Nil(t, tail)
		assert.Contains(t, out.String(), "out\n")
		assert.Contains(t, out.String(), "err\n")
	})
	t.Run("ReturnsCommandError", func(t *testing.T) {
		var out bytes.Buffer
		tail, err := osext.Stream(context.Background(), time.Minute, shell("echo boom >&2; exit 3"), &out, false)
		require.Error(t, err)
		assert.NotErrorIs(t, err, osext.ErrTimeout)
		assert.Equal(t, "boom\n", string(tail))
	})
	t.Run("Timeout", func(t *testing.T) {
		var out bytes.Buffer
		start := time.Now()
		_, err := osext.Stream(context.Background(), 100*time.Millisecond, shell("sleep 30"), &out, false)
		require.ErrorIs(t, err, osext.ErrTimeout)
		assert.Less(t, time.Since(start), 5*time.Second)
	})
	t.Run("ParentCancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var out bytes.Buffer
		_, err := osext.Stream(ctx, time.Minute, shell("sleep 30"), &out, false)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, osext.ErrTimeout)
	})
}
