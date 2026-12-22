package networking

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/efa"
)

// railTraffic is what a rail sends between two checks.
type railTraffic struct {
	tx, retrans, timeouts uint64
}

// railCounters keeps running counters for test rails and returns the next
// reading after adding traffic to each rail.
type railCounters map[string]efa.EFARail

func (c railCounters) next(traffic map[string]railTraffic) []efa.EFARail {
	var rails []efa.EFARail
	for name, add := range traffic {
		rail := c[name]
		rail.Name = name
		rail.TxPkts += add.tx
		rail.RetransPkts += add.retrans
		rail.RetransTimeoutEvents += add.timeouts
		c[name] = rail
		rails = append(rails, rail)
	}
	return rails
}

// healthyRails returns n rails that each send 2,000,000 packets and
// retransmit 400 of them (0.02%) with 2 timeouts.
func healthyRails(n int) map[string]railTraffic {
	traffic := map[string]railTraffic{}
	for i := 0; i < n; i++ {
		traffic[fmt.Sprintf("rdmap%ds27:1", 16+i)] = railTraffic{tx: 2_000_000, retrans: 400, timeouts: 2}
	}
	return traffic
}

func TestEFARailRetransmissionsCheck(t *testing.T) {
	drain := func(mgr *mockManager) []monitor.Condition {
		var got []monitor.Condition
		for len(mgr.res) > 0 {
			got = append(got, <-mgr.res)
		}
		return got
	}
	// run feeds the same traffic for n checks after a first baseline reading.
	run := func(t *testing.T, mon *NetworkingMonitor, counters railCounters, traffic map[string]railTraffic, n int, now time.Time) {
		t.Helper()
		for i := 0; i < n; i++ {
			require.NoError(t, mon.checkEFARailRetransmissions(context.TODO(), counters.next(traffic), now))
		}
	}

	t.Run("ReportsRailRetransmittingFarMoreAfterConsecutiveChecks", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		counters, now := railCounters{}, time.Now()
		traffic := healthyRails(16)
		traffic["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000, timeouts: 2}
		run(t, mon, counters, traffic, 1, now) // baseline
		run(t, mon, counters, traffic, efaRetransOutlierThreshold-1, now)
		assert.Empty(t, drain(mgr), "should wait for consecutive checks")
		run(t, mon, counters, traffic, 1, now)
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "EFARailHighRetransmission", got[0].Reason)
		assert.Equal(t, monitor.SeverityWarning, got[0].Severity)
		assert.Equal(t, "EFA rail retransmitting far more than the other 15 rails since the last check: rdmap20s27:1 retransmitted 2.1% of packets (median of other rails 0.02%)", got[0].Message)
	})

	t.Run("ReportsRailWithFarMoreTimeouts", func(t *testing.T) {
		// the spec's example: retransmit timeouts rose about twentyfold on a
		// rail, while its share of packets retransmitted stayed small.
		mon, mgr := newEFATestMonitor(false)
		counters, now := railCounters{}, time.Now()
		traffic := healthyRails(16)
		traffic["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 600, timeouts: 460}
		traffic["rdmap21s27:1"] = railTraffic{tx: 2_000_000, retrans: 600, timeouts: 460}
		run(t, mon, counters, traffic, 1+efaRetransOutlierThreshold, now)
		got := drain(mgr)
		require.Len(t, got, 1, "both rails should be reported in one Warning")
		assert.Contains(t, got[0].Message, "rdmap20s27:1 had 460 retransmit timeouts, 230 per million packets (median of other rails 1)")
		assert.Contains(t, got[0].Message, "rdmap21s27:1 had 460 retransmit timeouts")
	})

	for _, healthy := range []struct {
		name    string
		traffic map[string]railTraffic
	}{
		{"AllRailsHealthy", healthyRails(16)},
		{"AllRailsRetransmittingAlike", func() map[string]railTraffic {
			// everyone retransmitting more points at the network, not one rail.
			traffic := map[string]railTraffic{}
			for name := range healthyRails(16) {
				traffic[name] = railTraffic{tx: 2_000_000, retrans: 40_000, timeouts: 300}
			}
			return traffic
		}()},
		{"OutlierBelowMinimumRate", func() map[string]railTraffic {
			traffic := healthyRails(16)
			traffic["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 1_500, timeouts: 2} // 0.075%, 4x
			return traffic
		}()},
		{"OutlierBelowMinimumTimeouts", func() map[string]railTraffic {
			traffic := healthyRails(16)
			traffic["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 400, timeouts: 40}
			return traffic
		}()},
		{"IdleOutlier", func() map[string]railTraffic {
			// a rail that barely sends anything is not compared.
			traffic := healthyRails(16)
			traffic["rdmap20s27:1"] = railTraffic{tx: 1_000, retrans: 500, timeouts: 100}
			return traffic
		}()},
		{"TooFewRails", func() map[string]railTraffic {
			traffic := healthyRails(2)
			traffic["rdmap17s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000, timeouts: 500}
			return traffic
		}()},
		{"IdleNode", map[string]railTraffic{"rdmap16s27:1": {}, "rdmap17s27:1": {}, "rdmap18s27:1": {}, "rdmap19s27:1": {}}},
	} {
		t.Run("DoesNotReport"+healthy.name, func(t *testing.T) {
			mon, mgr := newEFATestMonitor(false)
			run(t, mon, railCounters{}, healthy.traffic, 1+efaRetransOutlierThreshold+2, time.Now())
			assert.Empty(t, drain(mgr))
		})
	}

	t.Run("RecoveryRestartsTheCount", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		counters, now := railCounters{}, time.Now()
		bad := healthyRails(16)
		bad["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000}
		run(t, mon, counters, bad, 1+efaRetransOutlierThreshold-1, now)
		run(t, mon, counters, healthyRails(16), 1, now)
		run(t, mon, counters, bad, efaRetransOutlierThreshold-1, now)
		assert.Empty(t, drain(mgr), "a rail that recovered should need consecutive checks again")
	})

	t.Run("CounterResetStartsNewBaseline", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		traffic := healthyRails(16)
		counters := railCounters{}
		run(t, mon, counters, traffic, 2, now)
		// the driver reloaded: counters start over, which must not read as a
		// huge rate on the next check.
		reset := railCounters{}
		bad := healthyRails(16)
		bad["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000}
		require.NoError(t, mon.checkEFARailRetransmissions(context.TODO(), reset.next(bad), now))
		assert.Empty(t, drain(mgr))
		assert.Empty(t, mon.efaRailOutlierChecks, "the first reading after a reset is only recorded")
	})

	t.Run("RateLimitsUnchangedReport", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		counters, now := railCounters{}, time.Now()
		bad := healthyRails(16)
		bad["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000}
		run(t, mon, counters, bad, 1+efaRetransOutlierThreshold, now)
		require.Len(t, drain(mgr), 1)

		now = now.Add(5 * time.Minute)
		run(t, mon, counters, bad, 1, now)
		assert.Empty(t, drain(mgr), "an unchanged set of rails should wait for the re-notify interval")

		now = now.Add(efaReNotifyInterval)
		run(t, mon, counters, bad, 1, now)
		assert.Len(t, drain(mgr), 1, "an unchanged set of rails should be sent again after the re-notify interval")
	})

	t.Run("RetriesAfterFailedNotify", func(t *testing.T) {
		mon, _ := newEFATestMonitor(false)
		mon.manager = &failingNotifyManager{}
		counters, now := railCounters{}, time.Now()
		bad := healthyRails(16)
		bad["rdmap20s27:1"] = railTraffic{tx: 2_000_000, retrans: 42_000}
		run(t, mon, counters, bad, efaRetransOutlierThreshold, now)
		require.Error(t, mon.checkEFARailRetransmissions(context.TODO(), counters.next(bad), now))

		mgr := &mockManager{res: make(chan monitor.Condition, 1)}
		mon.manager = mgr
		run(t, mon, counters, bad, 1, now)
		assert.Len(t, drain(mgr), 1, "a failed Notify should be retried on the next check")
	})
}

func TestMedian(t *testing.T) {
	assert.Equal(t, 0.0, median(nil))
	assert.Equal(t, 2.0, median([]float64{3, 1, 2}))
	assert.Equal(t, 2.5, median([]float64{4, 1, 3, 2}))
	assert.Equal(t, 0.0002, median([]float64{0.0002, 0.0002, 0.021, 0.0002}), "one high value should not move the median")
}

func TestLogSkippedEFARails(t *testing.T) {
	var logged []string
	ctx := log.IntoContext(context.TODO(), funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
	mon, mgr := newEFATestMonitor(false)
	skipped := []efa.EFARailSkip{{Name: "rdmap16s27:1", Err: errors.New("failed to read retrans_pkts: no such file")}}

	mon.logSkippedEFARails(ctx, nil, skipped)
	mon.logSkippedEFARails(ctx, nil, skipped)
	require.Len(t, logged, 1, "a rail that keeps failing should be logged once")
	assert.Contains(t, logged[0], `"rail"="rdmap16s27:1"`)
	assert.Contains(t, logged[0], "failed to read retrans_pkts")

	// the rail is readable again, then fails again: it is logged again.
	mon.logSkippedEFARails(ctx, []efa.EFARail{{Name: "rdmap16s27:1"}}, nil)
	mon.logSkippedEFARails(ctx, nil, skipped)
	assert.Len(t, logged, 2)
	assert.Empty(t, mgr.res, "a read failure is only logged, never reported as a condition")
}
