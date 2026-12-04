// Package longterm looks for slow memory leaks over days rather than the
// hours of a soak window. A leak just under the window's slope limit passes
// every window, yet OOM-kills the agent within days. A 5h window can't
// measure growth that slow, so this check fits each agent's memory over up to
// 72h of the series the controller already publishes to CloudWatch, and asks
// whether the agent would run out of memory within a node's lifetime.
//
// It only raises an alarm (and a low-severity ticket); it never blocks a release.
package longterm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/aws/eks-node-monitoring-agent/e2e/soak/collector"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/publish"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/workload"
)

const (
	// DefaultNodeLifetime is how long a node is assumed to run before it is
	// replaced: Karpenter's default expireAfter. An agent that would OOM
	// sooner after starting is trending to OOM.
	DefaultNodeLifetime = 720 * time.Hour
	// DefaultMinHistory is the least post-warm-up data a node needs for a fit.
	DefaultMinHistory = 24 * time.Hour
	// DefaultMaxHistory is the longest span fitted.
	DefaultMaxHistory = 72 * time.Hour
	// DefaultPeriod is the CloudWatch period the series are read at.
	DefaultPeriod = 5 * time.Minute
	// DefaultInterval is how often the check runs. Twice an hour, so every
	// hourly alarm period gets a datapoint even as the runs drift.
	DefaultInterval = 30 * time.Minute
	// DefaultSoakNodesToAlarm is how many soak-pool nodes must trend to OOM
	// for a systemic leak. The churn node alarms on its own, since leaks
	// driven by pod churn only show there.
	DefaultSoakNodesToAlarm = 3
	// DefaultQueryTimeout bounds one check's Kubernetes and CloudWatch calls.
	DefaultQueryTimeout = 2 * time.Minute

	// maxQueriesPerCall is the GetMetricData limit.
	maxQueriesPerCall = 500
)

// Config tunes the check.
type Config struct {
	Stage          string
	AgentNamespace string
	AgentSelector  string
	AgentContainer string
	// WarmUp after an agent starts is excluded from its fit, like the soak
	// window's warm-up.
	WarmUp           time.Duration
	NodeLifetime     time.Duration
	MinHistory       time.Duration
	MaxHistory       time.Duration
	Period           time.Duration
	Interval         time.Duration
	SoakNodesToAlarm int
	QueryTimeout     time.Duration
}

// DefaultConfig returns the defaults for a stage.
func DefaultConfig(stage string, warmUp time.Duration) Config {
	return Config{
		Stage:            stage,
		AgentNamespace:   collector.DefaultAgentNamespace,
		AgentSelector:    collector.DefaultAgentSelector,
		AgentContainer:   collector.DefaultAgentContainer,
		WarmUp:           warmUp,
		NodeLifetime:     DefaultNodeLifetime,
		MinHistory:       DefaultMinHistory,
		MaxHistory:       DefaultMaxHistory,
		Period:           DefaultPeriod,
		Interval:         DefaultInterval,
		SoakNodesToAlarm: DefaultSoakNodesToAlarm,
		QueryTimeout:     DefaultQueryTimeout,
	}
}

func (c Config) validate() error {
	var errs []error
	if c.Stage == "" {
		errs = append(errs, errors.New("stage is required"))
	}
	if c.Period <= 0 || c.Interval <= 0 || c.QueryTimeout <= 0 {
		errs = append(errs, errors.New("period, interval and query timeout must be positive"))
	}
	if c.MinHistory <= 0 || c.MaxHistory < c.MinHistory {
		errs = append(errs, fmt.Errorf("need 0 < minHistory (%s) <= maxHistory (%s)", c.MinHistory, c.MaxHistory))
	}
	if c.NodeLifetime <= 0 {
		errs = append(errs, errors.New("node lifetime must be positive"))
	}
	if c.SoakNodesToAlarm < 1 {
		errs = append(errs, errors.New("soak nodes to alarm must be at least 1"))
	}
	return errors.Join(errs...)
}

// MetricDataAPI is the CloudWatch API the check reads with.
type MetricDataAPI interface {
	GetMetricData(ctx context.Context, in *cloudwatch.GetMetricDataInput, opts ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error)
}

// Publisher records each check's result.
type Publisher interface {
	PublishLongTerm(ctx context.Context, r publish.LongTermResult) error
}

// Checker runs the long-horizon check.
type Checker struct {
	kube kubernetes.Interface
	cw   MetricDataAPI
	cfg  Config
	log  *slog.Logger
}

// New returns a Checker.
func New(kube kubernetes.Interface, cw MetricDataAPI, cfg Config, log *slog.Logger) (*Checker, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Checker{kube: kube, cw: cw, cfg: cfg, log: log}, nil
}

