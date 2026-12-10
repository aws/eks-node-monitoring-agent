package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/e2e/soak/analysis"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/churn"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/collector"
)

const (
	requestParam = "/nma-soak/beta/request"
	resultParam  = "/nma-soak/beta/result"
	image        = "602401143452.dkr.ecr.us-west-2.amazonaws.com/eks/eks-node-monitoring-agent:v1.7.4-eksbuild.1"
	mi           = 1 << 20
)

type fakeStore struct {
	values map[string]string
	puts   map[string][]string
	putErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{values: map[string]string{}, puts: map[string][]string{}}
}

func (s *fakeStore) Get(_ context.Context, name string) (string, bool, error) {
	v, ok := s.values[name]
	return v, ok, nil
}

func (s *fakeStore) Put(_ context.Context, name, value string) error {
	if s.putErr != nil {
		return s.putErr
	}
	s.values[name] = value
	s.puts[name] = append(s.puts[name], value)
	return nil
}

func (s *fakeStore) request(t *testing.T, req Request) {
	t.Helper()
	data, err := json.Marshal(req)
	require.NoError(t, err)
	s.values[requestParam] = string(data)
}

func (s *fakeStore) result(t *testing.T) ReleaseResult {
	t.Helper()
	raw, ok := s.values[resultParam]
	require.True(t, ok, "no result written")
	var r ReleaseResult
	require.NoError(t, json.Unmarshal([]byte(raw), &r))
	return r
}

func (s *fakeStore) statuses(t *testing.T) []Status {
	t.Helper()
	var out []Status
	for _, raw := range s.puts[resultParam] {
		var r ReleaseResult
		require.NoError(t, json.Unmarshal([]byte(raw), &r))
		out = append(out, r.Status)
	}
	return out
}

// fakeSampler returns one sample per node, with values from fn.
type fakeSampler struct {
	now   func() time.Time
	nodes []string
	fn    func(elapsed time.Duration) map[string]float64
	start time.Time
	err   error
}

func (f *fakeSampler) Collect(context.Context) ([]collector.Sample, error) {
	var out []collector.Sample
	for _, node := range f.nodes {
		out = append(out, collector.Sample{Time: f.now(), Node: node, Pod: "nma-" + node, Pool: "soak", Values: f.fn(f.now().Sub(f.start))})
	}
	return out, f.err
}

type fakeMetrics struct {
	samples      int
	churn        []churn.Stats
	results      []analysis.Result
	heartbeats   int
	sampleErrors []int
}

func (m *fakeMetrics) PublishSampleErrors(_ context.Context, failed int, _ time.Time) error {
	m.sampleErrors = append(m.sampleErrors, failed)
	return nil
}

func (m *fakeMetrics) PublishSamples(_ context.Context, s []collector.Sample) error {
	m.samples += len(s)
	return nil
}

func (m *fakeMetrics) PublishChurn(_ context.Context, s churn.Stats, _ time.Time) error {
	m.churn = append(m.churn, s)
	return nil
}

func (m *fakeMetrics) PublishResult(_ context.Context, r analysis.Result, _ time.Time) error {
	m.results = append(m.results, r)
	return nil
}

func (m *fakeMetrics) PublishHeartbeat(context.Context, time.Time) error {
	m.heartbeats++
	return nil
}

type fakeRollout struct {
	done       bool
	lastImage  string
	desired    int
	desiredErr error
}

func (r *fakeRollout) DesiredAgents(context.Context) (int, error) {
	return r.desired, r.desiredErr
}

func (r *fakeRollout) RolledOut(_ context.Context, imageURI string) (bool, string, error) {
	r.lastImage = imageURI
	if r.done {
		return true, "", nil
	}
	return false, "1 of 11 agent pods updated", nil
}

// fakeChurn is cumulative like the real churner: each Stats call reports
// more pods created and Ready, unless stalled.
type fakeChurn struct {
	stats   churn.Stats
	stalled bool
}

func (f *fakeChurn) Stats() churn.Stats {
	if !f.stalled {
		f.stats.Created += 120
		f.stats.Ready += 118
	}
	return f.stats
}

func flat(time.Duration) map[string]float64 {
	return map[string]float64{
		collector.HeapInuse: 30 * mi, collector.HeapAlloc: 24 * mi, collector.RuntimeSys: 60 * mi,
		collector.RSS: 80 * mi, collector.WorkingSet: 82 * mi, collector.Goroutines: 100,
		collector.OpenFDs: 30, collector.Restarts: 0, collector.OOMKilled: 0,
	}
}

func heapLeak(elapsed time.Duration) map[string]float64 {
	v := flat(elapsed)
	v[collector.HeapInuse] += 4 * mi * elapsed.Hours()
	return v
}

