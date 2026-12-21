package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	controllerruntime "sigs.k8s.io/controller-runtime"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/collect"
	"github.com/aws/eks-node-monitoring-agent/pkg/logcollection"
	packet_capture "github.com/aws/eks-node-monitoring-agent/pkg/packet_capture"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/captureguard"
	fileutil "github.com/aws/eks-node-monitoring-agent/pkg/util/file"
	netutil "github.com/aws/eks-node-monitoring-agent/pkg/util/net"
)

type nodeDiagnosticController struct {
	kubeClient     client.Client
	nodeName       string
	runtimeContext *config.RuntimeContext

	// packetCancelFunc stores a pointer to the CancelFunc for the in-flight packet capture.
	// It is accessed atomically so the informer event handler can cancel a blocked capture
	// without racing with the Reconcile goroutine.
	packetCancelFunc atomic.Pointer[context.CancelFunc]

	// captureFunc is the function called to execute the packet capture. It defaults to
	// captureAndUploadPackets but can be overridden in tests to avoid running tcpdump.
	captureFunc func(ctx context.Context, nd *v1alpha1.NodeDiagnostic, captureID string) ([]error, error)

	// collectFunc is the function called to collect logs. It defaults to
	// collectLogs but can be overridden in tests to avoid reading host state.
	collectFunc func(ctx context.Context, categories []v1alpha1.LogCategory) (io.Reader, int, error)

	// logCaptureTimeout overrides LogCaptureTimeout. Zero means the default; it
	// is only set in tests, which cannot wait out the real bound.
	logCaptureTimeout time.Duration

	// guard allows only one log collection at a time. A collector blocked on
	// unresponsive host I/O never returns, so without this every later
	// NodeDiagnostic would start a fresh collection and leak both a goroutine
	// and the temp directory that collection is writing into, for the life of
	// the node. It is shared with the auto log capture worker, which can hold
	// the same slot.
	guard *captureguard.Guard
	// waitingGeneration and waitingStartedAt identify the NodeDiagnostic that is
	// waiting for guard, and when it first began to. They keep StartedAt stable
	// across requeues, so the status does not restart its clock every retry.
	// Reconcile is serialized (MaxConcurrentReconciles is 1), so no lock is
	// needed. They are deliberately in memory only: after an NMA restart the
	// clock starts again.
	waitingGeneration int64
	waitingStartedAt  metav1.Time
}

func NewNodeDiagnosticController(kubeClient client.Client, nodeName string, runtimeContext *config.RuntimeContext, guard *captureguard.Guard) *nodeDiagnosticController {
	c := &nodeDiagnosticController{
		kubeClient:     kubeClient,
		nodeName:       nodeName,
		runtimeContext: runtimeContext,
		guard:          guard,
	}
	c.captureFunc = c.captureAndUploadPackets
	c.collectFunc = c.collectLogs
	return c
}

