package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
)

const (
	// defaultKubeletPort is used when a node doesn't report its kubelet port.
	defaultKubeletPort = 10250
	// maxMetricsBytes bounds one response. A busy churn node's cAdvisor
	// output is a few MiB.
	maxMetricsBytes = 64 << 20
)

// directFetcher reads metrics straight from each node, without the API
// server's proxy, so the collector needs no proxy permissions:
//
//   - the agent's /metrics on its pod IP. The agent runs with hostNetwork and
//     the chart binds the endpoint on every node interface, unauthenticated,
//     so this adds no exposure. It's read without credentials.
//   - the kubelet's /metrics/cadvisor on the node's InternalIP, over TLS
//     verified against the cluster CA, with the service-account token. The
//     kubelet authorizes it as nodes/metrics, which can only read metrics.
type directFetcher struct {
	// kubelet carries the service-account token and the cluster CA.
	kubelet *http.Client
	// agent carries no credentials, so the token is never sent to the agent.
	agent *http.Client
}

// NewFetcher returns a Fetcher that reads metrics from each node directly.
// The kubelet requests authenticate with cfg's credentials (in cluster, the
// rotating service-account token) and verify the kubelet's serving
// certificate against cfg's CA. The caller needs get on nodes/metrics, and a
// network path to each node's kubelet port and to the agent's metrics port.
func NewFetcher(cfg *rest.Config) (Fetcher, error) {
	if cfg.Insecure {
		return nil, errors.New("refusing to skip TLS verification for the kubelet")
	}
	// the kubelet's certificate names the node, not the API server.
	cfg = rest.CopyConfig(cfg)
	cfg.TLSClientConfig.ServerName = ""
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("building the kubelet transport: %w", err)
	}
	return directFetcher{
		kubelet: &http.Client{Transport: transport},
		agent:   &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()},
	}, nil
}

func (f directFetcher) AgentMetrics(ctx context.Context, pod *corev1.Pod, port int) ([]byte, error) {
	if pod.Status.PodIP == "" {
		return nil, fmt.Errorf("pod %s has no IP yet", pod.Name)
	}
	return get(ctx, f.agent, "http://"+net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port))+"/metrics")
}

func (f directFetcher) CadvisorMetrics(ctx context.Context, node *corev1.Node) ([]byte, error) {
	var ip string
	for _, a := range node.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			ip = a.Address
			break
		}
	}
	if ip == "" {
		return nil, fmt.Errorf("node %s has no InternalIP", node.Name)
	}
	port := int(node.Status.DaemonEndpoints.KubeletEndpoint.Port)
	if port == 0 {
		port = defaultKubeletPort
	}
	return get(ctx, f.kubelet, "https://"+net.JoinHostPort(ip, strconv.Itoa(port))+"/metrics/cadvisor")
}

func get(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetricsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s: %s", url, resp.Status, truncate(body, 200))
	}
	if len(body) > maxMetricsBytes {
		return nil, fmt.Errorf("GET %s: response over %d MiB", url, maxMetricsBytes>>20)
	}
	return body, nil
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}
