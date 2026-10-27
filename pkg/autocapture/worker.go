package autocapture

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/internal/version"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/captureguard"
)

// defaultCooldown keeps a flapping condition from uploading a bundle per flip.
const defaultCooldown = 30 * time.Minute

// defaultCaptureTimeout only bounds a stuck or very large capture.
const defaultCaptureTimeout = 10 * time.Minute

// Worker collects logs for capture requests from the node exporter.
type Worker struct {
	requests <-chan manager.CaptureRequest
	client   client.Reader
	nodeName string
	log      logr.Logger

	// guard is shared with the NodeDiagnostic controller so the two never
	// collect at once on an already-unhealthy node.
	guard *captureguard.Guard

	// Guard once-only informational logs so repeated requests don't spam.
	loggedOff bool

	cooldown time.Duration
	now      func() time.Time

	// A field so tests can use a short timeout.
	captureTimeout time.Duration
	// cooldownFile is where lastCapture is saved. Empty means do not persist.
	cooldownFile string
	// Saved to disk because a capture can itself kill NMA (OOM kill, collector
	// panic): with an in-memory map the restarted worker would start empty and
	// run the same capture again after every restart.
	// No lock needed: only handle touches the map, on Start's one goroutine.
	lastCapture map[corev1.NodeConditionType]time.Time

	stepRoot     string
	cleanupEvery time.Duration

	// A field so tests can fake it.
	collect func(ctx context.Context, categories []v1alpha1.LogCategory, trigger Trigger, handle StepFunc) (Summary, error)
}

func NewWorker(requests <-chan manager.CaptureRequest, reader client.Reader, runtimeContext *config.RuntimeContext, guard *captureguard.Guard, nodeName string, cooldownFile string, log logr.Logger) *Worker {
	w := &Worker{
		requests:       requests,
		client:         reader,
		nodeName:       nodeName,
		log:            log,
		guard:          guard,
		cooldown:       defaultCooldown,
		now:            time.Now,
		captureTimeout: defaultCaptureTimeout,
		lastCapture:    make(map[corev1.NodeConditionType]time.Time),
		stepRoot:       defaultStepRoot(),
		cleanupEvery:   staleStepAge,
		cooldownFile:   cooldownFile,
	}
	w.collect = func(ctx context.Context, categories []v1alpha1.LogCategory, trigger Trigger, handle StepFunc) (Summary, error) {
		return CollectSteps(ctx, runtimeContext, w.stepRoot, categories, trigger, handle)
	}
	if cooldownFile != "" {
		w.lastCapture = loadCooldowns(cooldownFile, w.now(), w.cooldown, log)
	}
	return w
}

// collectRecovered turns a panic anywhere in w.collect into an error. Without
// it a panic skips guard.Release and takes the agent down.
func (w *Worker) collectRecovered(ctx context.Context, req manager.CaptureRequest, trigger Trigger, handle StepFunc) (summary Summary, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			w.log.Error(err, "recovered a panic while collecting logs",
				"condition", req.Condition, "reason", req.Reason, "stack", string(debug.Stack()))
		}
	}()
	return w.collect(ctx, CategoriesFor(req.Condition), trigger, handle)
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
	cleanStaleStepDirs(w.log, w.stepRoot, w.now())
	// A capture killed by an OOM kill leaves a folder too young for the cleanup
	// at the next start, and the next capture may never come.
	cleanup := time.NewTicker(w.cleanupEvery)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-cleanup.C:
			cleanStaleStepDirs(w.log, w.stepRoot, w.now())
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

	// The NodeDiagnostic controller shares this guard, so their load never stacks.
	if !w.guard.TryAcquire(fmt.Sprintf("automatic log capture (%s)", req.Condition)) {
		kv := []any{"condition", req.Condition, "reason", req.Reason}
		if hold, ok := w.guard.Current(); ok {
			kv = append(kv, "heldBy", hold.Holder, "heldFor", hold.HeldFor().Truncate(time.Second))
		}
		w.log.Info("capture skipped: another log collection is running", kv...)
		// Nothing was collected, so don't let this skip start a cooldown.
		delete(w.lastCapture, req.Condition)
		w.persistCooldowns()
		return
	}

	ctxCap, cancel := context.WithTimeout(ctx, w.captureTimeout)
	defer cancel()
	started := w.now()
	trigger := Trigger{
		Condition:  req.Condition,
		Reason:     req.Reason,
		Message:    req.Message,
		At:         req.At,
		Node:       w.nodeName,
		NMAVersion: version.String(),
	}

	type collectResult struct {
		summary Summary
		err     error
	}
	// Buffered so the send never blocks after handle stops waiting.
	done := make(chan collectResult, 1)
	go func() {
		summary, err := w.collectRecovered(ctxCap, req, trigger, func(_ context.Context, step Step) error {
			// Per-collector detail is for debugging; the end summary is what
			// an operator needs.
			w.log.V(3).Info("collector collected",
				"condition", req.Condition, "reason", req.Reason, "step", step.Name,
				"files", step.Files, "bytes", step.Bytes, "failed", step.Failed,
				"seconds", step.Duration.Seconds())
			return nil
		})
		// Released here, before the send, so whoever gets the result sees the
		// guard free. Never defer it in handle: a timeout returns while this runs.
		w.guard.Release()
		done <- collectResult{summary: summary, err: err}
	}()

	select {
	case <-ctxCap.Done():
		// Parent canceled means the agent is stopping; otherwise our timeout fired.
		if ctx.Err() != nil {
			w.log.Info("capture stopped",
				"condition", req.Condition, "reason", req.Reason)
		} else {
			w.log.Info("capture timed out, collector may be blocked on host I/O",
				"condition", req.Condition, "reason", req.Reason)
		}
		// The collector stops at its next ctx check and cleans up its own folder.
		return
	case res := <-done:
		if errors.Is(res.err, ErrLowDisk) {
			// Keep the cooldown entry: a full disk won't clear soon, so a retry
			// would only write the trigger note again.
			w.log.Info("capture not collected: not enough free disk",
				"condition", req.Condition, "reason", req.Reason, "minFreePercent", minFreePercent)
			return
		}
		if res.err != nil {
			w.log.Error(res.err, "failed to collect logs for capture",
				"condition", req.Condition, "reason", req.Reason)
			return
		}
		w.log.Info("capture collected",
			"condition", req.Condition, "reason", req.Reason,
			"files", res.summary.Files, "bytes", res.summary.Bytes,
			"failedCollectors", res.summary.Failed, "skippedCollectors", len(res.summary.Skipped),
			"seconds", w.now().Sub(started).Seconds())
	}
}
