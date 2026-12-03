package scrape

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

// acceptHeader asks for delimited protobuf, falling back to the text format.
const acceptHeader = "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.7,text/plain;version=0.0.4;q=0.3"

// HTTPConfig configures an HTTPCollector for one target.
type HTTPConfig struct {
	Scope    string
	Endpoint config.TargetEndpoint
	Path     string
	Timeout  time.Duration
	MaxBytes int64
	// Identity, if set, is a metric every response must contain.
	Identity string
	// Metrics is the allowlist, with MaxSeries already resolved.
	Metrics []config.MetricSpec
	// NotReportingAfter is how many failed scrapes in a row it takes to report
	// the target as not reporting.
	NotReportingAfter int
	// OnceSeen ignores failed scrapes until the first successful one.
	OnceSeen bool
	// Clock defaults to time.Now.
	Clock  func() time.Time
	Logger logr.Logger
}

// HTTPCollector scrapes one target's Prometheus metrics endpoint over plain
// HTTP. Each scrape is a GET to http://<Endpoint.Address>:<Endpoint.Port><Path>
// whose Accept header asks for the Prometheus exposition format, either
// delimited protobuf (io.prometheus.client.MetricFamily) or text (version
// 0.0.4). The response is parsed according to its Content-Type, and as text
// if the Content-Type isn't a Prometheus format. Other formats, such as JSON,
// fail to parse.
//
// A scrape fails if the target can't be reached or times out, answers with a
// status of 300 or above (redirects aren't followed), returns more than
// MaxBytes, can't be parsed, or doesn't expose the Identity metric. Otherwise
// only allowlisted Metrics are kept: counters become deltas against their
// baselines, and gauges are combined across series that share their kept
// labels.
type HTTPCollector struct {
	cfg      HTTPConfig
	allow    map[string]config.MetricSpec
	url      string
	client   *http.Client
	failures int
	seen     bool
	// lastFailure is the reason and HTTP status of the last failed scrape, so a
	// failure is logged when it changes rather than on every scrape.
	lastFailure failure

	mu        sync.Mutex
	baselines *Baselines
}

// NewHTTPCollector returns an HTTPCollector for cfg.
func NewHTTPCollector(cfg HTTPConfig) *HTTPCollector {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	allow := map[string]config.MetricSpec{}
	for _, spec := range cfg.Metrics {
		allow[spec.Name] = spec
	}
	return &HTTPCollector{
		cfg:   cfg,
		allow: allow,
		url:   "http://" + net.JoinHostPort(cfg.Endpoint.Address, strconv.Itoa(cfg.Endpoint.Port)) + cfg.Path,
		client: &http.Client{
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		baselines: NewBaselines(),
	}
}

// Scope returns the target's component name.
func (collector *HTTPCollector) Scope() string { return collector.cfg.Scope }

// Scrape scrapes the target once. Only one scrape should run at a time.
func (collector *HTTPCollector) Scrape(ctx context.Context) Result {
	now := collector.cfg.Clock()
	parsed, failed := collector.fetch(ctx)
	if failed.reason == "" && collector.cfg.Identity != "" && !parsed.SawIdentity {
		failed = failure{reason: ReasonIdentityMismatch, cause: fmt.Errorf("no %s metric", collector.cfg.Identity)}
	}
	if failed.reason != "" {
		return collector.failed(failed)
	}
	collector.failures, collector.seen, collector.lastFailure = 0, true, failure{}

	return buildResult(collector.cfg.Scope, parsed, collector.allow, now, &collector.mu, collector.baselines)
}

// buildResult turns one scrape's allowlisted content into a Result: gauges are
// sent as read, counters are transformed into the delta since the last accepted report.
// The returned Advance commits those baselines once the report lands.
func buildResult(scope string, parsed Parsed, allow map[string]config.MetricSpec, now time.Time, mu *sync.Mutex, baselines *Baselines) Result {
	res := Result{Scope: nodetelemetry.Scope{Name: scope, Insights: parsed.Insights}}
	counters := map[string][]Series{}
	for name, series := range parsed.Series {
		spec := allow[name]
		if spec.Type == config.MetricTypeCounter {
			counters[name] = series
			continue
		}
		// TODO: constrain to accepted config fields after adding config validation
		res.Metrics = append(res.Metrics, nodetelemetry.Metric{Name: name, Unit: spec.Unit, Gauges: gauges(series, spec)})
	}
	mu.Lock()
	deltas := baselines.Observe(now, counters)
	mu.Unlock()
	for name, sums := range sums(deltas, allow) {
		res.Metrics = append(res.Metrics, nodetelemetry.Metric{Name: name, Unit: allow[name].Unit, Sums: sums})
	}
	sort.Slice(res.Metrics, func(left, right int) bool { return res.Metrics[left].Name < res.Metrics[right].Name })
	res.Advance = func() {
		mu.Lock()
		defer mu.Unlock()
		baselines.Advance()
	}
	return res
}

// failedResult records a failed scrape against the baselines and returns its
// Result. Like buildResult it is shared by every collector, so a failure
// affects the counter baselines the same way however the scrape was made.
func failedResult(scope, reason string, mu *sync.Mutex, baselines *Baselines) Result {
	mu.Lock()
	baselines.ScrapeFailed()
	mu.Unlock()
	return Result{Scope: nodetelemetry.Scope{Name: scope}, Failure: reason}
}

// failure is why a scrape failed: its not-reporting reason, the HTTP status if
// the target answered with an error status, and the underlying error.
type failure struct {
	reason string
	status int
	cause  error
}

func (collector *HTTPCollector) fetch(ctx context.Context) (Parsed, failure) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, collector.url, nil)
	if err != nil {
		return Parsed{}, failure{reason: ReasonParseError, cause: err}
	}
	req.Header.Set("Accept", acceptHeader)
	resp, err := collector.client.Do(req)
	if err != nil {
		var netError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netError) && netError.Timeout()) {
			return Parsed{}, failure{reason: ReasonTimeout, cause: err}
		}
		return Parsed{}, failure{reason: ReasonConnectionRefused, cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return Parsed{}, failure{reason: ReasonConnectionRefused, status: resp.StatusCode, cause: fmt.Errorf("status %d", resp.StatusCode)}
	}
	parsed, err := collector.parse(resp)
	switch {
	case errors.Is(err, errTooLarge):
		return Parsed{}, failure{reason: ReasonResponseTooLarge, cause: err}
	case err != nil:
		return Parsed{}, failure{reason: ReasonParseError, cause: err}
	}
	return parsed, failure{}
}

