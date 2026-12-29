// Package publish sends soak samples, churn stats and analysis results to
// CloudWatch, where the soak dashboard and alarms read them.
package publish

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/aws/eks-node-monitoring-agent/e2e/soak/analysis"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/churn"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/collector"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/workload"
)

// Namespace is the CloudWatch namespace for all soak metrics.
const Namespace = "EKSNodeMonitoringAgent/Soak"

const (
	DimensionStage = "Stage"
	DimensionPool  = "Pool"
	DimensionNode  = "Node"

	// churn metrics, all per publish interval except ChurnInFlight.
	ChurnPodsCreated       = "ChurnPodsCreated"
	ChurnPodsDeleted       = "ChurnPodsDeleted"
	ChurnCreateErrors      = "ChurnCreateErrors"
	ChurnDeleteErrors      = "ChurnDeleteErrors"
	ChurnSkippedAtCapacity = "ChurnSkippedAtCapacity"
	ChurnPodsFailed        = "ChurnPodsFailed"
	ChurnPodsNeverReady    = "ChurnPodsNeverReady"
	ChurnInFlight          = "ChurnInFlight"
	ChurnPodStartLatency   = "ChurnPodStartLatency"

	// analysis metrics, 1 when the latest window failed the check.
	LeakDetected    = "LeakDetected"
	ThresholdBreach = "ThresholdBreach"
	AgentRestarted  = "AgentRestarted"
	VerdictFailed   = "VerdictFailed"

	// WindowIncomplete is 1 when a window lacked the data for a verdict: no
	// samples, agents without trend data, or no churn.
	WindowIncomplete = "WindowIncomplete"

	// SampleErrors is how many agents couldn't be sampled in a collection.
	SampleErrors = "SampleErrors"

	// long-term (24-72h) leak check metrics, published every 30 minutes.
	//
	// LongTermLeak is 1 when the leak is systemic: enough soak nodes, or the
	// churn node, would OOM within a node's lifetime. Its alarm cuts a
	// low-severity ticket and never blocks a release.
	LongTermLeak = "LongTermLeak"
	// NodesTrendingToOOM counts, per pool, agents that would OOM within a
	// node's lifetime of starting.
	NodesTrendingToOOM = "NodesTrendingToOOM"
	// LongTermSlopeBytesPerHour is the steepest anonymous-RSS slope.
	LongTermSlopeBytesPerHour = "LongTermSlopeBytesPerHour"
	// TimeToOOMHours is the soonest any agent would OOM, capped at
	// maxHoursToOOM when nothing is growing.
	TimeToOOMHours = "TimeToOOMHours"
	// LongTermNodesSkipped counts agents without enough history to fit,
	// e.g. in the first 24h after a release.
	LongTermNodesSkipped = "LongTermNodesSkipped"

	// Heartbeat is emitted every minute while the soak controller is alive.
	// Its alarm treats missing data as breaching.
	Heartbeat = "Heartbeat"
)

// maxDatumsPerCall stays under the PutMetricData limit of 1000 metrics.
const maxDatumsPerCall = 500

// maxPendingLatencies bounds the start latencies kept across failed churn
// publishes: about half an hour of churn at the default rate.
const maxPendingLatencies = 4096

// PutMetricDataAPI is the CloudWatch API the publisher uses.
type PutMetricDataAPI interface {
	PutMetricData(ctx context.Context, in *cloudwatch.PutMetricDataInput, opts ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricDataOutput, error)
}

// Publisher writes soak metrics under Namespace with a Stage dimension.
type Publisher struct {
	api       PutMetricDataAPI
	stage     string
	lastChurn churn.Stats
	// pendingLatencies are start latencies from churn publishes that failed.
	// The churner hands each latency over only once, so they're kept and sent
	// with the next publish instead of being lost.
	pendingLatencies []time.Duration
}

// New returns a Publisher for the given pipeline stage (e.g. "beta").
func New(api PutMetricDataAPI, stage string) *Publisher {
	return &Publisher{api: api, stage: stage}
}

