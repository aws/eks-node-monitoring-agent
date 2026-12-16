package networking

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
)

const efaTestNodeName = "ip-10-0-0-1.us-west-2.compute.internal"

// efaTestNode returns a node whose capacity and allocatable list
// vpc.amazonaws.com/efa, or leave it out when capacity is negative, as on a
// node where the EFA device plugin never registered.
func efaTestNode(capacity, allocatable int64) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: efaTestNodeName}}
	if capacity >= 0 {
		node.Status.Capacity = corev1.ResourceList{efaResourceName: *resource.NewQuantity(capacity, resource.DecimalSI)}
		node.Status.Allocatable = corev1.ResourceList{efaResourceName: *resource.NewQuantity(allocatable, resource.DecimalSI)}
	}
	return node
}

func TestEFAAllocatableCheck(t *testing.T) {
	drain := func(mgr *mockManager) []monitor.Condition {
		var got []monitor.Condition
		for len(mgr.res) > 0 {
			got = append(got, <-mgr.res)
		}
		return got
	}
	newMonitor := func(autoMode bool, node *corev1.Node) (*NetworkingMonitor, *mockManager) {
		mon, mgr := newEFATestMonitor(autoMode)
		mon.SetNodeReader(efaTestNodeName, fake.NewClientBuilder().WithObjects(node).Build())
		return mon, mgr
	}
	// checkTimes runs the check n times with the same counts.
	checkTimes := func(t *testing.T, mon *NetworkingMonitor, n, attached, available int, now time.Time) {
		t.Helper()
		for i := 0; i < n; i++ {
			require.NoError(t, mon.checkEFAAllocatable(context.TODO(), attached, available, now))
		}
	}

	t.Run("ReportsDevicePluginNotReportingAfterConsecutiveChecks", func(t *testing.T) {
		// the plugin registered once, then stopped reporting devices.
		mon, mgr := newMonitor(false, efaTestNode(32, 0))
		now := time.Now()
		checkTimes(t, mon, efaAllocatableShortThreshold-1, 32, 32, now)
		assert.Empty(t, drain(mgr), "should wait for consecutive checks")
		checkTimes(t, mon, 1, 32, 32, now)
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "EFADevicesNotAllocatable", got[0].Reason)
		assert.Equal(t, monitor.SeverityWarning, got[0].Severity)
		assert.Equal(t, "32 EFA devices are available on the node, but Kubernetes can allocate only 0 vpc.amazonaws.com/efa; check that the EFA device plugin is running", got[0].Message)
	})

	t.Run("ReportsPartialAllocatable", func(t *testing.T) {
		mon, mgr := newMonitor(false, efaTestNode(32, 16))
		checkTimes(t, mon, efaAllocatableShortThreshold, 32, 32, time.Now())
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Message, "can allocate only 16")
	})

	t.Run("ReportsOnAutoModeWithoutRegistration", func(t *testing.T) {
		// the plugin is part of Auto Mode nodes, so it is expected even if it
		// never registered.
		mon, mgr := newMonitor(true, efaTestNode(-1, 0))
		checkTimes(t, mon, efaAllocatableShortThreshold, 1, 1, time.Now())
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Message, "1 EFA devices are available on the node, but Kubernetes can allocate only 0")
	})

	for _, healthy := range []struct {
		name            string
		autoMode        bool
		node            *corev1.Node
		attached, avail int
	}{
		{name: "AllocatableMatchesAvailable", node: efaTestNode(32, 32), attached: 32, avail: 32},
		{name: "AllocatableAboveAvailable", node: efaTestNode(32, 32), attached: 32, avail: 31},
		// a device that isn't available is EFARailCountMismatch's to report.
		{name: "UnavailableDeviceNotCounted", node: efaTestNode(32, 31), attached: 32, avail: 31},
		{name: "DevicePluginNeverRegistered", node: efaTestNode(-1, 0), attached: 32, avail: 32},
		{name: "NoEFAAttached", node: efaTestNode(-1, 0), attached: 0, avail: 0},
		{name: "NoEFAAttachedOnAutoMode", autoMode: true, node: efaTestNode(-1, 0), attached: 0, avail: 0},
	} {
		t.Run("DoesNotReport"+healthy.name, func(t *testing.T) {
			mon, mgr := newMonitor(healthy.autoMode, healthy.node)
			checkTimes(t, mon, efaAllocatableShortThreshold+2, healthy.attached, healthy.avail, time.Now())
			assert.Empty(t, drain(mgr))
		})
	}

	t.Run("SkipsWithoutNodeReader", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(true)
		checkTimes(t, mon, efaAllocatableShortThreshold+2, 32, 32, time.Now())
		assert.Empty(t, drain(mgr))
	})

	t.Run("RecoveryRestartsTheCount", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		node := efaTestNode(32, 0)
		kubeClient := fake.NewClientBuilder().WithObjects(node).Build()
		mon.SetNodeReader(efaTestNodeName, kubeClient)
		now := time.Now()
		checkTimes(t, mon, efaAllocatableShortThreshold-1, 32, 32, now)

		node.Status.Allocatable[efaResourceName] = *resource.NewQuantity(32, resource.DecimalSI)
		require.NoError(t, kubeClient.Status().Update(context.TODO(), node))
		checkTimes(t, mon, 1, 32, 32, now)

		node.Status.Allocatable[efaResourceName] = *resource.NewQuantity(0, resource.DecimalSI)
		require.NoError(t, kubeClient.Status().Update(context.TODO(), node))
		checkTimes(t, mon, efaAllocatableShortThreshold-1, 32, 32, now)
		assert.Empty(t, drain(mgr), "a plugin that recovered should need consecutive checks again")
	})

	t.Run("RateLimitsUnchangedReport", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		node := efaTestNode(32, 0)
		kubeClient := fake.NewClientBuilder().WithObjects(node).Build()
		mon.SetNodeReader(efaTestNodeName, kubeClient)
		now := time.Now()
		checkTimes(t, mon, efaAllocatableShortThreshold, 32, 32, now)
		require.Len(t, drain(mgr), 1)

		now = now.Add(5 * time.Minute)
		checkTimes(t, mon, 1, 32, 32, now)
		assert.Empty(t, drain(mgr), "an unchanged report should wait for the re-notify interval")

		node.Status.Allocatable[efaResourceName] = *resource.NewQuantity(16, resource.DecimalSI)
		require.NoError(t, kubeClient.Status().Update(context.TODO(), node))
		checkTimes(t, mon, 1, 32, 32, now)
		got := drain(mgr)
		require.Len(t, got, 1, "a change in the counts should be reported right away")
		assert.Contains(t, got[0].Message, "can allocate only 16")

		now = now.Add(efaReNotifyInterval)
		checkTimes(t, mon, 1, 32, 32, now)
		assert.Len(t, drain(mgr), 1, "an unchanged report should be sent again after the re-notify interval")
	})

	t.Run("ReturnsNodeReadErrors", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		mon.SetNodeReader(efaTestNodeName, fake.NewClientBuilder().
			WithObjects(efaTestNode(32, 0)).
			WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("apiserver unavailable")
			}}).Build())
		for i := 0; i < efaAllocatableShortThreshold+1; i++ {
			assert.ErrorContains(t, mon.checkEFAAllocatable(context.TODO(), 32, 32, time.Now()), "failed to read the node")
		}
		assert.Empty(t, drain(mgr), "a node that can't be read should not be reported")
	})

	t.Run("RetriesAfterFailedNotify", func(t *testing.T) {
		mon, _ := newMonitor(false, efaTestNode(32, 0))
		failing := &failingNotifyManager{}
		mon.manager = failing
		now := time.Now()
		checkTimes(t, mon, efaAllocatableShortThreshold-1, 32, 32, now)
		require.Error(t, mon.checkEFAAllocatable(context.TODO(), 32, 32, now))

		mgr := &mockManager{res: make(chan monitor.Condition, 1)}
		mon.manager = mgr
		checkTimes(t, mon, 1, 32, 32, now)
		assert.Len(t, drain(mgr), 1, "a failed Notify should be retried on the next check")
	})
}

func TestSetNodeReaderInterface(t *testing.T) {
	// main.go gives the node name and client to monitors through this
	// interface, so the networking monitor must keep satisfying it.
	type nodeReaderConfigurable interface {
		SetNodeReader(string, client.Client)
	}
	var mon monitor.Monitor = NewNetworkingMonitor()
	_, ok := mon.(nodeReaderConfigurable)
	assert.True(t, ok)
}
