package probe

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/monitor/resource"
	"github.com/aws/eks-node-monitoring-agent/api/probe"
)

// The reasons the test spec's checks report under.
const (
	livenessReason  = "IPAMDNotRunning"
	readinessReason = "IPAMDNotReady"
)

// testInterval is the spec interval. The test clock advances one interval
// per round.
const testInterval = 30 * time.Second

// note is one notification as the manager sees it, and the round it was sent
// in.
type note struct {
	round    int
	reason   string
	severity monitor.Severity
	resolved bool
}

// fakeManager records each notification, tagged with the round in progress.
type fakeManager struct {
	round    int
	notes    []note
	messages []string
}

func (m *fakeManager) Subscribe(resource.Type, []resource.Part) (<-chan string, error) {
	return nil, nil
}

func (m *fakeManager) Notify(_ context.Context, c monitor.Condition) error {
	m.notes = append(m.notes, note{round: m.round, reason: c.Reason, severity: c.Severity, resolved: c.Resolved})
	m.messages = append(m.messages, c.Message)
	return nil
}

// scriptedCheck answers a check from a script with one letter per run: U is
// unhealthy, H is healthy, and ? is a check that could not run.
type scriptedCheck struct {
	t      *testing.T
	name   string
	script string
	ran    int
}

// scriptedTransport answers the liveness (/healthz) and readiness (/readyz)
// checks from separate scripts.
type scriptedTransport map[string]*scriptedCheck

func (s scriptedTransport) Do(_ context.Context, check probe.Check) Result {
	c := s[check.Path]
	if c.ran == len(c.script) {
		c.t.Fatalf("%s check ran more than the %d times its script covers", c.name, len(c.script))
	}
	c.ran++
	switch c.script[c.ran-1] {
	case 'U':
		return Result{Outcome: OutcomeUnhealthy, Detail: "503 Service Unavailable"}
	case 'H':
		return Result{Outcome: OutcomeHealthy}
	case '?':
		return Result{Outcome: OutcomeUnknown, Detail: "check canceled"}
	}
	c.t.Fatalf("%s script %q: use only U, H and ?", c.name, c.script)
	return Result{}
}

// testSpec returns a spec whose liveness check reports livenessReason and,
// if withReadiness is set, whose readiness check reports readinessReason.
// Both reasons default to Fatal. The caller sets the thresholds.
func testSpec(withReadiness bool) probe.Spec {
	spec := probe.Spec{
		Subsystem: "ipamd",
		Checks: probe.Checks{
			Liveness: probe.Check{Transport: probe.TransportHTTPLoopback, Address: "127.0.0.1:8173", Path: "/healthz", ReasonOnFail: livenessReason},
		},
		Interval: metav1.Duration{Duration: testInterval},
	}
	if withReadiness {
		spec.Checks.Readiness = &probe.Check{Transport: probe.TransportHTTPLoopback, Address: "127.0.0.1:8173", Path: "/readyz", ReasonOnFail: readinessReason}
	}
	return spec
}

