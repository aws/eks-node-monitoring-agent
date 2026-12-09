package autocapture

import (
	"context"
	"os"
	"path/filepath"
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
	w := NewWorker(ch, c, "", countingLogger(counts))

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
	w := NewWorker(ch, c, "", countingLogger(counts))

	w.handle(context.Background(), manager.CaptureRequest{Condition: "NetworkingReady", Reason: "Down", At: time.Now()})

	assert.Equal(t, 1, counts[msgRequest], "a configured bucket must produce a capture-requested log")
	assert.Equal(t, 0, counts[msgOff])
}

func TestWorker_StartReturnsNilOnCancel(t *testing.T) {
	ch := make(chan manager.CaptureRequest)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	w := NewWorker(ch, c, "", logr.Discard())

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
			w := NewWorker(make(chan manager.CaptureRequest), c, "", countingLogger(counts))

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
	w := NewWorker(make(chan manager.CaptureRequest), c, "", countingLogger(counts))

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

// persistWorker builds a worker whose clock is fixed at now and whose cooldown
// state lives at path.
func persistWorker(t *testing.T, path string, now time.Time, counts map[string]int) *Worker {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(autoLogDiagnostic(v1alpha1.AutoLogCaptureObjectName, "my-bucket", time.Unix(100, 0))).Build()
	w := NewWorker(make(chan manager.CaptureRequest), c, path, countingLogger(counts))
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
	w := NewWorker(make(chan manager.CaptureRequest), c, path, logr.Discard())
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
