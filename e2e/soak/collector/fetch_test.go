package collector

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// kubeletServer is a TLS server standing in for a kubelet, with the CA a
// rest.Config would trust.
func kubeletServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, []byte) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return srv, ca
}

func hostPort(t *testing.T, srv *httptest.Server) (string, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	p, err := strconv.Atoi(port)
	require.NoError(t, err)
	return host, p
}

func nodeAt(ip string, port int) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeHostName, Address: "ip-10-0-0-1"},
				{Type: corev1.NodeInternalIP, Address: ip},
			},
			DaemonEndpoints: corev1.NodeDaemonEndpoints{KubeletEndpoint: corev1.DaemonEndpoint{Port: int32(port)}},
		},
	}
}

func TestCadvisorMetricsCallsTheKubeletWithTheToken(t *testing.T) {
	var gotAuth, gotPath string
	srv, ca := kubeletServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_, _ = w.Write([]byte(cadvisorText))
	})
	f, err := NewFetcher(&rest.Config{BearerToken: "sa-token", TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
	require.NoError(t, err)

	ip, port := hostPort(t, srv)
	body, err := f.CadvisorMetrics(context.Background(), nodeAt(ip, port))
	require.NoError(t, err)
	assert.Equal(t, cadvisorText, string(body))
	assert.Equal(t, "/metrics/cadvisor", gotPath)
	assert.Equal(t, "Bearer sa-token", gotAuth)
}

func TestCadvisorMetricsVerifiesTheKubeletCertificate(t *testing.T) {
	srv, _ := kubeletServer(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the request must not reach a kubelet whose certificate isn't trusted")
	})
	// no cluster CA, so only the system roots are trusted and the kubelet's
	// self-signed test certificate fails verification. (Every httptest TLS
	// server shares one certificate, so a second server's CA wouldn't do.)
	f, err := NewFetcher(&rest.Config{BearerToken: "sa-token"})
	require.NoError(t, err)

	ip, port := hostPort(t, srv)
	_, err = f.CadvisorMetrics(context.Background(), nodeAt(ip, port))
	assert.ErrorContains(t, err, "certificate")
}

func TestNewFetcherRefusesInsecureTLS(t *testing.T) {
	_, err := NewFetcher(&rest.Config{TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	assert.ErrorContains(t, err, "TLS verification")
}

func TestCadvisorMetricsErrors(t *testing.T) {
	srv, ca := kubeletServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Forbidden (user=system:serviceaccount:nma-soak-system:nma-soak-controller, verb=get, resource=nodes, subresource=metrics)", http.StatusForbidden)
	})
	f, err := NewFetcher(&rest.Config{BearerToken: "sa-token", TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
	require.NoError(t, err)
	ip, port := hostPort(t, srv)

	_, err = f.CadvisorMetrics(context.Background(), nodeAt(ip, port))
	assert.ErrorContains(t, err, "403", "a missing nodes/metrics grant is reported")

	_, err = f.CadvisorMetrics(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}})
	assert.ErrorContains(t, err, "node-b has no InternalIP")
}

func TestAgentMetricsReadsThePodIPWithoutCredentials(t *testing.T) {
	var gotAuth, gotPath string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_, _ = w.Write([]byte(agentMetricsText))
	}))
	t.Cleanup(agent.Close)
	_, ca := kubeletServer(t, func(http.ResponseWriter, *http.Request) {})
	f, err := NewFetcher(&rest.Config{BearerToken: "sa-token", TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
	require.NoError(t, err)

	ip, port := hostPort(t, agent)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "nma-a"}, Status: corev1.PodStatus{PodIP: ip}}
	body, err := f.AgentMetrics(context.Background(), pod, port)
	require.NoError(t, err)
	assert.Equal(t, agentMetricsText, string(body))
	assert.Equal(t, "/metrics", gotPath)
	assert.Empty(t, gotAuth, "the service-account token is never sent to the agent")

	_, err = f.AgentMetrics(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "nma-b"}}, port)
	assert.ErrorContains(t, err, "nma-b has no IP yet")
}