type harness struct {
	t       *testing.T
	c       *Controller
	store   *fakeStore
	sampler *fakeSampler
	metrics *fakeMetrics
	rollout *fakeRollout
	churn   *fakeChurn
	now     time.Time
}

func newHarness(t *testing.T, recordOnly bool) *harness {
	t.Helper()
	th, err := analysis.DefaultThresholds()
	require.NoError(t, err)
	th.RecordOnly = recordOnly
	h := &harness{
		t: t, store: newFakeStore(), metrics: &fakeMetrics{}, rollout: &fakeRollout{desired: 2}, churn: &fakeChurn{},
		now: time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC),
	}
	h.sampler = &fakeSampler{now: func() time.Time { return h.now }, nodes: []string{"node-a", "node-b"}, fn: flat, start: h.now}
	h.c = New(Config{
		RequestParameter: requestParam,
		ResultParameter:  resultParam,
		Window:           DefaultWindow,
		RolloutTimeout:   DefaultRolloutTimeout,
		Thresholds:       th,
	}, h.store, h.sampler, h.metrics, h.rollout, h.churn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.c.now = func() time.Time { return h.now }
	return h
}

// advance runs the controller's loops for d: Collect every 30s, Tick every minute.
func (h *harness) advance(d time.Duration) {
	h.t.Helper()
	for end := h.now.Add(d); h.now.Before(end); {
		h.now = h.now.Add(DefaultCollectInterval)
		h.c.Collect(context.Background())
		if h.now.Second() == 0 {
			h.c.Tick(context.Background())
		}
	}
}

func TestReleaseRunsFullWindowAndPasses(t *testing.T) {
	h := newHarness(t, false)
	h.store.request(t, Request{ReleaseID: "evt-1", ReleaseVersion: "v1.7.4-eksbuild.1", ImageURI: image})
	require.NoError(t, h.c.Start(context.Background()))
	assert.Equal(t, StatusRollingOut, h.store.result(t).Status)

	h.advance(10 * time.Minute)
	assert.Equal(t, StatusRollingOut, h.store.result(t).Status, "the window waits for the rollout")
	assert.Equal(t, image, h.rollout.lastImage)

	h.rollout.done = true
	h.advance(time.Minute)
	r := h.store.result(t)
	require.Equal(t, StatusEvaluating, r.Status)
	require.NotNil(t, r.WindowStart)
	windowStart := *r.WindowStart

	h.advance(DefaultWindow - time.Minute)
	assert.Equal(t, StatusEvaluating, h.store.result(t).Status, "not finished before the window ends")
	h.advance(time.Minute)

	r = h.store.result(t)
	assert.Equal(t, StatusComplete, r.Status)
	assert.Equal(t, analysis.VerdictPass, r.Verdict)
	assert.True(t, r.Passed())
	assert.Equal(t, "evt-1", r.ReleaseID)
	assert.Equal(t, image, r.ImageURI)
	require.NotNil(t, r.Analysis)
	assert.Equal(t, 2, r.Analysis.Nodes)
	assert.Equal(t, windowStart, r.Analysis.WindowStart)
	assert.Equal(t, DefaultWindow, r.WindowEnd.Sub(windowStart))
	assert.Equal(t, []Status{StatusRollingOut, StatusEvaluating, StatusComplete}, h.store.statuses(t))
	require.Len(t, h.metrics.results, 1, "the window result is published for alarms")
}

func TestLeakFailsRelease(t *testing.T) {
	h := newHarness(t, false)
	h.rollout.done = true
	h.store.request(t, Request{ReleaseID: "evt-1", ImageURI: image})
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Minute)
	h.sampler.start = h.now
	h.sampler.fn = heapLeak
	h.advance(DefaultWindow)

	r := h.store.result(t)
	assert.Equal(t, StatusComplete, r.Status)
	assert.Equal(t, analysis.VerdictFail, r.Verdict)
	assert.False(t, r.Passed())
	assert.True(t, r.Analysis.Has(analysis.CheckSlope))
}

func TestRecordOnlyLeakStillPasses(t *testing.T) {
	h := newHarness(t, true)
	h.rollout.done = true
	h.store.request(t, Request{ReleaseID: "evt-1"})
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Minute)
	h.sampler.start = h.now
	h.sampler.fn = heapLeak
	h.advance(DefaultWindow)

	r := h.store.result(t)
	assert.Equal(t, analysis.VerdictRecordOnly, r.Verdict)
	assert.True(t, r.Passed(), "record-only reports findings without blocking the release")
	assert.NotEmpty(t, r.Analysis.Findings)
}

