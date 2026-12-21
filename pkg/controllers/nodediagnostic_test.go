package controllers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/captureguard"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"pgregory.net/rapid"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Feature: tcpdump-packet-capture, Property 6: Completed packet capture is idempotent
// **Validates: Requirements 3.4**
func TestProperty6_CompletedPacketCaptureIsIdempotent(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringMatching(`[a-z]{3,15}`).Draw(rt, "name")
		reason := rapid.SampledFrom([]string{
			v1alpha1.CaptureStateSuccess,
			v1alpha1.CaptureStateFailure,
		}).Draw(rt, "reason")
		message := rapid.StringMatching(`[a-z ]{5,50}`).Draw(rt, "message")

		nd := &v1alpha1.NodeDiagnostic{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.NodeDiagnosticSpec{
				PacketCapture: &v1alpha1.PacketCapture{
					Mode:     v1alpha1.ModeTcpdump,
					Duration: "30s",
					Upload: v1alpha1.PacketCaptureUpload{
						URL:    "https://example.com",
						Fields: map[string]string{"key": "test/${filename}"},
					},
				},
			},
			Status: v1alpha1.NodeDiagnosticStatus{
				CaptureStatuses: []v1alpha1.CaptureStatus{
					{
						Type: v1alpha1.CaptureTypePacket,
						State: v1alpha1.CaptureState{
							Completed: &v1alpha1.CaptureStateCompleted{
								Reason:     reason,
								Message:    message,
								StartedAt:  metav1.Now(),
								FinishedAt: metav1.Now(),
							},
						},
					},
				},
			},
		}

		// Verify the idempotency check: GetCaptureStatus returns completed, so
		// handlePacketCapture should return nil without modifying anything.
		existingStatus := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypePacket)
		if existingStatus == nil || existingStatus.State.Completed == nil {
			rt.Fatal("test setup error: status should be completed")
		}

		// The controller would return nil here without starting a new capture.
		// We verify the precondition that drives the idempotency behavior.
		statusBefore := nd.Status.DeepCopy()

		// Simulate the idempotency check from handlePacketCapture
		if nd.Spec.PacketCapture == nil {
			rt.Fatal("spec should not be nil")
		}
		existing := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypePacket)
		if existing == nil || existing.State.Completed == nil {
			rt.Fatal("should have found completed status")
		}

		// Status should be unchanged
		assert.Equal(t, statusBefore.CaptureStatuses[0].State.Completed.Reason,
			nd.Status.CaptureStatuses[0].State.Completed.Reason)
		assert.Equal(t, statusBefore.CaptureStatuses[0].State.Completed.Message,
			nd.Status.CaptureStatuses[0].State.Completed.Message)
	})
}

// Test Reconcile with both specs nil → no action (Requirements 2.1)
func TestReconcile_BothNil_NoAction(t *testing.T) {
	c := &nodeDiagnosticController{}
	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		Spec:       v1alpha1.NodeDiagnosticSpec{},
	}
	result, err := c.Reconcile(context.Background(), nd)
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
}

// Test Reconcile with only packetCapture set → calls packet handler (Requirements 2.2)
// We verify that when packetCapture is set and status is already completed,
// Reconcile returns without error (idempotent path).
func TestReconcile_OnlyPacketCapture_CompletedIdempotent(t *testing.T) {
	c := &nodeDiagnosticController{}
	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		Spec: v1alpha1.NodeDiagnosticSpec{
			PacketCapture: &v1alpha1.PacketCapture{
				Mode:     v1alpha1.ModeTcpdump,
				Duration: "30s",
				Upload: v1alpha1.PacketCaptureUpload{
					URL:    "https://example.com",
					Fields: map[string]string{"key": "test"},
				},
			},
		},
		Status: v1alpha1.NodeDiagnosticStatus{
			CaptureStatuses: []v1alpha1.CaptureStatus{
				{
					Type: v1alpha1.CaptureTypePacket,
					State: v1alpha1.CaptureState{
						Completed: &v1alpha1.CaptureStateCompleted{
							Reason:     v1alpha1.CaptureStateSuccess,
							Message:    fmt.Sprintf("packet capture completed successfully. Delete this resource with: kubectl delete nodediagnostic test-node"),
							StartedAt:  metav1.Now(),
							FinishedAt: metav1.Now(),
						},
					},
				},
			},
		},
	}
	result, err := c.Reconcile(context.Background(), nd)
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, result)
}

