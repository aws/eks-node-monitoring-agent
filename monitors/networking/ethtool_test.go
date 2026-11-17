package networking

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/pkg/observer"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
)

var linkLocalInsight = monitor.Insight{Type: "NetworkAllowanceExceeded", Reason: "LinkLocal"}

func ens5Stats(t *testing.T) map[string]int {
	t.Helper()
	ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
	require.NoError(t, err)
	stats, err := parseEthtool(ethtoolBytes)
	require.NoError(t, err)
	return stats
}

func TestEthtoolLinkLocalInsight(t *testing.T) {
	stats := ens5Stats(t)
	mockManager := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
	ethtoolMonitor := makeEthtoolMonitor(mockManager)
	now := time.Now()
	ethtoolMonitor.now = func() time.Time { return now }
	handler := ethtoolTickHandler(context.Background(), ethtoolMonitor, func() (map[string]map[string]int, error) {
		return map[string]map[string]int{"ens5": stats}, nil
	})
	warnings := func() int {
		count := len(mockManager.res)
		for len(mockManager.res) > 0 {
			<-mockManager.res
		}
		return count
	}
	check := func(increase int) {
		stats[LinkLocalExceeded] += increase
		require.NoError(t, handler(now))
	}

	check(0)
	assert.Empty(t, mockManager.insights, "the first reading is only a baseline")
	assert.Positive(t, mockManager.setInsights, "but the reconcile still ran")

	check(100000)
	assert.Equal(t, 1, warnings())
	assert.Equal(t, map[monitor.Insight]struct{}{linkLocalInsight: {}}, mockManager.insights,
		"a spike publishes the insight")

	now = now.Add(reasons.AllowanceExceededCheckInterval)
	check(100000)
	assert.Zero(t, warnings(), "the Warning is suppressed within its re-notify interval")
	assert.Contains(t, mockManager.insights, linkLocalInsight, "but the insight stays while the spike continues")

	now = now.Add(reasons.AllowanceExceededCheckInterval)
	check(0)
	assert.Empty(t, mockManager.insights, "a check without a spike clears the insight")
}

func TestCheckEthtool_ReturnsInsights(t *testing.T) {
	stats := ens5Stats(t)
	ethtoolMonitor := makeEthtoolMonitor(&mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)})
	found, err := ethtoolMonitor.checkEthtool("ens5", stats)
	require.NoError(t, err)
	assert.Empty(t, found, "the first reading is only a baseline")

	stats[BandwidthInExceeded] += 100000
	found, err = ethtoolMonitor.checkEthtool("ens5", stats)
	require.NoError(t, err)
	assert.Empty(t, found, "a breached stat without an insight returns none")

	stats[LinkLocalExceeded] += 100000
	found, err = ethtoolMonitor.checkEthtool("ens5", stats)
	require.NoError(t, err)
	assert.Equal(t, []monitor.Insight{linkLocalInsight}, found)
}

func TestEthtoolLinkLocalInsight_TwoInterfaces(t *testing.T) {
	ens5, ens6 := ens5Stats(t), ens5Stats(t)
	mockManager := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
	ethtoolMonitor := makeEthtoolMonitor(mockManager)
	now := time.Now()
	ethtoolMonitor.now = func() time.Time { return now }
	handler := ethtoolTickHandler(context.Background(), ethtoolMonitor, func() (map[string]map[string]int, error) {
		return map[string]map[string]int{"ens5": ens5, "ens6": ens6}, nil
	})
	check := func(ens5Increase, ens6Increase int) {
		ens5[LinkLocalExceeded] += ens5Increase
		ens6[LinkLocalExceeded] += ens6Increase
		require.NoError(t, handler(now))
	}

	check(0, 0)
	assert.Empty(t, mockManager.insights, "the first reading is only a baseline")

	check(100000, 100000)
	assert.Equal(t, map[monitor.Insight]struct{}{linkLocalInsight: {}}, mockManager.insights,
		"two interfaces exceeding the allowance are still one insight")

	// ens5 recovers while ens6 keeps spiking
	now = now.Add(reasons.AllowanceExceededCheckInterval)
	check(0, 100000)
	assert.Contains(t, mockManager.insights, linkLocalInsight, "the insight stays while any interface exceeds the allowance")

	now = now.Add(reasons.AllowanceExceededCheckInterval)
	check(0, 0)
	assert.Empty(t, mockManager.insights, "and clears once none does")
}

