package probe

import (
	"context"
	"fmt"
	"strings"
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
// service. The server reporting SERVING at the check's address, or else at
// its fallback address, is healthy. Anything else, including nothing
// listening or a call that times out, is unhealthy.
type GRPCHealthTransport struct {
	timeout time.Duration
}

// NewGRPCHealthTransport returns a gRPC health transport with a bounded
// per-address timeout.
func NewGRPCHealthTransport() *GRPCHealthTransport {
	return &GRPCHealthTransport{timeout: grpcCheckTimeout}
}

func (t *GRPCHealthTransport) Do(ctx context.Context, check probe.Check) Result {
	detail, healthy := t.serving(ctx, check.Address)
	if !healthy && check.FallbackAddress != "" && ctx.Err() == nil {
		fallbackDetail, fallbackHealthy := t.serving(ctx, check.FallbackAddress)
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

// serving asks the server at address for its overall health, and returns
// why it is not serving when it is not.
func (t *GRPCHealthTransport) serving(ctx context.Context, address string) (string, bool) {
	target := address
	if !strings.HasPrefix(address, unixScheme) {
		target = "passthrough:///" + address
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Sprintf("%s: %v", address, err), false
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	resp, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		return fmt.Sprintf("%s: %v", address, err), false
	}
	if status := resp.GetStatus(); status != healthpb.HealthCheckResponse_SERVING {
		return fmt.Sprintf("%s: %s", address, status), false
	}
	return "", true
}
