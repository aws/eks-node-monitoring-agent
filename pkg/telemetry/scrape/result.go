package scrape

import (
	"sort"
	"sync"
	"time"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

// collectorState is what every collector keeps between scrapes: its allowlist,
// and the counter baselines its deltas are measured from. Collectors embed it,
// so every collector turns a scrape into a Result the same way.
type collectorState struct {
	allow map[string]config.MetricSpec

	mu        sync.Mutex
	baselines *Baselines
}

func (state *collectorState) init(specs []config.MetricSpec) {
	state.allow = map[string]config.MetricSpec{}
	for _, spec := range specs {
		state.allow[spec.Name] = spec
	}
	state.baselines = NewBaselines()
}

// result turns one scrape's allowlisted content into a Result: gauges are
// sent as read, and counters as the delta since the last accepted report. The
// returned Advance commits those baselines once the report lands.
func (state *collectorState) result(scope string, parsed Parsed, now time.Time) Result {
	res := Result{Scope: nodetelemetry.Scope{Name: scope, Insights: parsed.Insights}}
	counters := map[string][]Series{}
	for name, series := range parsed.Series {
		spec := state.allow[name]
		if spec.Type == config.MetricTypeCounter {
			counters[name] = series
			continue
		}
		// TODO: constrain to accepted config fields after adding config validation
		res.Metrics = append(res.Metrics, nodetelemetry.Metric{Name: name, Unit: spec.Unit, Gauges: gauges(series, spec)})
	}
	state.mu.Lock()
	deltas := state.baselines.Observe(now, counters)
	state.mu.Unlock()
	for name, sums := range sums(deltas, state.allow) {
		res.Metrics = append(res.Metrics, nodetelemetry.Metric{Name: name, Unit: state.allow[name].Unit, Sums: sums})
	}
	sort.Slice(res.Metrics, func(left, right int) bool { return res.Metrics[left].Name < res.Metrics[right].Name })
	res.Advance = func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.baselines.Advance()
	}
	return res
}

// failedResult records a failed scrape against the baselines, which are
// evicted once the target has failed enough times in a row, and returns its
// Result.
func (state *collectorState) failedResult(scope, reason string) Result {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.baselines.ScrapeFailed()
	return Result{Scope: nodetelemetry.Scope{Name: scope}, Failure: reason}
}
