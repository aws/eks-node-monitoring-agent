package networking

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
)

// ~~~~ EFA devices Kubernetes can't allocate (EFADevicesNotAllocatable) ~~~~

// efaResourceName is the extended resource the EFA Kubernetes device plugin
// advertises, and that pods request to use EFA.
const efaResourceName corev1.ResourceName = "vpc.amazonaws.com/efa"

// efaAllocatableShortThreshold is how many consecutive checks must find fewer
// allocatable EFA devices than available ones before EFADevicesNotAllocatable
// is reported, so a device plugin restarting is not reported.
const efaAllocatableShortThreshold = 3

// efaAllocatable is the state reported by EFADevicesNotAllocatable.
type efaAllocatable struct {
	available, allocatable int64
}

// SetNodeReader gives the monitor the name of its node and a client to read
// the node with, for the checks that need the node's status. Checks that need
// them are skipped until it is called.
func (m *NetworkingMonitor) SetNodeReader(nodeName string, kubeClient client.Client) {
	m.nodeName = nodeName
	m.kubeClient = kubeClient
}

// checkEFAAllocatable reports EFADevicesNotAllocatable when the node's
// allocatable vpc.amazonaws.com/efa has stayed below the EFA devices that are
// available on the node, meaning bound to the efa driver with an active port,
// for efaAllocatableShortThreshold consecutive checks. Pods then can't get
// those devices, although the devices are healthy, which is usually the EFA
// device plugin not running or not reporting all of them. Devices that are not
// available are reported by EFARailCountMismatch instead, so they are left out.
//
// Only nodes where the device plugin is expected are checked: nodes whose
// capacity lists vpc.amazonaws.com/efa, which the kubelet adds once the plugin
// registers, and Auto Mode nodes, where the plugin is part of the node. On
// other nodes an allocatable of 0 is how the cluster was set up.
func (m *NetworkingMonitor) checkEFAAllocatable(ctx context.Context, attached, available int, now time.Time) error {
	if m.kubeClient == nil || attached == 0 {
		m.resetEFAAllocatable()
		return nil
	}
	node := &corev1.Node{}
	if err := m.kubeClient.Get(ctx, client.ObjectKey{Name: m.nodeName}, node); err != nil {
		return fmt.Errorf("failed to read the node to check allocatable EFA devices: %w", err)
	}
	_, registered := node.Status.Capacity[efaResourceName]
	if !registered && !slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) {
		m.resetEFAAllocatable()
		return nil
	}
	allocatableQuantity := node.Status.Allocatable[efaResourceName]
	state := efaAllocatable{available: int64(available), allocatable: allocatableQuantity.Value()}
	if state.allocatable >= state.available {
		m.resetEFAAllocatable()
		return nil
	}
	m.efaAllocatableShortChecks++
	if m.efaAllocatableShortChecks < efaAllocatableShortThreshold {
		return nil
	}
	return notifyEFADevices(ctx, m.manager, m.efaAllocatableNotified, state, now,
		reasons.EFADevicesNotAllocatable.
			Builder().
			Message(fmt.Sprintf("%d EFA devices are available on the node, but Kubernetes can allocate only %d %s; check that the EFA device plugin is running", state.available, state.allocatable, efaResourceName)).
			Build(),
	)
}

// resetEFAAllocatable clears the EFADevicesNotAllocatable state once there is
// nothing to report.
func (m *NetworkingMonitor) resetEFAAllocatable() {
	m.efaAllocatableShortChecks = 0
	m.efaAllocatableNotified.Reset()
}
