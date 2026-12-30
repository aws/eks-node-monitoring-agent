package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/aws/eks-node-monitoring-agent/api/probe"
)

const (
	// grpcCheckTimeout bounds the health call to one address.
	grpcCheckTimeout = 5 * time.Second
	unixScheme       = "unix://"
)

// GRPCHealthTransport executes checks as calls to the standard gRPC health
// service. The server at the check's address reporting SERVING is healthy.
// The fallback address is asked only when nothing listens at the address, so
// a server there that hangs or is not serving stays unhealthy. Anything other
// than SERVING, including nothing listening or a call that times out, is
// unhealthy.
type GRPCHealthTransport struct {
	timeout time.Duration
}

// NewGRPCHealthTransport returns a gRPC health transport with a bounded
// per-address timeout.
func NewGRPCHealthTransport() *GRPCHealthTransport {
	return &GRPCHealthTransport{timeout: grpcCheckTimeout}
}

func (t *GRPCHealthTransport) Do(ctx context.Context, check probe.Check) Result {
	detail, healthy, nothingListening := t.serving(ctx, check.Address)
	if nothingListening && check.FallbackAddress != "" && ctx.Err() == nil {
		fallbackDetail, fallbackHealthy, _ := t.serving(ctx, check.FallbackAddress)
		healthy = fallbackHealthy
		detail += "; " + fallbackDetail
	}
	switch {
	case healthy:
		return Result{Outcome: OutcomeHealthy}
	case ctx.Err() != nil:
		return Result{Outcome: OutcomeUnknown, Detail: fmt.Sprintf("check canceled: %v", ctx.Err())}
	}
	return Result{Outcome: OutcomeUnhealthy, Detail: detail}
}

// serving asks the server at address for its overall health. When it is not
// serving, it returns why, and whether that is because nothing listens there.
func (t *GRPCHealthTransport) serving(ctx context.Context, address string) (detail string, healthy, nothingListening bool) {
	network, dialAddress := "tcp", address
	if path, ok := strings.CutPrefix(address, unixScheme); ok {
		network, dialAddress = "unix", path
	}
	var mu sync.Mutex
	var dialErr error
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, dialAddress)
		mu.Lock()
		dialErr = err
		mu.Unlock()
		return conn, err
	}
	conn, err := grpc.NewClient("passthrough:///localhost",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dial))
	if err != nil {
		return fmt.Sprintf("%s: %v", address, err), false, false
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		mu.Lock()
		defer mu.Unlock()
		absent := errors.Is(dialErr, syscall.ENOENT) || errors.Is(dialErr, syscall.ECONNREFUSED)
		return fmt.Sprintf("%s: %v", address, err), false, absent
	}
	if status := resp.GetStatus(); status != healthpb.HealthCheckResponse_SERVING {
		return fmt.Sprintf("%s: %s", address, status), false, false
	}
	return "", true, false
}