func (c *nodeDiagnosticController) Register(ctx context.Context, m controllerruntime.Manager) error {
	if err := controllerruntime.NewControllerManagedBy(m).
		Named("node-diagnostic").
		For(&v1alpha1.NodeDiagnostic{}).
		WithEventFilter(predicate.And(
			// only action the NodeDiagnostic corresponding to the controller node.
			predicate.NewPredicateFuncs(func(object client.Object) bool { return object.GetName() == c.nodeName }),
			// only react to user changes to NodeDiagnostic spec
			predicate.GenerationChangedPredicate{},
			// ignore delete events since they don't trigger an action
			predicate.Funcs{DeleteFunc: func(event.TypedDeleteEvent[client.Object]) bool { return false }},
		)).
		WithOptions(controller.Options{
			// be explicit about concurrency for Reconcile. this allows us to
			// assume that mutating actions are fully completed before procesing
			// the next item.
			MaxConcurrentReconciles: 1,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), c)); err != nil {
		return err
	}

	// Attach the mid-capture cancellation event handler as a manager runnable
	// so it runs after the cache has started. Calling GetInformer directly
	// here would trigger synchronous API discovery against the cluster IP,
	// which can block for ~30s on a TCP SYN timeout if kube-proxy has not yet
	// programmed the DNAT rule for the kubernetes service. Deferring alone
	// does not avoid that race, so getInformerWithRetry retries until the
	// API server is reachable.
	mgrCache := m.GetCache()
	return m.Add(manager.RunnableFunc(func(ctx context.Context) error {
		logger := log.FromContext(ctx).WithName("capture-cancel-watcher")

		informer, err := getInformerWithRetry(ctx, logger, mgrCache, informerRetryInterval)
		if err != nil {
			return fmt.Errorf("failed to get informer for NodeDiagnostic: %w", err)
		}

		logger.Info("registering informer event handler for mid-capture cancellation")
		reg, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(oldObj, newObj interface{}) {
				c.handleSpecChange(logger, oldObj, newObj)
			},
			DeleteFunc: func(obj interface{}) {
				c.handleDelete(logger, obj)
			},
		})
		if err != nil {
			return fmt.Errorf("failed to add event handler: %w", err)
		}
		logger.Info("informer event handler registered", "hasSynced", reg.HasSynced())

		// Block until the manager shuts down. Runnables must block until ctx
		// is done; returning early would cause the manager to treat this
		// runnable as finished.
		<-ctx.Done()
		return nil
	}))
}

// informerRetryInterval matches the interval controller-runtime's source.Kind uses when retrying GetInformer.
const informerRetryInterval = 10 * time.Second

type informerGetter interface {
	GetInformer(ctx context.Context, obj client.Object, opts ...crcache.InformerGetOption) (crcache.Informer, error)
}

// getInformerWithRetry retries GetInformer until it succeeds or ctx is done. Right after node boot the kubernetes
// service cluster IP can be unreachable until kube-proxy programs its DNAT rule, and failing on the first attempt
// stops the manager. The controller's own CacheSyncTimeout still bounds how long startup can stay broken.
func getInformerWithRetry(
	ctx context.Context, logger logr.Logger, getter informerGetter, interval time.Duration,
) (crcache.Informer, error) {
	var (
		informer crcache.Informer
		lastErr  error
	)
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		informer, lastErr = getter.GetInformer(ctx, &v1alpha1.NodeDiagnostic{})
		if lastErr != nil {
			logger.Error(lastErr, "failed to get informer for NodeDiagnostic, retrying", "interval", interval)
			return false, nil
		}
		return true, nil
	})
	if err != nil && lastErr != nil {
		return nil, lastErr
	}
	return informer, err
}

func (c *nodeDiagnosticController) Reconcile(ctx context.Context, nodeDiagnostic *v1alpha1.NodeDiagnostic) (reconcile.Result, error) {
	if nodeDiagnostic.Spec.LogCapture == nil && nodeDiagnostic.Spec.PacketCapture == nil {
		return reconcile.Result{}, nil
	}

	requeueAfter, logErr := c.handleLogCapture(ctx, nodeDiagnostic)
	packetErr := c.handlePacketCapture(ctx, nodeDiagnostic)

	if logErr != nil || packetErr != nil {
		return reconcile.Result{}, fmt.Errorf("captures failed: log=%v, packet=%v", logErr, packetErr)
	}
	return reconcile.Result{RequeueAfter: requeueAfter}, nil
}

// guardBusyRetryInterval is how long a NodeDiagnostic waits before retrying
// when the guard is held. The wait is bounded by the capture timeout, and a
// shorter interval adds API traffic for no gain.
const guardBusyRetryInterval = 30 * time.Second

// guardBusyError is returned by collectLogsBounded when another log
// collection holds the guard.
type guardBusyError struct {
	// hold is nil when the guard was released after the refusal.
	hold *captureguard.Hold
}

func (e *guardBusyError) collection() string {
	if e.hold == nil {
		return "another log collection"
	}
	return "log collection by " + e.hold.Holder
}

// shouldWait reports whether a refused NodeDiagnostic should be requeued. An
// unknown hold means the guard was released after the refusal, so the next
// retry may find it free. The capture timeout stays the only bound on how long a
// known hold is waited out.
func (e *guardBusyError) shouldWait(timeout time.Duration) bool {
	return e.hold == nil || e.hold.HeldFor() < timeout
}