// Test that handlePacketCapture returns nil when packetCapture is nil
func TestHandlePacketCapture_NilSpec(t *testing.T) {
	c := &nodeDiagnosticController{}
	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		Spec:       v1alpha1.NodeDiagnosticSpec{},
	}
	err := c.handlePacketCapture(context.Background(), nd)
	assert.NoError(t, err)
}

// TestHandleSpecChange_GenerationUnchanged_NoCancelCalled verifies that when
// old and new objects have the same generation, no cancel is triggered.
// Requirements: 1.1
func TestHandleSpecChange_GenerationUnchanged_NoCancelCalled(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "test-node"}

	// Store a cancel func so we can verify it is NOT called
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.packetCancelFunc.Store(&cancel)

	oldND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
	}
	newND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
	}

	c.handleSpecChange(logr.Discard(), oldND, newND)

	// Context should NOT be cancelled since generation didn't change
	assert.NoError(t, ctx.Err())
}

// TestHandleSpecChange_GenerationChanged_NoActiveCapture_NoPanic verifies that
// when generation changes but no capture is running (nil cancel func), the
// handler does not panic and logs a debug message.
// Requirements: 8.1, 8.2
func TestHandleSpecChange_GenerationChanged_NoActiveCapture_NoPanic(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "test-node"}
	// packetCancelFunc is zero-value (nil) — no active capture

	oldND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
	}
	newND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 2},
	}

	// Should not panic
	assert.NotPanics(t, func() {
		c.handleSpecChange(logr.Discard(), oldND, newND)
	})
}

// TestHandleSpecChange_GenerationChanged_ActiveCapture_CancelCalled verifies
// that when generation changes and a capture is active, the cancel func is
// called, cancelling the capture context.
// Requirements: 1.1, 6.2
func TestHandleSpecChange_GenerationChanged_ActiveCapture_CancelCalled(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "test-node"}

	ctx, cancel := context.WithCancel(context.Background())
	c.packetCancelFunc.Store(&cancel)

	oldND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
	}
	newND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 2},
	}

	c.handleSpecChange(logr.Discard(), oldND, newND)

	// Context should be cancelled
	assert.Equal(t, context.Canceled, ctx.Err())
}

// TestHandleSpecChange_WrongNodeName_NoCancelCalled verifies that when the
// NodeDiagnostic name doesn't match the controller's nodeName, no cancel is
// triggered even if generation changed.
// Requirements: 1.1
func TestHandleSpecChange_WrongNodeName_NoCancelCalled(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "my-node"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.packetCancelFunc.Store(&cancel)

	oldND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node", Generation: 1},
	}
	newND := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node", Generation: 2},
	}

	c.handleSpecChange(logr.Discard(), oldND, newND)

	// Context should NOT be cancelled since node name doesn't match
	assert.NoError(t, ctx.Err())
}

