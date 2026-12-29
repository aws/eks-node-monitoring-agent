package longterm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/aws/eks-node-monitoring-agent/e2e/soak/collector"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/publish"
	"github.com/aws/eks-node-monitoring-agent/e2e/soak/workload"
)

const mi = 1 << 20

var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// node is one agent on the fake cluster. growth is its anonymous-RSS growth
// in bytes per hour since the agent started.
type node struct {
	name, pool string
	age        time.Duration
	growth     float64
	noLimit    bool
}

func soakNodes(n int, growth float64) []node {
	var out []node
	for i := range n {
		out = append(out, node{name: fmt.Sprintf("soak-%d", i), pool: workload.SoakPool, age: 100 * time.Hour, growth: growth})
	}
	return out
}

// fakeCloudWatch serves each node's series every 5 minutes: anonymous RSS
// of 40Mi plus growth since the agent started, and a working set 85Mi above
// it. Before the agent started, the series show a steep climb from the
// previous agent, which the check must ignore.
type fakeCloudWatch struct {
	nodes    map[string]node
	paginate bool
	calls    int
	err      error
}

func (f *fakeCloudWatch) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	start, end := aws.ToTime(in.StartTime), aws.ToTime(in.EndTime)
	if f.paginate {
		mid := start.Add(end.Sub(start) / 2)
		if in.NextToken == nil {
			end = mid
		} else {
			start = mid.Add(time.Second)
		}
	}
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		var nodeName string
		for _, d := range q.MetricStat.Metric.Dimensions {
			if aws.ToString(d.Name) == publish.DimensionNode {
				nodeName = aws.ToString(d.Value)
			}
		}
		n := f.nodes[nodeName]
		started := now.Add(-n.age)
		res := cwtypes.MetricDataResult{Id: q.Id}
		for t := start.Truncate(5 * time.Minute); !t.After(end); t = t.Add(5 * time.Minute) {
			if t.Before(start) {
				continue
			}
			anon := 40*mi + n.growth*t.Sub(started).Hours()
			if t.Before(started) {
				anon = 40*mi + 10*mi*t.Sub(started.Add(-48*time.Hour)).Hours()
			}
			// a little noise, so the fit isn't on a perfect line.
			anon += float64(int(t.Unix()/300)%3) * 0.5 * mi
			v := anon
			if aws.ToString(q.MetricStat.Metric.MetricName) == collector.WorkingSet {
				v = anon + 85*mi
			}
			res.Timestamps = append(res.Timestamps, t)
			res.Values = append(res.Values, v)
		}
		out.MetricDataResults = append(out.MetricDataResults, res)
	}
	if f.paginate && in.NextToken == nil {
		out.NextToken = aws.String("page-2")
	}
	return out, nil
}

func newChecker(t *testing.T, nodes []node) (*Checker, *fakeCloudWatch) {
	t.Helper()
	var objs []runtime.Object
	cw := &fakeCloudWatch{nodes: map[string]node{}}
	for _, n := range nodes {
		cw.nodes[n.name] = n
		objs = append(objs, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.name, Labels: map[string]string{workload.PoolLabel: n.pool}}})
		limits := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("200Mi")}
		if n.noLimit {
			limits = nil
		}
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nma-" + n.name, Namespace: collector.DefaultAgentNamespace,
				Labels: map[string]string{"app.kubernetes.io/name": "eks-node-monitoring-agent"},
			},
			Spec: corev1.PodSpec{NodeName: n.name, Containers: []corev1.Container{{
				Name: collector.DefaultAgentContainer, Resources: corev1.ResourceRequirements{Limits: limits},
			}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  collector.DefaultAgentContainer,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-n.age))}},
			}}},
		})
	}
	c, err := New(fake.NewClientset(objs...), cw, DefaultConfig("beta", 30*time.Minute), nil)
	require.NoError(t, err)
	return c, cw
}

func check(t *testing.T, nodes []node) publish.LongTermResult {
	t.Helper()
	c, _ := newChecker(t, nodes)
	r, err := c.Check(context.Background(), now)
	require.NoError(t, err)
	return r
}

func byName(r publish.LongTermResult, name string) publish.LongTermNode {
	for _, n := range r.Nodes {
		if n.Node == name {
			return n
		}
	}
	return publish.LongTermNode{}
}

func TestFlatBuildHasNoLeak(t *testing.T) {
	r := check(t, append(soakNodes(10, 0), node{name: "churn-0", pool: workload.ChurnPool, age: 100 * time.Hour}))
	assert.False(t, r.Leak)
	assert.Zero(t, r.Skipped)
	assert.Empty(t, r.TrendingByPool[workload.SoakPool])
	assert.Less(t, r.WorstSlopeBytesPerHour, 0.02*mi, "noise alone isn't a slope over 72h")
	assert.Greater(t, r.MinHoursToOOM, 720.0)
}

// The 5h window lets through anything under 2Mi/h. With ~75Mi of headroom an
// agent has to grow under ~0.1Mi/h to last a 30-day node lifetime.
func TestSlowLeakTheWindowMissesIsCaught(t *testing.T) {
	r := check(t, soakNodes(10, 0.5*mi))
	assert.True(t, r.Leak)
	assert.Equal(t, 10, r.TrendingByPool[workload.SoakPool])
	n := byName(r, "soak-0")
	assert.InDelta(t, 0.5*mi, n.SlopeBytesPerHour, 0.02*mi)
	assert.Equal(t, 200.0*mi, n.LimitBytes)
	// working set now: 40 + 0.5*100 + 85 = 175Mi, so 25Mi of headroom.
	assert.InDelta(t, 50, n.HoursToOOM, 3)
}