// PublishSamples writes every signal per node, plus the maximum across each
// pool's nodes so pool-wide alarms don't depend on node names.
func (p *Publisher) PublishSamples(ctx context.Context, samples []collector.Sample) error {
	var data []cwtypes.MetricDatum
	type poolKey struct{ pool, signal string }
	poolMax := map[poolKey]float64{}
	var latest time.Time
	for _, s := range samples {
		pool := PoolName(s.Pool)
		for signal, value := range s.Values {
			data = append(data, p.datum(signal, value, s.Time,
				dim(DimensionPool, pool), dim(DimensionNode, s.Node)))
			key := poolKey{pool, signal}
			if cur, ok := poolMax[key]; !ok || value > cur {
				poolMax[key] = value
			}
		}
		if s.Time.After(latest) {
			latest = s.Time
		}
	}
	for key, value := range poolMax {
		data = append(data, p.datum(key.signal, value, latest, dim(DimensionPool, key.pool)))
	}
	return p.put(ctx, data)
}

// PublishChurn writes the churn activity since the previous call.
func (p *Publisher) PublishChurn(ctx context.Context, stats churn.Stats, now time.Time) error {
	prev := p.lastChurn
	pool := dim(DimensionPool, workload.ChurnPool)
	data := []cwtypes.MetricDatum{
		p.datum(ChurnPodsCreated, float64(stats.Created-prev.Created), now, pool),
		p.datum(ChurnPodsDeleted, float64(stats.Deleted-prev.Deleted), now, pool),
		p.datum(ChurnCreateErrors, float64(stats.CreateErrors-prev.CreateErrors), now, pool),
		p.datum(ChurnDeleteErrors, float64(stats.DeleteErrors-prev.DeleteErrors), now, pool),
		p.datum(ChurnSkippedAtCapacity, float64(stats.SkippedAtCapacity-prev.SkippedAtCapacity), now, pool),
		p.datum(ChurnPodsFailed, float64(stats.Failed-prev.Failed), now, pool),
		p.datum(ChurnPodsNeverReady, float64(stats.NeverReady-prev.NeverReady), now, pool),
		p.datum(ChurnInFlight, float64(stats.InFlight), now, pool),
	}
	latencies := append(p.pendingLatencies, stats.StartLatencies...)
	if len(latencies) > 0 {
		set := &cwtypes.StatisticSet{
			Minimum:     aws.Float64(latencies[0].Seconds()),
			Maximum:     aws.Float64(latencies[0].Seconds()),
			Sum:         aws.Float64(0),
			SampleCount: aws.Float64(float64(len(latencies))),
		}
		for _, l := range latencies {
			v := l.Seconds()
			*set.Sum += v
			*set.Minimum = min(*set.Minimum, v)
			*set.Maximum = max(*set.Maximum, v)
		}
		d := p.datum(ChurnPodStartLatency, 0, now, pool)
		d.Value = nil
		d.StatisticValues = set
		d.Unit = cwtypes.StandardUnitSeconds
		data = append(data, d)
	}
	if err := p.put(ctx, data); err != nil {
		// the counters recover on their own, since the next publish's delta
		// is taken from the last successful one. The latencies don't.
		p.pendingLatencies = latencies[max(0, len(latencies)-maxPendingLatencies):]
		return err
	}
	p.lastChurn = stats
	p.lastChurn.StartLatencies = nil
	p.pendingLatencies = nil
	return nil
}

// PublishResult writes the outcome of an analysis window. Values are 0 or 1
// so alarms can use Maximum > 0.
func (p *Publisher) PublishResult(ctx context.Context, result analysis.Result, now time.Time) error {
	data := []cwtypes.MetricDatum{
		p.datum(LeakDetected, flag(result.Has(analysis.CheckSlope, analysis.CheckMedianGrowth, analysis.CheckCountGrowth)), now),
		p.datum(ThresholdBreach, flag(result.Has(analysis.CheckPeak)), now),
		p.datum(AgentRestarted, flag(result.Has(analysis.CheckRestarts, analysis.CheckOOMKilled, analysis.CheckPodReplaced)), now),
		p.datum(VerdictFailed, flag(result.Verdict == analysis.VerdictFail), now),
		p.datum(WindowIncomplete, flag(result.Incomplete()), now),
	}
	return p.put(ctx, data)
}

