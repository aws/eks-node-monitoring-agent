package networking

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"

	apiprobe "github.com/aws/eks-node-monitoring-agent/api/probe"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/ipamd"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/probe"
)

// withVPCCNIPod points the pod logs directory at a temp dir, with an aws-node
// pod when installed is set.
func withVPCCNIPod(t *testing.T, installed bool) {
	t.Helper()
	dir := t.TempDir()
	if installed {
		addVPCCNIPod(t, dir)
	}
	orig := config.PodLogsDirPath
	config.PodLogsDirPath = dir
	t.Cleanup(func() { config.PodLogsDirPath = orig })
}

func addVPCCNIPod(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "kube-system_aws-node-12345", "aws-vpc-cni-init"), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestIPAMDProbeSpec_NonAuto(t *testing.T) {
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	spec, ok := mon.ipamdProbeSpec()
	if !ok {
		t.Fatal("expected the IPAMD probe")
	}
	live := spec.Checks.Liveness
	if spec.Subsystem != "ipamd" || live.ReasonOnFail != "IPAMDNotRunning" {
		t.Errorf("unexpected identity: %+v", spec)
	}
	if live.Transport != apiprobe.TransportHTTPLoopback || live.Address != "localhost:61679" || live.Path != "/v1/ipamd-env-settings" {
		t.Errorf("unexpected liveness check: %+v", live)
	}
	// The failure threshold intentionally differs from Auto Mode, where ipamd
	// is a systemd unit that rarely restarts. Do not set the two equal.
	if spec.Interval.Duration != 30*time.Second || spec.FailureThreshold != nonAutoIPAMDFailureThreshold ||
		spec.RecoveryThreshold != 4 || spec.StartupGracePeriod.Duration != 5*time.Minute {
		t.Errorf("unexpected timing: %+v", spec)
	}
	if err := probe.Validate(spec); err != nil {
		t.Errorf("shipped probe spec is invalid: %v", err)
	}
}

func TestIPAMDProbeSpec_NonAutoIntrospectionAddressOverride(t *testing.T) {
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	t.Run("loopback is used", func(t *testing.T) {
		t.Setenv(ipamd.EnvIntrospectionAddress, "127.0.0.1:12345")
		spec, ok := mon.ipamdProbeSpec()
		if !ok || spec.Checks.Liveness.Address != "127.0.0.1:12345" {
			t.Fatalf("expected the override address, got %+v", spec)
		}
		if err := probe.Validate(spec); err != nil {
			t.Errorf("spec is invalid: %v", err)
		}
	})
	t.Run("link-local fails validation", func(t *testing.T) {
		t.Setenv(ipamd.EnvIntrospectionAddress, "169.254.1.1:61679")
		spec, ok := mon.ipamdProbeSpec()
		if !ok {
			t.Fatal("expected a spec")
		}
		if err := probe.Validate(spec); err == nil {
			t.Fatal("expected a non-loopback address to fail validation, so Register skips the probe")
		}
	})
}

func TestIPAMDProbeSpec_NoProbeOnHybrid(t *testing.T) {
	rc := &config.RuntimeContext{}
	rc.AddTags(config.Hybrid)
	mon := NewNetworkingMonitor(WithRuntimeContext(rc))
	if spec, ok := mon.ipamdProbeSpec(); ok {
		t.Fatalf("expected no probe on Hybrid, got %+v", spec)
	}
}

func TestIPAMDProbeSpec_AutoMode(t *testing.T) {
	rc := &config.RuntimeContext{}
	rc.AddTags(config.EKSAuto)
	mon := NewNetworkingMonitor(WithRuntimeContext(rc))

	spec, ok := mon.ipamdProbeSpec()
	if !ok {
		t.Fatal("expected the IPAMD probe on Auto Mode")
	}
	if spec.Subsystem != "ipamd" || spec.Checks.Liveness.ReasonOnFail != "IPAMDNotRunning" {
		t.Errorf("unexpected identity: %+v", spec)
	}
	if spec.Checks.Liveness.Transport != apiprobe.TransportSystemdDBus || spec.Checks.Liveness.Address != "ipamd.service" {
		t.Errorf("unexpected liveness check: %+v", spec.Checks.Liveness)
	}
	// Auto Mode keeps the shorter threshold on purpose: ipamd is a systemd
	// unit there and rarely restarts, so a real outage should surface fast.
	if spec.Interval.Duration != 30*time.Second || spec.FailureThreshold != 3 ||
		spec.RecoveryThreshold != 4 || spec.StartupGracePeriod.Duration != 5*time.Minute {
		t.Errorf("unexpected timing: %+v", spec)
	}
	if err := probe.Validate(spec); err != nil {
		t.Errorf("shipped probe spec is invalid: %v", err)
	}
}