// runScript runs one round per letter of the liveness script and returns the
// manager with everything the runner sent. Readiness runs only in rounds where
// liveness is healthy, so its script covers just those rounds. A check that
// runs more or fewer times than its script fails the test.
func runScript(t *testing.T, spec probe.Spec, liveness, readiness string, opts ...Option) *fakeManager {
	t.Helper()
	mgr := &fakeManager{}
	r, err := NewRunner(spec, mgr, logr.Discard(), opts...)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	checks := scriptedTransport{
		"/healthz": {t: t, name: livenessCheck, script: liveness},
		"/readyz":  {t: t, name: readinessCheck, script: readiness},
	}
	r.transports[probe.TransportHTTPLoopback] = checks
	r.startedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := r.startedAt
	r.now = func() time.Time {
		clock = clock.Add(spec.Interval.Duration)
		return clock
	}
	for round := 1; round <= len(liveness); round++ {
		mgr.round = round
		if err := r.runOnce(context.Background()); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
	for _, c := range checks {
		if c.ran != len(c.script) {
			t.Errorf("%s check ran %d times, but its script covers %d", c.name, c.ran, len(c.script))
		}
	}
	return mgr
}

func TestRunner(t *testing.T) {
	fatal, warning, info := monitor.SeverityFatal, monitor.SeverityWarning, monitor.SeverityInfo
	tests := []struct {
		name      string
		threshold int           // FailureThreshold
		recovery  int           // RecoveryThreshold
		grace     time.Duration // StartupGracePeriod; rounds are 30s apart
		// The checks' FailureSeverity; empty uses the reason's default, Fatal.
		livenessSeverity, readinessSeverity monitor.Severity
		// Each check's script (see scriptedCheck). There is one round per
		// liveness letter. An empty readiness script means no readiness check.
		liveness, readiness string
		want                []note
	}{
		{
			name:      "fires at the threshold, once per episode",
			threshold: 3,
			liveness:  "UUUUUU",
			want:      []note{{round: 3, reason: livenessReason, severity: fatal}},
		},
		{
			name:      "a healthy round resets the count, and the short streak gets a summary",
			threshold: 3,
			liveness:  "UUHUU",
			want:      []note{{round: 3, reason: livenessReason, severity: warning}},
		},
		{
			name:      "resolves when the check recovers",
			threshold: 2,
			liveness:  "UUHH",
			want: []note{
				{round: 2, reason: livenessReason, severity: fatal},
				{round: 3, reason: livenessReason, severity: fatal, resolved: true},
			},
		},
		{
			name:      "resolves after RecoveryThreshold healthy rounds in a row",
			threshold: 3,
			recovery:  2,
			liveness:  "UUUHUHH", // the failure in round 5 restarts the recovery count
			want: []note{
				{round: 3, reason: livenessReason, severity: fatal},
				{round: 7, reason: livenessReason, severity: fatal, resolved: true},
			},
		},
		{
			name:      "an Unknown round leaves the failure count alone",
			threshold: 3,
			liveness:  "UU?U",
			want:      []note{{round: 4, reason: livenessReason, severity: fatal}},
		},
		{
			name:      "an Unknown round leaves the recovery count alone",
			threshold: 1,
			recovery:  2,
			liveness:  "UH?H",
			want: []note{
				{round: 1, reason: livenessReason, severity: fatal},
				{round: 4, reason: livenessReason, severity: fatal, resolved: true},
			},
		},
		{
			name:      "startup grace holds a failure back until it ends",
			threshold: 1,
			grace:     75 * time.Second, // covers rounds 1 and 2
			liveness:  "UUU",
			want:      []note{{round: 3, reason: livenessReason, severity: fatal}},
		},
		{
			name:      "a streak that began in grace gets no summary",
			threshold: 3,
			grace:     75 * time.Second, // covers rounds 1 and 2
			liveness:  "UUHUH",
			want:      []note{{round: 5, reason: livenessReason, severity: warning}},
		},
		{
			name:              "readiness reports under its own reason and severity",
			threshold:         1,
			readinessSeverity: warning,
			liveness:          "H",
			readiness:         "U",
			want:              []note{{round: 1, reason: readinessReason, severity: warning}},
		},
		{
			// Three failed rounds in a row, but no check failed three times
			// in a row. Liveness's one-failure streak gets its summary.
			name:      "each check counts its own failures",
			threshold: 3,
			liveness:  "UHU",
			readiness: "U",
			want:      []note{{round: 2, reason: livenessReason, severity: warning}},
		},
		{
			// Readiness fires in round 1 and is not asked in round 2, when
			// liveness fires. Both recover in round 3.
			name:      "readiness is not asked while liveness fails",
			threshold: 1,
			liveness:  "HUH",
			readiness: "UH",
			want: []note{
				{round: 1, reason: readinessReason, severity: fatal},
				{round: 2, reason: livenessReason, severity: fatal},
				{round: 3, reason: livenessReason, severity: fatal, resolved: true},
				{round: 3, reason: readinessReason, severity: fatal, resolved: true},
			},
		},
		{
			name:             "a Warning check notifies once per episode and sends no resolve",
			threshold:        1,
			livenessSeverity: warning,
			liveness:         "UUHU",
			want: []note{
				{round: 1, reason: livenessReason, severity: warning},
				{round: 4, reason: livenessReason, severity: warning},
			},
		},
		{
			name:             "an Info check's summary is Info",
			threshold:        3,
			livenessSeverity: info,
			liveness:         "UH",
			want:             []note{{round: 2, reason: livenessReason, severity: info}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := testSpec(tc.readiness != "")
			spec.FailureThreshold = tc.threshold
			spec.RecoveryThreshold = tc.recovery
			spec.StartupGracePeriod = metav1.Duration{Duration: tc.grace}
			spec.Checks.Liveness.FailureSeverity = tc.livenessSeverity
			if spec.Checks.Readiness != nil {
				spec.Checks.Readiness.FailureSeverity = tc.readinessSeverity
			}
			if got := runScript(t, spec, tc.liveness, tc.readiness).notes; !slices.Equal(got, tc.want) {
				t.Errorf("notifications:\n got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestRunner_Messages(t *testing.T) {
	spec := testSpec(true)
	spec.FailureThreshold = 3
	// Liveness fails in rounds 1 and 3 and recovers in round 4. The Unknown
	// round 2 is not a failure but still takes time, so the summary reports
	// 90s since the first failure. Readiness then fails in rounds 4 to 6,
	// fires, and recovers in round 7.
	got := runScript(t, spec, "U?UHHHH", "UUUH").messages
	want := []string{
		"ipamd liveness check failed 2 times and recovered 1m30s after the first failure",
		"ipamd readiness check: 503 Service Unavailable",
		"The ipamd readiness check is healthy again",
	}
	if !slices.Equal(got, want) {
		t.Errorf("messages:\n got %q\nwant %q", got, want)
	}
}

func TestRunner_ResultFilter(t *testing.T) {
	spec := testSpec(false)
	spec.FailureThreshold = 3
	var seen []probe.Check
	toUnknown := WithResultFilter(func(_ context.Context, check probe.Check, r Result) Result {
		seen = append(seen, check)
		if r.Outcome == OutcomeUnhealthy {
			return Result{Outcome: OutcomeUnknown, Detail: "explained"}
		}
		return r
	})
	if mgr := runScript(t, spec, "UUUUH", "", toUnknown); len(mgr.notes) != 0 {
		t.Errorf("filtered failures were reported: %+v", mgr.notes)
	}
	if len(seen) != 5 || seen[0].Path != "/healthz" {
		t.Errorf("filter saw %d checks (%+v), want all 5 liveness runs", len(seen), seen)
	}

	passThrough := WithResultFilter(func(_ context.Context, _ probe.Check, r Result) Result { return r })
	want := []note{{round: 3, reason: livenessReason, severity: monitor.SeverityFatal}}
	if mgr := runScript(t, spec, "UUU", "", passThrough); !slices.Equal(mgr.notes, want) {
		t.Errorf("notes = %+v, want %+v", mgr.notes, want)
	}
}

func TestRunner_StartExitsOnContextCancel(t *testing.T) {
	spec := testSpec(false)
	spec.FailureThreshold = 1
	r, err := NewRunner(spec, &fakeManager{}, logr.Discard())
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not exit on context cancellation")
	}
}

// TestRunner_SpreadOutFailuresDoNotAccumulate uses the non-Auto ipamd
// thresholds: an aws-node restart costs a few failed checks, and the healthy
// checks between restarts must reset the count.
func TestRunner_SpreadOutFailuresDoNotAccumulate(t *testing.T) {
	spec := testSpec(false)
	spec.FailureThreshold, spec.RecoveryThreshold = 10, 4
	spec.StartupGracePeriod = metav1.Duration{Duration: 5 * time.Minute}
	day := strings.Repeat("H", int(24*time.Hour/testInterval))

	t.Run("restarts days apart", func(t *testing.T) {
		script := strings.Repeat("H", 10)
		restarts := []int{1, 2, 2, 1, 9, 2, 1, 2, 9, 1}
		for _, failures := range restarts {
			script += strings.Repeat("U", failures) + day
		}
		mgr := runScript(t, spec, script, "")
		if len(mgr.notes) != len(restarts) {
			t.Fatalf("got %d notes, want one summary per restart: %+v", len(mgr.notes), mgr.notes)
		}
		for _, n := range mgr.notes {
			if n.severity != monitor.SeverityWarning {
				t.Errorf("restart reported as %+v, want only Warning summaries", n)
			}
		}
	})
	t.Run("restarts back to back", func(t *testing.T) {
		script := strings.Repeat("H", 10) + strings.Repeat("UUH", 50)
		for _, n := range runScript(t, spec, script, "").notes {
			if n.severity == monitor.SeverityFatal {
				t.Fatalf("restarts with a healthy check between them fired %+v", n)
			}
		}
	})
	t.Run("an outage still fires, and clears after four healthy checks", func(t *testing.T) {
		script := strings.Repeat("H", 10) + "UUH" + strings.Repeat("U", 10) + "HHHH" + day
		want := []note{
			{round: 13, reason: livenessReason, severity: monitor.SeverityWarning},
			{round: 23, reason: livenessReason, severity: monitor.SeverityFatal},
			{round: 27, reason: livenessReason, severity: monitor.SeverityFatal, resolved: true},
		}
		if mgr := runScript(t, spec, script, ""); !slices.Equal(mgr.notes, want) {
			t.Errorf("notes = %+v, want %+v", mgr.notes, want)
		}
	})
}