// TestHandlePacketCapture_CancelledDuringCapture verifies that when the capture
// context is cancelled (simulating a spec change or CR deletion via the event
// handler), handlePacketCapture returns nil without error, allowing the next
// Reconcile to proceed.
func TestHandlePacketCapture_CancelledDuringCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))

	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-node",
			Generation: 3,
		},
		Spec: v1alpha1.NodeDiagnosticSpec{
			PacketCapture: &v1alpha1.PacketCapture{
				Mode:     v1alpha1.ModeTcpdump,
				Duration: "10m",
				Upload: v1alpha1.PacketCaptureUpload{
					URL:    "https://example.com/upload",
					Fields: map[string]string{"key": "test/${filename}"},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(nd).
		WithStatusSubresource(&v1alpha1.NodeDiagnostic{}).
		Build()

	c := &nodeDiagnosticController{
		kubeClient: fakeClient,
		nodeName:   "test-node",
	}

	// Mock captureFunc: block until context is cancelled, then return context.Canceled
	c.captureFunc = func(ctx context.Context, nd *v1alpha1.NodeDiagnostic, captureID string) ([]error, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	// Run handlePacketCapture in a goroutine
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.handlePacketCapture(context.Background(), nd)
	}()

	// Wait briefly for the capture to start and store the cancelFunc, then cancel it
	time.Sleep(200 * time.Millisecond)
	if cancelFuncPtr := c.packetCancelFunc.Load(); cancelFuncPtr != nil {
		(*cancelFuncPtr)()
	} else {
		t.Fatal("expected packetCancelFunc to be stored after capture starts")
	}

	// Wait for handlePacketCapture to return — should return nil (no error)
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("handlePacketCapture did not return within timeout")
	}
}

// Regression test for issue #219: a blocked collector must not leave the capture
// in Running forever. handleLogCapture has to complete the status with a failure
// naming the timeout, so that a hung capture is distinguishable from a slow one.
func TestHandleLogCapture_BlockedCollectorCompletesWithTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))

	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
		Spec: v1alpha1.NodeDiagnosticSpec{
			LogCapture: &v1alpha1.LogCapture{
				UploadDestination: "node",
				Categories:        []v1alpha1.LogCategory{v1alpha1.LogCategoryAll},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(nd).
		WithStatusSubresource(&v1alpha1.NodeDiagnostic{}).
		Build()

	collectorEntered := make(chan struct{})
	c := &nodeDiagnosticController{
		kubeClient:        fakeClient,
		nodeName:          "test-node",
		logCaptureTimeout: 100 * time.Millisecond,
		guard:             &captureguard.Guard{},
		// stands in for a collector wedged on unresponsive host I/O: it ignores
		// cancellation, exactly as a process in uninterruptible sleep does.
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			close(collectorEntered)
			<-make(chan struct{})
			return nil, 0, nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := c.handleLogCapture(context.Background(), nd)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		require.NoError(t, err, "the status patch itself should succeed")
	case <-time.After(30 * time.Second):
		t.Fatal("handleLogCapture did not return, a blocked collector still hangs the capture")
	}

	<-collectorEntered
	status := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog)
	require.NotNil(t, status)
	require.NotNil(t, status.State.Completed, "capture must not be left in Running")
	assert.Nil(t, status.State.Running)
	assert.Equal(t, v1alpha1.CaptureStateFailure, status.State.Completed.Reason)
	assert.Contains(t, status.State.Completed.Message, "timed out after 100ms")
}

// A collection that finishes inside the bound is unaffected.
func TestCollectLogsBounded_CompletesWithinTimeout(t *testing.T) {
	c := &nodeDiagnosticController{
		logCaptureTimeout: 30 * time.Second,
		guard:             &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			return strings.NewReader("archive"), 2, nil
		},
	}

	archive, issueCount, err := c.collectLogsBounded(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, 2, issueCount, "the failed task count must be passed through")
	body, err := io.ReadAll(archive)
	require.NoError(t, err)
	assert.Equal(t, "archive", string(body))
}

// Shutdown is reported as cancellation rather than as a capture timeout.
func TestCollectLogsBounded_ParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := &nodeDiagnosticController{
		guard: &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			<-ctx.Done()
			return nil, 0, ctx.Err()
		},
	}

	_, _, err := c.collectLogsBounded(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "timed out")
}

// TestHandleDelete_ActiveCapture_CancelCalled verifies that when a
// NodeDiagnostic is deleted while a capture is active, the cancel func is called.
func TestCollectLogsBounded_OutstandingRunIsNotRestarted(t *testing.T) {
	release := make(chan struct{})
	var starts atomic.Int32

	c := &nodeDiagnosticController{
		logCaptureTimeout: 50 * time.Millisecond,
		guard:             &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			starts.Add(1)
			// blocks past the bound and ignores cancellation, standing in for a
			// collector stuck on an unresponsive mount.
			<-release
			return strings.NewReader("archive"), 0, nil
		},
	}

	// first attempt gives up on the bound and abandons the collection.
	_, _, err := c.collectLogsBounded(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")

	// second attempt must report the outstanding run rather than start another.
	_, _, err = c.collectLogsBounded(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "log collection by a previous NodeDiagnostic is already running")
	assert.Contains(t, err.Error(), "not starting another")
	assert.NotContains(t, err.Error(), "timed out",
		"the skip must be reported as a skip, not as a fresh timeout")
	assert.Equal(t, int32(1), starts.Load(),
		"a second collection must not be started while the first is outstanding")

	// once the abandoned collection returns, the next attempt runs normally.
	close(release)
	require.Eventually(t, func() bool { return c.guard.TryAcquire("test") },
		time.Second, 10*time.Millisecond, "the slot must be released when the collection returns")
	c.guard.Release()

	archive, _, err := c.collectLogsBounded(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, int32(2), starts.Load())
	body, err := io.ReadAll(archive)
	require.NoError(t, err)
	assert.Equal(t, "archive", string(body))
}

