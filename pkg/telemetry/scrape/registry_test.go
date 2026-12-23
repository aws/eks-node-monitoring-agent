package scrape

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

const nmaScope = "node-monitoring-agent"

// failingGatherer stands in for a registry whose collectors error.
type failingGatherer struct{}

func (failingGatherer) Gather() ([]*dto.MetricFamily, error) {
	return nil, errors.New("a collector failed")
}

func registryCollector(t *testing.T, gatherer prometheus.Gatherer, specs ...config.MetricSpec) *RegistryCollector {
	t.Helper()
	for i := range specs {
		if specs[i].MaxSeries == 0 {
			specs[i].MaxSeries = 10
		}
	}
	return NewRegistryCollector(RegistryConfig{Scope: nmaScope, Metrics: specs, Gatherer: gatherer})
}

func TestRegistryCollector_GaugesAndAllowlist(t *testing.T) {
	registry := prometheus.NewRegistry()
	allowed := prometheus.NewGauge(prometheus.GaugeOpts{Name: "allowed_gauge"})
	allowed.Set(3)
	ignored := prometheus.NewGauge(prometheus.GaugeOpts{Name: "ignored_gauge"})
	ignored.Set(7)
	registry.MustRegister(allowed, ignored)

	collector := registryCollector(t, registry, config.MetricSpec{Name: "allowed_gauge"})
	res := collector.Scrape(context.Background())

	require.Empty(t, res.Failure)
	assert.Equal(t, nmaScope, collector.Scope())
	require.Len(t, res.Metrics, 1, "a metric outside the allowlist is not reported")
	assert.Equal(t, "allowed_gauge", res.Metrics[0].Name)
	require.Len(t, res.Metrics[0].Gauges, 1)
	assert.Equal(t, 3.0, res.Metrics[0].Gauges[0].Value)
}

func TestRegistryCollector_CountersAreDeltas(t *testing.T) {
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "a_total"})
	registry.MustRegister(counter)

	now := time.Now()
	collector := NewRegistryCollector(RegistryConfig{
		Scope:    nmaScope,
		Metrics:  []config.MetricSpec{{Name: "a_total", Type: config.MetricTypeCounter, MaxSeries: 10}},
		Gatherer: registry,
		Clock:    func() time.Time { return now },
	})

	// the first scrape only takes a baseline, so nothing is sent for it
	counter.Add(10)
	first := collector.Scrape(context.Background())
	require.Empty(t, first.Failure)
	assert.Empty(t, first.Metrics, "a counter with no baseline yet sends no delta")
	first.Advance()

	// what is sent is the increase since the baseline, not the total
	baselineAt := now
	now = now.Add(time.Minute)
	counter.Add(5)
	second := collector.Scrape(context.Background())
	require.Len(t, second.Metrics, 1)
	require.Len(t, second.Metrics[0].Sums, 1)
	assert.Equal(t, 5.0, second.Metrics[0].Sums[0].Delta, "the delta since the last report, not the 15 total")
	assert.Equal(t, baselineAt, second.Metrics[0].Sums[0].StartTime, "the increase started when the baseline was taken")
	second.Advance()

	// once a report is accepted, the next increase starts where it ended
	acceptedAt := now
	now = now.Add(time.Minute)
	counter.Add(2)
	third := collector.Scrape(context.Background())
	require.Len(t, third.Metrics, 1)
	require.Len(t, third.Metrics[0].Sums, 1)
	assert.Equal(t, 2.0, third.Metrics[0].Sums[0].Delta)
	assert.Equal(t, acceptedAt, third.Metrics[0].Sums[0].StartTime, "the increase started at the last accepted report's scrape")
}

