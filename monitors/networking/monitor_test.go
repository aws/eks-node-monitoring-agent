package networking

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"
	cri "k8s.io/cri-api/pkg/apis"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/monitor/resource"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/efa"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/iptables"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/observer"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
)

type mockManager struct {
	err error
	obs observer.BaseObserver
	res chan monitor.Condition
}

type mockExec struct {
	commands map[string]mockCommand
}

type mockCommand struct {
	output []byte
	err    error
}

func (m *mockExec) Command(name string, args ...string) *exec.Cmd {
	cmdKey := name + " " + strings.Join(args, " ")

	// Create a command that will be executed via a shell script
	// This is a simple way to mock the command execution
	if mockCmd, ok := m.commands[cmdKey]; ok {
		if mockCmd.err != nil {
			// Return a command that will fail
			return exec.Command("false")
		}
		// Create a command that outputs the expected result
		return exec.Command("echo", "-n", string(mockCmd.output))
	}

	// Command not found, return a failing command
	return exec.Command("false")
}

func (m *mockManager) Subscribe(resource.Type, []resource.Part) (<-chan string, error) {
	return m.obs.Subscribe(), m.err
}

func (m *mockManager) Notify(ctx context.Context, condition monitor.Condition) error {
	m.res <- condition
	return nil
}

// failingNotifyManager returns a distinct error from every Notify call.
type failingNotifyManager struct {
	errs []error
}

func (m *failingNotifyManager) Subscribe(resource.Type, []resource.Part) (<-chan string, error) {
	return nil, nil
}

func (m *failingNotifyManager) Notify(_ context.Context, condition monitor.Condition) error {
	err := fmt.Errorf("notify %d failed for %s", len(m.errs), condition.Reason)
	m.errs = append(m.errs, err)
	return err
}

func TestNetworkingMonitor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, testCase := range []struct {
		log    string
		reason string
		monitor.Severity
	}{
		{"Failed to check API server connectivity: invalid configuration: no configuration has been provided", "IPAMDNotReady", monitor.SeverityFatal},
		{"Unable to reach API Server", "IPAMDNotReady", monitor.SeverityFatal},
		{"Failed to check API server connectivity", "IPAMDNotReady", monitor.SeverityFatal},
		{"Starting L-IPAMD", "IPAMDRepeatedlyRestart", monitor.SeverityWarning},
		{"InsufficientFreeAddressesInSubnet", "IPAMDNoIPs", monitor.SeverityWarning},
	} {
		t.Run(testCase.log, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			mon := NewNetworkingMonitor()
			mockManager := mockManager{
				obs: observer.BaseObserver{},
				res: make(chan monitor.Condition, 5),
			}
			mon.Register(ctx, &mockManager)
			mockManager.obs.Broadcast("mock", testCase.log)
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case monitorResult := <-mockManager.res:
				assert.Equal(t, testCase.Severity, monitorResult.Severity)
				assert.Equal(t, testCase.reason, monitorResult.Reason)
			}
		})
	}

	t.Run("SubscribeError", func(t *testing.T) {
		networkingMonitor := NewNetworkingMonitor()
		mockError := fmt.Errorf("mock error")
		mockManager := &mockManager{err: mockError, obs: observer.BaseObserver{}}
		assert.NotNil(t, networkingMonitor.Register(ctx, mockManager))
	})
}

