package autocapture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/captureguard"
)

// countingLogger records each emitted message so tests can assert how many
// times a given line was logged.
func countingLogger(counts map[string]int) logr.Logger {
	return logr.New(&countingSink{counts: counts})
}

// countingLoggerWithErrors is countingLogger that also keeps each Error call's error.
func countingLoggerWithErrors(counts map[string]int, errs map[string]error) logr.Logger {
	return logr.New(&countingSink{counts: counts, errs: errs})
}

type countingSink struct {
	counts map[string]int
	// errs is optional; when set, Error also keeps the error for each message.
	errs map[string]error
	// kvs is optional; when set, Info also keeps the last key-values for each message.
	kvs map[string][]any
}

func (s *countingSink) Init(logr.RuntimeInfo)          {}
func (s *countingSink) Enabled(int) bool               { return true }
func (s *countingSink) WithValues(...any) logr.LogSink { return s }
func (s *countingSink) WithName(string) logr.LogSink   { return s }
func (s *countingSink) Info(level int, msg string, kv ...any) {
	s.counts[msg]++
	if s.kvs != nil {
		s.kvs[msg] = kv
	}
}
func (s *countingSink) Error(err error, msg string, kv ...any) {
	s.counts[msg]++
	if s.errs != nil {
		s.errs[msg] = err
	}
}

// newTestWorker is NewWorker with up served by a fake factory, so no test reaches AWS.
func newTestWorker(requests <-chan manager.CaptureRequest, reader client.Reader, runtimeContext *config.RuntimeContext, guard *captureguard.Guard, nodeName string, up objectUploader, log logr.Logger) *Worker {
	w := NewWorker(requests, reader, runtimeContext, guard, nodeName, "", log)
	w.newUploader = func(context.Context) (objectUploader, error) { return up, nil }
	return w
}

const (
	msgOff       = "auto log capture is off: the NodeDiagnostic named auto-log-capture does not set spec.autoLogCapture.bucket"
	msgRequest   = "capture requested"
	msgSkip      = "capture skipped: cooldown active"
	msgSkipGuard = "capture skipped: another log collection is running"
	msgCollected = "capture finished"
	msgStep      = "collector collected"
	msgSkipDisk  = "capture not collected: not enough free disk"
	msgTimedOut  = "capture timed out, collector may be blocked on host I/O"
	msgStopped   = "capture stopped"
	msgFailed    = "failed to collect logs for capture"
)

// collectFunc is the shape of Worker.collect.
type collectFunc = func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error)

// stubCollect fakes w.collect: it counts calls and reports nSteps steps.
func stubCollect(nSteps int) (fn collectFunc, calls *int) {
	n := 0
	fn = func(ctx context.Context, _ []v1alpha1.LogCategory, _ Trigger, handle StepFunc) (Summary, error) {
		n++
		var summary Summary
		for i := 0; i < nSteps; i++ {
			step := Step{Name: "Base/step" + strconv.Itoa(i), Files: 2, Bytes: 4}
			if err := handle(ctx, step); err != nil {
				return summary, err
			}
			summary.Steps++
			summary.Files += step.Files
			summary.Bytes += step.Bytes
		}
		return summary, nil
	}
	return fn, &n
}

func TestWorker_NoBucketLogsOffOnce(t *testing.T) {
	counts := map[string]int{}
	ch := make(chan manager.CaptureRequest, 2)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := newTestWorker(ch, c, nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLogger(counts))
	collectFn, calls := stubCollect(1)
	w.collect = collectFn
	builds := 0
	w.newUploader = func(context.Context) (objectUploader, error) {
		builds++
		return &fakeUploader{}, nil
	}

	// Two requests with no bucket configured: the "off" message logs once.
	req := manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", At: time.Now()}
	w.handle(context.Background(), req)
	w.handle(context.Background(), req)

	assert.Equal(t, 1, counts[msgOff], "off message must be logged once for repeated requests")
	assert.Equal(t, 0, counts[msgRequest])
	assert.Equal(t, 0, *calls, "no bucket must not trigger collection")
	assert.Equal(t, 0, builds, "no bucket must not build an S3 client")
}

func TestWorker_BucketHandlesRequest(t *testing.T) {
	counts := map[string]int{}
	ch := make(chan manager.CaptureRequest, 1)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
	w := newTestWorker(ch, c, nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLogger(counts))
	collectFn, _ := stubCollect(0)
	w.collect = collectFn

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", At: time.Now()})

	assert.Equal(t, 1, counts[msgRequest], "a configured bucket must produce a capture-requested log")
	assert.Equal(t, 0, counts[msgOff])
}

