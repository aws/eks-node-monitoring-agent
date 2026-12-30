package networking

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	apiprobe "github.com/aws/eks-node-monitoring-agent/api/probe"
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
	want := apiprobe.Check{
		Transport:       apiprobe.TransportGRPCHealth,
		Address:         "unix:///run/aws-node/ipamd.sock",
		FallbackAddress: "127.0.0.1:50051",
		ReasonOnFail:    "IPAMDNotRunning",
	}
	if live != want {
		t.Errorf("liveness check = %+v, want %+v", live, want)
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

func TestIPAMDProbeSpec_NonAutoSocketUnderHostRoot(t *testing.T) {
	t.Setenv(config.HOST_ROOT_ENV, "/host")
	mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
	spec, _ := mon.ipamdProbeSpec()
	if got := spec.Checks.Liveness.Address; got != "unix:///host/run/aws-node/ipamd.sock" {
		t.Errorf("address = %q, want the socket under the host root", got)
	}
}

// TestIPAMDProbeSpec_ReachesSocketUnderHostRoot builds a host root where
// /var/run is an absolute link to /run, as on Ubuntu, and asks the spec's
// socket for health through the real transport.
func TestIPAMDProbeSpec_ReachesSocketUnderHostRoot(t *testing.T) {
	root, err := os.MkdirTemp("", "hostroot")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err := os.MkdirAll(filepath.Join(root, "run", "aws-node"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "var"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/run", filepath.Join(root, "var", "run")); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(root, "run", "aws-node", "ipamd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	healthpb.RegisterHealthServer(server, health.NewServer())
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	t.Setenv(config.HOST_ROOT_ENV, root)
	spec, _ := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{})).ipamdProbeSpec()
	check := spec.Checks.Liveness
	check.FallbackAddress = ""
	if result := probe.NewGRPCHealthTransport().Do(context.Background(), check); result.Outcome != probe.OutcomeHealthy {
		t.Fatalf("outcome = %q (%s), want Healthy from the socket under the host root", result.Outcome, result.Detail)
	}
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
	unhealthy := probe.Result{Outcome: probe.OutcomeUnhealthy, Detail: "connection refused"}
	healthy := probe.Result{Outcome: probe.OutcomeHealthy}
	for _, tc := range []struct {
		name         string
		cniInstalled bool
		in           probe.Result
		want         probe.Outcome
	}{
		{name: "healthy passes through", cniInstalled: true, in: healthy, want: probe.OutcomeHealthy},
		{name: "a failure with the VPC CNI installed passes through", cniInstalled: true, in: unhealthy, want: probe.OutcomeUnhealthy},
		{name: "VPC CNI removed", cniInstalled: false, in: unhealthy, want: probe.OutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withVPCCNIPod(t, tc.cniInstalled)
			mon := NewNetworkingMonitor(WithRuntimeContext(&config.RuntimeContext{}))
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