func TestRolloutTimeout(t *testing.T) {
	h := newHarness(t, false)
	h.store.request(t, Request{ReleaseID: "evt-1", ImageURI: image})
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(DefaultRolloutTimeout)

	r := h.store.result(t)
	assert.Equal(t, StatusRolloutTimeout, r.Status)
	assert.Equal(t, analysis.VerdictFail, r.Verdict)
	assert.False(t, r.Passed())
	assert.Contains(t, r.Detail, "1 of 11 agent pods updated")

	h.rollout.done = true
	h.advance(time.Hour)
	assert.Equal(t, StatusRolloutTimeout, h.store.result(t).Status, "a timed-out release isn't retried")
}

func TestHandledReleaseIsNotRerunAfterRestart(t *testing.T) {
	h := newHarness(t, false)
	h.store.request(t, Request{ReleaseID: "evt-1"})
	prev, err := json.Marshal(ReleaseResult{Request: Request{ReleaseID: "evt-1"}, Status: StatusComplete, Verdict: analysis.VerdictPass})
	require.NoError(t, err)
	h.store.values[resultParam] = string(prev)

	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Hour)
	assert.Empty(t, h.store.puts[resultParam], "the stored result must not be overwritten")
}

func TestUnfinishedReleaseRestartsAfterRestart(t *testing.T) {
	h := newHarness(t, false)
	h.store.request(t, Request{ReleaseID: "evt-1"})
	prev, err := json.Marshal(ReleaseResult{Request: Request{ReleaseID: "evt-1"}, Status: StatusEvaluating})
	require.NoError(t, err)
	h.store.values[resultParam] = string(prev)

	require.NoError(t, h.c.Start(context.Background()))
	assert.Equal(t, StatusRollingOut, h.store.result(t).Status, "the window starts over since its samples were lost")
}

func TestNewReleaseSupersedesInFlightRelease(t *testing.T) {
	h := newHarness(t, false)
	h.rollout.done = true
	h.store.request(t, Request{ReleaseID: "evt-1"})
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Hour)

	h.store.request(t, Request{ReleaseID: "evt-2"})
	h.advance(time.Minute)
	assert.Equal(t, []Status{StatusRollingOut, StatusEvaluating, StatusSuperseded, StatusRollingOut, StatusEvaluating}, h.store.statuses(t))
	r := h.store.result(t)
	assert.Equal(t, "evt-2", r.ReleaseID)
	assert.Equal(t, StatusEvaluating, r.Status)
}

func TestRollingWindowsBetweenReleases(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))
	h.sampler.fn = heapLeak
	h.advance(2 * DefaultWindow)

	assert.Empty(t, h.store.puts[resultParam], "rolling windows don't write a release result")
	require.Len(t, h.metrics.results, 2, "each rolling window publishes its result so leaks still alarm")
	for _, r := range h.metrics.results {
		assert.Equal(t, analysis.VerdictFail, r.Verdict)
	}
}

func TestWindowOnlyKeepsItsOwnSamples(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(DefaultWindow + time.Hour)
	assert.LessOrEqual(t, len(h.c.samples), 2*int(time.Hour/DefaultCollectInterval)+2, "samples are dropped when a window ends")
}

func TestTickPublishesHeartbeatAndChurn(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(5 * time.Minute)
	assert.Equal(t, 5, h.metrics.heartbeats)
	assert.Len(t, h.metrics.churn, 5)
	assert.Equal(t, 5*2*2, h.metrics.samples, "two nodes sampled every 30s")
}

func TestHeartbeatContinuesWhenSamplingFails(t *testing.T) {
	h := newHarness(t, false)
	h.sampler.err = errors.New("proxy refused")
	h.sampler.nodes = nil
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(3 * time.Minute)
	assert.Equal(t, 3, h.metrics.heartbeats)
	assert.Zero(t, h.metrics.samples)
}

// runRelease runs a full window for req on a flat build.
func (h *harness) runRelease(req Request) ReleaseResult {
	h.t.Helper()
	h.rollout.done = true
	h.store.request(h.t, req)
	h.advance(time.Minute + DefaultWindow)
	return h.store.result(h.t)
}

func TestIncompleteWindowFailsRelease(t *testing.T) {
	cases := map[string]struct {
		setup func(h *harness)
		check analysis.Check
	}{
		"an agent is never sampled": {
			setup: func(h *harness) { h.rollout.desired = 3 },
			check: analysis.CheckMissingNodes,
		},
		"the expected agent count is unknown": {
			setup: func(h *harness) { h.rollout.desiredErr = errors.New("daemonset not found") },
			check: analysis.CheckMissingNodes,
		},
		"churn stalls": {
			setup: func(h *harness) { h.churn.stalled = true },
			check: analysis.CheckChurnInactive,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, true)
			tc.setup(h)
			require.NoError(t, h.c.Start(context.Background()))
			r := h.runRelease(Request{ReleaseID: "evt-1", ImageURI: image})
			assert.Equal(t, StatusComplete, r.Status)
			assert.Equal(t, analysis.VerdictFail, r.Verdict, "an incomplete window fails even in record-only mode")
			assert.False(t, r.Passed())
			assert.True(t, r.Analysis.Has(tc.check), "findings: %+v", r.Analysis.Findings)
		})
	}
}