func (e *guardBusyError) Error() string {
	if e.hold != nil {
		return fmt.Sprintf(
			"%s is already running (started %s ago); not starting another until it finishes",
			e.collection(), e.hold.HeldFor().Truncate(time.Second))
	}
	return e.collection() + " is already running; not starting another until it finishes"
}

// captureTimeout returns the bound for one log collection.
func (c *nodeDiagnosticController) captureTimeout() time.Duration {
	if c.logCaptureTimeout > 0 {
		return c.logCaptureTimeout
	}
	return LogCaptureTimeout
}

// handleLogCapture handles the log capture workflow. The returned duration is
// zero unless the caller should requeue the NodeDiagnostic after that long
// because the guard is held by a collection that may still finish.
func (c *nodeDiagnosticController) handleLogCapture(ctx context.Context, nodeDiagnostic *v1alpha1.NodeDiagnostic) (time.Duration, error) {
	if nodeDiagnostic.Spec.LogCapture == nil {
		return 0, nil
	}

	log := log.FromContext(ctx)
	// read before the status patch, which refreshes nodeDiagnostic from the API server.
	generation := nodeDiagnostic.Generation
	startedAt := metav1.Now()
	retrying := c.waitingGeneration == generation && !c.waitingStartedAt.IsZero()
	if retrying {
		startedAt = c.waitingStartedAt
	} else {
		c.clearWaiting()
	}
	log.V(1).Info("updating logCapture status to running")
	captureStatus := v1alpha1.CaptureStatus{
		Type: v1alpha1.CaptureTypeLog,
		State: v1alpha1.CaptureState{
			Running: &v1alpha1.CaptureStateRunning{StartedAt: startedAt},
		},
	}
	stored := nodeDiagnostic.DeepCopy()
	nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
	if err := c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored)); err != nil {
		return 0, err
	}

	log.Info("beginning log collection")
	archiveReader, issueCount, err := c.collectLogsBounded(ctx, nodeDiagnostic.Spec.Categories)
	var busy *guardBusyError
	if errors.As(err, &busy) {
		if busy.shouldWait(c.captureTimeout()) {
			switch {
			case retrying && busy.hold != nil:
				log.V(1).Info("guard still held, requeueing", "heldFor", busy.hold.HeldFor().Truncate(time.Second))
			case retrying:
				log.V(1).Info("guard released after the refusal, requeueing")
			case busy.hold != nil:
				log.Info("guard held by another log collection, waiting", "heldBy", busy.hold.Holder, "heldFor", busy.hold.HeldFor().Truncate(time.Second))
			default:
				log.Info("guard released after the refusal, waiting")
			}
			if !retrying {
				c.waitingGeneration = generation
				c.waitingStartedAt = startedAt
			}
			return guardBusyRetryInterval, nil
		}
		c.clearWaiting()
		message := fmt.Sprintf("%s has not returned after %s and is still blocked on host I/O; not starting another until it does",
			busy.collection(), busy.hold.HeldFor().Truncate(time.Second))
		log.Error(err, "guard held past the capture timeout")
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:     v1alpha1.CaptureStateFailure,
				Message:    message,
				StartedAt:  startedAt,
				FinishedAt: metav1.Now(),
			},
		}
		stored := nodeDiagnostic.DeepCopy()
		nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
		return 0, c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
	}
	c.clearWaiting()
	return 0, c.finishLogCapture(ctx, nodeDiagnostic, captureStatus, archiveReader, issueCount, err)
}

func (c *nodeDiagnosticController) clearWaiting() {
	c.waitingGeneration = 0
	c.waitingStartedAt = metav1.Time{}
}

