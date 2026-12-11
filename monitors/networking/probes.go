package networking

import (
	"context"
	"slices"
	"time"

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

// probeSpecs returns the subagent health probes supervised by the networking
// monitor for the current delivery path. Probes replace only agent-mediated
// liveness detection; checkpoint cross-checks and configuration validation
// remain handler-based.
func (m *NetworkingMonitor) probeSpecs() []apiprobe.Spec {
	tags := m.runtimeContext.Tags()
	failureThreshold := 3
	liveness := apiprobe.Check{
		Transport:    apiprobe.TransportSystemdDBus,
		Address:      "ipamd.service",
		ReasonOnFail: "IPAMDNotRunning",
	}
	if !slices.Contains(tags, config.EKSAuto) {
		// Hybrid nodes have no ipamd.
		if slices.Contains(tags, config.Hybrid) {
			return nil
		}
		// The HTTP transport reports connection refused as Unhealthy, so a
		// node running another CNI would raise a false Fatal condition.
		_, installed, err := m.isVPCCNIInstalled()
		if err != nil {
			m.log.Error(err, "Could not check for the VPC CNI, skipping the ipamd probe for now")
			return nil
		}
		if !installed {
			return nil
		}
		// Outside Auto, ipamd runs inside the hostNetwork aws-node pod and has
		// no systemd unit, so it is reached on its introspection port. The
		// env settings response is small and static, and only the status code
		// matters on a probe that runs every interval on every node.
		failureThreshold = nonAutoIPAMDFailureThreshold
		liveness = apiprobe.Check{
			Transport:    apiprobe.TransportHTTPLoopback,
			Address:      ipamd.Address(),
			Path:         "/v1/ipamd-env-settings",
			ReasonOnFail: "IPAMDNotRunning",
		}
	}
	spec := apiprobe.Spec{
		Subsystem: "ipamd",
		Checks:    apiprobe.Checks{Liveness: liveness},
		// Only the failure threshold differs between modes. The interval
		// stays shared so IPAMDNotRunning is evaluated at the same pace
		// however ipamd is reached.
		Interval:         metav1.Duration{Duration: 30 * time.Second},
		FailureThreshold: failureThreshold,
		// Clear the condition only after four healthy checks in a row, so
		// a crash-looping ipamd that passes an occasional check between
		// restarts does not keep resetting Auto Repair's wait.
		RecoveryThreshold: 4,
		// Tolerate ipamd coming up after the monitoring agent during
		// boot: systemd ordering does not sequence the unit on Auto, and
		// the aws-node pod may start after the agent elsewhere.
		StartupGracePeriod: metav1.Duration{Duration: 5 * time.Minute},
	}
	// The override may point off loopback (e.g. a link-local bind), which the
	// probe framework rejects. Skip the probe here so an unsupported address
	// cannot make runner creation fail and stop the agent from starting.
	if err := probe.Validate(spec); err != nil {
		// probeSpecs reruns every retry tick and the address does not change
		// within a process, so one log line is enough.
		if m.unsupportedAddressLogged.CompareAndSwap(false, true) {
			m.log.Error(err, "Skipping the ipamd probe because its address is not supported", "address", liveness.Address, "env", ipamd.EnvIntrospectionAddress)
		}
		return nil
	}
	return []apiprobe.Spec{spec}
}

// startProbes starts the probes that are ready now. On a non-Auto, non-Hybrid
// node the aws-node pod can appear after the agent starts, so the VPC CNI
// check repeats until a probe is returned. Without the retry a late aws-node
// would leave ipamd unwatched until the agent restarts.
func (m *NetworkingMonitor) startProbes(ctx context.Context, retryEvery time.Duration, start func(apiprobe.Spec) error) error {
	specs := m.probeSpecs()
	for _, spec := range specs {
		if err := start(spec); err != nil {
			return err
		}
	}
	tags := m.runtimeContext.Tags()
	if len(specs) > 0 || slices.Contains(tags, config.EKSAuto) || slices.Contains(tags, config.Hybrid) {
		return nil
	}
	// A single goroutine owns the retry, so a probe is never started twice.
	go func() {
		ticker := time.NewTicker(retryEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			specs := m.probeSpecs()
			if len(specs) == 0 {
				continue
			}
			// Only a successful start ends the retry. A failed start may be
			// transient, and abandoning the loop would leave ipamd unwatched
			// until the agent restarts. Returning after success keeps this
			// goroutine the only starter, so no second runner is created.
			started := true
			for _, spec := range specs {
				if err := start(spec); err != nil {
					m.log.Error(err, "Failed to start probe, will retry", "subsystem", spec.Subsystem)
					started = false
					break
				}
			}
			if started {
				return
			}
		}
	}()
	return nil
}