func TestWorker_StartReturnsNilOnCancel(t *testing.T) {
	ch := make(chan manager.CaptureRequest)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := newTestWorker(ch, c, nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, logr.Discard())
	w.stepRoot = t.TempDir()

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

func TestWorker_StartCleansStaleStepFolders(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, stepDirPrefix+"crashed")
	fresh := filepath.Join(root, stepDirPrefix+"live")
	require.NoError(t, os.Mkdir(stale, 0o700))
	require.NoError(t, os.Mkdir(fresh, 0o700))
	old := time.Now().Add(-2 * staleStepAge)
	require.NoError(t, os.Chtimes(stale, old, old))

	w := NewWorker(make(chan manager.CaptureRequest), fake.NewClientBuilder().WithScheme(testScheme(t)).Build(),
		nil, &captureguard.Guard{}, "node-1", "", logr.Discard())
	w.stepRoot = root
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, w.Start(ctx))

	assert.NoDirExists(t, stale)
	assert.DirExists(t, fresh)
}

func TestWorker_CleansStaleStepFoldersWhileRunning(t *testing.T) {
	root := t.TempDir()
	w := NewWorker(make(chan manager.CaptureRequest), fake.NewClientBuilder().WithScheme(testScheme(t)).Build(),
		nil, &captureguard.Guard{}, "node-1", "", logr.Discard())
	w.stepRoot = root
	w.cleanupEvery = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	defer func() { cancel(); <-done }()

	stale := filepath.Join(root, stepDirPrefix+"crashed")
	require.NoError(t, os.Mkdir(stale, 0o700))
	old := time.Now().Add(-2 * staleStepAge)
	require.NoError(t, os.Chtimes(stale, old, old))

	assert.Eventually(t, func() bool {
		_, err := os.Stat(stale)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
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
			w := newTestWorker(make(chan manager.CaptureRequest), c, nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLogger(counts))
			collectFn, calls := stubCollect(0)
			w.collect = collectFn

			var cur time.Time
			w.now = func() time.Time { return cur }
			for _, s := range tc.steps {
				cur = base.Add(s.offset)
				w.handle(context.Background(), manager.CaptureRequest{Condition: s.condition, Reason: "Down"})
			}

			assert.Equal(t, tc.wantRequest, counts[msgRequest], "capture-requested count")
			assert.Equal(t, tc.wantSkip, counts[msgSkip], "cooldown-skip count")
			assert.Equal(t, tc.wantRequest, *calls, "a request inside the cooldown must not collect")
		})
	}
}

func TestWorker_NoBucketDoesNotStartCooldown(t *testing.T) {
	counts := map[string]int{}
	// A NodeDiagnostic whose bucket we flip on later, backing the same client.
	nd := autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "", time.Unix(100, 0))
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(nd).Build()
	w := newTestWorker(make(chan manager.CaptureRequest), c, nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLogger(counts))
	collectFn, _ := stubCollect(0)
	w.collect = collectFn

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

func bucketClient(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
}

func TestWorker_LogsEachCollectorAndTotal(t *testing.T) {
	counts := map[string]int{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLogger(counts))
	collectFn, calls := stubCollect(2)
	w.collect = collectFn

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})

	assert.Equal(t, 1, *calls, "collect must be called once")
	assert.Equal(t, 2, counts[msgStep], "each finished collector must be logged")
	assert.Equal(t, 1, counts[msgCollected], "a successful capture must log 'capture finished' once")
}

func TestWorker_GuardSkipLogNamesTheHolder(t *testing.T) {
	counts, kvs := map[string]int{}, map[string][]any{}
	guard := &captureguard.Guard{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, guard, "node-1", &fakeUploader{},
		logr.New(&countingSink{counts: counts, kvs: kvs}))
	w.collect, _ = stubCollect(0)
	require.True(t, guard.TryAcquire("a previous NodeDiagnostic"))

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})

	require.Equal(t, 1, counts[msgSkipGuard])
	kv := kvs[msgSkipGuard]
	assert.Contains(t, kv, "heldBy")
	assert.Contains(t, kv, "a previous NodeDiagnostic")
	assert.Contains(t, kv, "heldFor")
}