// finishLogCapture records the outcome of a collection that was started, and
// uploads or saves its archive.
func (c *nodeDiagnosticController) finishLogCapture(ctx context.Context, nodeDiagnostic *v1alpha1.NodeDiagnostic, captureStatus v1alpha1.CaptureStatus, archiveReader io.Reader, issueCount int, err error) error {
	log := log.FromContext(ctx)
	var stored *v1alpha1.NodeDiagnostic
	if err != nil {
		log.Error(err, "failed to collect logs")
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:     v1alpha1.CaptureStateFailure,
				Message:    fmt.Sprintf("fatal error during log collection process: %s", err),
				StartedAt:  captureStatus.State.Running.StartedAt,
				FinishedAt: metav1.Now(),
			},
		}
		stored := nodeDiagnostic.DeepCopy()
		nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
		return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
	} else {
		log.Info("finished log collection", "issueCount", issueCount)
	}

	destType := "remote"
	if nodeDiagnostic.Spec.UploadDestination == "node" {
		destType = "node"
	}
	log.Info("uploading logs", "destinationType", destType)

	if nodeDiagnostic.Spec.UploadDestination == "node" {
		log.Info("saving logs to /var/log/support for download via node proxy")
		supportDir := filepath.Join(config.HostRoot(), "var/log/support")
		if err := os.MkdirAll(supportDir, 0600); err != nil {
			log.Error(err, "failed to create support directory")
			captureStatus.State = v1alpha1.CaptureState{
				Completed: &v1alpha1.CaptureStateCompleted{
					Reason:     v1alpha1.CaptureStateFailure,
					Message:    "failed to create support directory",
					StartedAt:  captureStatus.State.Running.StartedAt,
					FinishedAt: metav1.Now(),
				},
			}
			stored := nodeDiagnostic.DeepCopy()
			nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
			return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
		}
		destPath := filepath.Join(supportDir, fmt.Sprintf("%s-logs.tar.gz", c.nodeName))
		destFile, err := os.Create(destPath)
		if err != nil {
			log.Error(err, "failed to create log file")
			captureStatus.State = v1alpha1.CaptureState{
				Completed: &v1alpha1.CaptureStateCompleted{
					Reason:     v1alpha1.CaptureStateFailure,
					Message:    "failed to create log file",
					StartedAt:  captureStatus.State.Running.StartedAt,
					FinishedAt: metav1.Now(),
				},
			}
			stored := nodeDiagnostic.DeepCopy()
			nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
			return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
		}
		defer destFile.Close()
		if _, err := io.Copy(destFile, archiveReader); err != nil {
			log.Error(err, "failed to write logs to file")
			captureStatus.State = v1alpha1.CaptureState{
				Completed: &v1alpha1.CaptureStateCompleted{
					Reason:     v1alpha1.CaptureStateFailure,
					Message:    "failed to write logs to file",
					StartedAt:  captureStatus.State.Running.StartedAt,
					FinishedAt: metav1.Now(),
				},
			}
			stored := nodeDiagnostic.DeepCopy()
			nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
			return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
		}
		log.Info("logs saved successfully", "path", destPath)
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:     v1alpha1.CaptureStateSuccess,
				Message:    fmt.Sprintf("successfully saved logs to %s", destPath),
				StartedAt:  captureStatus.State.Running.StartedAt,
				FinishedAt: metav1.Now(),
			},
		}
		if issueCount > 0 {
			captureStatus.State.Completed.Reason = v1alpha1.CaptureStateSuccessWithErrors
			captureStatus.State.Completed.Message = fmt.Sprintf("successfully saved logs to %s with some errors", destPath)
		}
		stored := nodeDiagnostic.DeepCopy()
		nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
		// Delete file from /var/log/support after 10 minutes
		go func() {
			time.Sleep(600 * time.Second)
			if err := os.Remove(destPath); err != nil {
				if !os.IsNotExist(err) {
					log.Error(err, "failed to delete log file after timeout", "path", destPath)
				}
			} else {
				log.Info("successfully deleted log file after timeout", "path", destPath)
			}
		}()
		return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
	}
	// wrapping this setup into one function to avoid redundant failure code
	doUpload := func() error {
		uploadRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, string(nodeDiagnostic.Spec.UploadDestination), archiveReader)
		if err != nil {
			return err
		}
		body, err := netutil.DoRequest(uploadRequest)
		if body != nil { // If there's an error back from the API, body is likely nil.
			defer body.Close()
		}
		return err
	}
	// NOTE: max size of an upload via PUT request using S3 REST apis is 5GB. This
	// doesn't sounds like an issue right now, but it could come up in the future.
	// see docs: https://docs.aws.amazon.com/AmazonS3/latest/userguide/upload-objects.html
	if err := doUpload(); err != nil {
		log.Error(err, "failed to upload logs")
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:     v1alpha1.CaptureStateFailure,
				Message:    fmt.Sprint("fatal error during log upload process", err),
				StartedAt:  captureStatus.State.Running.StartedAt,
				FinishedAt: metav1.Now(),
			},
		}
		stored := nodeDiagnostic.DeepCopy()
		nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
		return c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored))
	}

	log.Info("upload completed successfully")
	captureStatus.State = v1alpha1.CaptureState{
		Completed: &v1alpha1.CaptureStateCompleted{
			Reason:     v1alpha1.CaptureStateSuccess,
			Message:    "successfully uploaded logs with no errors",
			StartedAt:  captureStatus.State.Running.StartedAt,
			FinishedAt: metav1.Now(),
		},
	}

	if issueCount > 0 {
		captureStatus.State.Completed.Reason = v1alpha1.CaptureStateSuccessWithErrors
		captureStatus.State.Completed.Message = "successfully uploaded logs with some errors"
	}

	stored = nodeDiagnostic.DeepCopy()
	nodeDiagnostic.Status.SetCaptureStatus(captureStatus)
	if err := c.kubeClient.Status().Patch(ctx, nodeDiagnostic, client.MergeFrom(stored)); err != nil {
		return err
	}

	return nil
}