func TestNetworkingPeriodic(t *testing.T) {
	for _, testCase := range []struct {
		caseName                 string
		flags                    net.Flags
		notificationOnFirstCycle bool
	}{
		{"InterfaceNotUp", net.FlagRunning | net.FlagLoopback, false},
		{"InterfaceNotRunning", net.FlagUp | net.FlagLoopback, false},
		{"MissingLoopbackInterface", net.FlagUp | net.FlagRunning, true},
	} {
		t.Run(testCase.caseName, func(t *testing.T) {
			mon := NewNetworkingMonitor()
			mockManager := &mockManager{
				obs: observer.BaseObserver{},
				res: make(chan monitor.Condition, 5),
			}
			mon.Register(context.TODO(), mockManager)
			interfaces := []net.Interface{{Flags: testCase.flags}}

			if err := mon.checkInterfaces(interfaces); err != nil {
				t.Fatal(err)
			}
			select {
			case monitorResult := <-mockManager.res:
				if testCase.notificationOnFirstCycle {
					assert.Equal(t, testCase.caseName, monitorResult.Reason)
					return
				} else {
					t.Fatalf("unexpected notification after first checkInterfaces cycle: %v", monitorResult)
				}
			default:
				if testCase.notificationOnFirstCycle {
					t.Fatalf("missing notification after first checkInterfaces cycle")
				}
			}

			if err := mon.checkInterfaces(interfaces); err != nil {
				t.Fatal(err)
			}
			select {
			case monitorResult := <-mockManager.res:
				assert.Equal(t, testCase.caseName, monitorResult.Reason)
			default:
				t.Fatalf("missing notification after second checkInterfaces cycle")
			}
		})
	}

	t.Run("ExcludedInterfaceSkipped", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(context.TODO(), mockManager)
		require.NoError(t, mon.SetExcludedInterfaceNameRegexps([]string{`^ibp[0-9]+s[0-9]+f[0-9]+$`}))

		// A healthy loopback avoids the MissingLoopbackInterface notification. The
		// IPoIB interface is down/not-running but matches the exclusion regexp, so
		// it should never trigger InterfaceNotUp / InterfaceNotRunning.
		interfaces := []net.Interface{
			{Name: "lo", Flags: net.FlagUp | net.FlagRunning | net.FlagLoopback},
			{Name: "ibp115s0f0", Flags: net.FlagMulticast | net.FlagBroadcast},
		}

		for i := 0; i < 2; i++ {
			if err := mon.checkInterfaces(interfaces); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case monitorResult := <-mockManager.res:
			t.Fatalf("unexpected notification for excluded interface: %v", monitorResult)
		default:
		}
	})

	t.Run("NonExcludedInterfaceStillReported", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(context.TODO(), mockManager)
		require.NoError(t, mon.SetExcludedInterfaceNameRegexps([]string{`^ibp[0-9]+s[0-9]+f[0-9]+$`}))

		// eth0 does not match the exclusion regexp, so it must still be reported.
		interfaces := []net.Interface{
			{Name: "lo", Flags: net.FlagUp | net.FlagRunning | net.FlagLoopback},
			{Name: "eth0", Flags: net.FlagMulticast | net.FlagBroadcast},
		}

		for i := 0; i < 2; i++ {
			if err := mon.checkInterfaces(interfaces); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "InterfaceNotUp", monitorResult.Reason)
		default:
			t.Fatalf("missing notification for non-excluded interface")
		}
	})

	t.Run("AutoModeOnlyChecksManagedInterfaces", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			autoMode bool
			intf     string
			reported bool
		}{
			{"AutoEth", true, "eth0", true},
			{"AutoSecondaryEth", true, "eth3", true},
			{"AutoPodVeth", true, "enif609533d9c3", true},
			{"AutoPredictableName", true, "ens5", false},
			{"AutoCustomerInterface", true, "strix0", false},
			{"AutoCustomerBridge", true, "br-1234abcd", false},
			{"AutoEthLookalike", true, "eth0-custom", false},
			{"NonAutoCustomerInterface", false, "strix0", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mon := NewNetworkingMonitor()
				mockManager := &mockManager{
					obs: observer.BaseObserver{},
					res: make(chan monitor.Condition, 5),
				}
				mon.Register(context.TODO(), mockManager)
				mon.runtimeContext = &config.RuntimeContext{}
				if tc.autoMode {
					mon.runtimeContext.AddTags(config.EKSAuto)
				}

				interfaces := []net.Interface{
					{Name: "lo", Flags: net.FlagUp | net.FlagRunning | net.FlagLoopback},
					{Name: tc.intf, Flags: net.FlagMulticast | net.FlagBroadcast},
				}
				for i := 0; i < 2; i++ {
					require.NoError(t, mon.checkInterfaces(interfaces))
				}
				select {
				case monitorResult := <-mockManager.res:
					if !tc.reported {
						t.Fatalf("unexpected notification for %q: %v", tc.intf, monitorResult)
					}
					assert.Equal(t, "InterfaceNotUp", monitorResult.Reason)
				default:
					if tc.reported {
						t.Fatalf("missing notification for %q", tc.intf)
					}
				}
			})
		}
	})

	t.Run("AutoModeLoopbackStillChecked", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(context.TODO(), mockManager)
		mon.runtimeContext = &config.RuntimeContext{}
		mon.runtimeContext.AddTags(config.EKSAuto)

		interfaces := []net.Interface{{Name: "eth0", Flags: net.FlagUp | net.FlagRunning | net.FlagMulticast | net.FlagBroadcast}}
		require.NoError(t, mon.checkInterfaces(interfaces))
		select {
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingLoopbackInterface", monitorResult.Reason)
		default:
			t.Fatalf("missing MissingLoopbackInterface notification")
		}
	})

	t.Run("InvalidRegexpReturnsError", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		assert.Error(t, mon.SetExcludedInterfaceNameRegexps([]string{`^ibp[0-9+$`}))
	})

	t.Run("PortConflict", func(t *testing.T) {
		rule, err := iptables.ParseIPTablesRule(`-A CNI-DN-08cb4d05ff8daf230ce42 -p tcp -m tcp --dport 10250 -j DNAT --to-destination 172.31.106.34:10250`)
		assert.NoError(t, err)
		rules := []iptables.IPTablesRule{*rule}

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		if !assert.NoError(t, mon.checkIPTables(rules)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "PortConflict", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	for _, ruleRaw := range []string{
		`-A SOMETHING-ELSE -m comment -j DROP`,
		`-A TWISTLOCK-NET-OUTPUT -s 1.2.3.4/26 -p tcp -m tcp --tcp-flags FIN,SYN,RST,ACK SYN -m mark --mark 0x10101010 -m comment --comment TWISTLOCK-RULE -j REJECT --reject-with tcp-reset`,
	} {
		rule, err := iptables.ParseIPTablesRule(ruleRaw)
		assert.NoError(t, err)
		rules := []iptables.IPTablesRule{*rule}

		t.Run("UnexpectedRejectRule", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
			defer cancel()

			mon := NewNetworkingMonitor()
			mockManager := &mockManager{
				obs: observer.BaseObserver{},
				res: make(chan monitor.Condition, 5),
			}
			mon.Register(ctx, mockManager)
			if !assert.NoError(t, mon.checkIPTables(rules)) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case monitorResult := <-mockManager.res:
				assert.Equal(t, "UnexpectedRejectRule", monitorResult.Reason)
				assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			}
		})
	}

	t.Run("IPAMDNotRunning", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// First call resets the consistency timer and returns nil
		if !assert.NoError(t, mon.checkIPAMD(false)) {
			return
		}
		// Second call sees ipamdNotRunningTime was set recently (within the
		// consistency duration), so it fires the notification.
		if !assert.NoError(t, mon.checkIPAMD(false)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "IPAMDNotRunning", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityFatal, monitorResult.Severity)
		}
	})

	t.Run("EthtoolCheck", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		ethtoolMonitor := makeEthtoolMonitor(mockManager)
		mon.Register(ctx, mockManager)
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		if !assert.NoError(t, err) {
			return
		}
		stats, err := parseEthtool(ethtoolBytes)
		if !assert.NoError(t, err) {
			return
		}
		ethtoolMonitor.checkEthtool("ens5", stats)
		stats[BandwidthInExceeded] = stats[BandwidthInExceeded] + 5000
		if !assert.NoError(t, ethtoolMonitor.checkEthtool("ens5", stats)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "BandwidthInExceeded", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	// Exercises the production tick handler (the one wired up in Register)
	// rather than a hand-held ethtoolMonitor, so state must survive between
	// ticks for a spike to be detected.
	t.Run("EthtoolTickHandlerDetectsSpikeAcrossTicks", func(t *testing.T) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		require.NoError(t, err)
		baseline, err := parseEthtool(ethtoolBytes)
		require.NoError(t, err)

		// Spike every allowance-exceeded counter well beyond its burst.
		spiked := make(map[string]int, len(baseline))
		for k, v := range baseline {
			spiked[k] = v
		}
		for statKey := range statLimiterConstructors {
			spiked[statKey] = baseline[statKey] + 100000
		}

		readings := []map[string]int{baseline, spiked}
		tick := 0
		fakeReader := func() (map[string]map[string]int, error) {
			stats := readings[tick]
			tick++
			return map[string]map[string]int{"ens5": stats}, nil
		}

		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, len(statLimiterConstructors)),
		}
		handler := ethtoolTickHandler(mockManager, logr.Discard(), fakeReader)

		require.NoError(t, handler(time.Now())) // tick 1: establishes baseline
		require.NoError(t, handler(time.Now())) // tick 2: should detect spike

		var gotReasons []string
		for len(mockManager.res) > 0 {
			gotReasons = append(gotReasons, (<-mockManager.res).Reason)
		}
		assert.ElementsMatch(t, []string{
			"BandwidthInExceeded",
			"BandwidthOutExceeded",
			"ConntrackExceeded",
			"LinkLocalExceeded",
			"PPSExceeded",
		}, gotReasons, "a spike between ticks should raise a condition for each allowance-exceeded stat")
	})

	t.Run("EthtoolCheckRateLimitsWarningsPerInterface", func(t *testing.T) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		require.NoError(t, err)
		stats, err := parseEthtool(ethtoolBytes)
		require.NoError(t, err)

		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 10),
		}
		ethtoolMonitor := makeEthtoolMonitor(mockManager)
		now := time.Now()
		ethtoolMonitor.now = func() time.Time { return now }

		drain := func() []string {
			var got []string
			for len(mockManager.res) > 0 {
				got = append(got, (<-mockManager.res).Reason)
			}
			return got
		}
		spike := func(iface string) {
			stats[BandwidthInExceeded] += 100000
			require.NoError(t, ethtoolMonitor.checkEthtool(iface, stats))
		}

		require.NoError(t, ethtoolMonitor.checkEthtool("ens5", stats)) // baseline
		require.NoError(t, ethtoolMonitor.checkEthtool("ens6", stats)) // baseline

		spike("ens5")
		assert.Equal(t, []string{"BandwidthInExceeded"}, drain(), "first spike should be reported")

		now = now.Add(interfaceMonitorPeriod)
		spike("ens5")
		assert.Empty(t, drain(), "spike within the re-notify interval should be suppressed")

		spike("ens6")
		assert.Equal(t, []string{"BandwidthInExceeded"}, drain(), "other interfaces are rate-limited independently")

		now = now.Add(reasons.AllowanceExceededReNotifyInterval)
		spike("ens5")
		assert.Equal(t, []string{"BandwidthInExceeded"}, drain(), "spike after the re-notify interval should be reported")
	})

	// newENAResetMonitor returns an ethtoolMonitor whose interfaces are all
	// bound to the ena driver, with stats read from the ens5 fixture.
	newENAResetMonitor := func(t *testing.T, mgr monitor.Manager) (*ethtoolMonitor, map[string]int, *time.Time) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		require.NoError(t, err)
		stats, err := parseEthtool(ethtoolBytes)
		require.NoError(t, err)
		m := makeEthtoolMonitor(mgr)
		m.interfaceDriver = func(string) (string, error) { return enaDriverName, nil }
		now := time.Now()
		m.now = func() time.Time { return now }
		return m, stats, &now
	}
	drainConditions := func(mgr *mockManager) []monitor.Condition {
		var got []monitor.Condition
		for len(mgr.res) > 0 {
			got = append(got, <-mgr.res)
		}
		return got
	}

	// a reset for lost tx completions, as in amzn-drivers#134, increments
	// total_resets and missing_tx_cmpl but not tx_timeout or wd_expired.
	t.Run("ENAResetReportsLostTxCompletionReset", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, stats, _ := newENAResetMonitor(t, mgr)
		require.NoError(t, m.checkENAResets("ens5", stats)) // baseline

		stats["total_resets"]++
		stats["missing_tx_cmpl"]++
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1, "a reset for any reason should be reported")
		assert.Equal(t, "ENADriverReset", got[0].Reason)
		assert.Contains(t, got[0].Message, "total_resets increased from 0 to 1")
		assert.Contains(t, got[0].Message, "missing_tx_cmpl increased from 0 to 1", "the report should name the reset reason")
		assert.NotContains(t, got[0].Message, "tx_timeout")
		assert.NotContains(t, got[0].Message, "wd_expired")
	})

	// the upstream kernel ena driver has no total_resets or reason counters.
	t.Run("ENAResetReportsResetsOnUpstreamDriver", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, _, _ := newENAResetMonitor(t, mgr)
		stats := map[string]int{"tx_timeout": 0, "wd_expired": 0, "reset_fail": 0, "interface_up": 1}
		require.NoError(t, m.checkENAResets("eth0", stats)) // baseline

		stats["wd_expired"]++
		require.NoError(t, m.checkENAResets("eth0", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Message, "wd_expired increased from 0 to 1")
	})

	t.Run("ENAResetReportsCounterIncreases", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, stats, _ := newENAResetMonitor(t, mgr)

		// counters already non-zero when the agent starts are not reported.
		stats["wd_expired"] = 5
		require.NoError(t, m.checkENAResets("ens5", stats))
		assert.Empty(t, drainConditions(mgr), "the first reading should only be recorded")

		require.NoError(t, m.checkENAResets("ens5", stats))
		assert.Empty(t, drainConditions(mgr), "unchanged counters should not be reported")

		stats["wd_expired"] = 6
		stats["tx_timeout"] = 1
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1, "one event should cover every counter that increased")
		assert.Equal(t, "ENADriverReset", got[0].Reason)
		assert.Equal(t, monitor.SeverityWarning, got[0].Severity)
		assert.Contains(t, got[0].Message, "tx_timeout increased from 0 to 1")
		assert.Contains(t, got[0].Message, "wd_expired increased from 5 to 6")
	})

	t.Run("ENAResetDefersResetsHeldBackByReNotifyInterval", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, stats, now := newENAResetMonitor(t, mgr)

		require.NoError(t, m.checkENAResets("ens5", stats)) // baseline
		stats["tx_timeout"] = 1
		require.NoError(t, m.checkENAResets("ens5", stats))
		require.Len(t, drainConditions(mgr), 1)

		*now = now.Add(interfaceMonitorPeriod)
		stats["reset_fail"] = 1
		require.NoError(t, m.checkENAResets("ens5", stats))
		assert.Empty(t, drainConditions(mgr), "a reset within the re-notify interval should be held back")

		*now = now.Add(enaResetReNotifyInterval)
		stats["reset_fail"] = 2
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1, "a reset after the re-notify interval should be reported")
		assert.Contains(t, got[0].Message, "reset_fail increased from 0 to 2", "held-back resets should be included, not dropped")
		assert.NotContains(t, got[0].Message, "tx_timeout", "already reported increases should not be repeated")
	})

	t.Run("ENAResetRetriesAfterFailedNotify", func(t *testing.T) {
		failing := &failingNotifyManager{}
		m, stats, _ := newENAResetMonitor(t, failing)
		require.NoError(t, m.checkENAResets("ens5", stats)) // baseline
		stats["wd_expired"] = 1
		require.Error(t, m.checkENAResets("ens5", stats))

		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 1)}
		m.manager = mgr
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1, "a failed Notify should be retried on the next check")
		assert.Contains(t, got[0].Message, "wd_expired increased from 0 to 1")
	})

	t.Run("ENAResetTreatsCounterDecreaseAsNewBaseline", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, stats, _ := newENAResetMonitor(t, mgr)
		stats["tx_timeout"] = 7
		require.NoError(t, m.checkENAResets("ens5", stats)) // baseline
		stats["tx_timeout"] = 0                             // driver reloaded
		require.NoError(t, m.checkENAResets("ens5", stats))
		assert.Empty(t, drainConditions(mgr), "a counter going down should not be reported")
		stats["tx_timeout"] = 1
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Message, "tx_timeout increased from 0 to 1")
	})

	t.Run("ENAResetIsNotHeldBackByAllowanceWarnings", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
		m, stats, _ := newENAResetMonitor(t, mgr)
		require.NoError(t, m.handleEthtool(func() (map[string]map[string]int, error) {
			return map[string]map[string]int{"ens5": stats}, nil
		})) // baseline

		stats[BandwidthInExceeded] += 100000
		require.NoError(t, m.checkEthtool("ens5", stats))
		require.Equal(t, "BandwidthInExceeded", (<-mgr.res).Reason)

		stats["wd_expired"] = 1
		require.NoError(t, m.checkENAResets("ens5", stats))
		got := drainConditions(mgr)
		require.Len(t, got, 1, "an allowance Warning should not hold back a reset")
		assert.Equal(t, "ENADriverReset", got[0].Reason)
	})

	t.Run("ENAResetSkipsInterfacesNotBoundToENA", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 1)}
		m, stats, _ := newENAResetMonitor(t, mgr)
		m.interfaceDriver = func(string) (string, error) { return "mlx5_core", nil }
		require.NoError(t, m.checkENAResets("eth1", stats))
		stats["tx_timeout"] = 1
		require.NoError(t, m.checkENAResets("eth1", stats))
		assert.Empty(t, mgr.res)
		assert.Empty(t, m.enaResetReported)
	})

	t.Run("ENAResetLogsUnexpectedlySkippedInterfacesOnce", func(t *testing.T) {
		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 1)}
		m, enaStats, _ := newENAResetMonitor(t, mgr)
		var logged []string
		m.log = funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
		drivers := map[string]struct {
			driver string
			err    error
		}{
			"lo":       {"", fs.ErrNotExist},
			"eni1234":  {"", fs.ErrNotExist},
			"ens5":     {"", fs.ErrNotExist},   // ENA stats, but no driver link: sysfs not readable
			"ens6":     {"", fs.ErrPermission}, // read failed for another reason
			"enp125s0": {"mlx5_core", nil},     // another NIC driver, without ENA stats
		}
		m.interfaceDriver = func(name string) (string, error) { return drivers[name].driver, drivers[name].err }
		statsFor := map[string]map[string]int{
			"lo":       {},
			"eni1234":  {"peer_ifindex": 3},
			"ens5":     enaStats,
			"ens6":     {},
			"enp125s0": {"rx_packets": 1},
		}

		for i := 0; i < 2; i++ {
			for name, stats := range statsFor {
				require.NoError(t, m.checkENAResets(name, stats))
			}
		}
		require.Len(t, logged, 2, "only ens5 and ens6 should be logged, and only once each")
		joined := strings.Join(logged, "\n")
		assert.Contains(t, joined, `"interface"="ens5"`)
		assert.Contains(t, joined, "reports ENA stats but is not bound to the ena driver")
		assert.Contains(t, joined, `"interface"="ens6"`)
		assert.Contains(t, joined, "failed to read the interface driver")
		assert.Empty(t, mgr.res)
	})

	t.Run("EthtoolCheckJoinsAllNotifyErrors", func(t *testing.T) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		require.NoError(t, err)
		stats, err := parseEthtool(ethtoolBytes)
		require.NoError(t, err)

		mgr := &failingNotifyManager{}
		ethtoolMonitor := makeEthtoolMonitor(mgr)
		require.NoError(t, ethtoolMonitor.checkEthtool("ens5", stats)) // baseline
		for statKey := range statLimiterConstructors {
			stats[statKey] += 100000
		}

		err = ethtoolMonitor.checkEthtool("ens5", stats)
		require.Len(t, mgr.errs, len(statLimiterConstructors))
		for _, notifyErr := range mgr.errs {
			assert.ErrorIs(t, err, notifyErr, "every Notify error should be returned, not just the last")
		}
	})

	t.Run("NetworkSysctl", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		if !assert.NoError(t, mon.checkNetworkSysctl(0)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "NetworkSysctl", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("BadIPMode", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		assert.Error(t, mon.checkIPRulesAndRoutes(
			99,
			map[string]*ipMetadata{},
			[]string{},
			[]string{`anything. just need to run at least one rule`},
		))
	})

	t.Run("MissingDefaultRoutes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// rules will pick up the table name, and there should be no matching
		// default in the routes list. no ips are needed.
		if !assert.NoError(t, mon.checkIPRulesAndRoutes(
			IPv4,
			map[string]*ipMetadata{},
			[]string{`1536:	from 192.168.55.179 lookup 3`},
			[]string{},
		)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingDefaultRoutes", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MACAddressPolicyNoPolicy", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(context.TODO(), mockManager)

		// Should skip files without MACAddressPolicy
		err := mon.checkMACAddressPolicy("[Network]\nDHCP=yes", "test.link")
		assert.NoError(t, err)

		// Should not send any event
		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event for file without MACAddressPolicy: %+v", result)
		default:
			// Expected no event
		}
	})

	t.Run("MACAddressPolicyNone", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(context.TODO(), mockManager)

		// MACAddressPolicy=none should not send any event
		err := mon.checkMACAddressPolicy("MACAddressPolicy=none", "test.link")
		assert.NoError(t, err)

		// Should not send any event
		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event for MACAddressPolicy=none: %+v", result)
		default:
			// Expected no event
		}
	})

	t.Run("MACAddressPolicyEmpty", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(context.TODO(), mockManager)

		// Empty value should be treated as 'none' (healthy) - no event
		err := mon.checkMACAddressPolicy("MACAddressPolicy=", "test.link")
		assert.NoError(t, err)

		// Should not send any event
		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event for empty MACAddressPolicy: %+v", result)
		default:
			// Expected no event
		}
	})

	t.Run("MACAddressPolicyMisconfigured", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)

		err := mon.checkMACAddressPolicy("MACAddressPolicy=persistent", "99-default.link")
		assert.NoError(t, err)

		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MACAddressPolicyMisconfigured", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MissingIPRules-IPv4", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// we need a single ip that has no corresponding rules.
		// because we have an ip, we need a route.
		if !assert.NoError(t, mon.checkIPRulesAndRoutes(
			IPv4,
			map[string]*ipMetadata{"mock-ip": {primary: false}},
			[]string{`1536:	from 192.168.55.179 lookup mytable`},
			[]string{
				`mock-ip dev eni6f7ecb4a8e8 scope link`,
				`default via 192.168.32.1 dev ens7 table mytable `,
			},
		)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingIPRules", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MissingIPRules-IPv6", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// we need a single ip that has no corresponding rules.
		// because we have an ip, we need a route.
		if !assert.NoError(t, mon.checkIPRulesAndRoutes(
			IPv6,
			map[string]*ipMetadata{"mock-ip": {primary: false}},
			[]string{`1536:	from 192.168.55.179 lookup 3`},
			[]string{
				`mock-ip dev (...) metric 1024 pref medium`,
				`default via 192.168.32.1 dev ens7 table 3 `,
			},
		)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingIPRules", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MissingIPRoutes-IPv4", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// we need a single ip that has no corresponding routes.
		// because we have an ip, we need a rule.
		if !assert.NoError(t, mon.checkIPRulesAndRoutes(
			IPv4,
			map[string]*ipMetadata{"mock-ip": {primary: true}},
			[]string{`1536:	from mock-ip lookup 3`},
			[]string{`default via 192.168.32.1 dev ens7 table 3`},
		)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingIPRoutes", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MissingIPRoutes-IPv6", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mon := NewNetworkingMonitor()
		mockManager := &mockManager{
			obs: observer.BaseObserver{},
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)
		// we need a single ip that has no corresponding routes.
		// because we have an ip, we need a rule.
		if !assert.NoError(t, mon.checkIPRulesAndRoutes(
			IPv6,
			map[string]*ipMetadata{"mock-ip": {primary: true}},
			[]string{`1536:	from mock-ip lookup 3`},
			[]string{`default via 192.168.32.1 dev ens7 table 3`},
		)) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MissingIPRoutes", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})
}

func TestSysfsInterfaceDriver(t *testing.T) {
	root := t.TempDir()
	t.Setenv(config.HOST_ROOT_ENV, root)

	// lay out sysfs as the kernel does: the interface's device link points at
	// the PCI device, whose driver link points at the bound driver.
	pciDevice := filepath.Join(root, "sys/devices/pci0000:00/0000:00:05.0")
	driverDir := filepath.Join(root, "sys/bus/pci/drivers/ena")
	netDir := filepath.Join(root, "sys/class/net")
	for _, dir := range []string{pciDevice, driverDir, netDir} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.Symlink(driverDir, filepath.Join(pciDevice, "driver")))
	ens5 := filepath.Join(netDir, "ens5")
	require.NoError(t, os.MkdirAll(ens5, 0o755))
	require.NoError(t, os.Symlink(pciDevice, filepath.Join(ens5, "device")))
	// a virtual interface such as lo has no device link.
	require.NoError(t, os.MkdirAll(filepath.Join(netDir, "lo"), 0o755))

	driver, err := sysfsInterfaceDriver("ens5")
	require.NoError(t, err)
	assert.Equal(t, enaDriverName, driver, "the driver should be read under the host root")
	for _, name := range []string{"lo", "missing0"} {
		driver, err := sysfsInterfaceDriver(name)
		assert.Empty(t, driver, "%s has no driver", name)
		assert.True(t, os.IsNotExist(err), "%s should report a missing driver link, got %v", name, err)
	}
}

func TestHandleMACAddressPolicy(t *testing.T) {
	t.Run("SkipWhenNotUbuntu", func(t *testing.T) {
		rtCtx := &config.RuntimeContext{}
		mon := NewNetworkingMonitor(WithRuntimeContext(rtCtx))
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(context.TODO(), mockManager)

		err := mon.handleMACAddressPolicy()
		assert.NoError(t, err)

		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event when MAC policy check should be skipped for non-Ubuntu: %+v", result)
		default:
			// Expected no event
		}
	})

	t.Run("SkipWhenVPCCNINotInstalled", func(t *testing.T) {
		// Create empty pod logs directory (no aws-node directories)
		tmpDir := t.TempDir()
		originalPodLogsDir := config.PodLogsDirPath
		config.PodLogsDirPath = tmpDir
		defer func() { config.PodLogsDirPath = originalPodLogsDir }()

		rtCtx := &config.RuntimeContext{}
		rtCtx.AddTags(config.UbuntuDistro)
		mon := NewNetworkingMonitor(WithRuntimeContext(rtCtx))
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(context.TODO(), mockManager)

		// No aws-node directory in pod logs - VPC CNI not installed
		err := mon.handleMACAddressPolicy()
		assert.NoError(t, err)

		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event when VPC CNI not installed: %+v", result)
		default:
			// Expected no event
		}
	})

	t.Run("MACAddressPolicyPersistent", func(t *testing.T) {
		// Test case 3: networkctl returns valid interface list and MACAddressPolicy=persistent
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mockExec := &mockExec{
			commands: map[string]mockCommand{
				"networkctl --json=short": {
					output: []byte(`{"Interfaces":[{"Name":"eth0","LinkFile":"99-default.link"}]}`),
					err:    nil,
				},
				"systemd-analyze cat-config 99-default.link": {
					output: []byte("MACAddressPolicy=persistent"),
					err:    nil,
				},
			},
		}

		// Create mock pod logs directory with aws-node
		tmpDir := t.TempDir()
		awsNodeDir := filepath.Join(tmpDir, "kube-system_aws-node-12345", "aws-vpc-cni-init")
		os.MkdirAll(awsNodeDir, 0755)
		originalPodLogsDir := config.PodLogsDirPath
		config.PodLogsDirPath = tmpDir
		defer func() { config.PodLogsDirPath = originalPodLogsDir }()

		rtCtx := &config.RuntimeContext{}
		rtCtx.AddTags(config.UbuntuDistro)
		mon := NewNetworkingMonitor(WithExec(mockExec), WithRuntimeContext(rtCtx))
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, mockManager)

		err := mon.handleMACAddressPolicy()
		assert.NoError(t, err)

		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "MACAddressPolicyMisconfigured", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("MACAddressPolicyNone", func(t *testing.T) {
		// Test case 4: networkctl returns valid interface list and MACAddressPolicy=none
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		mockExec := &mockExec{
			commands: map[string]mockCommand{
				"networkctl --json=short": {
					output: []byte(`{"Interfaces":[{"Name":"eth0","LinkFile":"99-default.link"}]}`),
					err:    nil,
				},
				"systemd-analyze cat-config 99-default.link": {
					output: []byte("MACAddressPolicy=none"),
					err:    nil,
				},
			},
		}

		// Create mock pod logs directory with aws-node
		tmpDir := t.TempDir()
		awsNodeDir := filepath.Join(tmpDir, "kube-system_aws-node-12345", "aws-vpc-cni-init")
		os.MkdirAll(awsNodeDir, 0755)
		originalPodLogsDir := config.PodLogsDirPath
		config.PodLogsDirPath = tmpDir
		defer func() { config.PodLogsDirPath = originalPodLogsDir }()

		rtCtx := &config.RuntimeContext{}
		rtCtx.AddTags(config.UbuntuDistro)
		mon := NewNetworkingMonitor(WithExec(mockExec), WithRuntimeContext(rtCtx))
		mockManager := &mockManager{
			res: make(chan monitor.Condition, 1),
		}
		mon.Register(ctx, mockManager)

		err := mon.handleMACAddressPolicy()
		assert.NoError(t, err)

		// Should receive no error and no notification
		select {
		case result := <-mockManager.res:
			t.Fatalf("unexpected event for MACAddressPolicy=none: %+v", result)
		default:
			// Expected no event
		}
	})
}

