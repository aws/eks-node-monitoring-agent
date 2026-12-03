package scrape

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

// RegistryConfig configures a collector that reads a Prometheus registry in
// process.
type RegistryConfig struct {
	// Scope is the component's report scope name.
	Scope string
	// Metrics is the allowlist: a metric that isn't here is not reported.
	Metrics []config.MetricSpec
	// Clock defaults to time.Now.
	Clock func() time.Time
}

// RegistryCollector reports the metrics a component registered in its own
// process
type RegistryCollector struct {
	cfg   RegistryConfig
	allow map[string]config.MetricSpec
	// gatherer is the registry the agent registers its own collectors with.
	// Exposed as a field so that tests can substitute their own, rather than
	// registering into that process-global registry.
	gatherer prometheus.Gatherer

	mu        sync.Mutex
	baselines *Baselines
}

// NewRegistryCollector returns a collector over the agent's own registry.
func NewRegistryCollector(cfg RegistryConfig) *RegistryCollector {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	allow := map[string]config.MetricSpec{}
	for _, spec := range cfg.Metrics {
		allow[spec.Name] = spec
	}
	return &RegistryCollector{
		cfg:       cfg,
		allow:     allow,
		gatherer:  metrics.Registry,
		baselines: NewBaselines(),
	}
}

func (collector *RegistryCollector) Scope() string { return collector.cfg.Scope }

func (collector *RegistryCollector) Scrape(ctx context.Context) Result {
	now := collector.cfg.Clock()
	families, err := collector.gatherer.Gather()
	if err != nil {
		log.FromContext(ctx).Info("telemetry scrape failed", "component", collector.cfg.Scope, "reason", ReasonParseError, "error", err.Error())
		return failedResult(collector.cfg.Scope, ReasonParseError, &collector.mu, collector.baselines)
	}
	parsed := ParseFamilies(families, collector.allow, "")
	return buildResult(collector.cfg.Scope, parsed, collector.allow, now, &collector.mu, collector.baselines)
}