// MaxCaptureDuration is the maximum allowed packet capture duration.
const MaxCaptureDuration = 1 * time.Hour

// handlePacketCapture handles the packet capture workflow.
func (c *nodeDiagnosticController) handlePacketCapture(ctx context.Context, nd *v1alpha1.NodeDiagnostic) error {
	if nd.Spec.PacketCapture == nil {
		return nil
	}

	// Check if already completed for this generation — don't re-execute unless spec changed
	existingStatus := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypePacket)
	if existingStatus != nil && existingStatus.State.Completed != nil {
		if existingStatus.State.Completed.ObservedGeneration == nd.Generation {
			return nil
		}
		// Generation changed — user updated the spec, clear old status and re-execute
		logger := log.FromContext(ctx)
		logger.Info("spec changed (generation updated), re-executing packet capture",
			"oldGeneration", existingStatus.State.Completed.ObservedGeneration,
			"newGeneration", nd.Generation)
	}

	// Cancel any in-flight capture from a previous generation
	var cancelledCaptureID string
	if cancelFuncPtr := c.packetCancelFunc.Load(); cancelFuncPtr != nil {
		if existingStatus != nil && existingStatus.State.Running != nil {
			cancelledCaptureID = existingStatus.State.Running.CaptureID
		}
		log.FromContext(ctx).Info("cancelling previous packet capture", "previousCaptureID", cancelledCaptureID)
		(*cancelFuncPtr)()
		c.packetCancelFunc.Store(nil)
	} else if existingStatus != nil && existingStatus.State.Running != nil {
		// Informer already cancelled the capture; pick up the ID for the status message.
		cancelledCaptureID = existingStatus.State.Running.CaptureID
	}

	// Validate duration is within bounds
	duration, err := time.ParseDuration(nd.Spec.PacketCapture.Duration)
	if err != nil || duration > MaxCaptureDuration {
		captureStatus := v1alpha1.CaptureStatus{
			Type: v1alpha1.CaptureTypePacket,
			State: v1alpha1.CaptureState{
				Completed: &v1alpha1.CaptureStateCompleted{
					Reason:             v1alpha1.CaptureStateFailure,
					Message:            fmt.Sprintf("invalid or excessive duration %q (max %s). Delete this resource with: kubectl delete nodediagnostic %s", nd.Spec.PacketCapture.Duration, MaxCaptureDuration, nd.Name),
					StartedAt:          metav1.Now(),
					FinishedAt:         metav1.Now(),
					ObservedGeneration: nd.Generation,
				},
			},
		}
		stored := nd.DeepCopy()
		nd.Status.SetCaptureStatus(captureStatus)
		return c.kubeClient.Status().Patch(ctx, nd, client.MergeFrom(stored))
	}

	// Generate capture ID for tracing
	captureID := uuid.New().String()

	// Inject captureID into logger so all subsequent logs carry it
	logger := log.FromContext(ctx).WithValues("captureID", captureID)
	ctx = log.IntoContext(ctx, logger)

	startTime := metav1.Now()

	// Update status to Running
	logger.Info("updating packetCapture status to running")
	captureStatus := v1alpha1.CaptureStatus{
		Type: v1alpha1.CaptureTypePacket,
		State: v1alpha1.CaptureState{
			Running: &v1alpha1.CaptureStateRunning{StartedAt: startTime, CaptureID: captureID},
		},
	}
	stored := nd.DeepCopy()
	nd.Status.SetCaptureStatus(captureStatus)
	if err := c.kubeClient.Status().Patch(ctx, nd, client.MergeFrom(stored)); err != nil {
		return err
	}

	// Create cancellable context for this capture
	captureCtx, cancelFunc := context.WithCancel(ctx)
	c.packetCancelFunc.Store(&cancelFunc)

	// Build cancel suffix for status messages
	cancelNote := ""
	if cancelledCaptureID != "" {
		cancelNote = fmt.Sprintf(" Previous capture %s was cancelled.", cancelledCaptureID)
	}

	// Execute capture
	uploadErrors, fatalErr := c.captureFunc(captureCtx, nd, captureID)
	c.packetCancelFunc.Store(nil)

	// Detect mid-capture cancellation (triggered by spec change or CR deletion via event handler).
	// No status update needed: spec change will be handled by the next Reconcile,
	// and CR deletion means the resource is already gone.
	if captureCtx.Err() == context.Canceled {
		logger.Info("packet capture cancelled", "captureID", captureID)
		return nil
	}

	if fatalErr != nil {
		logger.Error(fatalErr, "fatal error during packet capture")
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:             v1alpha1.CaptureStateFailure,
				Message:            fmt.Sprintf("packet capture failed.%s", cancelNote),
				CaptureID:          captureID,
				StartedAt:          startTime,
				FinishedAt:         metav1.Now(),
				ObservedGeneration: nd.Generation,
			},
		}
		stored = nd.DeepCopy()
		nd.Status.SetCaptureStatus(captureStatus)
		return c.kubeClient.Status().Patch(ctx, nd, client.MergeFrom(stored))
	}

	if len(uploadErrors) > 0 {
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:             v1alpha1.CaptureStateFailure,
				Message:            fmt.Sprintf("packet capture completed but %d file uploads failed.%s", len(uploadErrors), cancelNote),
				CaptureID:          captureID,
				StartedAt:          startTime,
				FinishedAt:         metav1.Now(),
				ObservedGeneration: nd.Generation,
			},
		}
	} else {
		captureStatus.State = v1alpha1.CaptureState{
			Completed: &v1alpha1.CaptureStateCompleted{
				Reason:             v1alpha1.CaptureStateSuccess,
				Message:            fmt.Sprintf("packet capture completed successfully.%s", cancelNote),
				CaptureID:          captureID,
				StartedAt:          startTime,
				FinishedAt:         metav1.Now(),
				ObservedGeneration: nd.Generation,
			},
		}
	}

	stored = nd.DeepCopy()
	nd.Status.SetCaptureStatus(captureStatus)
	return c.kubeClient.Status().Patch(ctx, nd, client.MergeFrom(stored))
}

