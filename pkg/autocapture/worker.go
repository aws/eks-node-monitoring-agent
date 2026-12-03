package autocapture

import (
	"context"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
)

// Worker reacts to capture requests from the node exporter. For now it only
// logs what it would capture; collection and upload arrive in a later change.
type Worker struct {
	requests <-chan manager.CaptureRequest
	client   client.Reader
	log      logr.Logger

	// Guard once-only informational logs so repeated requests don't spam.
	loggedOff bool
}

func NewWorker(requests <-chan manager.CaptureRequest, reader client.Reader, log logr.Logger) *Worker {
	return &Worker{
		requests: requests,
		client:   reader,
		log:      log,
	}
}

// Start runs until the context is canceled. It always returns nil: as a
// manager Runnable, a returned error would stop the whole agent, and one
// failed capture must never take monitoring down.
func (w *Worker) Start(ctx context.Context) error {
	w.log.Info("starting auto log capture worker")
	for {
		select {
		case <-ctx.Done():
			return nil
		case req := <-w.requests:
			w.handle(ctx, req)
		}
	}
}

// handle processes one request. Errors are logged and the request dropped:
// there's nothing to retry against, since the next failure sends a fresh one.
func (w *Worker) handle(ctx context.Context, req manager.CaptureRequest) {
	bucket, err := findBucket(ctx, w.client)
	if err != nil {
		w.log.Error(err, "failed to look up the automatic log capture bucket",
			"condition", req.Condition, "reason", req.Reason)
		return
	}
	if bucket == "" {
		if !w.loggedOff {
			w.log.Info("auto log capture is off: the NodeDiagnostic named auto-log-capture does not set spec.autoLogCapture.bucket")
			w.loggedOff = true
		}
		return
	}

	w.log.Info("capture requested",
		"condition", req.Condition, "reason", req.Reason,
		"bucket", bucket)
}