// Run checks every Interval until ctx is cancelled, publishing each result.
// Failures are logged and retried at the next interval: the check is an
// alarm, and the controller's Heartbeat already covers a stuck controller.
func (c *Checker) Run(ctx context.Context, pub Publisher) {
	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()
	for {
		c.runOnce(ctx, pub, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Checker) runOnce(ctx context.Context, pub Publisher, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.QueryTimeout)
	defer cancel()
	r, err := c.Check(ctx, now)
	if err != nil {
		if ctx.Err() == nil || !errors.Is(err, context.Canceled) {
			c.log.Warn("long-term leak check", "error", err)
		}
		return
	}
	for _, n := range r.Nodes {
		c.log.Info("long-term node trend", "node", n.Node, "pool", n.Pool, "skipped", n.Skipped,
			"slope_mib_per_hour", n.SlopeBytesPerHour/(1<<20), "hours_to_oom", n.HoursToOOM, "trending_to_oom", n.TrendingToOOM)
	}
	if r.Leak {
		c.log.Warn("long-term leak: agents trending to OOM within the node lifetime",
			"trending_by_pool", r.TrendingByPool, "node_lifetime", c.cfg.NodeLifetime)
	}
	if err := pub.PublishLongTerm(ctx, r); err != nil {
		c.log.Warn("publishing long-term result", "error", err)
	}
}

// agent is one agent pod the check can fit.
type agent struct {
	node, pool string
	from       time.Time
	limit      float64
	ageHours   float64
}

// Check fits every agent's memory and applies the alarm rule.
func (c *Checker) Check(ctx context.Context, now time.Time) (publish.LongTermResult, error) {
	r := publish.LongTermResult{Time: now, TrendingByPool: map[string]int{}}

	nodes, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return r, fmt.Errorf("listing nodes: %w", err)
	}
	pools := map[string]string{}
	for _, n := range nodes.Items {
		pools[n.Name] = n.Labels[workload.PoolLabel]
	}
	pods, err := c.kube.CoreV1().Pods(c.cfg.AgentNamespace).List(ctx, metav1.ListOptions{LabelSelector: c.cfg.AgentSelector})
	if err != nil {
		return r, fmt.Errorf("listing agent pods: %w", err)
	}

	var agents []agent
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == "" {
			continue
		}
		n := publish.LongTermNode{Node: pod.Spec.NodeName, Pool: publish.PoolName(pools[pod.Spec.NodeName])}
		a, skip := c.eligible(pod, now)
		if skip != "" {
			n.Skipped = skip
			r.Nodes = append(r.Nodes, n)
			continue
		}
		a.node, a.pool = n.Node, n.Pool
		agents = append(agents, a)
	}

	series, err := c.read(ctx, agents, now)
	if err != nil {
		return r, err
	}
	for i, a := range agents {
		r.Nodes = append(r.Nodes, c.fit(a, series[rssID(i)], series[wsID(i)], now))
	}

	r.MinHoursToOOM = math.Inf(1)
	for _, n := range r.Nodes {
		if n.Skipped != "" {
			r.Skipped++
			continue
		}
		r.WorstSlopeBytesPerHour = max(r.WorstSlopeBytesPerHour, n.SlopeBytesPerHour)
		r.MinHoursToOOM = min(r.MinHoursToOOM, n.HoursToOOM)
		if n.TrendingToOOM {
			r.TrendingByPool[n.Pool]++
		}
	}
	r.Leak = r.TrendingByPool[workload.SoakPool] >= c.cfg.SoakNodesToAlarm || r.TrendingByPool[workload.ChurnPool] >= 1
	return r, nil
}

// eligible returns the span an agent pod can be fitted over, or why not.
func (c *Checker) eligible(pod *corev1.Pod, now time.Time) (agent, string) {
	var started time.Time
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == c.cfg.AgentContainer && s.State.Running != nil {
			started = s.State.Running.StartedAt.Time
		}
	}
	if started.IsZero() {
		return agent{}, "agent container not running"
	}
	var limit float64
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name == c.cfg.AgentContainer {
			if q, ok := ctr.Resources.Limits[corev1.ResourceMemory]; ok {
				limit = q.AsApproximateFloat64()
			}
		}
	}
	if limit <= 0 {
		return agent{}, "agent has no memory limit"
	}
	// only data since the agent last started: a restart or a new release
	// resets memory, which would read as a slope.
	from := started.Add(c.cfg.WarmUp)
	if oldest := now.Add(-c.cfg.MaxHistory); from.Before(oldest) {
		from = oldest
	}
	if span := now.Sub(from); span < c.cfg.MinHistory {
		// during the warm-up the span is negative: there's no usable data yet.
		return agent{}, fmt.Sprintf("only %s of data since the agent started (need %s)", max(span, 0).Round(time.Minute), c.cfg.MinHistory)
	}
	return agent{from: from, limit: limit, ageHours: now.Sub(started).Hours()}, ""
}

func rssID(i int) string { return fmt.Sprintf("rss%d", i) }
func wsID(i int) string  { return fmt.Sprintf("ws%d", i) }