// handleSpecChange is called by the informer event handler when a NodeDiagnostic
// is updated. It runs outside the Reconcile queue, allowing it to cancel a blocked
// capture immediately when the spec changes.
func (c *nodeDiagnosticController) handleSpecChange(logger logr.Logger, oldObj, newObj interface{}) {
	newND, ok := newObj.(*v1alpha1.NodeDiagnostic)
	if !ok || newND.GetName() != c.nodeName {
		return
	}
	oldND, ok := oldObj.(*v1alpha1.NodeDiagnostic)
	if !ok {
		return
	}

	// Only trigger on spec changes (generation bump)
	if oldND.Generation == newND.Generation {
		return
	}

	cancelFuncPtr := c.packetCancelFunc.Load()
	if cancelFuncPtr == nil {
		logger.V(1).Info("spec changed but no active capture to cancel",
			"oldGeneration", oldND.Generation,
			"newGeneration", newND.Generation)
		return
	}

	logger.Info("spec changed, cancelling active capture",
		"oldGeneration", oldND.Generation,
		"newGeneration", newND.Generation)
	(*cancelFuncPtr)()
}

// handleDelete is called by the informer event handler when a NodeDiagnostic
// is deleted. It cancels any in-flight capture so tcpdump doesn't keep running
// after the CR is gone.
func (c *nodeDiagnosticController) handleDelete(logger logr.Logger, obj interface{}) {
	nd, ok := obj.(*v1alpha1.NodeDiagnostic)
	if !ok || nd.GetName() != c.nodeName {
		return
	}

	cancelFuncPtr := c.packetCancelFunc.Load()
	if cancelFuncPtr == nil {
		logger.V(1).Info("CR deleted but no active capture to cancel")
		return
	}

	logger.Info("CR deleted, cancelling active capture")
	(*cancelFuncPtr)()
}