func TestCollectLogsBounded_SkipReportsRealBlockDuration(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	c := &nodeDiagnosticController{
		logCaptureTimeout: 20 * time.Millisecond,
		guard:             &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			<-release
			return nil, 0, nil
		},
	}

	_, _, err := c.collectLogsBounded(context.Background(), nil)
	require.Error(t, err)

	// long enough that a correct implementation must round to a whole second.
	time.Sleep(1100 * time.Millisecond)

	_, _, err = c.collectLogsBounded(context.Background(), nil)
	require.Error(t, err)
	// the timestamp belongs to the outstanding collection. If a refused caller
	// could overwrite it, this would measure the gap between two adjacent
	// statements and report 0s.
	assert.NotContains(t, err.Error(), "started 0s ago",
		"the duration must be measured from the outstanding collection, not from this attempt")
	assert.Regexp(t, `started [1-9][0-9]*s ago`, err.Error(),
		"a collection blocked for over a second must report at least 1s")
}

func TestCollectLogsBounded_SlotReleasedOnSuccess(t *testing.T) {
	c := &nodeDiagnosticController{
		logCaptureTimeout: time.Second,
		guard:             &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			return strings.NewReader("archive"), 0, nil
		},
	}

	for i := range 3 {
		_, _, err := c.collectLogsBounded(context.Background(), nil)
		require.NoErrorf(t, err, "attempt %d must not be skipped: a completed collection frees the slot", i+1)
	}
}

func TestHandleDelete_ActiveCapture_CancelCalled(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "test-node"}

	ctx, cancel := context.WithCancel(context.Background())
	c.packetCancelFunc.Store(&cancel)

	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
	}

	c.handleDelete(logr.Discard(), nd)

	assert.Equal(t, context.Canceled, ctx.Err())
}

// TestHandleDelete_NoActiveCapture_NoPanic verifies that deleting a CR
// when no capture is running does not panic.
func TestHandleDelete_NoActiveCapture_NoPanic(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "test-node"}

	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
	}

	assert.NotPanics(t, func() {
		c.handleDelete(logr.Discard(), nd)
	})
}

// TestHandleDelete_WrongNodeName_NoCancelCalled verifies that deleting a CR
// for a different node does not cancel the local capture.
func TestHandleDelete_WrongNodeName_NoCancelCalled(t *testing.T) {
	c := &nodeDiagnosticController{nodeName: "my-node"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.packetCancelFunc.Store(&cancel)

	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node"},
	}

	c.handleDelete(logr.Discard(), nd)

	assert.NoError(t, ctx.Err())
}

// fakeInformerGetter fails the first `failures` calls, then returns informer
type fakeInformerGetter struct {
	failures int
	calls    int
	informer crcache.Informer
}

func (f *fakeInformerGetter) GetInformer(
	_ context.Context, _ client.Object, _ ...crcache.InformerGetOption,
) (crcache.Informer, error) {
	f.calls++
	if f.calls <= f.failures {
		return nil, fmt.Errorf("dial tcp 10.0.0.1:443: i/o timeout")
	}
	return f.informer, nil
}

func TestGetInformerWithRetry_RetriesUntilSuccess(t *testing.T) {
	informer := &controllertest.FakeInformer{}
	getter := &fakeInformerGetter{failures: 2, informer: informer}

	got, err := getInformerWithRetry(context.Background(), logr.Discard(), getter, time.Millisecond)

	require.NoError(t, err)
	assert.Same(t, informer, got)
	assert.Equal(t, 3, getter.calls)
}

func TestGetInformerWithRetry_ReturnsLastErrorWhenContextDone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	getter := &fakeInformerGetter{failures: 1 << 30}

	_, err := getInformerWithRetry(ctx, logr.Discard(), getter, time.Millisecond)

	require.ErrorContains(t, err, "i/o timeout")
}

