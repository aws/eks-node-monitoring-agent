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
		if err := os.MkdirAll(filepath.Join(dir, "kube-system_aws-node-12345", "aws-vpc-cni-init"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	orig := config.PodLogsDirPath
	config.PodLogsDirPath = dir
	t.Cleanup(func() { config.PodLogsDirPath = orig })
}

func TestProbeSpecs_NonAutoIPAMDLiveness(t *testing.T) {
	withVPCCNIPod(t, true)
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	specs := mon.probeSpecs()
	if len(specs) != 1 {
		t.Fatalf("expected exactly the IPAMD probe, got %+v", specs)
	}
	spec := specs[0]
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

func TestProbeSpecs_NonAutoIntrospectionAddressOverride(t *testing.T) {
	withVPCCNIPod(t, true)
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	t.Run("loopback is used", func(t *testing.T) {
		t.Setenv(ipamd.EnvIntrospectionAddress, "127.0.0.1:12345")
		specs := mon.probeSpecs()
		if len(specs) != 1 || specs[0].Checks.Liveness.Address != "127.0.0.1:12345" {
			t.Fatalf("expected the override address, got %+v", specs)
		}
		if err := probe.Validate(specs[0]); err != nil {
			t.Errorf("spec is invalid: %v", err)
		}
	})
	t.Run("link-local yields no probe", func(t *testing.T) {
		t.Setenv(ipamd.EnvIntrospectionAddress, "169.254.1.1:61679")
		if specs := mon.probeSpecs(); len(specs) != 0 {
			t.Fatalf("expected no probes for a non-loopback address, got %+v", specs)
		}
	})
}

func TestProbeSpecs_NonAutoNoProbeWithoutIPAMD(t *testing.T) {
	t.Run("Hybrid", func(t *testing.T) {
		withVPCCNIPod(t, true)
		rc := &config.RuntimeContext{}
		rc.AddTags(config.Hybrid)
		mon := NewNetworkingMonitor(WithRuntimeContext(rc))
		if specs := mon.probeSpecs(); len(specs) != 0 {
			t.Fatalf("expected no probes on Hybrid, got %+v", specs)
		}
	})
	t.Run("VPCCNINotInstalled", func(t *testing.T) {
		withVPCCNIPod(t, false)
		mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
		if specs := mon.probeSpecs(); len(specs) != 0 {
			t.Fatalf("expected no probes without the VPC CNI, got %+v", specs)
		}
	})
}

func TestProbeSpecs_AutoModeIPAMDLiveness(t *testing.T) {
	rc := &config.RuntimeContext{}
	rc.AddTags(config.EKSAuto)
	mon := NewNetworkingMonitor(WithRuntimeContext(rc))

	specs := mon.probeSpecs()
	if len(specs) != 1 {
		t.Fatalf("expected exactly the IPAMD probe on Auto Mode, got %+v", specs)
	}
	spec := specs[0]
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

	// Every shipped spec must pass the same startup validation the runner
	// applies, including the reason taxonomy lookup.
	if err := probe.Validate(spec); err != nil {
		t.Errorf("shipped probe spec is invalid: %v", err)
	}
}

func TestStartProbes_RetriesUntilVPCCNIAppears(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	orig := config.PodLogsDirPath
	t.Cleanup(func() { config.PodLogsDirPath = orig })
	// An unreadable logs dir is an error, which must be retried, not final.
	config.PodLogsDirPath = dir
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var started atomic.Int32
	if err := mon.startProbes(ctx, 10*time.Millisecond, func(apiprobe.Spec) error {
		started.Add(1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if started.Load() != 0 {
		t.Fatal("probe started before the VPC CNI appeared")
	}
	if err := os.MkdirAll(filepath.Join(dir, "kube-system_aws-node-1", "aws-vpc-cni-init"), 0755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for started.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := started.Load(); got != 1 {
		t.Fatalf("expected the probe to start exactly once, got %d", got)
	}
}

func TestProbeSpecs_UnsupportedAddressLoggedOnce(t *testing.T) {
	withVPCCNIPod(t, true)
	t.Setenv(ipamd.EnvIntrospectionAddress, "169.254.1.1:61679")
	sink := &countingSink{}
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	mon.log = logr.New(sink)
	for i := 0; i < 3; i++ {
		if specs := mon.probeSpecs(); len(specs) != 0 {
			t.Fatalf("expected no probes, got %+v", specs)
		}
	}
	if got := sink.errors.Load(); got != 1 {
		t.Fatalf("expected one error log across repeated calls, got %d", got)
	}
}

func TestStartProbes_RetriesAfterStartError(t *testing.T) {
	withVPCCNIPod(t, false)
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts atomic.Int32
	if err := mon.startProbes(ctx, 10*time.Millisecond, func(apiprobe.Spec) error {
		if attempts.Add(1) < 3 {
			return errors.New("runner failed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The VPC CNI appears after the first start so the retry loop owns the start.
	if err := os.MkdirAll(filepath.Join(config.PodLogsDirPath, "kube-system_aws-node-1", "aws-vpc-cni-init"), 0755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for attempts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// After the successful third attempt the loop must stop.
	time.Sleep(60 * time.Millisecond)
	if got := attempts.Load(); got != 3 {
		t.Fatalf("expected 2 failed starts then 1 success and no more, got %d attempts", got)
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
