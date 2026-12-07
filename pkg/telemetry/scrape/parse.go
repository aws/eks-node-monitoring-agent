package scrape

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/encoding/protodelim"

	"github.com/aws/eks-node-monitoring-agent/pkg/nodetelemetry"
	"github.com/aws/eks-node-monitoring-agent/pkg/telemetry/config"
)

var errTooLarge = errors.New("scrape response too large")

// Labels of a scraped eks_insight.
const (
	insightLabelType           = "type"
	insightLabelReason         = "reason"
	insightLabelResourcePrefix = "resource_"
)

// Series is one series of a scraped metric, with all of its labels.
type Series struct {
	Labels map[string]string
	Value  float64
}

// Parsed is the allowlisted content of a scrape response.
type Parsed struct {
	// Series are the allowlisted metrics' series, by metric name.
	Series map[string][]Series
	// Insights are the active eks_insight points, if eks_insight is allowlisted.
	Insights []nodetelemetry.Insight
	// TypeMismatches are the types exposed for allowlisted metrics that were left
	// out because they're configured as another type, by metric name.
	TypeMismatches map[string]string
	// SawIdentity is whether the identity metric was in the response.
	SawIdentity bool
}

// Parse decodes a Prometheus exposition body of the given Content-Type, keeping
// only allowlisted metrics. It fails if the body is larger than maxBytes.
func Parse(contentType string, body io.Reader, allow map[string]config.ResolvedMetric, maxBytes int64, identity string) (Parsed, error) {
	format := expfmt.ResponseFormat(http.Header{"Content-Type": {contentType}})
	if format.FormatType() == expfmt.TypeUnknown {
		format = expfmt.NewFormat(expfmt.TypeTextPlain)
	}
	limited := &limitReader{reader: body, left: maxBytes}
	var dec metricFamilyDecoder
	if format.FormatType() == expfmt.TypeProtoDelim {
		dec = &protoDecoder{reader: bufio.NewReader(limited), maxBytes: maxBytes}
	} else {
		dec = expfmt.NewDecoder(limited, format)
	}
	res := Parsed{Series: map[string][]Series{}, TypeMismatches: map[string]string{}}
	for {
		var metricFamily dto.MetricFamily
		err := dec.Decode(&metricFamily)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return res, nil
			} else if errors.Is(err, errTooLarge) {
				return Parsed{}, errTooLarge
			}
			return Parsed{}, fmt.Errorf("decode exposition: %w", err)
		}
		name := metricFamily.GetName()
		if name == identity && len(metricFamily.Metric) > 0 {
			res.SawIdentity = true
		}
		spec, ok := allow[name]
		switch {
		case !ok:
		case name == nodetelemetry.MetricEksInsight:
			res.Insights = append(res.Insights, insights(&metricFamily)...)
		case name == nodetelemetry.MetricEksNotReporting:
			// NMA reports a component's not-reporting status itself: reports of this
			// from target agents are deliberately not handled.
		case !typeMatches(spec.Type, metricFamily.GetType()):
			res.TypeMismatches[name] = strings.ToLower(metricFamily.GetType().String())
		default:
			var series []Series
			sent := map[string]bool{}
			for _, metric := range metricFamily.Metric {
				if metricValue, ok := value(metric); ok {
					metricLabels := labels(metric)
					sent[seriesKey("", kept(metricLabels, spec.Labels))] = true
					series = append(series, Series{Labels: metricLabels, Value: metricValue})
				}
			}
			// MaxSeries caps the series that are sent: source series that differ only
			// in labels outside the allowlist are combined into one, so they count once.
			// TODO: count metrics dropped for exceeding MaxSeries.
			if len(series) > 0 && len(sent) <= spec.MaxSeries {
				res.Series[name] = series
			}
		}
	}
}

func insights(metricFamily *dto.MetricFamily) []nodetelemetry.Insight {
	var out []nodetelemetry.Insight
	for _, metric := range metricFamily.Metric {
		if metricValue, ok := value(metric); !ok || metricValue != 1 {
			continue
		}
		insight := nodetelemetry.Insight{Resources: map[string]string{}}
		for labelName, labelValue := range labels(metric) {
			switch {
			case labelName == insightLabelType:
				insight.Type = labelValue
			case labelName == insightLabelReason:
				insight.Reason = labelValue
			case strings.HasPrefix(labelName, insightLabelResourcePrefix):
				insight.Resources[camelCase(strings.TrimPrefix(labelName, insightLabelResourcePrefix))] = labelValue
			}
		}
		if insight.Type != "" && insight.Reason != "" {
			out = append(out, insight)
		}
	}
	return out
}

// typeMatches is whether a metric can be sent as its configured type. One
// exposed without a type is taken to be what it's configured as, if it's configured
// for an accepted type.
func typeMatches(configured config.MetricType, exposed dto.MetricType) bool {
	switch exposed {
	case dto.MetricType_UNTYPED:
		return slices.Contains([]config.MetricType{config.MetricTypeGauge, config.MetricTypeCounter}, configured)
	case dto.MetricType_GAUGE:
		return configured == config.MetricTypeGauge
	case dto.MetricType_COUNTER:
		return configured == config.MetricTypeCounter
	}
	return false
}

// value is a metric's single value.
func value(metric *dto.Metric) (float64, bool) {
	switch {
	case metric.Gauge != nil:
		return metric.Gauge.GetValue(), true
	case metric.Counter != nil:
		return metric.Counter.GetValue(), true
	case metric.Untyped != nil:
		return metric.Untyped.GetValue(), true
	}
	return 0, false
}

func labels(metric *dto.Metric) map[string]string {
	out := make(map[string]string, len(metric.Label))
	for _, pair := range metric.Label {
		out[pair.GetName()] = pair.GetValue()
	}
	return out
}

func camelCase(snakeCase string) string {
	parts := strings.Split(snakeCase, "_")
	for index := 1; index < len(parts); index++ {
		if parts[index] != "" {
			parts[index] = strings.ToUpper(parts[index][:1]) + parts[index][1:]
		}
	}
	return strings.Join(parts, "")
}

// metricFamilyDecoder is the part of expfmt.Decoder Parse uses.
type metricFamilyDecoder interface {
	Decode(*dto.MetricFamily) error
}

// protoDecoder decodes length-delimited protobuf like expfmt's decoder, but
// refuses a message that claims to be longer than the response's byte limit
// before allocating for it. expfmt allocates whatever length the target claims,
// so a few bytes claiming a huge message could exhaust NMA's memory.
type protoDecoder struct {
	reader   *bufio.Reader
	maxBytes int64
}

// Decode reads the next metric family, limiting the size to the configured MaxBytes.
func (decoder *protoDecoder) Decode(metricFamily *dto.MetricFamily) error {
	err := protodelim.UnmarshalOptions{MaxSize: decoder.maxBytes}.UnmarshalFrom(decoder.reader, metricFamily)
	var sizeError *protodelim.SizeTooLargeError
	if errors.As(err, &sizeError) {
		return errTooLarge
	}
	return err
}

type limitReader struct {
	reader io.Reader
	left   int64
}

func (limited *limitReader) Read(buffer []byte) (int, error) {
	if limited.left < 0 {
		return 0, errTooLarge
	}
	if int64(len(buffer)) > limited.left+1 {
		buffer = buffer[:limited.left+1]
	}
	count, err := limited.reader.Read(buffer)
	limited.left -= int64(count)
	if limited.left < 0 {
		return count, errTooLarge
	}
	return count, err
}