func TestIsVPCCNIInstalled(t *testing.T) {
	t.Run("VPCCNINotInstalled", func(t *testing.T) {
		mon := NewNetworkingMonitor()
		_, result, _ := mon.isVPCCNIInstalled()
		assert.False(t, result)
	})
}

func TestCheckIPAMD_CacheExpiry(t *testing.T) {
	// Regression test: cache entry exists on first check but expires before second check.
	// The code must not panic on type assertion when GetByKey returns exists=false.
	tmpDir := t.TempDir()
	t.Setenv("HOST_ROOT", tmpDir)

	// Create checkpoint file
	checkpointDir := filepath.Join(tmpDir, "var", "run", "aws-node")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	checkpointData := `{"allocations":[{"containerID":"test-container","ipv4":"10.0.0.1"}]}`
	if err := os.WriteFile(filepath.Join(checkpointDir, "ipam.json"), []byte(checkpointData), 0644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	mon := NewNetworkingMonitor(WithRuntimeService(&fakeRuntimeService{}))
	mockManager := &mockManager{
		obs: observer.BaseObserver{},
		res: make(chan monitor.Condition, 5),
	}
	mon.Register(ctx, mockManager)

	// Pre-populate cache so first GetByKey returns ok=true
	mon.criIPCache.Add(criIPDetails{
		ip:          "10.0.0.1",
		containerId: "test-container",
		name:        "test-pod",
		namespace:   "default",
	})

	// Replace cache with one that returns exists=false on second call (simulating expiry)
	mon.criIPCache = &expiringCache{
		Store:      mon.criIPCache,
		expireNext: true,
	}

	// This should not panic even if cache entry "expires" between checks
	err := mon.checkIPAMD(true)
	assert.NoError(t, err)
}

// expiringCache wraps a cache.Store and simulates entry expiry
type expiringCache struct {
	cache.Store
	calls      int
	expireNext bool
}

func (c *expiringCache) GetByKey(key string) (interface{}, bool, error) {
	c.calls++
	if c.calls == 1 {
		// First call: entry exists
		return c.Store.GetByKey(key)
	}
	// Second call: simulate expiry
	if c.expireNext {
		return nil, false, nil
	}
	return c.Store.GetByKey(key)
}

func TestUtils(t *testing.T) {
	t.Run("EthtoolParseNoStats", func(t *testing.T) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-lo.txt")
		if !assert.NoError(t, err) {
			return
		}
		stats, err := parseEthtool(ethtoolBytes)
		if !assert.NoError(t, err) {
			return
		}
		assert.Empty(t, stats)
	})

	t.Run("EthtoolParse", func(t *testing.T) {
		ethtoolBytes, err := os.ReadFile("testdata/ethtool-ens5.txt")
		if !assert.NoError(t, err) {
			return
		}
		stats, err := parseEthtool(ethtoolBytes)
		if !assert.NoError(t, err) {
			return
		}
		assert.Len(t, stats, 115)
		assert.Equal(t, 11072, stats[BandwidthInExceeded])
	})
}

