// Package insights publishes the insights NMA detects in its Prometheus
// registry as the eks_insight gauge, in the same form node agents publish
// theirs:
//
//	eks_insight{type="NetworkAllowanceExceeded",reason="LinkLocal"} 1
//
// An insight's series is present while it's active, and removed once it
// clears.
package insights

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
)

const (
	metricName  = "eks_insight"
	help        = "An insight was detected. Only present while the insight is active."
	labelType   = "type"
	labelReason = "reason"
)

var desc = prometheus.NewDesc(metricName, help, []string{labelType, labelReason}, nil)

// reporter is one monitor's report of one insight. The monitor is part of the
// identity but never a label, so that two monitors reporting the same insight
// do not clear each other, while still publishing it as one series.
type reporter struct {
	monitor string
	insight monitor.Insight
}

// Active is the set of active insights. It's a Prometheus collector: each
// active insight is one eks_insight series with value 1. Register it with a
// registry to publish it.
type Active struct {
	mu        sync.Mutex
	reporters map[reporter]struct{}
}

// New returns an empty set of active insights.
func New() *Active {
	return &Active{reporters: map[reporter]struct{}{}}
}

// Set marks the insight active or cleared for the monitor. The insight stays
// published while any monitor has it active.
func (active *Active) Set(monitorName string, insight monitor.Insight, isActive bool) {
	key := reporter{monitor: monitorName, insight: insight}
	active.mu.Lock()
	defer active.mu.Unlock()
	if isActive {
		active.reporters[key] = struct{}{}
	} else {
		delete(active.reporters, key)
	}
}

// Describe sends no descriptors, which makes Active an unchecked collector:
// insights are about different resources, so their series have different
// labels.
func (active *Active) Describe(chan<- *prometheus.Desc) {}

// Collect sends one series per active insight.
func (active *Active) Collect(metrics chan<- prometheus.Metric) {
	for _, metric := range active.snapshot() {
		metrics <- metric
	}
}

// snapshot builds the series under the lock and returns them, so that Collect
// never holds the lock while sending on a channel.
func (active *Active) snapshot() []prometheus.Metric {
	active.mu.Lock()
	defer active.mu.Unlock()
	// two monitors reporting the same insight would be the same series twice,
	// which a registry rejects by failing the whole scrape
	insights := map[monitor.Insight]struct{}{}
	for key := range active.reporters {
		insights[key.insight] = struct{}{}
	}
	snapshot := make([]prometheus.Metric, 0, len(insights))
	for insight := range insights {
		snapshot = append(snapshot, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, insight.Type, insight.Reason))
	}
	return snapshot
}
