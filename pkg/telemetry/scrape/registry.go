package scrape

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

// RegistryConfig configures a collector that reads a Prometheus registry in
// process.
type RegistryConfig struct {
	// Scope is the component's report scope name.
	Scope string
	// Metrics is the allowlist: a metric that isn't here is not reported.
	Metrics []config.MetricSpec
	// Gatherer is the registry to read. Defaults to metrics.Registry, which NMA
	// registers its own collectors with.
	Gatherer prometheus.Gatherer
	// Clock defaults to time.Now.
	Clock  func() time.Time
	Logger logr.Logger
}

var _ Collector = (*RegistryCollector)(nil)

// RegistryCollector reports the metrics a component registered in its own
// process: NMA's, read from the registry it serves its metrics from.
type RegistryCollector struct {
	cfg RegistryConfig
	// lastError is the last Gather error, so a failure is logged when it
	// changes rather than on every scrape, as HTTPCollector does.
	lastError string

	collectorState
}

// NewRegistryCollector returns a RegistryCollector for cfg.
func NewRegistryCollector(cfg RegistryConfig) *RegistryCollector {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Gatherer == nil {
		cfg.Gatherer = metrics.Registry
	}
	collector := &RegistryCollector{cfg: cfg}
	collector.collectorState.init(cfg.Metrics)
	return collector
}

// Scope returns the component's report scope name.
func (collector *RegistryCollector) Scope() string { return collector.cfg.Scope }

// Scrape reads the registry once, keeping only allowlisted metrics. Only one
// scrape should run at a time.
//
// A failed Gather fails the scrape as ReasonRegistryGatherError, but never marks the
// scope as not reporting  since it is a part of the agent. Counter baselines are
// retained since a scrape failure cannot mean an target restart in this case.
func (collector *RegistryCollector) Scrape(context.Context) Result {
	now := collector.cfg.Clock()
	families, err := collector.cfg.Gatherer.Gather()
	if err != nil {
		if err.Error() != collector.lastError {
			collector.cfg.Logger.Info("telemetry scrape failed", "component", collector.cfg.Scope, "reason", ReasonRegistryGatherError, "error", err.Error())
			collector.lastError = err.Error()
		}
		return Result{Scope: nodetelemetry.Scope{Name: collector.cfg.Scope}, Failure: ReasonRegistryGatherError}
	}
	collector.lastError = ""
	return collector.result(collector.cfg.Scope, parseFamilies(families, collector.allow), now)
}