func TestWindowChurnIsCountedFromWindowStart(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Hour)
	// churn stops: the totals so far are large, but the next window has none.
	h.churn.stalled = true
	r := h.runRelease(Request{ReleaseID: "evt-1", ImageURI: image})
	assert.True(t, r.Analysis.Has(analysis.CheckChurnInactive))
	require.NotNil(t, r.Analysis.Churn)
	assert.Zero(t, r.Analysis.Churn.Created)
}

func TestCollectPublishesSampleErrors(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))

	h.c.Collect(context.Background())
	h.sampler.err = collector.Errors{errors.New("node-c: timeout"), errors.New("node-d: refused")}
	h.c.Collect(context.Background())
	h.sampler.err = errors.New("listing agent pods: forbidden")
	h.c.Collect(context.Background())

	assert.Equal(t, []int{0, 2, 1}, h.metrics.sampleErrors)
	assert.Equal(t, 3*2, h.metrics.samples, "samples from the agents that answered are still kept")
	assert.Len(t, h.c.samples, 3*2)
}

func TestReusedReleaseIDWithNewImageGetsItsOwnWindow(t *testing.T) {
	h := newHarness(t, false)
	require.NoError(t, h.c.Start(context.Background()))
	first := h.runRelease(Request{ReleaseID: "evt-1", ImageURI: image})
	require.Equal(t, StatusComplete, first.Status)

	other := image + "-rc2"
	h.store.request(t, Request{ReleaseID: "evt-1", ImageURI: other})
	h.advance(time.Minute)
	r := h.store.result(t)
	assert.Equal(t, StatusEvaluating, r.Status)
	assert.Equal(t, other, r.ImageURI)
}

func TestRestartRerunsReleaseWhenRequestChanged(t *testing.T) {
	h := newHarness(t, false)
	prev, err := json.Marshal(ReleaseResult{Request: Request{ReleaseID: "evt-1", ImageURI: image}, Status: StatusComplete, Verdict: analysis.VerdictPass})
	require.NoError(t, err)
	h.store.values[resultParam] = string(prev)
	h.store.request(t, Request{ReleaseID: "evt-1", ImageURI: image + "-rc2"})

	require.NoError(t, h.c.Start(context.Background()))
	assert.Equal(t, StatusRollingOut, h.store.result(t).Status)
}

func TestWriteResultTrimsFindings(t *testing.T) {
	h := newHarness(t, false)
	findings := make([]analysis.Finding, maxStoredFindings+5)
	for i := range findings {
		findings[i] = analysis.Finding{Node: "node-a", Check: analysis.CheckSlope, Message: "growing"}
	}
	result := &ReleaseResult{Request: Request{ReleaseID: "evt-1"}, Status: StatusComplete, Analysis: &analysis.Result{Findings: findings}}
	h.c.writeResult(context.Background(), result, h.now)

	stored := h.store.result(t)
	assert.Len(t, stored.Analysis.Findings, maxStoredFindings)
	assert.Contains(t, stored.Analysis.Notes, "5 more findings omitted; see the soak controller logs")
	assert.Len(t, result.Analysis.Findings, maxStoredFindings+5, "the in-memory result keeps every finding")
}

func TestFailedResultWriteDoesNotStopTheController(t *testing.T) {
	h := newHarness(t, false)
	h.store.putErr = errors.New("throttled")
	h.rollout.done = true
	h.store.request(t, Request{ReleaseID: "evt-1"})
	require.NoError(t, h.c.Start(context.Background()))
	h.advance(time.Minute + DefaultWindow)

	_, written := h.store.values[resultParam]
	assert.False(t, written, "a missing result blocks the pipeline rather than passing it")
	require.Len(t, h.metrics.results, 1, "the window still finishes and publishes")
	assert.Equal(t, int((time.Minute+DefaultWindow)/time.Minute), h.metrics.heartbeats, "ticks keep running")

	h.store.putErr = nil
	h.store.request(t, Request{ReleaseID: "evt-2"})
	h.advance(time.Minute)
	assert.Equal(t, "evt-2", h.store.result(t).ReleaseID, "later writes recover")
}