func TestWorker_PassesTriggerToCollect(t *testing.T) {
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, logr.Discard())
	var got Trigger
	w.collect = func(_ context.Context, _ []v1alpha1.LogCategory, trigger Trigger, _ StepFunc) (Summary, error) {
		got = trigger
		return Summary{}, nil
	}

	at := time.Unix(1_000_000, 0)
	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", Message: "eth0 is down", At: at})

	assert.Equal(t, corev1.NodeConditionType("NetworkingReady"), got.Condition)
	assert.Equal(t, "Down", got.Reason)
	assert.Equal(t, "eth0 is down", got.Message)
	assert.Equal(t, at, got.At)
	assert.Equal(t, "node-1", got.Node)
	assert.NotEmpty(t, got.NMAVersion)
}

func TestWorker_GuardHeldSkipsCollectionAndFreesCooldown(t *testing.T) {
	counts := map[string]int{}
	guard := &captureguard.Guard{}
	ch := make(chan manager.CaptureRequest)
	c := bucketClient(t)
	w := newTestWorker(ch, c, nil, guard, "node-1", &fakeUploader{}, countingLogger(counts))
	collectFn, calls := stubCollect(0)
	w.collect = collectFn

	// The NodeDiagnostic controller holds the guard.
	require.True(t, guard.TryAcquire("a previous NodeDiagnostic"))

	req := manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"}
	w.handle(context.Background(), req)

	assert.Equal(t, 0, *calls, "collect must not run while the guard is held elsewhere")
	assert.Equal(t, 1, counts[msgSkipGuard], "a guard conflict must log the skip message")

	// The skipped request must not have consumed the cooldown.
	guard.Release()
	w.handle(context.Background(), req)
	assert.Equal(t, 1, *calls, "a later request must be collected once the guard is free")
	assert.Equal(t, 0, counts[msgSkip], "the earlier guard skip must not have consumed the cooldown")
}

func TestWorker_GuardFreedAfterHandleReturns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		collect collectFunc
	}{
		{
			name: "success",
			collect: func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
				return Summary{}, nil
			},
		},
		{
			name: "collect error",
			collect: func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
				return Summary{}, errors.New("collect boom")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := map[string]int{}
			guard := &captureguard.Guard{}
			w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, guard, "node-1", &fakeUploader{}, countingLogger(counts))
			calls := 0
			w.collect = func(ctx context.Context, cats []v1alpha1.LogCategory, trig Trigger, handle StepFunc) (Summary, error) {
				calls++
				return tc.collect(ctx, cats, trig, handle)
			}

			w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})

			assert.Equal(t, 1, calls, "collect must be called exactly once")
			assert.True(t, guard.TryAcquire("test"), "the guard must be free once handle returns")
			guard.Release()
		})
	}
}

// The guard must stay held while the collect goroutine runs, even after handle
// times out. The stub ignores ctx, so only the goroutine can explain a held guard.
func TestWorker_GuardHeldUntilCollectReturns(t *testing.T) {
	counts := map[string]int{}
	guard := &captureguard.Guard{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, guard, "node-1", &fakeUploader{}, countingLogger(counts))
	w.captureTimeout = 10 * time.Millisecond

	release := make(chan struct{})
	returned := make(chan struct{})
	w.collect = func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
		<-release
		close(returned)
		return Summary{}, errors.New("collect boom")
	}

	done := make(chan struct{})
	go func() {
		w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handle did not return after the capture timeout")
	}

	assert.False(t, guard.TryAcquire("test"), "the guard must still be held while collection is outstanding")

	close(release)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("stubbed collect never returned")
	}

	assert.Eventually(t, func() bool {
		return guard.TryAcquire("test")
	}, 2*time.Second, 10*time.Millisecond, "the guard must be released once collection actually finishes")
}

func TestWorker_CollectErrorIsLoggedNotFatal(t *testing.T) {
	counts := map[string]int{}
	errs := map[string]error{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLoggerWithErrors(counts, errs))
	wantErr := errors.New("collect boom")
	w.collect = func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
		return Summary{}, wantErr
	}

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
	assert.Equal(t, 0, counts[msgCollected], "a collect error must not log a successful collection")
	assert.Equal(t, 1, counts[msgFailed], "the collect error must be logged")
	assert.ErrorIs(t, errs[msgFailed], wantErr, "the logged error must be the one collect returned")
}