// fakeRuntimeService is a stub cri.RuntimeService that records PodSandboxStatus
// calls and returns a canned response. Other interface methods inherit the
// embedded nil and panic if invoked, surfacing unexpected dependencies.
type fakeRuntimeService struct {
	cri.RuntimeService

	statusResp *runtimeapi.PodSandboxStatusResponse
	calls      int
}

func (f *fakeRuntimeService) PodSandboxStatus(ctx context.Context, podSandboxID string, verbose bool) (*runtimeapi.PodSandboxStatusResponse, error) {
	f.calls++
	return f.statusResp, nil
}

func TestCheckIPAMD_DetectsInconsistentIP(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOST_ROOT", tmpDir)
	checkpointDir := filepath.Join(tmpDir, "var", "run", "aws-node")
	if err := os.MkdirAll(checkpointDir, 0755); err != nil {
		t.Fatal(err)
	}
	checkpointData := `{"allocations":[{"containerID":"c1","ipv4":"10.0.0.1"}]}`
	if err := os.WriteFile(filepath.Join(checkpointDir, "ipam.json"), []byte(checkpointData), 0644); err != nil {
		t.Fatal(err)
	}

	fake := &fakeRuntimeService{
		statusResp: &runtimeapi.PodSandboxStatusResponse{
			Status: &runtimeapi.PodSandboxStatus{
				Network: &runtimeapi.PodSandboxNetworkStatus{Ip: "10.0.0.99"},
				Metadata: &runtimeapi.PodSandboxMetadata{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	mon := NewNetworkingMonitor(WithRuntimeService(fake))
	mockManager := &mockManager{
		obs: observer.BaseObserver{},
		res: make(chan monitor.Condition, 1),
	}
	mon.Register(ctx, mockManager)

	assert.NoError(t, mon.checkIPAMD(true))
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case got := <-mockManager.res:
		assert.Equal(t, "IPAMDInconsistentState", got.Reason)
	}
}

// TestNPAGate_SkipsWithoutEKSAutoTag verifies the Auto-mode gate: NPA detection
// is only wired when the runtime context carries the EKSAuto tag. The default
// test runtime context has no EKSAuto tag, so the NPA log handler is not
// subscribed and a matching NPA log line must produce no condition.
func TestNPAGate_SkipsWithoutEKSAutoTag(t *testing.T) {
	// Precondition: the test runtime context must not be Auto, otherwise the
	// gate would (correctly) wire NPA up and this test wouldn't be meaningful.
	if slices.Contains(config.GetRuntimeContext().Tags(), config.EKSAuto) {
		t.Skip("runtime context has the EKSAuto tag; gate test not applicable")
	}

	mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 5)}
	mon := NewNetworkingMonitor()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := mon.Register(ctx, mgr); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// A matching NPA recovery-error line; with the gate off, no handler consumes
	// it as an NPA signal, so no condition should be emitted.
	mgr.obs.Broadcast("mock", "Failed to recover the BPF state")

	select {
	case c := <-mgr.res:
		t.Fatalf("expected no condition without EKSAuto tag, but got %q", c.Reason)
	case <-time.After(100 * time.Millisecond):
		// no condition emitted — gate working as intended
	}
}

// flakyManager fails its first failures Notify calls and then behaves like
// mockManager.
type flakyManager struct {
	mockManager
	failures int
}

func (m *flakyManager) Notify(ctx context.Context, condition monitor.Condition) error {
	if m.failures > 0 {
		m.failures--
		return fmt.Errorf("notify failed")
	}
	return m.mockManager.Notify(ctx, condition)
}

// newEFATestMonitor returns a monitor whose EFA conditions are sent to the
// returned manager, with the EKSAuto tag when autoMode is set.
func newEFATestMonitor(autoMode bool) (*NetworkingMonitor, *mockManager) {
	mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 10)}
	mon := NewNetworkingMonitor()
	mon.manager = mgr
	mon.runtimeContext = &config.RuntimeContext{}
	if autoMode {
		mon.runtimeContext.AddTags(config.EKSAuto)
	}
	return mon, mgr
}