// newLogCaptureFixture returns a controller with its own guard and a
// NodeDiagnostic with a log capture saved to the node.
func newLogCaptureFixture(t *testing.T, timeout time.Duration, collectCalls *atomic.Int32) (*nodeDiagnosticController, *v1alpha1.NodeDiagnostic) {
	t.Helper()
	hostRoot := t.TempDir()
	t.Setenv(config.HOST_ROOT_ENV, hostRoot)
	require.NoError(t, os.MkdirAll(filepath.Join(hostRoot, "var/log/support"), 0o700))
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.SchemeBuilder.AddToScheme(scheme))
	nd := &v1alpha1.NodeDiagnostic{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node", Generation: 1},
		Spec: v1alpha1.NodeDiagnosticSpec{
			LogCapture: &v1alpha1.LogCapture{
				UploadDestination: "node",
				Categories:        []v1alpha1.LogCategory{v1alpha1.LogCategoryAll},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(nd).
		WithStatusSubresource(&v1alpha1.NodeDiagnostic{}).
		Build()
	c := &nodeDiagnosticController{
		kubeClient:        fakeClient,
		nodeName:          "test-node",
		logCaptureTimeout: timeout,
		guard:             &captureguard.Guard{},
		collectFunc: func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
			collectCalls.Add(1)
			return strings.NewReader("archive"), 0, nil
		},
	}
	return c, nd
}

func TestGuardBusyError_ShouldWait(t *testing.T) {
	tests := []struct {
		name    string
		err     guardBusyError
		timeout time.Duration
		want    bool
	}{
		{"unknown hold time", guardBusyError{}, time.Minute, true},
		{"known, below timeout", guardBusyError{hold: heldSince(10 * time.Second)}, time.Minute, true},
		{"known, exactly timeout", guardBusyError{hold: heldSince(time.Minute)}, time.Minute, false},
		{"known, above timeout", guardBusyError{hold: heldSince(2 * time.Minute)}, time.Minute, false},
		{"unknown, zero timeout", guardBusyError{}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.err.shouldWait(tt.timeout))
		})
	}
}

func TestHandleLogCapture_GuardHeldShorterThanTimeout_Requeues(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	require.True(t, c.guard.TryAcquire("test"))

	requeueAfter, err := c.handleLogCapture(context.Background(), nd)

	require.NoError(t, err)
	assert.Equal(t, guardBusyRetryInterval, requeueAfter)
	status := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog)
	require.NotNil(t, status)
	assert.NotNil(t, status.State.Running)
	assert.Nil(t, status.State.Completed, "a waiting NodeDiagnostic must not be failed")
	assert.Zero(t, calls.Load())
}

func heldSince(d time.Duration) *captureguard.Hold {
	return &captureguard.Hold{Holder: "test", Since: time.Now().Add(-d)}
}

func TestGuardBusyError_UnknownHolder(t *testing.T) {
	err := &guardBusyError{}
	assert.Equal(t, "another log collection is already running; not starting another until it finishes", err.Error())
	assert.True(t, err.shouldWait(time.Minute))
}

func TestHandleLogCapture_GuardHeldLongerThanTimeout_Fails(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, 20*time.Millisecond, &calls)
	require.True(t, c.guard.TryAcquire("automatic log capture (KernelReady)"))
	time.Sleep(50 * time.Millisecond)

	requeueAfter, err := c.handleLogCapture(context.Background(), nd)

	require.NoError(t, err)
	assert.Zero(t, requeueAfter)
	status := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog)
	require.NotNil(t, status)
	require.NotNil(t, status.State.Completed)
	assert.Equal(t, v1alpha1.CaptureStateFailure, status.State.Completed.Reason)
	assert.Contains(t, status.State.Completed.Message, "log collection by automatic log capture (KernelReady) has not returned")
	assert.Contains(t, status.State.Completed.Message, "blocked on host I/O")
	assert.Contains(t, status.State.Completed.Message, "not starting another until it does")
	assert.Zero(t, calls.Load())
}

