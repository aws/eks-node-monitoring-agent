package probe

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/probe"
)

// healthServer serves the gRPC health service on listener with the given
// overall status, until the test ends.
func healthServer(t *testing.T, listener net.Listener, status healthpb.HealthCheckResponse_ServingStatus) {
	t.Helper()
	server := grpc.NewServer()
	h := health.NewServer()
	h.SetServingStatus("", status)
	healthpb.RegisterHealthServer(server, h)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
}

// socketPath returns a path for a Unix socket. t.TempDir can exceed the
// 108-byte limit on socket paths.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "grpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "health.sock")
}

func listenUnix(t *testing.T) (net.Listener, string) {
	t.Helper()
	path := socketPath(t)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	return listener, unixScheme + path
}

func listenTCP(t *testing.T) (net.Listener, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener, listener.Addr().String()
}

// closedTCPAddress returns a loopback address with nothing listening.
func closedTCPAddress(t *testing.T) string {
	t.Helper()
	listener, address := listenTCP(t)
	listener.Close()
	return address
}

// neverAnswer accepts connections on listener and never writes to them.
func neverAnswer(t *testing.T, listener net.Listener) {
	t.Helper()
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
}

func grpcCheck(address, fallback string) probe.Check {
	return probe.Check{Transport: probe.TransportGRPCHealth, Address: address, FallbackAddress: fallback}
}

func TestGRPCHealthTransport(t *testing.T) {
	serving, notServing := healthpb.HealthCheckResponse_SERVING, healthpb.HealthCheckResponse_NOT_SERVING
	tests := []struct {
		name        string
		check       func(t *testing.T) probe.Check
		want        Outcome
		wantDetails []string
	}{
		{
			name: "serving over a unix socket",
			check: func(t *testing.T) probe.Check {
				listener, address := listenUnix(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, "")
			},
			want: OutcomeHealthy,
		},
		{
			name: "serving over loopback TCP",
			check: func(t *testing.T) probe.Check {
				listener, address := listenTCP(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, "")
			},
			want: OutcomeHealthy,
		},
		{
			name: "not serving",
			check: func(t *testing.T) probe.Check {
				listener, address := listenUnix(t)
				healthServer(t, listener, notServing)
				return grpcCheck(address, "")
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"NOT_SERVING"},
		},
		{
			name: "no socket file",
			check: func(t *testing.T) probe.Check {
				return grpcCheck(unixScheme+socketPath(t), "")
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"no such file or directory"},
		},
		{
			name: "socket file left behind by a server that exited",
			check: func(t *testing.T) probe.Check {
				listener, address := listenUnix(t)
				listener.(*net.UnixListener).SetUnlinkOnClose(false)
				listener.Close()
				return grpcCheck(address, "")
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"connection refused"},
		},
		{
			name: "nothing listening on TCP",
			check: func(t *testing.T) probe.Check {
				return grpcCheck(closedTCPAddress(t), "")
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"connection refused"},
		},
		{
			name: "server accepts but never answers",
			check: func(t *testing.T) probe.Check {
				listener, address := listenTCP(t)
				neverAnswer(t, listener)
				return grpcCheck(address, "")
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"DeadlineExceeded"},
		},
		{
			name: "fallback serving when nothing is at the address",
			check: func(t *testing.T) probe.Check {
				listener, fallback := listenTCP(t)
				healthServer(t, listener, serving)
				return grpcCheck(unixScheme+socketPath(t), fallback)
			},
			want: OutcomeHealthy,
		},
		{
			name: "fallback serving when the socket file was left behind",
			check: func(t *testing.T) probe.Check {
				primary, address := listenUnix(t)
				primary.(*net.UnixListener).SetUnlinkOnClose(false)
				primary.Close()
				listener, fallback := listenTCP(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, fallback)
			},
			want: OutcomeHealthy,
		},
		{
			name: "fallback not asked when the server at the address is not serving",
			check: func(t *testing.T) probe.Check {
				primary, address := listenUnix(t)
				healthServer(t, primary, notServing)
				listener, fallback := listenTCP(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, fallback)
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"NOT_SERVING"},
		},
		{
			name: "fallback not asked when the server at the address hangs",
			check: func(t *testing.T) probe.Check {
				primary, address := listenUnix(t)
				neverAnswer(t, primary)
				listener, fallback := listenTCP(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, fallback)
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"DeadlineExceeded"},
		},
		{
			name: "fallback not needed",
			check: func(t *testing.T) probe.Check {
				listener, address := listenUnix(t)
				healthServer(t, listener, serving)
				return grpcCheck(address, closedTCPAddress(t))
			},
			want: OutcomeHealthy,
		},
		{
			name: "neither address serving",
			check: func(t *testing.T) probe.Check {
				missing := unixScheme + socketPath(t)
				return grpcCheck(missing, closedTCPAddress(t))
			},
			want:        OutcomeUnhealthy,
			wantDetails: []string{"no such file or directory", "connection refused"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &GRPCHealthTransport{timeout: 500 * time.Millisecond}
			result := transport.Do(context.Background(), tt.check(t))
			if result.Outcome != tt.want {
				t.Fatalf("outcome = %q (%s), want %q", result.Outcome, result.Detail, tt.want)
			}
			for _, want := range tt.wantDetails {
				if !strings.Contains(result.Detail, want) {
					t.Errorf("detail %q should contain %q", result.Detail, want)
				}
			}
		})
	}
}