func TestEFADevicesCheck(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		pciDevices  efa.EFAPCIDevices
		activeCount int
		wantMessage string
	}{
		{name: "EFANotAttached"},
		{name: "AllDevicesAvailable", pciDevices: efa.EFAPCIDevices{Attached: 32, Bound: 32}, activeCount: 32},
		{name: "FewerAttachedThanSupported", pciDevices: efa.EFAPCIDevices{Attached: 16, Bound: 16}, activeCount: 16},
		{
			name:        "DeviceNotBound",
			pciDevices:  efa.EFAPCIDevices{Attached: 32, Bound: 31},
			activeCount: 31,
			wantMessage: "Only 31 of 32 attached EFA devices are available",
		},
		{
			name:        "LinkDown",
			pciDevices:  efa.EFAPCIDevices{Attached: 32, Bound: 32},
			activeCount: 30,
			wantMessage: "Only 30 of 32 attached EFA devices are available",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			mon, mgr := newEFATestMonitor(false)

			// run enough consecutive checks for a persistent mismatch to be reported.
			now := time.Now()
			for i := range efaRailCountMismatchChecks {
				require.NoError(t, mon.checkEFADevices(context.TODO(), testCase.pciDevices, testCase.activeCount, now.Add(time.Duration(i)*5*time.Minute)))
			}
			if testCase.wantMessage == "" {
				assert.Empty(t, mgr.res)
				return
			}
			require.Len(t, mgr.res, 1)
			condition := <-mgr.res
			assert.Equal(t, "EFARailCountMismatch", condition.Reason)
			assert.Equal(t, monitor.SeverityWarning, condition.Severity)
			assert.Equal(t, testCase.wantMessage, condition.Message)
		})
	}

	t.Run("RequiresConsecutiveChecks", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		attached := efa.EFAPCIDevices{Attached: 32, Bound: 32}

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now))
		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(5*time.Minute)))
		assert.Empty(t, mgr.res, "a mismatch shorter than the required checks should not be reported")

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 32, now.Add(10*time.Minute)))
		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(15*time.Minute)))
		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(20*time.Minute)))
		assert.Empty(t, mgr.res, "a healthy check should restart the count")

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 30, now.Add(25*time.Minute)))
		require.Len(t, mgr.res, 1, "a mismatch that persists for the required checks should be reported, even if its count changes")
		assert.Equal(t, "Only 30 of 32 attached EFA devices are available", (<-mgr.res).Message)
	})

	t.Run("RetriesAfterNotifyFails", func(t *testing.T) {
		mon, _ := newEFATestMonitor(false)
		mgr := &flakyManager{mockManager: mockManager{res: make(chan monitor.Condition, 1)}, failures: 1}
		mon.manager = mgr
		now := time.Now()
		attached := efa.EFAPCIDevices{Attached: 32, Bound: 32}

		// the mismatch is first sent on the efaRailCountMismatchChecks-th check.
		for i := range efaRailCountMismatchChecks - 1 {
			require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(time.Duration(i-efaRailCountMismatchChecks+1)*5*time.Minute)))
		}
		require.Error(t, mon.checkEFADevices(context.TODO(), attached, 31, now))
		assert.Empty(t, mgr.res, "a failed send records nothing")

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(5*time.Minute)))
		assert.Len(t, mgr.res, 1, "the next check retries instead of waiting out the re-notify interval")
	})

	t.Run("RateLimitsWarnings", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		attached := efa.EFAPCIDevices{Attached: 32, Bound: 32}

		for i := range efaRailCountMismatchChecks {
			require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(time.Duration(i-efaRailCountMismatchChecks+1)*5*time.Minute)))
		}
		assert.Len(t, mgr.res, 1, "first persistent mismatch should be reported")
		<-mgr.res

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 31, now.Add(5*time.Minute)))
		assert.Empty(t, mgr.res, "mismatch within the re-notify interval should be suppressed")

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 30, now.Add(10*time.Minute)))
		assert.Len(t, mgr.res, 1, "a change in the device count should be reported right away")
		<-mgr.res

		require.NoError(t, mon.checkEFADevices(context.TODO(), attached, 30, now.Add(10*time.Minute+efaReNotifyInterval)))
		assert.Len(t, mgr.res, 1, "mismatch after the re-notify interval should be reported")
		<-mgr.res

		require.NoError(t, mon.checkEFADevices(context.TODO(), efa.EFAPCIDevices{Attached: 31, Bound: 31}, 30, now.Add(15*time.Minute+efaReNotifyInterval)))
		require.Len(t, mgr.res, 1, "a change in the attached count alone should be reported right away")
		assert.Equal(t, "Only 30 of 31 attached EFA devices are available", (<-mgr.res).Message)
	})
}