// captureAndUploadPackets creates a temp directory, runs the packet capture, and returns errors.
func (c *nodeDiagnosticController) captureAndUploadPackets(ctx context.Context, nd *v1alpha1.NodeDiagnostic, captureID string) ([]error, error) {
	log := log.FromContext(ctx)

	captureDir, err := os.MkdirTemp("", "eks-packet-capture-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(captureDir); err != nil {
			log.Error(err, "failed to clean up capture directory")
		}
	}()

	// Inject captureID into upload key: ${filename} → <captureID>/${filename}
	fields := make(map[string]string, len(nd.Spec.PacketCapture.Upload.Fields))
	for k, v := range nd.Spec.PacketCapture.Upload.Fields {
		if k == "key" {
			v = strings.ReplaceAll(v, packet_capture.S3PresignedFilenamePlaceholder,
				captureID+"/"+packet_capture.S3PresignedFilenamePlaceholder)
		}
		fields[k] = v
	}

	capturer := packet_capture.NewTcpdumpCapturer()
	config := packet_capture.Config{
		OutputPath: captureDir,
		Spec:       nd.Spec.PacketCapture,
		UploadConfig: &packet_capture.UploadConfig{
			URL:    nd.Spec.PacketCapture.Upload.URL,
			Fields: fields,
		},
	}

	uploadErrors, err := capturer.CaptureAndUpload(ctx, config)
	if err != nil {
		return uploadErrors, err
	}

	return uploadErrors, nil
}

// LogCaptureTimeout bounds a whole LogCapture. Individual commands are bounded
// by collect.DefaultCommandTimeout, so this is the backstop for a collector that
// blocks outside of a subprocess, such as reading a file on an unresponsive
// mount. Without it a blocked collector leaves CaptureState in Running forever,
// which is indistinguishable from a slow capture and, with
// MaxConcurrentReconciles of 1, also stops every later NodeDiagnostic.
const LogCaptureTimeout = 20 * time.Minute

