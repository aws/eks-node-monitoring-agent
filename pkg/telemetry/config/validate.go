package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
)

// InProcessComponent is the component of the target that is NMA itself: the
// only target without an endpoint.
const InProcessComponent = "node-monitoring-agent"

// MinReportInterval is the shortest report.interval allowed.
const MinReportInterval = 30 * time.Second

// ScrapeWaitSlack is how much longer than the longest target timeout each
// interval waits for its collectors, so a scrape that ends right at its timeout
// is still in the report.
const ScrapeWaitSlack = time.Second

// minMaxBytes is the smallest maxBytes allowed: below it, a typo such as 1m
// (a thousandth of a byte, rounded up to 1) would fail every scrape.
var minMaxBytes = resource.MustParse("1Ki")

// Units are the units a metric may be sent with.
var Units = []string{"1", "By", "s", "ms", "%", "1/s", "By/s"}

var (
	// componentPattern keeps component names to lowercase DNS labels, since
	// they become the report's scope names.
	componentPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// metricNamePattern and labelNamePattern are Prometheus' legacy name
	// rules: a name or label outside them can never match a scraped one.
	// https://prometheus.io/docs/concepts/data_model/#metric-names-and-labels
	metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNamePattern  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Validate checks the config. Every problem found is returned in the order
// of the fields in the config, each prefixed with the path of the field.
func (cfg *Config) Validate() error {
	if cfg == nil {
		return nil
	}
	if !cfg.Enabled {
		if !reflect.DeepEqual(cfg, &Config{}) {
			return errors.New("telemetry: other fields can only be set when enabled is true")
		}
		return nil
	}
	var v validator
	if cfg.Report.Interval != nil && cfg.Report.Interval.Duration < MinReportInterval {
		v.errorf("report.interval", "must be at least %s, got %s", MinReportInterval, cfg.Report.Interval.Duration)
	} else {
		// a timeout is only held to an interval that's valid, so an invalid
		// one doesn't also fail every timeout
		v.interval = cfg.ReportInterval()
	}
	if cfg.NotReporting.AfterFailedIntervals != nil && *cfg.NotReporting.AfterFailedIntervals < 1 {
		v.errorf("notReporting.afterFailedIntervals", "must be at least 1, got %d", *cfg.NotReporting.AfterFailedIntervals)
	}
	v.validateTargetSettings("targetDefaults", cfg.TargetDefaults, false)

	seenComponent := map[string]bool{}
	for i, target := range cfg.Targets {
		v.validateTarget(fmt.Sprintf("targets[%d]", i), target, seenComponent[target.Component])
		seenComponent[target.Component] = true
	}
	return v.err()
}

type validator struct {
	errs []error
	// interval is the report interval each timeout must fit in, or 0 if
	// report.interval is invalid.
	interval time.Duration
}

func (v *validator) errorf(path, format string, args ...any) {
	v.errs = append(v.errs, fmt.Errorf("telemetry.%s: %s", path, fmt.Sprintf(format, args...)))
}

func (v *validator) err() error { return errors.Join(v.errs...) }

// validateTarget checks one target. duplicate is whether an earlier target
// has the same component
func (v *validator) validateTarget(targetPath string, target Target, duplicate bool) {
	if !componentPattern.MatchString(target.Component) {
		v.errorf(targetPath+".component", "must be a lowercase DNS label, got %q", target.Component)
	} else if duplicate {
		v.errorf(targetPath+".component", "%q is already a target", target.Component)
	}
	inProcess := target.Component == InProcessComponent
	switch {
	case inProcess && target.Endpoint != nil:
		v.errorf(targetPath+".endpoint", "must not be set for %s", InProcessComponent)
	case !inProcess && target.Endpoint == nil:
		v.errorf(targetPath+".endpoint", "must be set")
	case target.Endpoint != nil:
		if _, err := netip.ParseAddr(target.Endpoint.Address); err != nil {
			v.errorf(targetPath+".endpoint.address", "must be an IP address, got %q", target.Endpoint.Address)
		}
		if port := target.Endpoint.Port; port < 1 || port > 65535 {
			v.errorf(targetPath+".endpoint.port", "must be between 1 and 65535, got %d", port)
		}
	}
	if target.Identity != nil {
		switch {
		case inProcess:
			v.errorf(targetPath+".identity", "must not be set")
		case !metricNamePattern.MatchString(target.Identity.RequireMetric):
			v.errorf(targetPath+".identity.requireMetric", "must be a Prometheus metric name, got %q", target.Identity.RequireMetric)
		}
	}

	names := map[string]bool{}
	for i, metric := range target.Metrics {
		metricPath := fmt.Sprintf("%s.metrics[%d]", targetPath, i)
		if !metricNamePattern.MatchString(metric.Name) {
			v.errorf(metricPath+".name", "must be a Prometheus metric name, got %q", metric.Name)
		} else if names[metric.Name] {
			v.errorf(metricPath+".name", "%q is already in the target's metrics", metric.Name)
		}
		names[metric.Name] = true
		v.validateMetric(metricPath, metric, inProcess)
	}
	v.validateTargetSettings(targetPath, target.TargetSettings, inProcess)
}

// validateTargetSettings checks the fields a target can override from
// targetDefaults.
func (v *validator) validateTargetSettings(settingsPath string, settings TargetSettings, inProcess bool) {
	v.validatePath(settingsPath+".path", settings.Path, inProcess)
	v.validateTimeout(settingsPath+".timeout", settings.Timeout, inProcess)
	v.validateMaxBytes(settingsPath+".maxBytes", settings.MaxBytes, inProcess)
	v.validateExpected(settingsPath+".expected", settings.Expected, inProcess)
	v.validateMaxSeries(settingsPath+".maxSeries", settings.MaxSeries)
}

// notScrapedError reports a scrape setting on the in-process target.
func (v *validator) notScrapedError(fieldPath string) {
	v.errorf(fieldPath, "must not be set for %s", InProcessComponent)
}

// validatePath checks a scrape path: an absolute HTTP path, with no query or
// fragment, that the request can be built from.
func (v *validator) validatePath(fieldPath string, path *string, inProcess bool) {
	if path == nil {
		return
	}
	if inProcess {
		v.notScrapedError(fieldPath)
		return
	}
	parsed, err := url.ParseRequestURI(*path)
	switch {
	case !strings.HasPrefix(*path, "/"):
		v.errorf(fieldPath, "must start with /, got %q", *path)
	case err != nil:
		v.errorf(fieldPath, "must be a valid URL path, got %q", *path)
	case parsed.RawQuery != "" || strings.Contains(*path, "#"):
		v.errorf(fieldPath, "must not have a query or fragment, got %q", *path)
	}
}

// validateTimeout checks a scrape timeout. Each interval waits for the longest
// timeout plus ScrapeWaitSlack before it reports, so a longer one would run
// into the next interval.
func (v *validator) validateTimeout(fieldPath string, timeout *metav1.Duration, inProcess bool) {
	if timeout == nil {
		return
	}
	if inProcess {
		v.notScrapedError(fieldPath)
		return
	}
	switch {
	case timeout.Duration <= 0:
		v.errorf(fieldPath, "must be positive, got %s", timeout.Duration)
	case v.interval > 0 && timeout.Duration+ScrapeWaitSlack >= v.interval:
		v.errorf(fieldPath, "must be under %s, so a scrape and its %s of slack fit in report.interval (%s), got %s",
			v.interval-ScrapeWaitSlack, ScrapeWaitSlack, v.interval, timeout.Duration)
	}
}

// validateMaxBytes checks the largest scrape response read: a whole number of
// bytes, and at least minMaxBytes.
func (v *validator) validateMaxBytes(fieldPath string, maxBytes *resource.Quantity, inProcess bool) {
	if maxBytes == nil {
		return
	}
	if inProcess {
		v.notScrapedError(fieldPath)
		return
	}
	switch {
	case maxBytes.Cmp(minMaxBytes) < 0:
		v.errorf(fieldPath, "must be at least %s, got %s", &minMaxBytes, maxBytes)
	case resource.NewQuantity(maxBytes.Value(), maxBytes.Format).Cmp(*maxBytes) != 0:
		// Value rounds up, so a quantity it changes isn't a whole number
		v.errorf(fieldPath, "must be a whole number of bytes, got %s", maxBytes)
	}
}

// validateExpected checks when a target is expected to be reachable.
func (v *validator) validateExpected(fieldPath string, expected *ExpectedPolicy, inProcess bool) {
	if expected == nil {
		return
	}
	if inProcess {
		v.notScrapedError(fieldPath)
		return
	}
	if !slices.Contains([]ExpectedPolicy{ExpectedAlways, ExpectedOnceSeen}, *expected) {
		v.errorf(fieldPath, "must be %q or %q, got %q", ExpectedAlways, ExpectedOnceSeen, *expected)
	}
}

// validateMaxSeries checks a maxSeries: each series sent is one point per
// report, so more than the API accepts per metric could never be sent. It
// applies to the in-process target too.
func (v *validator) validateMaxSeries(fieldPath string, maxSeries *int) {
	if maxSeries == nil {
		return
	}
	if *maxSeries < 1 || *maxSeries > nodetelemetry.MaxPointsPerMetric {
		v.errorf(fieldPath, "must be between 1 and %d, got %d", nodetelemetry.MaxPointsPerMetric, *maxSeries)
	}
}

func (v *validator) validateMetric(metricPath string, metric MetricSpec, inProcess bool) {
	if metric.Name == nodetelemetry.MetricEksInsight || metric.Name == nodetelemetry.MetricEksNotReporting {
		if inProcess && metric.Name == nodetelemetry.MetricEksNotReporting {
			v.errorf(metricPath+".name", "%s is sent for the targets NMA can't collect, never for itself (%s)", metric.Name, InProcessComponent)
		}
		// reserved metrics have their own encoding, so none of the fields
		// that shape a scraped metric apply. checked in the fields' order
		for _, field := range []struct {
			name string
			set  bool
		}{
			{"type", metric.Type != ""},
			{"unit", metric.Unit != ""},
			{"labels", metric.Labels != nil},
			{"aggregate", metric.Aggregate != ""},
			{"maxSeries", metric.MaxSeries != nil},
		} {
			if field.set {
				v.errorf(metricPath+"."+field.name, "must not be set for the reserved metric %s", metric.Name)
			}
		}
		return
	}
	switch metric.Type {
	case MetricTypeGauge:
		if metric.Aggregate != "" && !slices.Contains([]Aggregation{AggregateSum, AggregateMax, AggregateMin}, metric.Aggregate) {
			v.errorf(metricPath+".aggregate", "must be %q, %q or %q, got %q", AggregateSum, AggregateMax, AggregateMin, metric.Aggregate)
		}
	case MetricTypeCounter:
		if metric.Aggregate != "" {
			v.errorf(metricPath+".aggregate", "only applies to gauges: a counter's combined series are summed")
		}
	default:
		v.errorf(metricPath+".type", "must be %q or %q, got %q", MetricTypeGauge, MetricTypeCounter, metric.Type)
	}

	if !slices.Contains(Units, metric.Unit) {
		v.errorf(metricPath+".unit", "must be one of %q, got %q", Units, metric.Unit)
	}
	seen := map[string]bool{}
	for i, label := range metric.Labels {
		if !labelNamePattern.MatchString(label) {
			v.errorf(fmt.Sprintf("%s.labels[%d]", metricPath, i), "must be a Prometheus label name, got %q", label)
		} else if seen[label] {
			v.errorf(fmt.Sprintf("%s.labels[%d]", metricPath, i), "%q is already in the metric's labels", label)
		}
		seen[label] = true
	}
	v.validateMaxSeries(metricPath+".maxSeries", metric.MaxSeries)
}