// LongTermNode is one agent's long-term fit.
type LongTermNode struct {
	Node, Pool string
	// From is the start of the fitted data: the agent's start plus warm-up,
	// or the oldest data read.
	From   time.Time
	Points int
	// SlopeBytesPerHour is the least-squares slope of anonymous RSS.
	SlopeBytesPerHour float64
	// WorkingSetBytes is the mean working set over the last hour.
	WorkingSetBytes float64
	LimitBytes      float64
	// HoursToOOM is (limit - working set) / slope, +Inf when not growing.
	HoursToOOM    float64
	TrendingToOOM bool
	// Skipped says why the agent wasn't fitted; empty when it was.
	Skipped string
}

// LongTermResult is one run of the long-term leak check.
type LongTermResult struct {
	Time  time.Time
	Nodes []LongTermNode
	// TrendingByPool counts TrendingToOOM nodes per pool.
	TrendingByPool         map[string]int
	Skipped                int
	WorstSlopeBytesPerHour float64
	MinHoursToOOM          float64
	Leak                   bool
}

// maxHoursToOOM stands in for "never" in TimeToOOMHours, which can't be +Inf.
const maxHoursToOOM = 100000

// PublishLongTerm records a long-term leak check. It only calls the
// CloudWatch client, so it is safe alongside the controller's publishing.
func (p *Publisher) PublishLongTerm(ctx context.Context, r LongTermResult) error {
	data := []cwtypes.MetricDatum{
		p.datum(LongTermLeak, flag(r.Leak), r.Time),
		p.datum(LongTermNodesSkipped, float64(r.Skipped), r.Time),
		p.datum(LongTermSlopeBytesPerHour, r.WorstSlopeBytesPerHour, r.Time),
		p.datum(TimeToOOMHours, min(r.MinHoursToOOM, maxHoursToOOM), r.Time),
	}
	// every pool gets a count, including zero, so its graph has no gaps.
	pools := map[string]bool{workload.SoakPool: true, workload.ChurnPool: true, workload.ThpPool: true}
	for _, n := range r.Nodes {
		pools[n.Pool] = true
	}
	for pool := range pools {
		data = append(data, p.datum(NodesTrendingToOOM, float64(r.TrendingByPool[pool]), r.Time, dim(DimensionPool, pool)))
	}
	return p.put(ctx, data)
}

// PublishSampleErrors records how many agents a collection failed to sample.
func (p *Publisher) PublishSampleErrors(ctx context.Context, failed int, now time.Time) error {
	return p.put(ctx, []cwtypes.MetricDatum{p.datum(SampleErrors, float64(failed), now)})
}

// PublishHeartbeat records that the soak controller is alive.
func (p *Publisher) PublishHeartbeat(ctx context.Context, now time.Time) error {
	return p.put(ctx, []cwtypes.MetricDatum{p.datum(Heartbeat, 1, now)})
}

func (p *Publisher) datum(name string, value float64, ts time.Time, dims ...cwtypes.Dimension) cwtypes.MetricDatum {
	return cwtypes.MetricDatum{
		MetricName: aws.String(name),
		Value:      aws.Float64(value),
		Timestamp:  aws.Time(ts),
		Unit:       unitFor(name),
		Dimensions: append([]cwtypes.Dimension{dim(DimensionStage, p.stage)}, dims...),
	}
}

func (p *Publisher) put(ctx context.Context, data []cwtypes.MetricDatum) error {
	for start := 0; start < len(data); start += maxDatumsPerCall {
		end := min(start+maxDatumsPerCall, len(data))
		if _, err := p.api.PutMetricData(ctx, &cloudwatch.PutMetricDataInput{
			Namespace:  aws.String(Namespace),
			MetricData: data[start:end],
		}); err != nil {
			return fmt.Errorf("putting %d soak metrics: %w", end-start, err)
		}
	}
	return nil
}

func unitFor(name string) cwtypes.StandardUnit {
	if strings.HasSuffix(name, "Bytes") {
		return cwtypes.StandardUnitBytes
	}
	return cwtypes.StandardUnitCount
}

func dim(name, value string) cwtypes.Dimension {
	return cwtypes.Dimension{Name: aws.String(name), Value: aws.String(value)}
}

// PoolName is the Pool dimension value for a node's pool label. Nodes outside
// the soak pools (e.g. the system nodes) get a stable value.
func PoolName(pool string) string {
	if pool == "" {
		return "other"
	}
	return pool
}

// flag is 1 for true, so alarms can use Maximum > 0.
func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