func TestGRPCHealthTransport_CanceledIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := NewGRPCHealthTransport().Do(ctx, grpcCheck(closedTCPAddress(t), closedTCPAddress(t)))
	if result.Outcome != OutcomeUnknown {
		t.Fatalf("outcome = %q (%s), want Unknown", result.Outcome, result.Detail)
	}
}

// restartableServer serves gRPC health on a Unix socket and can stop and
// start again. While stopped it leaves its socket file behind, as ipamd does
// when it exits.
type restartableServer struct {
	t      *testing.T
	path   string
	server *grpc.Server
}

func (s *restartableServer) start() {
	s.t.Helper()
	os.Remove(s.path)
	listener, err := net.Listen("unix", s.path)
	if err != nil {
		s.t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	s.server = grpc.NewServer()
	healthpb.RegisterHealthServer(s.server, health.NewServer())
	go s.server.Serve(listener)
}

func (s *restartableServer) stop() {
	s.server.Stop()
	s.server = nil
}

// TestGRPCHealthTransport_RunnerAcrossRestarts drives the runner with the
// non-Auto ipamd thresholds against a real server. Each letter of the
// script is one round: + with the server running, - with it stopped.
func TestGRPCHealthTransport_RunnerAcrossRestarts(t *testing.T) {
	srv := &restartableServer{t: t, path: socketPath(t)}
	t.Cleanup(func() {
		if srv.server != nil {
			srv.stop()
		}
	})
	spec := testSpec(false)
	spec.Checks.Liveness = probe.Check{Transport: probe.TransportGRPCHealth, Address: unixScheme + srv.path, FallbackAddress: closedTCPAddress(t), ReasonOnFail: livenessReason}
	spec.FailureThreshold, spec.RecoveryThreshold = 10, 4
	mgr := &fakeManager{}
	r, err := NewRunner(spec, mgr, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	r.transports[probe.TransportGRPCHealth] = &GRPCHealthTransport{timeout: time.Second}
	r.startedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := r.startedAt
	r.now = func() time.Time {
		clock = clock.Add(testInterval)
		return clock
	}

	restarts := strings.Repeat("--"+strings.Repeat("+", 20), 20)
	script := "+++" + restarts + strings.Repeat("-", 10) + "++++"
	for i, state := range script {
		switch running := srv.server != nil; {
		case state == '+' && !running:
			srv.start()
		case state == '-' && running:
			srv.stop()
		}
		mgr.round = i + 1
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatalf("round %d: %v", mgr.round, err)
		}
	}

	outage := 3 + len(restarts) + 10
	var summaries int
	var rest []note
	for _, n := range mgr.notes {
		if n.severity == monitor.SeverityWarning {
			summaries++
		} else {
			rest = append(rest, n)
		}
	}
	want := []note{
		{round: outage, reason: livenessReason, severity: monitor.SeverityFatal},
		{round: outage + 4, reason: livenessReason, severity: monitor.SeverityFatal, resolved: true},
	}
	if summaries != 20 || !slices.Equal(rest, want) {
		t.Errorf("got %d summaries and %+v, want 20 summaries and %+v", summaries, rest, want)
	}
}