func TestEFADriverNotLoadedCheck(t *testing.T) {
	notLoaded := efa.EFAPCIDevices{Attached: 2}
	loaded := efa.EFAPCIDevices{Attached: 2, Bound: 2}
	wantMessage := "Found 2 attached EFA devices, but none have been bound to the efa driver for 15m0s"

	t.Run("AutoModeFatalAfterWindow", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(true)
		now := time.Now()

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now))
		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(10*time.Minute)))
		assert.Empty(t, mgr.res, "the driver not loading should not be reported before the window")

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(efaDriverNotLoadedWindow)))
		require.Len(t, mgr.res, 1)
		condition := <-mgr.res
		assert.Equal(t, "EFADriverNotLoaded", condition.Reason)
		assert.Equal(t, monitor.SeverityFatal, condition.Severity)
		assert.Equal(t, wantMessage, condition.Message)
		assert.False(t, condition.Resolved)

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(efaDriverNotLoadedWindow+5*time.Minute)))
		require.Len(t, mgr.res, 1, "the condition should be reported on every check while it persists")
		<-mgr.res

		require.NoError(t, mon.checkEFADevices(context.TODO(), loaded, 2, now.Add(efaDriverNotLoadedWindow+10*time.Minute)))
		require.Len(t, mgr.res, 1, "the condition should be resolved once the driver is bound")
		condition = <-mgr.res
		assert.Equal(t, "EFADriverNotLoaded", condition.Reason)
		assert.Equal(t, monitor.SeverityFatal, condition.Severity)
		assert.True(t, condition.Resolved)

		require.NoError(t, mon.checkEFADevices(context.TODO(), loaded, 2, now.Add(efaDriverNotLoadedWindow+15*time.Minute)))
		assert.Empty(t, mgr.res, "a resolved condition should only be resolved once")
	})

	t.Run("OtherNodesWarningAfterWindow", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now))
		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(efaDriverNotLoadedWindow)))
		require.Len(t, mgr.res, 1)
		condition := <-mgr.res
		assert.Equal(t, "EFADriverNotLoaded", condition.Reason)
		assert.Equal(t, monitor.SeverityWarning, condition.Severity)
		assert.Equal(t, wantMessage, condition.Message)

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(efaDriverNotLoadedWindow+5*time.Minute)))
		assert.Empty(t, mgr.res, "an unchanged Warning within the re-notify interval should be suppressed")

		require.NoError(t, mon.checkEFADevices(context.TODO(), loaded, 2, now.Add(efaDriverNotLoadedWindow+10*time.Minute)))
		assert.Empty(t, mgr.res, "a Warning has no condition to resolve")
	})

	t.Run("RecoveryRestartsWindow", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(true)
		now := time.Now()

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now))
		require.NoError(t, mon.checkEFADevices(context.TODO(), loaded, 2, now.Add(10*time.Minute)))
		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(20*time.Minute)))
		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(30*time.Minute)))
		assert.Empty(t, mgr.res, "binding the driver should restart the window")

		require.NoError(t, mon.checkEFADevices(context.TODO(), notLoaded, 0, now.Add(20*time.Minute+efaDriverNotLoadedWindow)))
		assert.Len(t, mgr.res, 1)
	})
}