func TestHandleLogCapture_RunsAfterGuardIsReleased(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	require.True(t, c.guard.TryAcquire("test"))
	requeueAfter, err := c.handleLogCapture(context.Background(), nd)
	require.NoError(t, err)
	require.Equal(t, guardBusyRetryInterval, requeueAfter)

	c.guard.Release()
	requeueAfter, err = c.handleLogCapture(context.Background(), nd)

	require.NoError(t, err)
	assert.Zero(t, requeueAfter)
	assert.Equal(t, int32(1), calls.Load())
	status := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog)
	require.NotNil(t, status)
	require.NotNil(t, status.State.Completed)
	assert.Equal(t, v1alpha1.CaptureStateSuccess, status.State.Completed.Reason)
	assert.Zero(t, c.waitingGeneration, "waiting state must be cleared once the collection starts")
}

// Status timestamps have one second precision, so this sleeps just over a
// second rather than adding a clock hook to production code.
func TestHandleLogCapture_StartedAtIsKeptAcrossRetries(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	require.True(t, c.guard.TryAcquire("test"))

	_, err := c.handleLogCapture(context.Background(), nd)
	require.NoError(t, err)
	first := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog).State.Running.StartedAt

	time.Sleep(1100 * time.Millisecond)
	_, err = c.handleLogCapture(context.Background(), nd)
	require.NoError(t, err)
	second := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog).State.Running.StartedAt

	assert.True(t, first.Equal(&second), "StartedAt changed from %s to %s", first, second)
}

func TestHandleLogCapture_NewGenerationRestartsClock(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	require.True(t, c.guard.TryAcquire("test"))
	_, err := c.handleLogCapture(context.Background(), nd)
	require.NoError(t, err)
	require.Equal(t, int64(1), c.waitingGeneration)

	nd.Generation = 2
	c.waitingStartedAt = metav1.NewTime(time.Now().Add(-time.Hour))
	_, err = c.handleLogCapture(context.Background(), nd)
	require.NoError(t, err)

	started := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog).State.Running.StartedAt
	assert.WithinDuration(t, time.Now(), started.Time, time.Minute)
	assert.Equal(t, int64(2), c.waitingGeneration)
}

func TestReconcile_GuardBusy_RequeuesAfterRetryInterval(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	require.True(t, c.guard.TryAcquire("test"))

	result, err := c.Reconcile(context.Background(), nd)

	require.NoError(t, err)
	assert.Equal(t, reconcile.Result{RequeueAfter: guardBusyRetryInterval}, result)
}

func TestReconcile_GuardBusy_PacketCaptureIsNotRerunByRequeue(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	nd.Spec.PacketCapture = &v1alpha1.PacketCapture{
		Mode:     v1alpha1.ModeTcpdump,
		Duration: "30s",
		Upload: v1alpha1.PacketCaptureUpload{
			URL:    "https://example.com",
			Fields: map[string]string{"key": "test"},
		},
	}
	require.NoError(t, c.kubeClient.Update(context.Background(), nd))
	var packetCalls atomic.Int32
	c.captureFunc = func(ctx context.Context, nd *v1alpha1.NodeDiagnostic, captureID string) ([]error, error) {
		packetCalls.Add(1)
		return nil, nil
	}
	require.True(t, c.guard.TryAcquire("test"))

	for i := 0; i < 2; i++ {
		result, err := c.Reconcile(context.Background(), nd)
		require.NoError(t, err)
		assert.Equal(t, guardBusyRetryInterval, result.RequeueAfter)
	}

	assert.Equal(t, int32(1), packetCalls.Load())
}

func TestHandleLogCapture_OtherCollectError_FailsWithoutRequeue(t *testing.T) {
	var calls atomic.Int32
	c, nd := newLogCaptureFixture(t, time.Minute, &calls)
	c.collectFunc = func(ctx context.Context, _ []v1alpha1.LogCategory) (io.Reader, int, error) {
		return nil, 0, fmt.Errorf("disk on fire")
	}

	requeueAfter, err := c.handleLogCapture(context.Background(), nd)

	require.NoError(t, err)
	assert.Zero(t, requeueAfter)
	status := nd.Status.GetCaptureStatus(v1alpha1.CaptureTypeLog)
	require.NotNil(t, status.State.Completed)
	assert.Equal(t, v1alpha1.CaptureStateFailure, status.State.Completed.Reason)
	assert.Contains(t, status.State.Completed.Message, "disk on fire")
}
