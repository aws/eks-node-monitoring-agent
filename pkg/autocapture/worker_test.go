package autocapture

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
)

// countingLogger records each emitted message so tests can assert how many
// times a given line was logged.
func countingLogger(counts map[string]int) logr.Logger {
	return logr.New(&countingSink{counts: counts})
}

type countingSink struct {
	counts map[string]int
}

func (s *countingSink) Init(logr.RuntimeInfo)                 {}
func (s *countingSink) Enabled(int) bool                      { return true }
func (s *countingSink) WithValues(...any) logr.LogSink        { return s }
func (s *countingSink) WithName(string) logr.LogSink          { return s }
func (s *countingSink) Error(error, string, ...any)           {}
func (s *countingSink) Info(level int, msg string, kv ...any) { s.counts[msg]++ }

const (
	msgOff     = "auto log capture is off: the NodeDiagnostic named auto-log-capture does not set spec.autoLogCapture.bucket"
	msgRequest = "capture requested"
	msgSkip    = "capture skipped: cooldown active"
)

func TestWorker_NoBucketLogsOffOnce(t *testing.T) {
	counts := map[string]int{}
	ch := make(chan manager.CaptureRequest, 2)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := NewWorker(ch, c, countingLogger(counts))

	// Two requests with no bucket configured: the "off" message logs once.
	req := manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", At: time.Now()}
	w.handle(context.Background(), req)
	w.handle(context.Background(), req)

	assert.Equal(t, 1, counts[msgOff], "off message must be logged once for repeated requests")
	assert.Equal(t, 0, counts[msgRequest])
}

func TestWorker_BucketHandlesRequest(t *testing.T) {
	counts := map[string]int{}
	ch := make(chan manager.CaptureRequest, 1)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
	w := NewWorker(ch, c, countingLogger(counts))

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", At: time.Now()})

	assert.Equal(t, 1, counts[msgRequest], "a configured bucket must produce a capture-requested log")
	assert.Equal(t, 0, counts[msgOff])
}

func TestWorker_StartReturnsNilOnCancel(t *testing.T) {
	ch := make(chan manager.CaptureRequest)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := NewWorker(ch, c, logr.Discard())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "Start must return nil when the context is canceled")
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after context cancel")
	}
}

func TestWorker_Cooldown(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	const condA = "NetworkingReady"
	const condB = "StorageReady"

	// step is one request: at offset from base, for a condition.
	type step struct {
		offset    time.Duration
		condition corev1.NodeConditionType
	}
	tests := []struct {
		name        string
		steps       []step
		wantRequest int
		wantSkip    int
	}{
		{
			name: "second request for same condition inside window is dropped",
			steps: []step{
				{0, condA},
				{29 * time.Minute, condA},
			},
			wantRequest: 1,
			wantSkip:    1,
		},
		{
			name: "request exactly at the window is handled",
			steps: []step{
				{0, condA},
				{30 * time.Minute, condA},
			},
			wantRequest: 2,
		},
		{
			name: "request after the window is handled",
			steps: []step{
				{0, condA},
				{31 * time.Minute, condA},
			},
			wantRequest: 2,
		},
		{
			name: "different conditions do not block each other",
			steps: []step{
				{0, condA},
				{1 * time.Minute, condB},
			},
			wantRequest: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			counts := map[string]int{}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).
				WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
			w := NewWorker(make(chan manager.CaptureRequest), c, countingLogger(counts))

			var cur time.Time
			w.now = func() time.Time { return cur }
			for _, s := range tc.steps {
				cur = base.Add(s.offset)
				w.handle(context.Background(), manager.CaptureRequest{Condition: s.condition, Reason: "Down"})
			}

			assert.Equal(t, tc.wantRequest, counts[msgRequest], "capture-requested count")
			assert.Equal(t, tc.wantSkip, counts[msgSkip], "cooldown-skip count")
		})
	}
}

func TestWorker_NoBucketDoesNotStartCooldown(t *testing.T) {
	counts := map[string]int{}
	// A NodeDiagnostic whose bucket we flip on later, backing the same client.
	nd := autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "", time.Unix(100, 0))
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(nd).Build()
	w := NewWorker(make(chan manager.CaptureRequest), c, countingLogger(counts))

	cur := time.Unix(1_000_000, 0)
	w.now = func() time.Time { return cur }

	// First request: no bucket, so nothing is captured and no cooldown starts.
	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
	assert.Equal(t, 0, counts[msgRequest])

	// Configure the bucket, then a request one minute later must be handled,
	// proving the earlier no-bucket request did not start a cooldown.
	nd.Spec.AutoLogCapture.Bucket = "my-bucket"
	require.NoError(t, c.Update(context.Background(), nd))

	cur = cur.Add(1 * time.Minute)
	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
	assert.Equal(t, 1, counts[msgRequest], "a request after a bucket is set must be handled")
	assert.Equal(t, 0, counts[msgSkip])
}