func TestEFADeviceHealthCheck(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	device := func(name string, noCompletion, keepAlive, cmdsErr uint64) efa.EFADeviceHealth {
		return efa.EFADeviceHealth{Device: name, NoCompletionCmds: u(noCompletion), KeepAliveRcvd: u(keepAlive), CmdsErr: u(cmdsErr)}
	}
	drain := func(mgr *mockManager) []monitor.Condition {
		var got []monitor.Condition
		for len(mgr.res) > 0 {
			got = append(got, <-mgr.res)
		}
		return got
	}
	check := func(t *testing.T, mon *NetworkingMonitor, now time.Time, devices ...efa.EFADeviceHealth) {
		t.Helper()
		require.NoError(t, mon.checkEFADeviceHealth(context.TODO(), devices, now))
	}

	t.Run("HealthyDeviceIsNotReported", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		for i := uint64(0); i < 5; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 100+i*300, 2))
		}
		assert.Empty(t, drain(mgr))
	})

	t.Run("FirstReadingIsOnlyRecorded", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		check(t, mon, time.Now(), device("rdmap0s31", 3, 100, 2))
		assert.Empty(t, drain(mgr), "commands left unanswered before the agent started should not be reported")
	})

	t.Run("ReportsUnansweredCommandRightAway", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		check(t, mon, now, device("rdmap0s31", 1, 400, 5))
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "EFADeviceUnresponsive", got[0].Reason)
		assert.Equal(t, monitor.SeverityWarning, got[0].Severity)
		assert.Equal(t, "EFA device unresponsive: rdmap0s31: no_completion_cmds increased from 0 to 1, cmds_err increased from 2 to 5", got[0].Message)
	})

	t.Run("ReportsStalledKeepAliveAfterConsecutiveChecks", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		for i := 1; i < efaKeepAliveStalledThreshold; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 100, 2))
			assert.Empty(t, drain(mgr), "check %d should not report yet", i)
		}
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "EFA device unresponsive: rdmap0s31: keep_alive_rcvd stopped at 100", got[0].Message)
	})

	t.Run("CmdsErrAloneIsNotReported", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		for i := uint64(0); i < 4; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 100+i*300, 2+i*10))
		}
		assert.Empty(t, drain(mgr), "applications can cause cmds_err, so it should not be reported on its own")
	})

	t.Run("RateLimitsOngoingProblem", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		for i := 0; i < efaKeepAliveStalledThreshold; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		}
		require.Len(t, drain(mgr), 1)

		// cmds_err keeps rising on a dead device, which changes the message
		// but should not re-send the Warning.
		now = now.Add(5 * time.Minute)
		check(t, mon, now, device("rdmap0s31", 0, 100, 9))
		assert.Empty(t, drain(mgr), "an ongoing problem should wait for the re-notify interval")

		now = now.Add(efaReNotifyInterval)
		check(t, mon, now, device("rdmap0s31", 0, 100, 12))
		assert.Len(t, drain(mgr), 1, "an ongoing problem should be sent again after the re-notify interval")
	})

	t.Run("DefersUnansweredCommandsHeldBackByReNotifyInterval", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		check(t, mon, now, device("rdmap0s31", 1, 400, 2))
		require.Len(t, drain(mgr), 1)

		now = now.Add(5 * time.Minute)
		check(t, mon, now, device("rdmap0s31", 2, 700, 2))
		assert.Empty(t, drain(mgr), "a second increase within the re-notify interval should be held back")

		now = now.Add(efaReNotifyInterval)
		check(t, mon, now, device("rdmap0s31", 2, 1000, 2))
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Message, "no_completion_cmds increased from 1 to 2", "a held-back increase should be reported later, not dropped")
	})

	t.Run("RetriesAfterFailedNotify", func(t *testing.T) {
		mon, _ := newEFATestMonitor(false)
		failing := &failingNotifyManager{}
		mon.manager = failing
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		require.Error(t, mon.checkEFADeviceHealth(context.TODO(), []efa.EFADeviceHealth{device("rdmap0s31", 1, 400, 2)}, now))

		mgr := &mockManager{obs: observer.BaseObserver{}, res: make(chan monitor.Condition, 1)}
		mon.manager = mgr
		check(t, mon, now, device("rdmap0s31", 1, 700, 2))
		got := drain(mgr)
		require.Len(t, got, 1, "a failed Notify should be retried on the next check")
		assert.Contains(t, got[0].Message, "no_completion_cmds increased from 0 to 1")
	})

	t.Run("CounterDecreaseStartsNewBaseline", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 5, 9000, 20))
		// the driver reloaded and the counters started over.
		check(t, mon, now, device("rdmap0s31", 0, 10, 0))
		check(t, mon, now, device("rdmap0s31", 0, 310, 0))
		assert.Empty(t, drain(mgr))
	})

	t.Run("RecoveryThenNewProblemIsReported", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		for i := 0; i < efaKeepAliveStalledThreshold; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 100, 2))
		}
		require.Len(t, drain(mgr), 1)

		check(t, mon, now, device("rdmap0s31", 0, 400, 2)) // keep-alives resume
		for i := 0; i < efaKeepAliveStalledThreshold; i++ {
			check(t, mon, now, device("rdmap0s31", 0, 400, 2))
		}
		assert.Len(t, drain(mgr), 1, "a new problem after recovery should not wait for the old re-notify interval")
	})

	t.Run("ReportsAllAffectedDevicesInOneWarning", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		now := time.Now()
		check(t, mon, now, device("rdmap0s31", 0, 100, 2), device("rdmap0s32", 0, 100, 2), device("rdmap0s33", 0, 100, 2))
		check(t, mon, now, device("rdmap0s31", 1, 400, 2), device("rdmap0s32", 0, 400, 2), device("rdmap0s33", 2, 400, 2))
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "EFA device unresponsive: rdmap0s31: no_completion_cmds increased from 0 to 1; rdmap0s33: no_completion_cmds increased from 0 to 2", got[0].Message)
	})

	t.Run("SkipsHybridNodes", func(t *testing.T) {
		mon, mgr := newEFATestMonitor(false)
		mon.runtimeContext.AddTags(config.Hybrid)
		assert.NoError(t, mon.handleEFADeviceHealth(context.TODO(), time.Now()))
		assert.Empty(t, drain(mgr))
	})
}

