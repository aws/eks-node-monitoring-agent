package diagnostic

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func healthcheckerMetrics(kubeProxyHealthy, kubeProxyUnhealthy, ipamdHealthy int) string {
	return fmt.Sprintf(`# HELP eks_healthcheck_checks_total Cumulative count of health check observations, keyed by service and result
# TYPE eks_healthcheck_checks_total counter
eks_healthcheck_checks_total{result="error",service="ipamd"} 17
eks_healthcheck_checks_total{result="error",service="kube-proxy"} 5
eks_healthcheck_checks_total{result="healthy",service="ipamd"} %d
eks_healthcheck_checks_total{result="healthy",service="kube-proxy"} %d
eks_healthcheck_checks_total{result="unhealthy",service="ipamd"} 0
eks_healthcheck_checks_total{result="unhealthy",service="kube-proxy"} %d
# HELP eks_healthcheck_errors_total Cumulative count of health checker internal errors, keyed by service
# TYPE eks_healthcheck_errors_total counter
eks_healthcheck_errors_total{service="ipamd"} 0
eks_healthcheck_errors_total{service="kube-proxy"} 0
go_goroutines 12
`, ipamdHealthy, kubeProxyHealthy, kubeProxyUnhealthy)
}

func TestHealthcheckerDelta(t *testing.T) {
	var body atomic.Value
	body.Store(healthcheckerMetrics(214, 0, 321))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body.Load().(string))
	}))
	defer server.Close()
	original := healthcheckerURL
	healthcheckerURL = server.URL
	t.Cleanup(func() { healthcheckerURL = original })

	start := time.Now()
	h := &healthcheckerDelta{now: func() time.Time { return start }}
	first := string(h.collect(context.Background()))
	lines := strings.Split(strings.TrimSpace(first), "\n")
	require.Len(t, lines, 3, first)
	assert.Equal(t, []string{"SERVICE", "HEALTHY", "UNHEALTHY", "ERROR", "INTERNAL"}, strings.Fields(lines[0]))
	// boot-time errors are counted while there is no previous sample.
	assert.Equal(t, []string{"ipamd", "321", "0", "17", "0"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"kube-proxy", "214", "0", "5", "0"}, strings.Fields(lines[2]))

	// kube-proxy starts failing its probe; ipamd stays healthy.
	body.Store(healthcheckerMetrics(220, 24, 351))
	h.now = func() time.Time { return start.Add(5 * time.Minute) }
	second := string(h.collect(context.Background()))
	lines = strings.Split(strings.TrimSpace(second), "\n")
	require.Len(t, lines, 4, second)
	assert.Equal(t, "probe counts (+change over the last 5m0s)", lines[0])
	assert.Equal(t, []string{"kube-proxy", "220(+6)", "24(+24)", "5(+0)", "0(+0)"}, strings.Fields(lines[2]), "a failing service is first")
	assert.Equal(t, []string{"ipamd", "351(+30)", "0(+0)", "17(+0)", "0(+0)"}, strings.Fields(lines[3]))
}

func TestHealthcheckerUnavailable(t *testing.T) {
	original := healthcheckerURL
	healthcheckerURL = "http://127.0.0.1:1/metrics"
	t.Cleanup(func() { healthcheckerURL = original })
	out := string((&healthcheckerDelta{now: time.Now}).collect(context.Background()))
	assert.Contains(t, out, "eks-healthchecker metrics not available")
}