func TestEthtoolLinkLocalInsight_InterfaceGone(t *testing.T) {
	baseline := ens5Stats(t)
	spiked := ens5Stats(t)
	spiked[LinkLocalExceeded] += 100000
	readings := []map[string]map[string]int{{"ens5": baseline}, {"ens5": spiked}, {}}
	tick := 0
	reader := func() (map[string]map[string]int, error) {
		reading := readings[tick]
		tick++
		return reading, nil
	}
	mockManager := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
	handler := ethtoolTickHandler(context.Background(), makeEthtoolMonitor(mockManager), reader)

	require.NoError(t, handler(time.Now()))
	require.NoError(t, handler(time.Now()))
	assert.Contains(t, mockManager.insights, linkLocalInsight)
	require.NoError(t, handler(time.Now()))
	assert.Empty(t, mockManager.insights, "an interface that's no longer read clears its insight")
}

func TestEthtoolLinkLocalInsight_ReadFailureKeepsInsight(t *testing.T) {
	stats := ens5Stats(t)
	readable := true
	mockManager := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
	handler := ethtoolTickHandler(context.Background(), makeEthtoolMonitor(mockManager), func() (map[string]map[string]int, error) {
		if !readable {
			return nil, errors.New("ethtool is wedged")
		}
		return map[string]map[string]int{"ens5": stats}, nil
	})

	require.NoError(t, handler(time.Now())) // baseline
	stats[LinkLocalExceeded] += 100000
	require.NoError(t, handler(time.Now()))
	require.Contains(t, mockManager.insights, linkLocalInsight, "the spike publishes the insight")

	readable = false
	assert.Error(t, handler(time.Now()), "the read failure is reported")
	assert.Contains(t, mockManager.insights, linkLocalInsight,
		"a check that read nothing leaves the insight alone rather than reporting a recovery")
}

func TestAllowanceThreshold(t *testing.T) {
	linkLocal := statThresholds[LinkLocalExceeded] // more than 100 per 10 minutes
	for name, tc := range map[string]struct {
		delta   int
		elapsed time.Duration
		want    bool
	}{
		"at the rate":               {delta: 50, elapsed: 5 * time.Minute, want: false},
		"just over the rate":        {delta: 51, elapsed: 5 * time.Minute, want: true},
		"same delta, longer check":  {delta: 51, elapsed: 7 * time.Minute, want: false},
		"same delta, shorter check": {delta: 40, elapsed: 3 * time.Minute, want: true},
		"no drops":                  {delta: 0, elapsed: 5 * time.Minute, want: false},
		"counter went down":         {delta: -500, elapsed: 5 * time.Minute, want: false},
		"no time has passed":        {delta: 1, elapsed: 0, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, linkLocal.exceededBy(tc.delta, tc.elapsed))
		})
	}
}

// A steady rate of drops gives the same answer on every check. With the rate
// limiter this replaced, a steady 80 drops per check flipped between exceeding
// and not as its tokens drained and refilled.
func TestEthtoolLinkLocalInsight_SteadyRateIsSteady(t *testing.T) {
	for name, tc := range map[string]struct {
		perCheck int
		want     bool
	}{
		"steady below the threshold": {perCheck: 40, want: false},
		"steady above the threshold": {perCheck: 80, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			stats := ens5Stats(t)
			mockManager := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 100)}
			ethtoolMonitor := makeEthtoolMonitor(mockManager)
			now := time.Now()
			ethtoolMonitor.now = func() time.Time { return now }
			handler := ethtoolTickHandler(context.Background(), ethtoolMonitor, func() (map[string]map[string]int, error) {
				return map[string]map[string]int{"ens5": stats}, nil
			})
			require.NoError(t, handler(now)) // baseline
			for check := range 12 {
				now = now.Add(reasons.AllowanceExceededCheckInterval)
				stats[LinkLocalExceeded] += tc.perCheck
				require.NoError(t, handler(now))
				_, published := mockManager.insights[linkLocalInsight]
				assert.Equal(t, tc.want, published, "check %d", check)
			}
		})
	}
}