func TestHandleEFADevices(t *testing.T) {
	// setupHostRoot points the host root at a temp dir and replaces each of
	// the given sysfs directories with a file, so reading it fails.
	setupHostRoot := func(t *testing.T, unreadable ...string) {
		root := t.TempDir()
		t.Setenv(config.HOST_ROOT_ENV, root)
		for _, dir := range []string{"/sys/bus/pci/devices", "/sys/class/infiniband"} {
			path := filepath.Join(root, dir)
			if slices.Contains(unreadable, dir) {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
				require.NoError(t, os.WriteFile(path, nil, 0644))
				continue
			}
			require.NoError(t, os.MkdirAll(path, 0755))
		}
	}

	t.Run("SkipsHybridNodes", func(t *testing.T) {
		setupHostRoot(t, "/sys/bus/pci/devices", "/sys/class/infiniband")
		mon, mgr := newEFATestMonitor(false)
		mon.runtimeContext.AddTags(config.Hybrid)

		assert.NoError(t, mon.handleEFADevices(context.TODO(), time.Now()), "hybrid nodes should not read sysfs")
		assert.Empty(t, mgr.res)
	})

	t.Run("PCIDevicesUnreadable", func(t *testing.T) {
		setupHostRoot(t, "/sys/bus/pci/devices")
		mon, _ := newEFATestMonitor(false)

		assert.ErrorContains(t, mon.handleEFADevices(context.TODO(), time.Now()), "failed to count EFA PCI devices")
	})

	t.Run("InfinibandUnreadable", func(t *testing.T) {
		setupHostRoot(t, "/sys/class/infiniband")
		mon, _ := newEFATestMonitor(false)

		assert.ErrorContains(t, mon.handleEFADevices(context.TODO(), time.Now()), "failed to count active EFA devices")
	})

	t.Run("NoEFADevices", func(t *testing.T) {
		setupHostRoot(t)
		mon, mgr := newEFATestMonitor(false)

		assert.NoError(t, mon.handleEFADevices(context.TODO(), time.Now()))
		assert.Empty(t, mgr.res)
	})
}

func TestHandleIPRulesAndRoutesRecheck(t *testing.T) {
	const a, b = "10.0.24.82", "10.0.17.51"
	route := func(ip string) string { return ip + " dev enia2d278c49cc scope link" }
	rule := func(ip string) string { return "512:\tfrom all to " + ip + " lookup main" }
	state := func(rules []string, routes []string, ips ...string) *ipState {
		meta := map[string]*ipMetadata{}
		for _, ip := range ips {
			meta[ip] = &ipMetadata{primary: true}
		}
		return &ipState{mode: IPv4, meta: meta, rules: rules, routes: routes}
	}
	missingRuleA := state(nil, []string{route(a)}, a)
	healthyA := state([]string{rule(a)}, []string{route(a)}, a)

	type observation struct {
		state *ipState
		err   error
	}
	run := func(t *testing.T, observations ...observation) (int, []monitor.Condition, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		rtCtx := &config.RuntimeContext{}
		rtCtx.AddTags(config.EKSAuto)
		mon := NewNetworkingMonitor(WithRuntimeContext(rtCtx))
		mon.ipRulesRecheckDelay = 0
		calls := 0
		mon.getIPState = func() (*ipState, error) {
			require.Less(t, calls, len(observations), "unexpected getIPState call")
			o := observations[calls]
			calls++
			return o.state, o.err
		}
		mockManager := &mockManager{res: make(chan monitor.Condition, 10)}
		mon.Register(ctx, mockManager)
		err := mon.handleIPRulesAndRoutes(ctx)
		var conditions []monitor.Condition
		for len(mockManager.res) > 0 {
			conditions = append(conditions, <-mockManager.res)
		}
		return calls, conditions, err
	}
	reasonsOf := func(conditions []monitor.Condition) (out []string) {
		for _, c := range conditions {
			out = append(out, c.Reason)
		}
		return out
	}

	t.Run("RuleWrittenBeforeRecheck", func(t *testing.T) {
		calls, conditions, err := run(t, observation{state: missingRuleA}, observation{state: healthyA})
		assert.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.Empty(t, conditions)
	})

	t.Run("StillMissingOnRecheck", func(t *testing.T) {
		_, conditions, err := run(t, observation{state: missingRuleA}, observation{state: missingRuleA})
		assert.NoError(t, err)
		assert.Equal(t, []string{"MissingIPRules"}, reasonsOf(conditions))
	})

	t.Run("NewIssueOnlyOnRecheck", func(t *testing.T) {
		// a was fixed, b only went missing on the recheck: neither persisted across both.
		second := state([]string{rule(a)}, []string{route(a), route(b)}, a, b)
		_, conditions, err := run(t, observation{state: missingRuleA}, observation{state: second})
		assert.NoError(t, err)
		assert.Empty(t, conditions)
	})

	t.Run("RuleWrittenRouteStillMissing", func(t *testing.T) {
		// both missing at first (reported as a rule issue); the rule appears but the route never does.
		first := state(nil, nil, a)
		second := state([]string{rule(a)}, nil, a)
		_, conditions, err := run(t, observation{state: first}, observation{state: second})
		assert.NoError(t, err)
		assert.Equal(t, []string{"MissingIPRoutes"}, reasonsOf(conditions))
	})

	t.Run("RecheckFailsReportsFirstObservation", func(t *testing.T) {
		_, conditions, err := run(t, observation{state: missingRuleA}, observation{err: errors.New("ipamd unavailable")})
		assert.Error(t, err)
		assert.Equal(t, []string{"MissingIPRules"}, reasonsOf(conditions))
	})

	t.Run("NothingMissingSkipsRecheck", func(t *testing.T) {
		calls, conditions, err := run(t, observation{state: healthyA})
		assert.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Empty(t, conditions)
	})
}

// TestStatReasonsAreAllowanceExceeded keeps reasons.AllowanceExceeded, which
// the e2e suite relies on, in step with what checkEthtool reports.
func TestStatReasonsAreAllowanceExceeded(t *testing.T) {
	var got []string
	for _, r := range statReasons {
		got = append(got, r.Template())
	}
	var want []string
	for _, r := range reasons.AllowanceExceeded {
		want = append(want, r.Template())
	}
	assert.ElementsMatch(t, want, got)
}
