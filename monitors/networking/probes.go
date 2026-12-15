package networking

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiprobe "github.com/aws/eks-node-monitoring-agent/api/probe"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/ipamd"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/probe"
)

// nonAutoIPAMDFailureThreshold is longer than the Auto value because outside
// Auto ipamd restarts together with its aws-node pod on every add-on upgrade.
// The earlier non-Auto check tolerated a restart of 5 to 10 minutes. 10 checks
// at the 30s interval match that tolerance, so a normal restart is not
// expected to raise a Fatal.
const nonAutoIPAMDFailureThreshold = 10

// vpcCNIRetryPeriod is how often a non-Auto node checks for a VPC CNI that has
// not started yet.
const vpcCNIRetryPeriod = 5 * time.Minute

// ipamdProbeSpec returns the ipamd liveness probe for this node, and false on
// nodes that have no ipamd.
func (m *NetworkingMonitor) ipamdProbeSpec() (apiprobe.Spec, bool) {
	tags := m.runtimeContext.Tags()
	liveness := apiprobe.Check{
		Transport:    apiprobe.TransportSystemdDBus,
		Address:      "ipamd.service",
		ReasonOnFail: "IPAMDNotRunning",
	}
	failureThreshold := 3
	if !slices.Contains(tags, config.EKSAuto) {
		if slices.Contains(tags, config.Hybrid) {
			return apiprobe.Spec{}, false
		}
		// Outside Auto, ipamd runs in the hostNetwork aws-node pod with no
		// systemd unit, so it is reached on its introspection port.
		liveness = apiprobe.Check{
			Transport:    apiprobe.TransportHTTPLoopback,
			Address:      ipamd.Address(),
			Path:         "/v1/ipamd-env-settings",
			ReasonOnFail: "IPAMDNotRunning",
		}
		failureThreshold = nonAutoIPAMDFailureThreshold
	}
	return apiprobe.Spec{
		Subsystem:        "ipamd",
		Checks:           apiprobe.Checks{Liveness: liveness},
		Interval:         metav1.Duration{Duration: 30 * time.Second},
		FailureThreshold: failureThreshold,
		// Clear the condition only after four healthy checks in a row, so
		// a crash-looping ipamd that passes an occasional check between
		// restarts does not keep resetting Auto Repair's wait.
		RecoveryThreshold: 4,
		// Tolerate ipamd coming up after the monitoring agent during boot.
		StartupGracePeriod: metav1.Duration{Duration: 5 * time.Minute},
	}, true
}

// vpcCNIInstalled reports whether the VPC CNI is on this node. On a node
// running another CNI the HTTP probe would read connection refused as a dead
// ipamd.
func (m *NetworkingMonitor) vpcCNIInstalled() bool {
	_, installed, err := m.isVPCCNIInstalled()
	if err != nil {
		if m.vpcCNICheckFailing.CompareAndSwap(false, true) {
			m.log.Error(err, "Could not check for the VPC CNI, will retry")
		}
		return false
	}
	if m.vpcCNICheckFailing.CompareAndSwap(true, false) {
		m.log.Info("VPC CNI check is working again")
	}
	return installed
}

// ipamdResultFilter turns a closed introspection port into Unknown when ipamd
// is not the cause: the VPC CNI was removed, or ipamd is running with its
// introspection server off or moved (DISABLE_INTROSPECTION or
// INTROSPECTION_BIND_ADDRESS on aws-node).
func (m *NetworkingMonitor) ipamdResultFilter(_ context.Context, _ apiprobe.Check, result probe.Result) probe.Result {
	if result.Outcome != probe.OutcomeUnhealthy || !result.Refused {
		return result
	}
	if !m.vpcCNIInstalled() {
		return probe.Result{Outcome: probe.OutcomeUnknown, Detail: "the VPC CNI is not installed or could not be checked"}
	}
	running, err := m.ipamdRunning()
	if err != nil {
		return probe.Result{Outcome: probe.OutcomeUnknown, Detail: fmt.Sprintf("checking for the ipamd process: %v", err)}
	}
	if running {
		return probe.Result{Outcome: probe.OutcomeUnknown, Detail: "ipamd is running but its introspection port is not answering; introspection may be disabled or moved on aws-node"}
	}
	return result
}

func ipamdProcessRunning() (bool, error) {
	procs, err := process.Processes()
	if err != nil {
		return false, err
	}
	for _, proc := range procs {
		if name, _ := proc.Name(); strings.Contains(name, "aws-k8s-agent") {
			return true, nil
		}
	}
	return false, nil
}

// waitForVPCCNI checks for the VPC CNI every interval until it is found, and
// returns false if ctx ends first. aws-node can start after this agent.
func (m *NetworkingMonitor) waitForVPCCNI(ctx context.Context, every time.Duration) bool {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		if m.vpcCNIInstalled() {
			return true
		}
	}
}