// A low-disk capture is a skip, not a failure, and keeps the cooldown entry.
func TestWorker_CollectLowDiskKeepsCooldown(t *testing.T) {
	counts := map[string]int{}
	errs := map[string]error{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, &captureguard.Guard{}, "node-1", &fakeUploader{}, countingLoggerWithErrors(counts, errs))
	calls := 0
	w.collect = func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
		calls++
		return Summary{}, fmt.Errorf("checking disk: %w", ErrLowDisk)
	}

	cur := time.Unix(1_000_000, 0)
	w.now = func() time.Time { return cur }
	req := manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"}

	w.handle(context.Background(), req)
	assert.Equal(t, 1, counts[msgSkipDisk], "low disk must log the skip message")
	assert.Equal(t, 0, counts[msgFailed], "low disk is a skip, not a collect failure")
	assert.Equal(t, 0, counts[msgCollected])

	cur = cur.Add(1 * time.Minute)
	w.handle(context.Background(), req)
	assert.Equal(t, 1, calls, "the cooldown entry must survive a low disk skip")
	assert.Equal(t, 1, counts[msgSkip], "the second request must hit the cooldown")
}

// handle must return at captureTimeout or agent shutdown when collect is
// stuck, and collect must see its context cancelled.
func TestWorker_CollectTimeoutReturns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		shutdown    bool
		wantTimeout int
		wantStopped int
	}{
		{name: "timer fires", wantTimeout: 1},
		{name: "agent stops", shutdown: true, wantStopped: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := map[string]int{}
			guard := &captureguard.Guard{}
			w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, guard, "node-1", &fakeUploader{}, countingLogger(counts))
			w.captureTimeout = 10 * time.Millisecond
			if tc.shutdown {
				w.captureTimeout = time.Hour
			}

			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			sawCancel := make(chan struct{})
			w.collect = func(ctx context.Context, _ []v1alpha1.LogCategory, _ Trigger, _ StepFunc) (Summary, error) {
				if tc.shutdown {
					stop()
				}
				<-ctx.Done()
				close(sawCancel)
				return Summary{}, ctx.Err()
			}

			done := make(chan struct{})
			go func() {
				w.handle(ctx, manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handle did not return after the capture timeout")
			}
			assert.Equal(t, tc.wantTimeout, counts[msgTimedOut], "a stuck collect must log the timeout message")
			assert.Equal(t, tc.wantStopped, counts[msgStopped], "shutdown must log the stopped message")

			select {
			case <-sawCancel:
			case <-time.After(5 * time.Second):
				t.Fatal("stubbed collect never saw its context cancelled")
			}
			assert.Eventually(t, func() bool {
				if guard.TryAcquire("test") {
					guard.Release()
					return true
				}
				return false
			}, 2*time.Second, 10*time.Millisecond, "the guard must be released once the abandoned collect returns")
		})
	}
}

// persistWorker builds a worker whose clock is fixed at now and whose cooldown
// state lives at path.
func persistWorker(t *testing.T, path string, now time.Time, counts map[string]int) *Worker {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
	w := NewWorker(make(chan manager.CaptureRequest), c, nil, &captureguard.Guard{}, "node-1", path, countingLogger(counts))
	collectFn, _ := stubCollect(0)
	w.collect = collectFn
	w.newUploader = func(context.Context) (objectUploader, error) { return &fakeUploader{}, nil }
	w.now = func() time.Time { return now }
	// NewWorker loaded the file with the real clock, before the override above
	// could apply, so load again with the fake one.
	if path != "" {
		w.lastCapture = loadCooldowns(path, now, w.cooldown, logr.Discard())
	}
	return w
}

func handleCond(w *Worker, cond corev1.NodeConditionType) {
	w.handle(context.Background(), manager.CaptureRequest{Condition: cond, Reason: "Down"})
}

func TestWorker_CooldownAcrossRestart(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	const cond = "NetworkingReady"
	tests := []struct {
		name        string
		restartAt   time.Duration
		wantRequest int
		wantSkip    int
	}{
		{"restart inside the window is remembered", 1 * time.Minute, 0, 1},
		{"restart past the window is handled", 31 * time.Minute, 1, 0},
		{"restart exactly at the window is handled", 30 * time.Minute, 1, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cooldown.json")
			handleCond(persistWorker(t, path, base, map[string]int{}), cond)
			counts := map[string]int{}
			handleCond(persistWorker(t, path, base.Add(tc.restartAt), counts), cond)
			assert.Equal(t, tc.wantRequest, counts[msgRequest])
			assert.Equal(t, tc.wantSkip, counts[msgSkip])
		})
	}
}

func TestWorker_CooldownFileMissing(t *testing.T) {
	counts := map[string]int{}
	path := filepath.Join(t.TempDir(), "sub", "cooldown.json")
	handleCond(persistWorker(t, path, time.Unix(1_000_000, 0), counts), "NetworkingReady")
	assert.Equal(t, 1, counts[msgRequest])
	assert.FileExists(t, path)
}