// parse parses a scrape response. A panic while decoding a malformed response
// fails the scrape as a parse error.
func (collector *HTTPCollector) parse(resp *http.Response) (parsed Parsed, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("decoding panicked: %v", recovered)
		}
	}()
	return Parse(resp.Header.Get("Content-Type"), resp.Body, collector.allow, collector.cfg.MaxBytes, collector.cfg.Identity)
}

func (collector *HTTPCollector) failed(failed failure) Result {
	reason := failed.reason
	// logged whether or not the target has been seen, so a target that's never
	// reachable, such as one configured with the wrong port, still shows up
	if failed.reason != collector.lastFailure.reason || failed.status != collector.lastFailure.status {
		collector.cfg.Logger.Info("telemetry scrape failed", "status", failed.status, "component", collector.cfg.Scope, "url", collector.url, "reason", reason, "error", failed.cause.Error())
		collector.lastFailure = failed
	}
	res := failedResult(collector.cfg.Scope, reason, &collector.mu, collector.baselines)
	if collector.cfg.OnceSeen && !collector.seen {
		return res
	}
	if collector.failures++; collector.failures >= collector.cfg.NotReportingAfter {
		res.NotReporting = reason
	}
	return res
}

func gauges(series []Series, spec config.MetricSpec) []nodetelemetry.GaugePoint {
	byKey := map[string]*nodetelemetry.GaugePoint{}
	for _, sample := range series {
		attrs := kept(sample.Labels, spec.Labels)
		key := seriesKey("", attrs)
		point, ok := byKey[key]
		switch {
		case !ok:
			byKey[key] = &nodetelemetry.GaugePoint{Value: sample.Value, Attrs: attrs}
		case spec.Aggregate == config.AggregateMax:
			point.Value = max(point.Value, sample.Value)
		case spec.Aggregate == config.AggregateMin:
			point.Value = min(point.Value, sample.Value)
		default:
			point.Value += sample.Value
		}
	}
	out := make([]nodetelemetry.GaugePoint, 0, len(byKey))
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		out = append(out, *byKey[key])
	}
	return out
}

func sums(deltas []Delta, allow map[string]config.MetricSpec) map[string][]nodetelemetry.SumPoint {
	byKey := map[string]map[string]*nodetelemetry.SumPoint{}
	for _, delta := range deltas {
		attrs := kept(delta.Series.Labels, allow[delta.Metric].Labels)
		key := seriesKey("", attrs)
		if byKey[delta.Metric] == nil {
			byKey[delta.Metric] = map[string]*nodetelemetry.SumPoint{}
		}
		point, ok := byKey[delta.Metric][key]
		if !ok {
			point = &nodetelemetry.SumPoint{Attrs: attrs, StartTime: delta.Start}
			byKey[delta.Metric][key] = point
		}
		point.Delta += delta.Value
		if delta.Start.Before(point.StartTime) {
			point.StartTime = delta.Start
		}
	}
	out := map[string][]nodetelemetry.SumPoint{}
	for metric, points := range byKey {
		for _, key := range slices.Sorted(maps.Keys(points)) {
			out[metric] = append(out[metric], *points[key])
		}
	}
	return out
}

func kept(labels map[string]string, keep []string) nodetelemetry.Attrs {
	out := nodetelemetry.Attrs{}
	for _, labelName := range keep {
		if labelValue, ok := labels[labelName]; ok {
			out[labelName] = labelValue
		}
	}
	return out
}

var _ Collector = (*HTTPCollector)(nil)
