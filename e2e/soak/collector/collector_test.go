package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/aws/eks-node-monitoring-agent/e2e/soak/workload"
)

const agentMetricsText = `# HELP go_goroutines Number of goroutines that currently exist.
# TYPE go_goroutines gauge
go_goroutines 87
# HELP go_memstats_heap_alloc_bytes Number of heap bytes allocated and currently in use.
# TYPE go_memstats_heap_alloc_bytes gauge
go_memstats_heap_alloc_bytes 1.2e+07
# HELP go_memstats_heap_inuse_bytes Number of heap bytes that are in use.
# TYPE go_memstats_heap_inuse_bytes gauge
go_memstats_heap_inuse_bytes 1.6e+07
# HELP go_memstats_sys_bytes Number of bytes obtained from system.
# TYPE go_memstats_sys_bytes gauge
go_memstats_sys_bytes 3.4e+07
# HELP go_threads Number of OS threads created.
# TYPE go_threads gauge
go_threads 12
# HELP process_open_fds Number of open file descriptors.
# TYPE process_open_fds gauge
process_open_fds 23
# HELP process_resident_memory_bytes Resident memory size in bytes.
# TYPE process_resident_memory_bytes gauge
process_resident_memory_bytes 4.1e+07
# HELP problem_condition_count unrelated agent metric
# TYPE problem_condition_count counter
problem_condition_count{reason="x",severity="Warning"} 3
`

const cadvisorText = `# HELP container_memory_working_set_bytes Current working set of the container in bytes
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{container="",namespace="kube-system",pod="nma-a"} 9.9e+07
container_memory_working_set_bytes{container="eks-node-monitoring-agent-dcgm",namespace="kube-system",pod="nma-a"} 1e+06
container_memory_working_set_bytes{container="eks-node-monitoring-agent",namespace="kube-system",pod="nma-a"} 3.9e+07
container_memory_working_set_bytes{container="nginx",namespace="nma-soak",pod="web-1"} 5e+06
# HELP container_memory_rss Size of RSS in bytes.
# TYPE container_memory_rss gauge
container_memory_rss{container="",namespace="kube-system",pod="nma-a"} 3e+07
container_memory_rss{container="eks-node-monitoring-agent",namespace="kube-system",pod="nma-a"} 2.5e+07
`

type fakeFetcher struct {
	agent    map[string]string
	cadvisor map[string]string
	err      error
	// hang lists agent pods whose endpoint accepts the request and never
	// answers.
	hang map[string]bool
}

func (f fakeFetcher) AgentMetrics(ctx context.Context, pod *corev1.Pod, port int) ([]byte, error) {
	if f.hang[pod.Name] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	if port != DefaultMetricsPort {
		return nil, errors.New("wrong port")
	}
	return []byte(f.agent[pod.Name]), nil
}

func (f fakeFetcher) CadvisorMetrics(_ context.Context, node *corev1.Node) ([]byte, error) {
	return []byte(f.cadvisor[node.Name]), nil
}

func agentPod(name, node string, restarts int32, lastReason string) *corev1.Pod {
	status := corev1.ContainerStatus{Name: DefaultAgentContainer, RestartCount: restarts}
	if lastReason != "" {
		status.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: lastReason}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: DefaultAgentNamespace,
			Labels: map[string]string{"app.kubernetes.io/name": "eks-node-monitoring-agent"},
		},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{status}},
	}
}

func node(name, pool string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{workload.PoolLabel: pool}}}
}

func TestCollect(t *testing.T) {
	client := fake.NewClientset(
		agentPod("nma-a", "node-a", 2, "OOMKilled"),
		node("node-a", workload.ChurnPool),
		// a pod that isn't scheduled yet is skipped, not an error.
		agentPod("nma-pending", "", 0, ""),
	)
	fetcher := fakeFetcher{
		agent:    map[string]string{"nma-a": agentMetricsText},
		cadvisor: map[string]string{"node-a": cadvisorText},
	}
	c := New(client, fetcher, DefaultConfig())
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	samples, err := c.Collect(context.Background())
	require.NoError(t, err)
	require.Len(t, samples, 1)
	s := samples[0]
	assert.Equal(t, now, s.Time)
	assert.Equal(t, "node-a", s.Node)
	assert.Equal(t, "nma-a", s.Pod)
	assert.Equal(t, workload.ChurnPool, s.Pool)
	assert.Equal(t, map[string]float64{
		HeapInuse:    1.6e7,
		HeapAlloc:    1.2e7,
		RuntimeSys:   3.4e7,
		RSS:          4.1e7,
		WorkingSet:   3.9e7, // the agent container only, not the pod total or dcgm.
		ContainerRSS: 2.5e7,
		Goroutines:   87,
		OpenFDs:      23,
		Threads:      12,
		Restarts:     2,
		OOMKilled:    1,
	}, s.Values)
}