func TestWorker_CooldownFileCorrupt(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	path := filepath.Join(t.TempDir(), "cooldown.json")
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
	counts := map[string]int{}
	handleCond(persistWorker(t, path, base, counts), "NetworkingReady")
	assert.Equal(t, 1, counts[msgRequest])
	// The rewritten file must be valid: a new worker honors its cooldown.
	counts2 := map[string]int{}
	handleCond(persistWorker(t, path, base.Add(time.Minute), counts2), "NetworkingReady")
	assert.Equal(t, 1, counts2[msgSkip])
}

func TestWorker_CooldownFileInFuture(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	path := filepath.Join(t.TempDir(), "cooldown.json")
	require.NoError(t, saveCooldowns(path, map[corev1.NodeConditionType]time.Time{"NetworkingReady": base.Add(10 * time.Minute)}))
	counts := map[string]int{}
	handleCond(persistWorker(t, path, base, counts), "NetworkingReady")
	assert.Equal(t, 1, counts[msgRequest])
	assert.Equal(t, 0, counts[msgSkip])
}

func TestWorker_CooldownConditionsPersistIndependently(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	path := filepath.Join(t.TempDir(), "cooldown.json")
	w := persistWorker(t, path, base, map[string]int{})
	handleCond(w, "NetworkingReady")
	handleCond(w, "StorageReady")
	counts := map[string]int{}
	w2 := persistWorker(t, path, base.Add(time.Minute), counts)
	handleCond(w2, "NetworkingReady")
	handleCond(w2, "StorageReady")
	handleCond(w2, "KernelReady")
	assert.Equal(t, 2, counts[msgSkip])
	assert.Equal(t, 1, counts[msgRequest])
}

func TestWorker_CooldownFileUnwritable(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(parent, []byte("x"), 0o600))
	counts := map[string]int{}
	w := persistWorker(t, filepath.Join(parent, "cooldown.json"), time.Unix(1_000_000, 0), counts)
	assert.NotPanics(t, func() { handleCond(w, "NetworkingReady") })
	assert.Equal(t, 1, counts[msgRequest])
}

func TestWorker_NoBucketCreatesNoCooldownFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cooldown.json")
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := NewWorker(make(chan manager.CaptureRequest), c, nil, &captureguard.Guard{}, "node-1", path, logr.Discard())
	handleCond(w, "NetworkingReady")
	assert.NoFileExists(t, path)
}

func TestWorker_CooldownLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cooldown.json")
	w := persistWorker(t, path, time.Unix(1_000_000, 0), map[string]int{})
	handleCond(w, "NetworkingReady")
	handleCond(w, "StorageReady")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "cooldown.json", entries[0].Name())
}

func TestWorker_EmptyCooldownFileNeverWrites(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	w := persistWorker(t, "", time.Unix(1_000_000, 0), map[string]int{})
	handleCond(w, "NetworkingReady")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestWorker_GuardBusyDropIsNotRememberedAfterRestart(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	path := filepath.Join(t.TempDir(), "cooldown.json")
	guard := &captureguard.Guard{}
	w := persistWorker(t, path, base, map[string]int{})
	w.guard = guard
	require.True(t, guard.TryAcquire("test"))
	handleCond(w, "NetworkingReady")

	counts := map[string]int{}
	w2 := persistWorker(t, path, base.Add(time.Minute), counts)
	handleCond(w2, "NetworkingReady")
	assert.Equal(t, 1, counts[msgRequest], "a dropped request must not block a capture after a restart")
	assert.Equal(t, 0, counts[msgSkip])
}

// Without a recover in the worker goroutine a panic would skip guard.Release
// and end the agent.
func TestWorker_PanicInCollectIsRecoveredAndReleasesGuard(t *testing.T) {
	counts := map[string]int{}
	errs := map[string]error{}
	guard := &captureguard.Guard{}
	w := newTestWorker(make(chan manager.CaptureRequest), bucketClient(t), nil, guard, "node-1", &fakeUploader{}, countingLoggerWithErrors(counts, errs))
	w.collect = func(context.Context, []v1alpha1.LogCategory, Trigger, StepFunc) (Summary, error) {
		panic("collect exploded")
	}
	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down"})
	assert.True(t, guard.TryAcquire("test"), "the guard must be free after a panic")
	guard.Release()
	assert.Equal(t, 1, counts[msgFailed], "the panic must be logged as a failed capture")
	assert.ErrorContains(t, errs[msgFailed], "collect exploded")
}
