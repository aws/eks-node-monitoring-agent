package captureguard

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTryAcquire_SecondCallerFailsWhileHeld(t *testing.T) {
	var g Guard

	require.True(t, g.TryAcquire("first"))
	assert.False(t, g.TryAcquire("second"))
}

func TestTryAcquire_SucceedsAfterRelease(t *testing.T) {
	var g Guard

	require.True(t, g.TryAcquire("first"))
	g.Release()
	assert.True(t, g.TryAcquire("second"))
}

func TestCurrent_FalseWhenNeverAcquired(t *testing.T) {
	var g Guard

	_, ok := g.Current()
	assert.False(t, ok)
}

func TestCurrent_ReportsTheWinnerAndHowLong(t *testing.T) {
	var g Guard

	require.True(t, g.TryAcquire("first"))
	require.False(t, g.TryAcquire("second"))
	const sleep = 10 * time.Millisecond
	time.Sleep(sleep)

	hold, ok := g.Current()
	require.True(t, ok)
	assert.Equal(t, "first", hold.Holder, "a refused caller must not replace the holder")
	assert.GreaterOrEqual(t, hold.HeldFor(), sleep)
	assert.Less(t, hold.HeldFor(), time.Minute)
}

func TestCurrent_FalseAfterRelease(t *testing.T) {
	var g Guard

	require.True(t, g.TryAcquire("first"))
	g.Release()

	_, ok := g.Current()
	assert.False(t, ok)
}

func TestTryAcquire_OnlyOneWinnerAmongConcurrentCallers(t *testing.T) {
	const n = 30
	var g Guard
	var wins atomic.Int32

	var wg sync.WaitGroup
	var start sync.WaitGroup
	start.Add(1)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start.Wait()
			if g.TryAcquire("racer") {
				wins.Add(1)
			}
		}()
	}
	start.Done()
	wg.Wait()

	assert.Equal(t, int32(1), wins.Load(), "exactly one caller must win the guard")
}