func TestCollectReportsFailingPodsAndKeepsOthers(t *testing.T) {
	client := fake.NewClientset(
		agentPod("nma-a", "node-a", 0, ""),
		agentPod("nma-b", "node-b", 0, ""),
		node("node-a", workload.SoakPool),
		node("node-b", workload.SoakPool),
	)
	fetcher := fakeFetcher{
		// nma-b's endpoint is missing the Go runtime metrics.
		agent:    map[string]string{"nma-a": agentMetricsText, "nma-b": "# TYPE up gauge\nup 1\n"},
		cadvisor: map[string]string{"node-a": cadvisorText, "node-b": cadvisorText},
	}
	samples, err := New(client, fetcher, DefaultConfig()).Collect(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nma-b")
	require.Len(t, samples, 1)
	assert.Equal(t, "nma-a", samples[0].Pod)
}

func TestCollectFetchError(t *testing.T) {
	client := fake.NewClientset(agentPod("nma-a", "node-a", 0, ""), node("node-a", workload.SoakPool))
	samples, err := New(client, fakeFetcher{err: errors.New("proxy refused")}, DefaultConfig()).Collect(context.Background())
	assert.ErrorContains(t, err, "proxy refused")
	assert.Empty(t, samples)
}

func TestCollectTimesOutHungAgent(t *testing.T) {
	client := fake.NewClientset(
		agentPod("nma-a", "node-a", 0, ""),
		agentPod("nma-hung", "node-b", 0, ""),
		node("node-a", workload.SoakPool),
		node("node-b", workload.SoakPool),
	)
	fetcher := fakeFetcher{
		agent:    map[string]string{"nma-a": agentMetricsText},
		cadvisor: map[string]string{"node-a": cadvisorText},
		hang:     map[string]bool{"nma-hung": true},
	}
	cfg := DefaultConfig()
	cfg.SampleTimeout = 50 * time.Millisecond
	start := time.Now()
	samples, err := New(client, fetcher, cfg).Collect(context.Background())
	assert.Less(t, time.Since(start), 5*time.Second, "a hung agent must not block the collector")

	var errs Errors
	require.ErrorAs(t, err, &errs)
	require.Len(t, errs, 1, "the hung agent is one sampling error")
	assert.ErrorContains(t, errs[0], "nma-hung")
	assert.ErrorIs(t, errs[0], context.DeadlineExceeded)
	require.Len(t, samples, 1, "the other agents are still sampled")
	assert.Equal(t, "nma-a", samples[0].Pod)
}

// countingFetcher records how many agents are sampled at once.
type countingFetcher struct {
	fakeFetcher
	inFlight, peak atomic.Int32
	delay          time.Duration
}

func (f *countingFetcher) AgentMetrics(ctx context.Context, pod *corev1.Pod, port int) ([]byte, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return f.fakeFetcher.AgentMetrics(ctx, pod, port)
}

func TestCollectSamplesInParallelUpToTheLimit(t *testing.T) {
	var objs []runtime.Object
	fetcher := &countingFetcher{
		fakeFetcher: fakeFetcher{agent: map[string]string{}, cadvisor: map[string]string{}},
		delay:       100 * time.Millisecond,
	}
	for i := range 12 {
		pod, nodeName := fmt.Sprintf("nma-%d", i), fmt.Sprintf("node-%d", i)
		objs = append(objs, agentPod(pod, nodeName, 0, ""), node(nodeName, workload.SoakPool))
		fetcher.agent[pod] = agentMetricsText
		fetcher.cadvisor[nodeName] = strings.ReplaceAll(cadvisorText, `pod="nma-a"`, fmt.Sprintf("pod=%q", pod))
	}
	client := fake.NewClientset(objs...)
	cfg := DefaultConfig()
	cfg.Concurrency = 4
	start := time.Now()
	samples, err := New(client, fetcher, cfg).Collect(context.Background())
	require.NoError(t, err)
	assert.Len(t, samples, 12)
	assert.Equal(t, int32(4), fetcher.peak.Load(), "at most Concurrency agents are sampled at once")
	// 12 agents at 4 at a time is 3 rounds of 100ms, not 12.
	assert.Less(t, time.Since(start), 1200*time.Millisecond)

	pods, err := client.CoreV1().Pods(DefaultAgentNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var want, got []string
	for _, p := range pods.Items {
		want = append(want, p.Name)
	}
	for _, s := range samples {
		got = append(got, s.Pod)
	}
	assert.Equal(t, want, got, "samples keep the pod list's order")
}

func TestCollectHungAgentsCostOneTimeout(t *testing.T) {
	client := fake.NewClientset(
		agentPod("nma-a", "node-a", 0, ""), node("node-a", workload.SoakPool),
		agentPod("nma-hung-1", "node-b", 0, ""), node("node-b", workload.SoakPool),
		agentPod("nma-hung-2", "node-c", 0, ""), node("node-c", workload.SoakPool),
		agentPod("nma-hung-3", "node-d", 0, ""), node("node-d", workload.SoakPool),
	)
	fetcher := fakeFetcher{
		agent:    map[string]string{"nma-a": agentMetricsText},
		cadvisor: map[string]string{"node-a": cadvisorText},
		hang:     map[string]bool{"nma-hung-1": true, "nma-hung-2": true, "nma-hung-3": true},
	}
	cfg := DefaultConfig()
	cfg.SampleTimeout = 300 * time.Millisecond
	start := time.Now()
	samples, err := New(client, fetcher, cfg).Collect(context.Background())
	assert.Less(t, time.Since(start), 2*cfg.SampleTimeout, "hung agents time out together, not one after another")
	var errs Errors
	require.ErrorAs(t, err, &errs)
	assert.Len(t, errs, 3)
	require.Len(t, samples, 1)
}

func TestCollectReportsAPodOnAnUnlistedNode(t *testing.T) {
	client := fake.NewClientset(agentPod("nma-a", "node-gone", 0, ""))
	fetcher := fakeFetcher{agent: map[string]string{"nma-a": agentMetricsText}}
	_, err := New(client, fetcher, DefaultConfig()).Collect(context.Background())
	var errs Errors
	require.ErrorAs(t, err, &errs)
	assert.ErrorContains(t, errs[0], "node-gone isn't in the node list")
}