// collectLogsBounded runs the log collection under LogCaptureTimeout.
//
// On timeout the collection goroutine is abandoned rather than waited on, for
// the same reason the command level bound abandons its child: a collector stuck
// on unresponsive host I/O cannot be interrupted, and waiting for it is what
// leaves the capture stuck in Running. The partial output of an abandoned
// collection is deliberately not archived — it writes into the temp directory
// that collectLogs removes on return, and archiving a directory with a live
// writer in it would race the archiver against a growing file.
//
// Abandoning is only safe because of guard. An abandoned collection still
// holds its goroutine and its temp directory: collectLogs removes that
// directory with a deferred call which does not run until the blocked read
// returns, and on a wedged mount it never does. While a collection is
// outstanding the caller is told the guard is busy (a *guardBusyError) instead
// of another one being started, and decides whether to wait or to fail. A
// permanently wedged collector therefore costs one goroutine and one temp
// directory rather than a fresh pair for every NodeDiagnostic.
func (c *nodeDiagnosticController) collectLogsBounded(ctx context.Context, categories []v1alpha1.LogCategory) (io.Reader, int, error) {
	timeout := c.captureTimeout()
	// Every NodeDiagnostic on this node has the same name, so a name would not
	// tell a refused NodeDiagnostic apart from the one holding the guard.
	if !c.guard.TryAcquire("a previous NodeDiagnostic") {
		busy := &guardBusyError{}
		if hold, ok := c.guard.Current(); ok {
			busy.hold = &hold
		}
		return nil, 0, busy
	}

	// not named "collect": that would shadow the log collector package.
	collectFn := c.collectFunc
	if collectFn == nil {
		collectFn = c.collectLogs
	}

	collectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type result struct {
		archive    io.Reader
		issueCount int
		err        error
	}
	// buffered so an abandoned collection can still publish and exit.
	done := make(chan result, 1)
	go func() {
		archive, issueCount, err := collectFn(collectCtx, categories)
		// released before publishing, so that a caller which receives the result
		// always observes the collection as free again.
		c.guard.Release()
		done <- result{archive, issueCount, err}
	}()

	select {
	case r := <-done:
		return r.archive, r.issueCount, r.err
	case <-collectCtx.Done():
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("log collection stopped: %w", err)
		}
		return nil, 0, fmt.Errorf("log collection timed out after %s, a collector is blocked on host I/O", timeout)
	}
}

// collectLogs is a small abstraction over the log collector that helps keep the
// controller code brief.
//
// Returns a reader for an archive of the collected logs, a count of how many
// collection tasks failed, and an error.
func (c *nodeDiagnosticController) collectLogs(ctx context.Context, categories []v1alpha1.LogCategory) (io.Reader, int, error) {
	logger := log.FromContext(ctx)

	logDir, err := os.MkdirTemp("", "eks-log-collector-*")
	if err != nil {
		return nil, 0, fmt.Errorf("failed creating temp directory due to: %s", err)
	}
	defer os.RemoveAll(logDir)

	cfg := collect.Config{
		Root:        config.HostRoot(),
		Destination: logDir,
		Tags: append(
			c.runtimeContext.Tags(),
			c.runtimeContext.OSDistro(),
			c.runtimeContext.AcceleratedHardware(),
		),
	}

	acc, err := collect.NewAccessor(ctx, cfg)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create accessor: %s", err)
	}

	// if there are any errors in the collection process they will be written to
	// this errors logfile so that users can investigate partial successes.
	const logCaptureReportLog = "log-capture-errors.log"

	subTasksFailed := 0
	var errBuf bytes.Buffer
	for _, collector := range logcollection.GetCollectors(categories...) {
		collectorName := reflect.TypeOf(collector).Elem().Name()
		if err := collector.Collect(acc); err != nil {
			// if there are errors during one step of the collection don't fail,
			// but indicate the failures to show the logs may be incomplete
			logger.Error(err, "failed collection task", "collector", collectorName)
			fmt.Fprintf(&errBuf, "--- Errors in collector %q ---\n%s\n", collectorName, err)
			subTasksFailed += 1
		}
	}
	if errBuf.Len() > 0 {
		if err := os.WriteFile(filepath.Join(logDir, logCaptureReportLog), errBuf.Bytes(), 0644); err != nil {
			return nil, 0, fmt.Errorf("failed to write capture summary: %s", err)
		}
	}

	archiveReader, err := fileutil.TarGzipDir(logDir)
	if err != nil {
		return nil, 0, fmt.Errorf("failed archiving logs due to: %s", err)
	}

	return archiveReader, subTasksFailed, nil
}
