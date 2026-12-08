package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	monitorconfig "github.com/aws/eks-node-monitoring-agent/pkg/config"
)

// validate loads a telemetry block, returning its validation error.
func validate(t *testing.T, block string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("telemetry:\n"+indent(block)), 0o644))
	_, _, err := monitorconfig.LoadMonitorConfig(path, nil)
	return err
}

func indent(block string) string {
	var out strings.Builder
	for _, line := range strings.Split(strings.Trim(block, "\n"), "\n") {
		out.WriteString("  " + line + "\n")
	}
	return out.String()
}

// target wraps one target's fields in an otherwise valid, enabled block.
func target(fields string) string {
	return "enabled: true\ntargets:\n  - " + strings.ReplaceAll(strings.Trim(fields, "\n"), "\n", "\n    ") + "\n"
}

// ipamd is a valid HTTP target, to which a case adds or overrides fields.
const ipamd = `component: ipamd
endpoint: { address: 127.0.0.1, port: 61678 }
`

func TestValidate_ExamplesAreValid(t *testing.T) {
	for _, path := range []string{"testdata/auto-mode.yaml", "testdata/addon.yaml"} {
		_, _, err := monitorconfig.LoadMonitorConfig(path, nil)
		assert.NoError(t, err, path)
	}
}

func TestValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		block   string
		wantErr string // empty: valid
	}{
		// top-level settings
		"interval at the minimum":    {block: "enabled: true\nreport: { interval: 30s }", wantErr: ""},
		"interval below the minimum": {block: "enabled: true\nreport: { interval: 29s }", wantErr: "telemetry.report.interval: must be at least 30s"},
		"explicit zero interval":     {block: "enabled: true\nreport: { interval: 0s }", wantErr: "telemetry.report.interval: must be at least 30s"},
		"negative interval":          {block: "enabled: true\nreport: { interval: -5m }", wantErr: "telemetry.report.interval"},
		"afterFailedIntervals 1":     {block: "enabled: true\nnotReporting: { afterFailedIntervals: 1 }", wantErr: ""},
		"explicit zero afterFailed":  {block: "enabled: true\nnotReporting: { afterFailedIntervals: 0 }", wantErr: "telemetry.notReporting.afterFailedIntervals: must be at least 1"},

		// targetDefaults: an explicit zero or empty value is rejected
		"explicit empty path":      {block: "enabled: true\ntargetDefaults: { path: \"\" }", wantErr: "telemetry.targetDefaults.path: must start with /"},
		"relative path":            {block: "enabled: true\ntargetDefaults: { path: metrics }", wantErr: "telemetry.targetDefaults.path: must start with /"},
		"explicit zero timeout":    {block: "enabled: true\ntargetDefaults: { timeout: 0s }", wantErr: "telemetry.targetDefaults.timeout: must be positive"},
		"explicit zero maxBytes":   {block: "enabled: true\ntargetDefaults: { maxBytes: 0 }", wantErr: "telemetry.targetDefaults.maxBytes: must be at least 1Ki"},
		"explicit zero maxSeries":  {block: "enabled: true\ntargetDefaults: { maxSeries: 0 }", wantErr: "telemetry.targetDefaults.maxSeries: must be between 1 and 50"},
		"unknown expected policy":  {block: "enabled: true\ntargetDefaults: { expected: sometimes }", wantErr: `telemetry.targetDefaults.expected: must be "always" or "onceSeen"`},
		"explicit empty expected":  {block: "enabled: true\ntargetDefaults: { expected: \"\" }", wantErr: "telemetry.targetDefaults.expected"},
		"every targetDefaults set": {block: "enabled: true\ntargetDefaults: { path: /m, timeout: 1s, maxBytes: 1Mi, expected: onceSeen, maxSeries: 5 }", wantErr: ""},
		"timeout not under interval": {block: "enabled: true\nreport: { interval: 30s }\ntargetDefaults: { timeout: 30s }\ntargets:\n  - " + strings.ReplaceAll(strings.Trim(ipamd, "\n"), "\n", "\n    "),
			wantErr: "telemetry.targetDefaults.timeout: must be under 29s, so a scrape and its 1s of slack fit in report.interval (30s), got 30s"},

		// targets
		"valid HTTP target":        {block: target(ipamd), wantErr: ""},
		"uppercase component":      {block: target("component: IPAMD\nendpoint: { address: 127.0.0.1, port: 1 }"), wantErr: "telemetry.targets[0].component: must be a lowercase DNS label"},
		"empty component":          {block: target("endpoint: { address: 127.0.0.1, port: 1 }"), wantErr: "telemetry.targets[0].component"},
		"duplicate component":      {block: "enabled: true\ntargets:\n  - { component: a, endpoint: { address: 127.0.0.1, port: 1 } }\n  - { component: a, endpoint: { address: 127.0.0.1, port: 2 } }", wantErr: `telemetry.targets[1].component: "a" is already a target`},
		"missing endpoint":         {block: target("component: ipamd"), wantErr: "telemetry.targets[0].endpoint: must be set"},
		"hostname address":         {block: target("component: ipamd\nendpoint: { address: localhost, port: 1 }"), wantErr: "telemetry.targets[0].endpoint.address: must be an IP address"},
		"IPv6 address":             {block: target("component: ipamd\nendpoint: { address: \"::1\", port: 1 }"), wantErr: ""},
		"port out of range":        {block: target("component: ipamd\nendpoint: { address: 127.0.0.1, port: 70000 }"), wantErr: "telemetry.targets[0].endpoint.port: must be between 1 and 65535"},
		"missing port":             {block: target("component: ipamd\nendpoint: { address: 127.0.0.1 }"), wantErr: "telemetry.targets[0].endpoint.port"},
		"empty requireMetric":      {block: target(ipamd + "identity: {}"), wantErr: "telemetry.targets[0].identity.requireMetric: must be a Prometheus metric name"},
		"target's explicit zero":   {block: target(ipamd + "maxSeries: 0"), wantErr: "telemetry.targets[0].maxSeries: must be between 1 and 50"},
		"in-process target":        {block: target("component: node-monitoring-agent\nmaxSeries: 5\nmetrics: [{ name: eks_insight }]"), wantErr: ""},
		"in-process with endpoint": {block: target("component: node-monitoring-agent\nendpoint: { address: 127.0.0.1, port: 1 }"), wantErr: "telemetry.targets[0].endpoint: must not be set for node-monitoring-agent"},
		"in-process with identity": {block: target("component: node-monitoring-agent\nidentity: { requireMetric: x }"), wantErr: "telemetry.targets[0].identity: must not be set"},
		"in-process with timeout":  {block: target("component: node-monitoring-agent\ntimeout: 1s"), wantErr: "telemetry.targets[0].timeout: must not be set for node-monitoring-agent"},
		"in-process with expected": {block: target("component: node-monitoring-agent\nexpected: always"), wantErr: "telemetry.targets[0].expected: must not be set"},

		// metrics
		"gauge and counter":      {block: target(ipamd + "metrics:\n  - { name: a, type: gauge, unit: By }\n  - { name: b_total, type: counter, unit: \"1\", labels: [api] }"), wantErr: ""},
		"missing type":           {block: target(ipamd + "metrics: [{ name: a, unit: \"1\" }]"), wantErr: `telemetry.targets[0].metrics[0].type: must be "gauge" or "counter", got ""`},
		"unknown type":           {block: target(ipamd + "metrics: [{ name: a, type: histogram, unit: \"1\" }]"), wantErr: "telemetry.targets[0].metrics[0].type"},
		"missing unit":           {block: target(ipamd + "metrics: [{ name: a, type: gauge }]"), wantErr: "telemetry.targets[0].metrics[0].unit: must be one of"},
		"unknown unit":           {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: bytes }]"), wantErr: "telemetry.targets[0].metrics[0].unit"},
		"invalid metric name":    {block: target(ipamd + "metrics: [{ name: a-b, type: gauge, unit: \"1\" }]"), wantErr: "telemetry.targets[0].metrics[0].name: must be a Prometheus metric name"},
		"duplicate metric":       {block: target(ipamd + "metrics:\n  - { name: a, type: gauge, unit: \"1\" }\n  - { name: a, type: gauge, unit: \"1\" }"), wantErr: `telemetry.targets[0].metrics[1].name: "a" is already in the target's metrics`},
		"invalid label":          {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", labels: [a.b] }]"), wantErr: "telemetry.targets[0].metrics[0].labels[0]: must be a Prometheus label name"},
		"duplicate label":        {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", labels: [x, x] }]"), wantErr: "telemetry.targets[0].metrics[0].labels[1]"},
		"gauge aggregate":        {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", labels: [x], aggregate: max }]"), wantErr: ""},
		"unknown aggregate":      {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", aggregate: avg }]"), wantErr: "telemetry.targets[0].metrics[0].aggregate"},
		"counter aggregate":      {block: target(ipamd + "metrics: [{ name: a, type: counter, unit: \"1\", aggregate: max }]"), wantErr: "telemetry.targets[0].metrics[0].aggregate: only applies to gauges"},
		"metric's explicit zero": {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", maxSeries: 0 }]"), wantErr: "telemetry.targets[0].metrics[0].maxSeries: must be between 1 and 50"},
		"reserved with type":     {block: target(ipamd + "metrics: [{ name: eks_insight, type: gauge }]"), wantErr: "telemetry.targets[0].metrics[0].type: must not be set for the reserved metric eks_insight"},
		"reserved with labels":   {block: target(ipamd + "metrics: [{ name: eks_not_reporting, labels: [agent] }]"), wantErr: "telemetry.targets[0].metrics[0].labels: must not be set for the reserved metric eks_not_reporting"},
		"not reporting from NMA": {block: target("component: node-monitoring-agent\nmetrics: [{ name: eks_not_reporting }]"), wantErr: "telemetry.targets[0].metrics[0].name: eks_not_reporting is sent for the targets NMA can't collect"},

		// maxSeries is bounded by the API's points per metric
		"maxSeries at the API limit":   {block: "enabled: true\ntargetDefaults: { maxSeries: 50 }", wantErr: ""},
		"maxSeries over the API limit": {block: "enabled: true\ntargetDefaults: { maxSeries: 51 }", wantErr: "telemetry.targetDefaults.maxSeries: must be between 1 and 50, got 51"},
		"metric over the API limit":    {block: target(ipamd + "metrics: [{ name: a, type: gauge, unit: \"1\", maxSeries: 500 }]"), wantErr: "telemetry.targets[0].metrics[0].maxSeries: must be between 1 and 50"},

		// a timeout and the scrape slack must fit in the interval
		"timeout that fits":           {block: "enabled: true\nreport: { interval: 30s }\ntargetDefaults: { timeout: 28s }", wantErr: ""},
		"timeout plus slack too long": {block: "enabled: true\nreport: { interval: 30s }\ntargetDefaults: { timeout: 29s }", wantErr: "telemetry.targetDefaults.timeout: must be under 29s"},
		"target's own timeout":        {block: "enabled: true\nreport: { interval: 30s }\ntargets:\n  - " + strings.ReplaceAll(strings.Trim(ipamd+"timeout: 29500ms", "\n"), "\n", "\n    "), wantErr: "telemetry.targets[0].timeout: must be under 29s"},

		// maxBytes
		"maxBytes at the minimum":    {block: "enabled: true\ntargetDefaults: { maxBytes: 1Ki }", wantErr: ""},
		"maxBytes in milli":          {block: "enabled: true\ntargetDefaults: { maxBytes: 1m }", wantErr: "telemetry.targetDefaults.maxBytes: must be at least 1Ki, got 1m"},
		"maxBytes not a whole byte":  {block: "enabled: true\ntargetDefaults: { maxBytes: 1025500m }", wantErr: "telemetry.targetDefaults.maxBytes: must be a whole number of bytes"},
		"maxBytes fractional suffix": {block: "enabled: true\ntargetDefaults: { maxBytes: 1.5Ki }", wantErr: ""},

		// path
		"path with a query":         {block: "enabled: true\ntargetDefaults: { path: \"/metrics?format=text\" }", wantErr: "telemetry.targetDefaults.path: must not have a query or fragment"},
		"path with a fragment":      {block: "enabled: true\ntargetDefaults: { path: \"/metrics#top\" }", wantErr: "telemetry.targetDefaults.path: must not have a query or fragment"},
		"path with a control char":  {block: "enabled: true\ntargetDefaults: { path: \"/metrics\\t\" }", wantErr: "telemetry.targetDefaults.path: must be a valid URL path"},
		"path with an escaped char": {block: "enabled: true\ntargetDefaults: { path: /a%20b }", wantErr: ""},

		// identity and in-process scrape settings
		"requireMetric not a metric name": {block: target(ipamd + "identity: { requireMetric: awscni-build-info }"), wantErr: "telemetry.targets[0].identity.requireMetric: must be a Prometheus metric name"},
		"in-process with path":            {block: target("component: node-monitoring-agent\npath: /metrics"), wantErr: "telemetry.targets[0].path: must not be set for node-monitoring-agent"},
		"in-process with maxBytes":        {block: target("component: node-monitoring-agent\nmaxBytes: 1Mi"), wantErr: "telemetry.targets[0].maxBytes: must not be set for node-monitoring-agent"},
		"reserved with unit":              {block: target(ipamd + "metrics: [{ name: eks_insight, unit: \"1\" }]"), wantErr: "telemetry.targets[0].metrics[0].unit: must not be set for the reserved metric"},
		"reserved with aggregate":         {block: target(ipamd + "metrics: [{ name: eks_insight, aggregate: max }]"), wantErr: "telemetry.targets[0].metrics[0].aggregate: must not be set for the reserved metric"},
		"reserved with maxSeries":         {block: target(ipamd + "metrics: [{ name: eks_insight, maxSeries: 5 }]"), wantErr: "telemetry.targets[0].metrics[0].maxSeries: must not be set for the reserved metric"},
	} {
		t.Run(name, func(t *testing.T) {
			err := validate(t, tc.block)
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestValidate_ReportsEveryProblem(t *testing.T) {
	err := validate(t, target("component: ipamd\nmetrics: [{ name: a }]"))
	require.Error(t, err)
	for _, want := range []string{"targets[0].endpoint", "targets[0].metrics[0].type", "targets[0].metrics[0].unit"} {
		assert.ErrorContains(t, err, want, "every problem is reported, not just the first")
	}
}

func TestValidate_InheritedTimeoutIsReportedOnce(t *testing.T) {
	err := validate(t, `enabled: true
report: { interval: 30s }
targetDefaults: { timeout: 29s }
targets:
  - { component: a, endpoint: { address: 127.0.0.1, port: 1 } }
  - { component: b, endpoint: { address: 127.0.0.1, port: 2 } }
`)
	require.ErrorContains(t, err, "telemetry.targetDefaults.timeout: must be under 29s")
	assert.NotContains(t, err.Error(), "targets[", "a timeout the targets inherit is reported where it's set, not on every target")
}

func TestValidate_InvalidIntervalDoesNotFailTimeouts(t *testing.T) {
	err := validate(t, "enabled: true\nreport: { interval: 10s }\ntargetDefaults: { timeout: 20s }")
	require.ErrorContains(t, err, "telemetry.report.interval")
	assert.NotContains(t, err.Error(), "timeout", "a timeout isn't held to an interval that's already invalid")
}

func TestValidate_ErrorsAreInConfigOrder(t *testing.T) {
	block := `enabled: true
report: { interval: 1s }
targetDefaults: { maxSeries: 0 }
targets:
  - component: node-monitoring-agent
    identity: { requireMetric: x }
    metrics:
      - { name: eks_insight, type: gauge, unit: "1", labels: [a], aggregate: max, maxSeries: 5 }
    path: /metrics
    timeout: 1s
    maxBytes: 1Mi
    expected: always
    maxSeries: 0
`
	want := []string{
		"telemetry.report.interval",
		"telemetry.targetDefaults.maxSeries",
		"telemetry.targets[0].identity",
		"telemetry.targets[0].metrics[0].type",
		"telemetry.targets[0].metrics[0].unit",
		"telemetry.targets[0].metrics[0].labels",
		"telemetry.targets[0].metrics[0].aggregate",
		"telemetry.targets[0].metrics[0].maxSeries",
		"telemetry.targets[0].path",
		"telemetry.targets[0].timeout",
		"telemetry.targets[0].maxBytes",
		"telemetry.targets[0].expected",
		"telemetry.targets[0].maxSeries",
	}
	// map iteration order is random, so a few runs would catch an error
	// order that depends on it
	for range 20 {
		err := validate(t, block)
		require.Error(t, err)
		var got []string
		for _, line := range strings.Split(strings.TrimPrefix(err.Error(), "validating monitor config: "), "\n") {
			got = append(got, strings.SplitN(line, ":", 2)[0])
		}
		require.Equal(t, want, got)
	}
}

func TestValidate_DuplicateTargetIsValidatedInFull(t *testing.T) {
	err := validate(t, `enabled: true
targets:
  - { component: a, endpoint: { address: 127.0.0.1, port: 1 } }
  - component: a
    endpoint: { address: localhost, port: 0 }
    metrics: [{ name: b }]
`)
	require.Error(t, err)
	assert.Equal(t, `validating monitor config: telemetry.targets[1].component: "a" is already a target
telemetry.targets[1].endpoint.address: must be an IP address, got "localhost"
telemetry.targets[1].endpoint.port: must be between 1 and 65535, got 0
telemetry.targets[1].metrics[0].type: must be "gauge" or "counter", got ""
telemetry.targets[1].metrics[0].unit: must be one of ["1" "By" "s" "ms" "%" "1/s" "By/s"], got ""`, err.Error(),
		"a duplicate's other errors are reported too, since renaming it leaves them to fix")
}