func TestRegistryCollector_Insights(t *testing.T) {
	registry := prometheus.NewRegistry()
	insight := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: nodetelemetry.MetricEksInsight},
		[]string{"type", "reason"},
	)
	// the agent's insights are about the node, so they name no resource
	insight.WithLabelValues("NetworkAllowanceExceeded", "LinkLocal").Set(1)
	registry.MustRegister(insight)

	collector := registryCollector(t, registry, config.MetricSpec{Name: nodetelemetry.MetricEksInsight})
	res := collector.Scrape(context.Background())

	require.Empty(t, res.Failure)
	assert.Equal(t, []nodetelemetry.Insight{{
		Type:      "NetworkAllowanceExceeded",
		Reason:    "LinkLocal",
		Resources: map[string]string{},
	}}, res.Insights, "the agent's own insights are decoded the same as a target's")
	assert.Empty(t, res.Metrics, "and are not also sent as a metric")
}

func TestRegistryCollector_GatherFailure(t *testing.T) {
	collector := registryCollector(t, failingGatherer{}, config.MetricSpec{Name: "allowed_gauge"})
	for range 2 * evictAfter {
		res := collector.Scrape(context.Background())
		assert.Equal(t, ReasonRegistryGatherError, res.Failure)
		assert.Equal(t, nmaScope, res.Scope.Name)
		assert.Empty(t, res.Metrics)
		assert.Empty(t, res.NotReporting, "NMA never reports itself as not reporting")
	}
}

func TestRegistryCollector_DefaultsToTheAgentsRegistry(t *testing.T) {
	collector := NewRegistryCollector(RegistryConfig{Scope: nmaScope})
	// the agent registers its collectors with controller-runtime's registry,
	// which is not prometheus' default one, so defaulting to the default would
	// gather nothing
	assert.Same(t, metrics.Registry, collector.cfg.Gatherer,
		"a collector with no gatherer reads the registry the agent actually uses")
	assert.NotNil(t, collector.cfg.Clock)
}

// switchableGatherer gathers from a registry until it is told to fail.
type switchableGatherer struct {
	registry *prometheus.Registry
	fail     bool
}

func (gatherer *switchableGatherer) Gather() ([]*dto.MetricFamily, error) {
	if gatherer.fail {
		return nil, errors.New("a collector failed")
	}
	return gatherer.registry.Gather()
}

func TestRegistryCollector_FailuresKeepBaselines(t *testing.T) {
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "a_total"})
	registry.MustRegister(counter)
	gatherer := &switchableGatherer{registry: registry}
	collector := registryCollector(t, gatherer, config.MetricSpec{Name: "a_total", Type: config.MetricTypeCounter})

	counter.Add(10)
	collector.Scrape(context.Background()).Advance() // baseline

	// as many failures in a row as evict an HTTP target's baselines: NMA's own
	// counters can't have reset meanwhile, so the baseline is kept
	gatherer.fail = true
	for range evictAfter {
		require.Equal(t, ReasonRegistryGatherError, collector.Scrape(context.Background()).Failure)
	}
	gatherer.fail = false
	counter.Add(5)
	res := collector.Scrape(context.Background())
	require.Empty(t, res.Failure)
	require.Len(t, res.Metrics, 1)
	require.Len(t, res.Metrics[0].Sums, 1)
	assert.Equal(t, 5.0, res.Metrics[0].Sums[0].Delta, "the increase during the failures isn't lost")
}

func TestRegistryCollector_LogsFailureChanges(t *testing.T) {
	var logged []string
	logger := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	gatherer := &switchableGatherer{registry: prometheus.NewRegistry(), fail: true}
	collector := NewRegistryCollector(RegistryConfig{Scope: nmaScope, Gatherer: gatherer, Logger: logger})

	collector.Scrape(context.Background())
	collector.Scrape(context.Background())
	require.Len(t, logged, 1, "a failure is logged when it starts, not on every scrape")
	assert.Contains(t, logged[0], "a collector failed")

	gatherer.fail = false
	collector.Scrape(context.Background())
	assert.Len(t, logged, 1, "a successful gather logs nothing")

	gatherer.fail = true
	collector.Scrape(context.Background())
	assert.Len(t, logged, 2, "a failure after a success is logged again")
}
