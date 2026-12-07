package config

import (
	"cmp"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// Config is the telemetry block of the NMA config file.
type Config struct {
	Enabled        bool                 `json:"enabled,omitempty"`
	Report         ReportSettings       `json:"report,omitempty"`
	NotReporting   NotReportingSettings `json:"notReporting,omitempty"`
	TargetDefaults TargetSettings       `json:"targetDefaults,omitempty"`
	Targets        []Target             `json:"targets,omitempty"`
}

// ReportSettings configures the reports sent to the telemetry API.
type ReportSettings struct {
	// Interval is how often a report is sent.
	Interval *metav1.Duration `json:"interval,omitempty"`
}

// NotReportingSettings configures when a target is reported as not reporting.
type NotReportingSettings struct {
	// AfterFailedIntervals is how many failed scrapes in a row it takes for a
	// target to be sent as eks_not_reporting.
	AfterFailedIntervals *int `json:"afterFailedIntervals,omitempty"`
}

// TargetSettings are the settings a target can override from targetDefaults.
type TargetSettings struct {
	// Path is the HTTP path scraped on the target's endpoint.
	Path *string `json:"path,omitempty"`
	// Timeout bounds each scrape.
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// MaxBytes is the largest scrape response read; a larger one fails the scrape.
	MaxBytes *resource.Quantity `json:"maxBytes,omitempty"`
	// Expected defines when a failed scrape counts toward not reporting.
	Expected *ExpectedPolicy `json:"expected,omitempty"`
	// MaxSeries is the default for each metric's MaxSeries.
	MaxSeries *int `json:"maxSeries,omitempty"`
}

// ExpectedPolicy is when a target is expected to be reachable.
type ExpectedPolicy string

const (
	// ExpectedAlways counts every failed scrape toward not reporting.
	ExpectedAlways ExpectedPolicy = "always"
	// ExpectedOnceSeen only counts failed scrapes once the target has been
	// scraped successfully since NMA started.
	ExpectedOnceSeen ExpectedPolicy = "onceSeen"
)

// Target is a component whose metrics are sent.
type Target struct {
	// Component is the report scope name.
	Component string `json:"component"`
	// Endpoint is where the target is scraped. If nil, the target is NMA itself.
	Endpoint *TargetEndpoint `json:"endpoint,omitempty"`
	// Identity, if set, is checked on every scrape response.
	Identity *TargetIdentity `json:"identity,omitempty"`
	// Metrics is the allowlist of metrics sent from the target.
	Metrics []MetricSpec `json:"metrics,omitempty"`
	TargetSettings
}

// TargetEndpoint is the address and port a target is scraped on.
type TargetEndpoint struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
}

// TargetIdentity identifies the process behind a target's endpoint.
type TargetIdentity struct {
	// RequireMetric must be in every scrape response, or the scrape fails.
	RequireMetric string `json:"requireMetric"`
}

// MetricSpec is an allowlisted metric.
type MetricSpec struct {
	Name string     `json:"name"`
	Type MetricType `json:"type,omitempty"`
	Unit string     `json:"unit,omitempty"`
	// Labels are the labels kept; series that differ only in dropped labels
	// are combined into one.
	Labels []string `json:"labels,omitempty"`
	// Aggregate is how combined gauge series are merged. Defaults to sum.
	Aggregate Aggregation `json:"aggregate,omitempty"`
	// MaxSeries is the most series the metric may have after Labels are
	// applied; with more, the metric is left out of the report.
	MaxSeries *int `json:"maxSeries,omitempty"`
}

// MetricType is a metric's type. Required for every metric except
// reserved ones.
type MetricType string

const (
	MetricTypeGauge   MetricType = "gauge"
	MetricTypeCounter MetricType = "counter"
)

// Aggregation is how gauge series combined by Labels are merged.
type Aggregation string

const (
	AggregateSum Aggregation = "sum"
	AggregateMax Aggregation = "max"
	AggregateMin Aggregation = "min"
)

// Defaults for unset fields.
const (
	DefaultReportInterval       = 5 * time.Minute
	DefaultAfterFailedIntervals = 2
	DefaultTargetPath           = "/metrics"
	DefaultTargetTimeout        = 2 * time.Second
	DefaultExpectedPolicy       = ExpectedAlways
	DefaultMaxSeries            = 50
	DefaultAggregate            = AggregateSum
)

// DefaultTargetMaxBytes is the default for an unset maxBytes.
var DefaultTargetMaxBytes = resource.MustParse("1Mi")

// Resolved is a target's settings with targetDefaults and defaults applied.
type Resolved struct {
	Path     string
	Timeout  time.Duration
	MaxBytes int64
	Expected ExpectedPolicy
	Metrics  []ResolvedMetric
}

// ResolvedMetric is a MetricSpec with its target's MaxSeries applied.
type ResolvedMetric struct {
	Name   string
	Type   MetricType
	Unit   string
	Labels []string
	// Aggregate is only set for gauges.
	Aggregate Aggregation
	// MaxSeries doesn't apply to reserved metrics.
	MaxSeries int
}

// Resolve returns t's settings, falling back to targetDefaults and then the
// defaults.
func (cfg *Config) Resolve(target Target) Resolved {
	defaults := cfg.TargetDefaults
	timeout := ptr.Deref(cmp.Or(target.Timeout, defaults.Timeout), metav1.Duration{Duration: DefaultTargetTimeout})
	maxBytes := ptr.Deref(cmp.Or(target.MaxBytes, defaults.MaxBytes), DefaultTargetMaxBytes)
	maxSeries := ptr.Deref(cmp.Or(target.MaxSeries, defaults.MaxSeries), DefaultMaxSeries)
	resolved := Resolved{
		Path:     ptr.Deref(cmp.Or(target.Path, defaults.Path), DefaultTargetPath),
		Timeout:  timeout.Duration,
		MaxBytes: maxBytes.Value(),
		Expected: ptr.Deref(cmp.Or(target.Expected, defaults.Expected), DefaultExpectedPolicy),
	}
	for _, spec := range target.Metrics {
		aggregate := spec.Aggregate
		if spec.Type == MetricTypeGauge {
			aggregate = cmp.Or(aggregate, DefaultAggregate)
		}
		resolved.Metrics = append(resolved.Metrics, ResolvedMetric{
			Name:      spec.Name,
			Type:      spec.Type,
			Unit:      spec.Unit,
			Labels:    spec.Labels,
			Aggregate: aggregate,
			MaxSeries: ptr.Deref(spec.MaxSeries, maxSeries),
		})
	}
	return resolved
}

// ReportInterval returns the report interval, or the default if unset.
func (cfg *Config) ReportInterval() time.Duration {
	return ptr.Deref(cfg.Report.Interval, metav1.Duration{Duration: DefaultReportInterval}).Duration
}

// NotReportingThreshold returns AfterFailedIntervals, or the default if unset.
func (cfg *Config) NotReportingThreshold() int {
	return ptr.Deref(cfg.NotReporting.AfterFailedIntervals, DefaultAfterFailedIntervals)
}

// IsEnabled returns true if the config is set and enabled.
func (cfg *Config) IsEnabled() bool {
	return cfg != nil && cfg.Enabled
}
