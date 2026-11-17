package insights

import (
	"bytes"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
)

const testMonitor = "test-monitor"

var linkLocal = monitor.Insight{Type: "NetworkAllowanceExceeded", Reason: "LinkLocal"}

// exposition gathers the active insights as the text exposition format.
func exposition(t *testing.T, active *Active) string {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	require.NoError(t, registry.Register(active))
	families, err := registry.Gather()
	require.NoError(t, err)
	var buf bytes.Buffer
	for _, family := range families {
		require.NoError(t, expfmt.NewEncoder(&buf, expfmt.NewFormat(expfmt.TypeTextPlain)).Encode(family))
	}
	return buf.String()
}

func TestActive_Set(t *testing.T) {
	active := New()
	assert.Empty(t, exposition(t, active), "no insights, no series")

	active.Set(testMonitor, linkLocal, true)
	assert.Equal(t, `# HELP eks_insight An insight was detected. Only present while the insight is active.
# TYPE eks_insight gauge
eks_insight{reason="LinkLocal",type="NetworkAllowanceExceeded"} 1
`, exposition(t, active))

	active.Set(testMonitor, linkLocal, true)
	assert.Contains(t, exposition(t, active), `eks_insight{reason="LinkLocal",type="NetworkAllowanceExceeded"} 1`,
		"setting an active insight again is a no-op")

	active.Set(testMonitor, linkLocal, false)
	assert.Empty(t, exposition(t, active), "a cleared insight has its series removed, not set to 0")

	active.Set(testMonitor, linkLocal, false)
	assert.Empty(t, exposition(t, active), "clearing an inactive insight is a no-op")
}

func TestActive_Set_OtherInsightsUntouched(t *testing.T) {
	active := New()
	active.Set(testMonitor, linkLocal, true)
	active.Set(testMonitor, monitor.Insight{Type: "KernelReady", Reason: "Panic"}, true)
	// another reason of the same type, and another type, are both left alone
	active.Set(testMonitor, monitor.Insight{Type: linkLocal.Type, Reason: "BandwidthOut"}, false)
	active.Set(testMonitor, monitor.Insight{Type: "StorageReady", Reason: "IOError"}, false)

	assert.Equal(t, `# HELP eks_insight An insight was detected. Only present while the insight is active.
# TYPE eks_insight gauge
eks_insight{reason="LinkLocal",type="NetworkAllowanceExceeded"} 1
eks_insight{reason="Panic",type="KernelReady"} 1
`, exposition(t, active))
}

func TestActive_Set_SameInsightFromTwoMonitors(t *testing.T) {
	active := New()
	active.Set("monitor-a", linkLocal, true)
	active.Set("monitor-b", linkLocal, true)
	assert.Equal(t, `# HELP eks_insight An insight was detected. Only present while the insight is active.
# TYPE eks_insight gauge
eks_insight{reason="LinkLocal",type="NetworkAllowanceExceeded"} 1
`, exposition(t, active), "the same insight from two monitors is one series, not a duplicate the registry rejects")

	active.Set("monitor-a", linkLocal, false)
	assert.Contains(t, exposition(t, active), `reason="LinkLocal"`,
		"one monitor clearing it leaves it published while the other still reports it")

	active.Set("monitor-b", linkLocal, false)
	assert.Empty(t, exposition(t, active))
}