type point struct {
	t time.Time
	v float64
}

// read fetches each agent's anonymous RSS and working set.
func (c *Checker) read(ctx context.Context, agents []agent, now time.Time) (map[string][]point, error) {
	var queries []cwtypes.MetricDataQuery
	for i, a := range agents {
		queries = append(queries,
			c.query(rssID(i), collector.ContainerRSS, a),
			c.query(wsID(i), collector.WorkingSet, a))
	}
	out := map[string][]point{}
	for start := 0; start < len(queries); start += maxQueriesPerCall {
		in := &cloudwatch.GetMetricDataInput{
			StartTime:         aws.Time(now.Add(-c.cfg.MaxHistory)),
			EndTime:           aws.Time(now),
			MetricDataQueries: queries[start:min(start+maxQueriesPerCall, len(queries))],
			ScanBy:            cwtypes.ScanByTimestampAscending,
		}
		for {
			resp, err := c.cw.GetMetricData(ctx, in)
			if err != nil {
				return nil, fmt.Errorf("reading memory history: %w", err)
			}
			for _, res := range resp.MetricDataResults {
				id := aws.ToString(res.Id)
				for j := range res.Timestamps {
					if j < len(res.Values) {
						out[id] = append(out[id], point{res.Timestamps[j], res.Values[j]})
					}
				}
			}
			if resp.NextToken == nil {
				break
			}
			in.NextToken = resp.NextToken
		}
	}
	return out, nil
}

func (c *Checker) query(id, signal string, a agent) cwtypes.MetricDataQuery {
	dim := func(k, v string) cwtypes.Dimension {
		return cwtypes.Dimension{Name: aws.String(k), Value: aws.String(v)}
	}
	return cwtypes.MetricDataQuery{
		Id: aws.String(id),
		MetricStat: &cwtypes.MetricStat{
			Metric: &cwtypes.Metric{
				Namespace:  aws.String(publish.Namespace),
				MetricName: aws.String(signal),
				// the same dimensions PublishSamples writes per node.
				Dimensions: []cwtypes.Dimension{
					dim(publish.DimensionStage, c.cfg.Stage),
					dim(publish.DimensionPool, a.pool),
					dim(publish.DimensionNode, a.node),
				},
			},
			Period: aws.Int32(int32(c.cfg.Period / time.Second)),
			Stat:   aws.String("Average"),
		},
	}
}

// fit computes one agent's long-term slope and time to OOM.
func (c *Checker) fit(a agent, rss, ws []point, now time.Time) publish.LongTermNode {
	n := publish.LongTermNode{Node: a.node, Pool: a.pool, From: a.from}
	rss = since(rss, a.from)
	// gaps (a stalled controller, a sampling outage) shrink the data; insist
	// on at least half the minimum history's points.
	if need := int(c.cfg.MinHistory / c.cfg.Period / 2); len(rss) < need {
		n.Skipped = fmt.Sprintf("only %d anonymous-RSS points since %s (need %d)", len(rss), a.from.Format(time.RFC3339), need)
		return n
	}
	recent := since(ws, now.Add(-time.Hour))
	if len(recent) == 0 {
		n.Skipped = "no working-set data in the last hour"
		return n
	}
	n.Points = len(rss)
	// the slope is fitted on anonymous memory, which a leak grows and the
	// kernel can't reclaim. The headroom is measured on the working set,
	// which is what the memory limit is enforced against.
	n.SlopeBytesPerHour = slopePerHour(rss)
	n.WorkingSetBytes = mean(recent)
	n.LimitBytes = a.limit
	n.HoursToOOM = math.Inf(1)
	if n.SlopeBytesPerHour > 0 {
		n.HoursToOOM = max(0, a.limit-n.WorkingSetBytes) / n.SlopeBytesPerHour
	}
	// would an agent like this one OOM within a node's lifetime of starting?
	// Counting from the agent's start, not now, judges the build rather than
	// how long this particular node happens to have run.
	n.TrendingToOOM = a.ageHours+n.HoursToOOM < c.cfg.NodeLifetime.Hours()
	return n
}

func since(points []point, from time.Time) []point {
	var out []point
	for _, p := range points {
		if !p.t.Before(from) {
			out = append(out, p)
		}
	}
	return out
}

func mean(points []point) float64 {
	var sum float64
	for _, p := range points {
		sum += p.v
	}
	return sum / float64(len(points))
}

// slopePerHour is the least-squares slope of points, in units per hour.
func slopePerHour(points []point) float64 {
	t0 := points[0].t
	var n, sumX, sumY, sumXY, sumXX float64
	for _, p := range points {
		x := p.t.Sub(t0).Hours()
		n++
		sumX += x
		sumY += p.v
		sumXY += x * p.v
		sumXX += x * x
	}
	denom := n*sumXX - sumX*sumX
	if denom == 0 {
		return 0
	}
	return (n*sumXY - sumX*sumY) / denom
}