func TestTrendingCountsFromAgentStart(t *testing.T) {
	for name, tc := range map[string]struct {
		growth   float64
		trending bool
	}{
		// 0.2Mi/h: 40+20+85 = 145Mi now, 55Mi left = 275h; 100h + 275h < 720h.
		"0.2Mi/h OOMs within 30 days": {0.2 * mi, true},
		// 0.05Mi/h: 130Mi now, 70Mi left = 1400h, well past 720h.
		"0.05Mi/h outlasts the node": {0.05 * mi, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := check(t, soakNodes(1, tc.growth))
			assert.Equal(t, tc.trending, byName(r, "soak-0").TrendingToOOM)
		})
	}
}

func TestSystemicRule(t *testing.T) {
	leaking := 0.5 * mi
	for name, tc := range map[string]struct {
		nodes []node
		leak  bool
	}{
		"3 soak nodes": {soakNodes(3, leaking), true},
		"2 soak nodes": {append(soakNodes(2, leaking), node{name: "soak-x", pool: workload.SoakPool, age: 100 * time.Hour}), false},
		"the churn node alone": {
			append(soakNodes(10, 0), node{name: "churn-0", pool: workload.ChurnPool, age: 100 * time.Hour, growth: leaking}), true,
		},
		"the THP node alone": {
			append(soakNodes(10, 0), node{name: "thp-0", pool: workload.ThpPool, age: 100 * time.Hour, growth: leaking}), false,
		},
		"2 soak nodes and the THP node": {
			append(soakNodes(2, leaking), node{name: "thp-0", pool: workload.ThpPool, age: 100 * time.Hour, growth: leaking}), false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.leak, check(t, tc.nodes).Leak)
		})
	}
}

func TestNodesWithoutEnoughHistoryAreSkipped(t *testing.T) {
	r := check(t, []node{
		{name: "new", pool: workload.SoakPool, age: 10 * time.Hour, growth: 5 * mi},
		{name: "warming-up", pool: workload.SoakPool, age: 5 * time.Minute},
		{name: "nolimit", pool: workload.SoakPool, age: 100 * time.Hour, noLimit: true},
		{name: "old", pool: workload.SoakPool, age: 100 * time.Hour},
	})
	assert.Equal(t, 3, r.Skipped)
	assert.Contains(t, byName(r, "warming-up").Skipped, "only 0s of data", "no negative span during the warm-up")
	assert.Contains(t, byName(r, "new").Skipped, "since the agent started")
	assert.Contains(t, byName(r, "nolimit").Skipped, "no memory limit")
	assert.Empty(t, byName(r, "old").Skipped)
	assert.False(t, r.Leak, "a node that hasn't run 24h isn't judged")
}

// A restart (or a release rollout) resets memory. The steep climb of the
// previous agent before it must not count as a slope.
func TestFitStartsAfterTheAgentStarted(t *testing.T) {
	r := check(t, []node{{name: "restarted", pool: workload.SoakPool, age: 30 * time.Hour}})
	n := byName(r, "restarted")
	require.Empty(t, n.Skipped)
	assert.Equal(t, now.Add(-30*time.Hour).Add(30*time.Minute), n.From)
	assert.Less(t, n.SlopeBytesPerHour, 0.05*mi)
	assert.False(t, n.TrendingToOOM)
}

func TestFlatAgentNeverOOMs(t *testing.T) {
	r := check(t, []node{{name: "flat", pool: workload.SoakPool, age: 100 * time.Hour, growth: -0.1 * mi}})
	assert.True(t, math.IsInf(byName(r, "flat").HoursToOOM, 1))
}

func TestReadFollowsPagination(t *testing.T) {
	c, cw := newChecker(t, soakNodes(3, 0.5*mi))
	cw.paginate = true
	r, err := c.Check(context.Background(), now)
	require.NoError(t, err)
	assert.Equal(t, 2, cw.calls)
	assert.True(t, r.Leak)
	assert.Equal(t, 72*12+1, byName(r, "soak-0").Points, "both pages are read")
}

func TestCloudWatchErrorsAreReturned(t *testing.T) {
	c, cw := newChecker(t, soakNodes(1, 0))
	cw.err = errors.New("throttled")
	_, err := c.Check(context.Background(), now)
	assert.ErrorContains(t, err, "throttled")
}

func TestConfigValidation(t *testing.T) {
	cfg := DefaultConfig("", 0)
	cfg.MaxHistory = time.Hour
	_, err := New(fake.NewClientset(), &fakeCloudWatch{}, cfg, nil)
	assert.ErrorContains(t, err, "stage is required")
	assert.ErrorContains(t, err, "maxHistory")
}

type fakePublisher struct{ results []publish.LongTermResult }

func (f *fakePublisher) PublishLongTerm(_ context.Context, r publish.LongTermResult) error {
	f.results = append(f.results, r)
	return nil
}

func TestRunOncePublishes(t *testing.T) {
	c, _ := newChecker(t, soakNodes(3, 0.5*mi))
	pub := &fakePublisher{}
	c.runOnce(context.Background(), pub, now)
	require.Len(t, pub.results, 1)
	assert.True(t, pub.results[0].Leak)
}
