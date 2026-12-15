package autocapture

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
)

// defaultCooldown keeps a flapping condition from uploading a bundle per flip.
const defaultCooldown = 30 * time.Minute

// Worker reacts to capture requests from the node exporter. For now it only
// logs what it would capture; collection and upload arrive in a later change.
type Worker struct {
	requests <-chan manager.CaptureRequest
	client   client.Reader
	log      logr.Logger

	// Guard once-only informational logs so repeated requests don't spam.
	loggedOff bool

	cooldown time.Duration
	now      func() time.Time
	// cooldownFile is where lastCapture is saved. Empty means do not persist.
	cooldownFile string
	// Saved to disk because a capture can itself kill NMA (OOM kill, collector
	// panic): with an in-memory map the restarted worker would start empty and
	// run the same capture again after every restart.
	// No lock needed: only handle touches the map, on Start's one goroutine.
	lastCapture map[corev1.NodeConditionType]time.Time
}

func NewWorker(requests <-chan manager.CaptureRequest, reader client.Reader, cooldownFile string, log logr.Logger) *Worker {
	w := &Worker{
		requests:    requests,
		client:      reader,
		log:         log,
		cooldown:    defaultCooldown,
		now:         time.Now,
		lastCapture: make(map[corev1.NodeConditionType]time.Time),

		cooldownFile: cooldownFile,
	}
	if cooldownFile != "" {
		w.lastCapture = loadCooldowns(cooldownFile, w.now(), w.cooldown, log)
	}
	return w
}

// persistCooldowns saves lastCapture. A failed write is logged and ignored: it
// must never block or crash the capture.
func (w *Worker) persistCooldowns() {
	if w.cooldownFile == "" {
		return
	}
	if err := saveCooldowns(w.cooldownFile, w.lastCapture); err != nil {
		w.log.Error(err, "failed to save the auto log capture cooldown file", "path", w.cooldownFile)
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

	// Checked only after a bucket is found, so an off worker never burns the
	// cooldown window on a request it couldn't have acted on anyway.
	now := w.now()
	if last, ok := w.lastCapture[req.Condition]; ok {
		if remaining := w.cooldown - now.Sub(last); remaining > 0 {
			w.log.V(1).Info("capture skipped: cooldown active",
				"condition", req.Condition, "remaining", remaining)
			return
		}
	}
	w.lastCapture[req.Condition] = now
	w.persistCooldowns()

	w.log.Info("capture requested",
		"condition", req.Condition, "reason", req.Reason,
		"bucket", bucket)
}
