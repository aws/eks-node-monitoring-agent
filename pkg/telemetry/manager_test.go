package telemetry

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/scrape"
)

type countingSender struct {
	mu sync.Mutex
	n  int
}

func (s *countingSender) Send(context.Context, *nodetelemetry.Report) (nodetelemetry.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return nodetelemetry.Result{Outcome: nodetelemetry.Accepted}, nil
}

func (s *countingSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func TestFirstReportTime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	a := FirstReportTime(now, 5*time.Minute, "node-a")
	assert.False(t, a.Before(now))
	assert.Less(t, a.Sub(now), 5*time.Minute)
	assert.NotEqual(t, a, FirstReportTime(now, 5*time.Minute, "node-b"), "nodes are spread out")
	assert.Zero(t, FirstReportTime(now.Add(7*time.Minute), 5*time.Minute, "node-a").Sub(a)%(5*time.Minute), "the offset doesn't depend on start time")
}

func TestManager_Schedule(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Unix(1_000_000, 0))
	sender := &countingSender{}
	m := NewManager(ManagerConfig{Interval: 5 * time.Minute, Node: nodetelemetry.NodeAttrs{NodeName: "node-a"}, Sender: sender, Clock: clk, ScrapeWait: time.Second, Logger: logr.Discard()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- m.Start(ctx) }()

	first := FirstReportTime(clk.Now(), 5*time.Minute, "node-a")
	require.Eventually(t, clk.HasWaiters, time.Second, time.Millisecond)
	clk.SetTime(first.Add(-time.Second))
	assert.Zero(t, sender.count())
	clk.SetTime(first)
	require.Eventually(t, func() bool { return sender.count() == 1 }, time.Second, time.Millisecond)
	require.Eventually(t, clk.HasWaiters, time.Second, time.Millisecond)
	clk.Step(5 * time.Minute)
	require.Eventually(t, func() bool { return sender.count() == 2 }, time.Second, time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Start did not return after cancel")
	}
}

type hung struct{ calls, release chan struct{} }

func (h hung) Scope() string { return "slow" }
func (h hung) Scrape(ctx context.Context) scrape.Result {
	h.calls <- struct{}{}
	<-h.release
	return scrape.Result{Scope: nodetelemetry.Scope{Name: "slow"}}
}

func TestManager_HungCollector(t *testing.T) {
	h := hung{calls: make(chan struct{}, 10), release: make(chan struct{})}
	defer close(h.release)
	sender := &countingSender{}
	m := NewManager(ManagerConfig{Collectors: []scrape.Collector{h}, ScrapeWait: 20 * time.Millisecond, Sender: sender, Logger: logr.Discard()})
	m.runInterval(context.Background(), time.Unix(0, 0), time.Unix(60, 0))
	m.runInterval(context.Background(), time.Unix(60, 0), time.Unix(120, 0))
	assert.Equal(t, 2, sender.count())
	assert.Len(t, h.calls, 1)
}

type panicking struct{}

func (panicking) Scope() string { return "agent" }

func (panicking) Scrape(context.Context) scrape.Result { panic("malformed response") }

func TestManager_PanickingCollector(t *testing.T) {
	sender := &countingSender{}
	m := NewManager(ManagerConfig{Collectors: []scrape.Collector{panicking{}}, ScrapeWait: time.Second, Sender: sender, Logger: logr.Discard()})
	results := m.collect(context.Background())
	require.Len(t, results, 1)
	assert.Equal(t, scrape.ReasonParseError, results[0].Failure, "a panic fails the scrape")
	assert.Equal(t, "agent", results[0].Scope.Name)

	m.runInterval(context.Background(), time.Unix(0, 0), time.Unix(60, 0))
	assert.Equal(t, 1, sender.count(), "the report still goes out")
}

type scriptedSender struct{ results []nodetelemetry.Result }

func (s *scriptedSender) Send(context.Context, *nodetelemetry.Report) (nodetelemetry.Result, error) {
	r := s.results[0]
	s.results = s.results[1:]
	return r, nil
}