func TestVPCCNIInstalled(t *testing.T) {
	for _, installed := range []bool{true, false} {
		withVPCCNIPod(t, installed)
		mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
		if got := mon.vpcCNIInstalled(); got != installed {
			t.Errorf("vpcCNIInstalled() = %v, want %v", got, installed)
		}
	}
}

func TestWaitForVPCCNI(t *testing.T) {
	t.Run("retries until aws-node appears", func(t *testing.T) {
		// An unreadable logs dir is an error, which must be retried, not final.
		dir := filepath.Join(t.TempDir(), "absent")
		orig := config.PodLogsDirPath
		config.PodLogsDirPath = dir
		t.Cleanup(func() { config.PodLogsDirPath = orig })
		mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))

		found := make(chan bool, 1)
		go func() { found <- mon.waitForVPCCNI(context.Background(), 10*time.Millisecond) }()
		select {
		case <-found:
			t.Fatal("returned before the VPC CNI appeared")
		case <-time.After(50 * time.Millisecond):
		}
		addVPCCNIPod(t, dir)
		select {
		case ok := <-found:
			if !ok {
				t.Fatal("expected the VPC CNI to be found")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("did not find the VPC CNI after it appeared")
		}
	})
	t.Run("stops when the context ends", func(t *testing.T) {
		withVPCCNIPod(t, false)
		mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if mon.waitForVPCCNI(ctx, 10*time.Millisecond) {
			t.Fatal("expected false without the VPC CNI")
		}
	})
}

func TestIPAMDResultFilter(t *testing.T) {
	refused := probe.Result{Outcome: probe.OutcomeUnhealthy, Detail: "connection refused", Refused: true}
	answered := probe.Result{Outcome: probe.OutcomeUnhealthy, Detail: "500 Internal Server Error"}
	healthy := probe.Result{Outcome: probe.OutcomeHealthy}
	for _, tc := range []struct {
		name         string
		cniInstalled bool
		running      bool
		runningErr   error
		in           probe.Result
		want         probe.Outcome
	}{
		{name: "healthy passes through", cniInstalled: true, in: healthy, want: probe.OutcomeHealthy},
		{name: "an error response passes through", cniInstalled: true, running: true, in: answered, want: probe.OutcomeUnhealthy},
		{name: "VPC CNI removed", cniInstalled: false, in: refused, want: probe.OutcomeUnknown},
		{name: "introspection off or moved", cniInstalled: true, running: true, in: refused, want: probe.OutcomeUnknown},
		{name: "ipamd not running", cniInstalled: true, running: false, in: refused, want: probe.OutcomeUnhealthy},
		{name: "process check fails", cniInstalled: true, runningErr: errors.New("no /proc"), in: refused, want: probe.OutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withVPCCNIPod(t, tc.cniInstalled)
			mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
			mon.ipamdRunning = func() (bool, error) { return tc.running, tc.runningErr }
			got := mon.ipamdResultFilter(context.Background(), apiprobe.Check{}, tc.in)
			if got.Outcome != tc.want {
				t.Errorf("outcome = %q (%s), want %q", got.Outcome, got.Detail, tc.want)
			}
		})
	}
}

func TestVPCCNIInstalled_LogsCheckErrorOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	orig := config.PodLogsDirPath
	config.PodLogsDirPath = dir
	t.Cleanup(func() { config.PodLogsDirPath = orig })
	sink := &countingSink{}
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	mon.log = logr.New(sink)

	for i := 0; i < 3; i++ {
		mon.vpcCNIInstalled()
	}
	if got := sink.errors.Load(); got != 1 {
		t.Fatalf("expected one error log across repeated failures, got %d", got)
	}
	addVPCCNIPod(t, dir)
	if !mon.vpcCNIInstalled() {
		t.Fatal("expected the VPC CNI to be found")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	mon.vpcCNIInstalled()
	if got := sink.errors.Load(); got != 2 {
		t.Fatalf("expected a new error log after the check recovered and failed again, got %d", got)
	}
}

// countingSink counts Error calls so tests can assert log volume.
type countingSink struct{ errors atomic.Int32 }

func (s *countingSink) Init(logr.RuntimeInfo)          {}
func (s *countingSink) Enabled(int) bool               { return true }
func (s *countingSink) Info(int, string, ...any)       {}
func (s *countingSink) Error(error, string, ...any)    { s.errors.Add(1) }
func (s *countingSink) WithValues(...any) logr.LogSink { return s }
func (s *countingSink) WithName(string) logr.LogSink   { return s }