func TestManager_LogsAPIRegistrationChanges(t *testing.T) {
	notFound := nodetelemetry.Result{Outcome: nodetelemetry.Dropped, Status: http.StatusNotFound}
	accepted := nodetelemetry.Result{Outcome: nodetelemetry.Accepted, Status: http.StatusOK}
	transport := nodetelemetry.Result{Outcome: nodetelemetry.Hold}
	var logs []string
	m := NewManager(ManagerConfig{
		Sender: &scriptedSender{results: []nodetelemetry.Result{notFound, notFound, transport, notFound, accepted, accepted, notFound}},
		Logger: funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{}),
	})
	for i := 0; i < 7; i++ {
		m.runInterval(context.Background(), time.Unix(int64(i)*60, 0), time.Unix(int64(i+1)*60, 0))
	}
	var msgs []string
	for _, l := range logs {
		for _, want := range []string{"telemetry API is not registered", "telemetry API is registered", "telemetry report rejected"} {
			if strings.Contains(l, `"msg"="`+want) {
				msgs = append(msgs, want)
			}
		}
	}
	assert.Equal(t, []string{
		"telemetry API is not registered",
		"telemetry API is registered",
		"telemetry API is not registered",
	}, msgs, "logged once when it goes missing and once when it comes back; a transport error changes nothing")
}

func TestResolveMetrics_CapsMaxSeriesAtTheAPILimit(t *testing.T) {
	got := map[string]int{}
	for _, m := range resolveMetrics([]config.MetricSpec{
		{Name: "small", MaxSeries: 10},
		{Name: "huge", MaxSeries: 500},
		{Name: "default"},
	}, config.DefaultMaxSeries) {
		got[m.Name] = m.MaxSeries
	}
	assert.Equal(t, map[string]int{"small": 10, "huge": nodetelemetry.MaxPointsPerMetric, "default": config.DefaultMaxSeries}, got)
	assert.Equal(t, nodetelemetry.MaxPointsPerMetric, resolveMetrics([]config.MetricSpec{{Name: "m"}}, 200)[0].MaxSeries, "a target default above the limit is capped too")
}

// TestBuildCollectors_InProcessTarget covers the wiring a config drives: a
// target with an endpoint is scraped over HTTP, one without is read from the
// agent's own registry, and only the latter's absence of a timeout keeps the
// interval's wait from growing.
func TestBuildCollectors_InProcessTarget(t *testing.T) {
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "nma_test_gauge"})
	registry.MustRegister(gauge)
	gauge.Set(1)

	endpoint := config.TargetEndpoint{Address: "127.0.0.1", Port: 61678}
	cfg := &config.Config{Targets: []config.Target{
		{Component: "ipamd", Endpoint: &endpoint, Metrics: []config.MetricSpec{{Name: "awscni_assigned_ip_addresses"}}},
		{
			Component: "node-monitoring-agent",
			// no maxSeries: it must be resolved, or every series would be dropped
			Metrics: []config.MetricSpec{{Name: "nma_test_gauge", Type: config.MetricTypeGauge}},
		},
	}}

	collectors, _ := BuildCollectors(cfg, logr.Discard(), registry)
	require.Len(t, collectors, 2, "both targets get a collector")

	byScope := map[string]scrape.Collector{}
	for _, collector := range collectors {
		byScope[collector.Scope()] = collector
	}
	assert.IsType(t, &scrape.HTTPCollector{}, byScope["ipamd"],
		"a target with an endpoint is scraped over HTTP")
	require.IsType(t, &scrape.RegistryCollector{}, byScope["node-monitoring-agent"],
		"a target without one is read in process")

	res := byScope["node-monitoring-agent"].Scrape(context.Background())
	require.Empty(t, res.Failure)
	require.Len(t, res.Metrics, 1, "the in-process target reads the given gatherer")
	assert.Equal(t, "nma_test_gauge", res.Metrics[0].Name)
	assert.Len(t, res.Metrics[0].Gauges, 1, "a metric without maxSeries gets the target's default")

	inProcessOnly := &config.Config{Targets: cfg.Targets[1:]}
	_, inProcessWait := BuildCollectors(inProcessOnly, logr.Discard(), registry)
	assert.Equal(t, time.Second, inProcessWait,
		"the in-process target adds no timeout, so its wait is only the slack")
}
