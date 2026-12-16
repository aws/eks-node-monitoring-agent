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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/time/rate"
	"k8s.io/client-go/tools/cache"
	cri "k8s.io/cri-api/pkg/apis"
	criclient "k8s.io/cri-client/pkg"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/monitor/resource"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/corefile"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/efa"
	toolexec "github.com/aws/eks-node-monitoring-agent/monitors/networking/exec"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/ipamd"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/iptables"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/networkutils"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/npa"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
	"github.com/aws/eks-node-monitoring-agent/pkg/probe"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
	"github.com/aws/eks-node-monitoring-agent/pkg/util"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/renotify"
)

var _ monitor.Monitor = (*NetworkingMonitor)(nil)

const (
	criIPCacheTTL = 2 * time.Hour

	// TODO: should we shorten this? it'll take 2 monitor periods for terminal issues to be raised
	interfaceMonitorPeriod = 5 * time.Minute
	// we only need to store the interfaces from our previous monitor period
	interfaceCacheTTL = interfaceMonitorPeriod * 2

	// max duration between two observations of IPAMDNotRunning to indicate a fatal condition. depends
	// on the handleIPAMD interval (currently 5m), so this should ideally be kept longer than that
	// TODO: should preferably use a concept of a minimum rate for a condition in node exporter
	ipamdNotRunningConsistencyDuration = 15 * time.Minute

	// how long to wait before re-checking IP rules/routes that looked missing. ipamd records an
	// address as assigned to a container before the CNI plugin finishes writing the pod's ip rule
	// and route (typically ~100-200ms later), so a single observation during pod startup is not
	// enough to report MissingIPRules/MissingIPRoutes/MissingDefaultRoutes.
	defaultIPRulesRecheckDelay = 2 * time.Second
)

type criIPDetails struct {
	ip          string
	containerId string
	name        string
	namespace   string
}

type NetworkingMonitor struct {
	manager               monitor.Manager
	ctrdRuntimeService    cri.RuntimeService
	criIPCache            cache.Store // containerID -> IP and metadata
	vpcCNIPodID           string      // may be empty if on Auto or if pod was not prev. observed
	ipamdNotRunningTime   time.Time   // the last time IPAMD was observed not running
	interfaceCache        cache.Store
	log                   logr.Logger
	exec                  osext.Exec
	runtimeContext        *config.RuntimeContext
	allowedIPTablesChains []string
	// excludedInterfaceNameRegexps holds compiled regexps. Interfaces whose
	// name matches any of these are skipped during InterfaceNotUp /
	// InterfaceNotRunning checks.
	excludedInterfaceNameRegexps []*regexp.Regexp
	// efaDriverNotLoadedSince is when no attached EFA device was first found
	// bound to the efa driver, or zero while the driver is bound.
	efaDriverNotLoadedSince time.Time
	// efaDriverNotLoadedReported records that the Fatal EFADriverNotLoaded
	// condition was set, so it can be resolved once the driver is bound.
	efaDriverNotLoadedReported bool
	// efaDriverNotified rate-limits the EFADriverNotLoaded Warning on nodes
	// outside Auto Mode, keyed by the number of attached EFA devices.
	efaDriverNotified *renotify.Tracker[int]
	// efaRailCountNotified rate-limits the EFARailCountMismatch Warning,
	// keyed by both counts in its message so a change in either is reported.
	efaRailCountNotified *renotify.Tracker[efaRailCount]
	// efaRailCountDegradedChecks counts consecutive checks that found fewer
	// available EFA devices than attached ones.
	efaRailCountDegradedChecks int
	// efaDeviceHealth is the health counter state of each EFA device, keyed
	// by infiniband device name.
	efaDeviceHealth map[string]*efaDeviceHealthState
	// efaDeviceHealthNotified rate-limits the EFADeviceUnresponsive Warning,
	// keyed by which devices have which problem, so the counts in the message
	// changing does not re-send it.
	efaDeviceHealthNotified *renotify.Tracker[string]

	// ipRulesRecheckDelay and getIPState are overridable for tests.
	ipRulesRecheckDelay time.Duration
	getIPState          func() (*ipState, error)
}

func (m *NetworkingMonitor) Name() string {
	return "networking"
}

func (m *NetworkingMonitor) Conditions() []monitor.Condition {
	return []monitor.Condition{}
}

func criCacheFunc(obj interface{}) (string, error) {
	return obj.(criIPDetails).containerId, nil
}

func interfaceCacheKeyFunc(obj any) (string, error) {
	return obj.(net.Interface).Name, nil
}

type Option func(*NetworkingMonitor)

func WithExec(exec osext.Exec) Option {
	return func(m *NetworkingMonitor) {
		m.exec = exec
	}
}

func WithRuntimeContext(runtimeContext *config.RuntimeContext) Option {
	return func(m *NetworkingMonitor) {
		m.runtimeContext = runtimeContext
	}
}

// WithRuntimeService injects a CRI RuntimeService client. When set, checkIPAMD
// will use it instead of dialing the CRI endpoint. Intended for tests.
func WithRuntimeService(svc cri.RuntimeService) Option {
	return func(m *NetworkingMonitor) {
		m.ctrdRuntimeService = svc
	}
}

func (m *NetworkingMonitor) SetAllowedIPTablesChains(chains []string) {
	m.allowedIPTablesChains = chains
}

// SetExcludedInterfaceNameRegexps compiles the provided regexps and stores them
// for use during interface checks. An error is returned if any regexp is
// invalid, allowing the caller to fail fast on misconfiguration.
func (m *NetworkingMonitor) SetExcludedInterfaceNameRegexps(exprs []string) error {
	compiled := make([]*regexp.Regexp, 0, len(exprs))
	for _, expr := range exprs {
		re, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("invalid excludedInterfaceNameRegexps entry %q: %w", expr, err)
		}
		compiled = append(compiled, re)
	}
	m.excludedInterfaceNameRegexps = compiled
	return nil
}

// autoModeMonitoredInterfaceNameRegexps are the only interfaces checked on Auto Mode nodes.
var autoModeMonitoredInterfaceNameRegexps = []*regexp.Regexp{
	regexp.MustCompile(`^lo$`),
	regexp.MustCompile(`^eth[0-9]+$`),
	regexp.MustCompile(`^eni[0-9a-f]+$`),
}

func isAutoModeMonitoredInterface(name string) bool {
	for _, re := range autoModeMonitoredInterfaceNameRegexps {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// isInterfaceExcluded reports whether the given interface name matches any of
// the configured exclusion regexps.
func (m *NetworkingMonitor) isInterfaceExcluded(name string) bool {
	for _, re := range m.excludedInterfaceNameRegexps {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

func NewNetworkingMonitor(options ...Option) *NetworkingMonitor {
	m := &NetworkingMonitor{
		exec:                    osext.NewExec(config.HostRoot()),
		runtimeContext:          config.GetRuntimeContext(),
		efaDriverNotified:       renotify.New[int](efaReNotifyInterval),
		efaRailCountNotified:    renotify.New[efaRailCount](efaReNotifyInterval),
		efaDeviceHealth:         make(map[string]*efaDeviceHealthState),
		efaDeviceHealthNotified: renotify.New[string](efaReNotifyInterval),
		ipRulesRecheckDelay:     defaultIPRulesRecheckDelay,
	}
	m.getIPState = m.readIPState

	for _, option := range options {
		option(m)
	}

	return m
}

func (m *NetworkingMonitor) Register(ctx context.Context, mgr monitor.Manager) error {
	m.manager = mgr
	m.log = log.FromContext(ctx)
	m.criIPCache = cache.NewTTLStore(criCacheFunc, criIPCacheTTL)
	go func() {
		// this TTL cache is lazy and uses on-access expiration. so we
		// periodically touch all of the items to prevent containers that havent
		// been seen in some time from occupying memory.
		for range util.TimeTickWithJitterContext(ctx, criIPCacheTTL) {
			m.criIPCache.List()
		}
	}()

	m.interfaceCache = cache.NewTTLStore(interfaceCacheKeyFunc, interfaceCacheTTL)
	go func() {
		// this TTL cache is lazy and uses on-access expiration. so we
		// periodically touch all of the items to prevent interfaces that havent
		// been seen in some time from occupying memory.
		for range util.TimeTickWithJitterContext(ctx, interfaceCacheTTL) {
			m.interfaceCache.List()
		}
	}()

	subscriptionArgs := []util.SubscriptionArgs[string]{
		{
			Handler: m.handleIPAMDLogs,
			SubscriptionFn: func() (<-chan string, error) {
				return mgr.Subscribe(resource.ResourceTypeFile, []resource.Part{resource.Part(config.IPAMDLogPath)})
			},
		},
	}

	// Walk the kubernetes pod logs directory to find the log stream for
	// kube-proxy. TODO: This is brittle as it can change when the pod restarts,
	// so we need to trigger this search periodically or find a better
	// source/heuristic for getting pod logs.
	filepath.WalkDir(config.PodLogsDirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.Contains(path, "kube-proxy") {
			subscriptionArgs = append(subscriptionArgs, util.SubscriptionArgs[string]{
				Handler: m.handleKubeProxy,
				SubscriptionFn: func() (<-chan string, error) {
					return mgr.Subscribe(resource.ResourceTypeFile, []resource.Part{resource.Part(path)})
				},
			})
		}
		return nil
	})

	// NPA (Network Policy Agent) detection — Auto Mode only. Driven here so its
	// conditions surface under this monitor's NetworkingReady condition.
	npaEnabled := slices.Contains(m.runtimeContext.Tags(), config.EKSAuto)
	var npaDetector *npa.Detector
	if npaEnabled {
		npaDetector = npa.New(mgr, m.log)
		subscriptionArgs = append(subscriptionArgs, util.SubscriptionArgs[string]{
			Handler: npaDetector.HandleLogs,
			SubscriptionFn: func() (<-chan string, error) {
				return mgr.Subscribe(resource.ResourceTypeFile, []resource.Part{resource.Part(config.NPALogPath)})
			},
		})
	}

	for _, subArgs := range subscriptionArgs {
		handler, err := util.NewChannelHandlerFromSubscriptionArgs(m.manager, subArgs)
		if err != nil {
			return err
		}
		go handler.Start(ctx)
	}

	for _, handler := range []interface{ Start(context.Context) error }{
		util.NewChannelHandler(ethtoolTickHandler(mgr, m.log, readEthtoolStats), util.TimeTickWithJitterContext(ctx, reasons.AllowanceExceededCheckInterval)),
		util.NewChannelHandler(func(time.Time) error { return m.handleIPRulesAndRoutes(ctx) }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		util.NewChannelHandler(func(time.Time) error { return m.handleIPTables() }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		util.NewChannelHandler(func(time.Time) error { return m.handleInterfaces() }, util.TimeTickWithJitterContext(ctx, interfaceMonitorPeriod)),
		util.NewChannelHandler(func(time.Time) error { return m.handleNetworkSysctl() }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		// handleIPAMD interval also currently dictates IPAMD startup duration tolerance on non-auto. if changing
		// one value, consider separating out the two
		util.NewChannelHandler(func(time.Time) error { return m.handleIPAMD() }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		util.NewChannelHandler(func(time.Time) error { return m.handleMACAddressPolicy() }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		util.NewChannelHandler(func(now time.Time) error { return m.handleEFADevices(ctx, now) }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
		util.NewChannelHandler(func(now time.Time) error { return m.handleEFADeviceHealth(ctx, now) }, util.TimeTickWithJitterContext(ctx, 5*time.Minute)),
	} {
		go handler.Start(ctx)
	}

	// Subagent health probes (Auto Mode: IPAMD liveness). Runners emit
	// through this monitor's manager, so probe findings surface under the
	// NetworkingReady condition like any handler-derived condition.
	for _, spec := range m.probeSpecs() {
		runner, err := probe.NewRunner(spec, mgr, m.log)
		if err != nil {
			return err
		}
		go runner.Start(ctx)
	}

	// NPA (Network Policy Agent) D-Bus state monitoring (crash-loop + not-running) — Auto Mode only.
	if npaEnabled {
		go util.NewChannelHandler(
			func(time.Time) error { return npaDetector.HandleState() },
			util.TimeTickWithJitterContext(ctx, 5*time.Minute),
		).Start(ctx)
	}

	// Corefile agent /readyz polling on Auto Mode nodes that have the agent.
	// Short cadence because the outcome changes on a ConfigMap edit.
	if slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) && corefile.AgentInstalled(ctx, m.log) {
		corefileDetector := corefile.New(mgr, m.log)
		go util.NewChannelHandler(
			func(time.Time) error { return corefileDetector.HandleState() },
			util.TimeTickWithJitterContext(ctx, 30*time.Second),
		).Start(ctx)
	}

	// EFA hardware counter monitoring
	efaSystem := efa.NewEFASystem()
	go func() {
		for range util.TimeTickWithJitterContext(ctx, time.Minute) {
			conditions, err := efaSystem.HardwareCounters(ctx)
			if err != nil {
				m.log.Error(err, "failed to check EFA hardware counters")
				continue
			}
			for _, condition := range conditions {
				if err := m.manager.Notify(ctx, condition); err != nil {
					m.log.Error(err, "failed to notify EFA condition")
				}
			}
		}
	}()

	return nil
}

var failedToWatchListRegex = regexp.MustCompile(`Failed to watch (.*): failed to list (.*): the server could not find the requested resource`)

func (m *NetworkingMonitor) handleKubeProxy(line string) error {
	if match := failedToWatchListRegex.FindStringSubmatch(line); match != nil {
		return m.manager.Notify(context.TODO(),
			reasons.KubeProxyNotReady.
				Builder().
				Message("Kube Proxy has failed to watch or list resources, which may impact pod to service communication.").
				Build(),
		)
	}
	return nil
}

// ~~~~ IPAMD ~~~~

func (m *NetworkingMonitor) handleIPAMDLogs(line string) error {
	if strings.Contains(line, "Failed to check API server connectivity: invalid configuration: no configuration has been provided") {
		return m.manager.Notify(context.TODO(),
			reasons.IPAMDNotReady.
				Builder().
				Message("IPAM-D Missing Service Account Token and the IPAM daemon cannot connect to the API server.").
				Build(),
		)
	} else if strings.Contains(line, "Unable to reach API Server") || strings.Contains(line, "Failed to check API server connectivity") {
		return m.manager.Notify(context.TODO(),
			reasons.IPAMDNotReady.
				Builder().
				Message("IPAM-D has failed to connect to API Server which could be an issue with IPTable rules or any other network configuration.").
				Build(),
		)
	} else if strings.Contains(line, "Starting L-IPAMD") {
		return m.manager.Notify(context.TODO(),
			reasons.IPAMDRepeatedlyRestart.
				Builder().
				Message("IPAMD is restarting often which leads to other CNI components failing.").
				MinOccurrences(5).
				Build(),
		)
	} else if strings.Contains(line, "InsufficientFreeAddressesInSubnet") {
		return m.manager.Notify(context.TODO(),
			reasons.IPAMDNoIPs.
				Builder().
				Message("There are no available IP addresses for IPAMD to assign to pods").
				Build(),
		)
	}

	return nil
}

func (m *NetworkingMonitor) handleIPAMD() error {
	if slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) {
		// Liveness of ipamd.service is owned by the IPAMD probe registered in
		// probeSpecs; only the checkpoint/CRI cross-check runs here.
		return m.checkIPAMD(true)
	} else {
		ipamdRunning := false
		podName, isInstalled, err := m.isVPCCNIInstalled()
		if err != nil {
			return fmt.Errorf("failed to check if the VPC CNI is installed: %w", err)
		} else if !isInstalled {
			return nil
		} else if podName != m.vpcCNIPodID {
			// if this is the first time seeing a given pod, do not require IPAMD
			// to run immediately. gives at least the IPAMD monitor interval
			// as startup toleration (currently ~5m)
			m.vpcCNIPodID = podName
			m.ipamdNotRunningTime = time.Time{}
			m.log.Info("New VPC CNI pod detected", "podName", podName)
			return nil
		}

		procs, err := process.Processes()
		if err != nil {
			return fmt.Errorf("failed to check for a running IPAMD process: %w", err)
		}
		for _, proc := range procs {
			name, _ := proc.Name()
			if strings.Contains(name, "aws-k8s-agent") {
				ipamdRunning = true
				break
			}
		}
		return m.checkIPAMD(ipamdRunning)
	}
}

func (m *NetworkingMonitor) checkIPAMD(ipamdRunning bool) error {
	if !ipamdRunning {
		now := time.Now()
		if now.Sub(m.ipamdNotRunningTime) > ipamdNotRunningConsistencyDuration {
			m.log.Info("IPAMD not found running for the first time in consistency duration", "durationSeconds", ipamdNotRunningConsistencyDuration)
			m.ipamdNotRunningTime = now
			return nil
		}
		return m.manager.Notify(context.Background(),
			reasons.IPAMDNotRunning.
				Builder().
				Message("The AWS VPC CNI was detected on this node but IPAMD was not found running").
				Build(),
		)
	}

	// To ensure that pods haven't been incorrectly assigned IPs, we discover all containers and their assigned IPs
	// as per the IPAMD checkpoint file, and cross-verify with the IPs assigned per the CRI.
	checkpointData, err := ipamd.GetCheckpoint()
	if err != nil {
		if os.IsNotExist(err) {
			// Skip this check if the file doesn't exist
			return nil
		}
		return err
	}
	if m.ctrdRuntimeService == nil {
		m.ctrdRuntimeService, err = criclient.NewRemoteRuntimeService(context.Background(), config.CRIEndpoint, 5*time.Second, nil, false)
		if err != nil {
			return err
		}
	}
	for _, entry := range checkpointData.Allocations {
		if _, ok, _ := m.criIPCache.GetByKey(entry.ContainerID); !ok {
			resp, err := m.ctrdRuntimeService.PodSandboxStatus(context.Background(), entry.ContainerID, false)
			if err != nil {
				// If the CRI is down, or if the container doesn't exist in the CRI, skip this check.
				m.log.Info("failed to get pod sandbox status", "containerId", entry.ContainerID)
				continue
			} else {
				// cache responses from CRI, since each container will always be associated with the same IP for its lifetime
				m.criIPCache.Add(criIPDetails{
					ip:          resp.Status.Network.Ip,
					containerId: entry.ContainerID,
					name:        resp.Status.Metadata.Name,
					namespace:   resp.Status.Metadata.Namespace,
				})
			}
		}
		cacheEntry, exists, err := m.criIPCache.GetByKey(entry.ContainerID)
		if err != nil {
			return err
		}
		if !exists {
			m.log.Info("cache entry expired", "containerId", entry.ContainerID)
			continue
		}
		criDetails := cacheEntry.(criIPDetails)
		if !(criDetails.ip == entry.IPv4 || criDetails.ip == entry.IPv6) {
			return m.manager.Notify(context.Background(),
				reasons.IPAMDInconsistentState.
					Builder().
					Message(fmt.Sprintf("Internal IPAMD state has conflicting IP addresses for pod %s/%s", criDetails.namespace, criDetails.name)).
					Build(),
			)
		}
	}
	return nil
}

// ~~~~ interfaces ~~~~

func (m *NetworkingMonitor) handleInterfaces() error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	return m.checkInterfaces(interfaces)
}

func (m *NetworkingMonitor) checkInterfaces(interfaces []net.Interface) error {
	hasLoopback := false
	for _, intf := range interfaces {
		m.log.Info("Checking interface", "interface", intf.Name)
		// ignores things like docker0 for now.
		// NetworkingReady         False   Tue, 11 Mar 2025 14:47:30 +0000   Fri, 07 Mar 2025 21:27:30 +0000   InterfaceNotRunning          Interface "docker0" is not running
		if strings.HasPrefix(intf.Name, "docker") {
			continue
		}
		if net.FlagLoopback&intf.Flags != 0 {
			hasLoopback = true
		} else if net.FlagMulticast&intf.Flags == 0 || net.FlagBroadcast&intf.Flags == 0 {
			// Intended as a catch-all for dummy interfaces based on a pattern observed with
			// nodelocaldns and kube-proxy when using IPVS mode, but not a hard rule
			continue
		}

		// Operators can configure regexps to exclude known non-node-networking
		// interfaces (e.g. Mellanox/NVIDIA IPoIB interfaces such as ibp115s0f0)
		// that may legitimately remain down or lack an IP address. Skip the
		// InterfaceNotUp / InterfaceNotRunning checks for these.
		if m.isInterfaceExcluded(intf.Name) {
			m.log.V(1).Info("skipping interface checks due to excludedInterfaceNameRegexps configuration", "interface", intf.Name)
			continue
		}

		if slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) && !isAutoModeMonitoredInterface(intf.Name) {
			m.log.V(1).Info("skipping interface checks for interface not managed by EKS Auto Mode", "interface", intf.Name)
			continue
		}

		obj, ok, _ := m.interfaceCache.GetByKey(intf.Name)
		defer m.interfaceCache.Add(intf)
		if !ok {
			continue
		}
		prevIntf := obj.(net.Interface)

		// only emit a fatal notification if the same issue is seen in adjacent monitor periods

		if interfaceHasConsistentIssue(net.FlagUp, prevIntf, intf) {
			return m.manager.Notify(context.TODO(),
				reasons.InterfaceNotUp.
					Builder().
					Message(fmt.Sprintf("Interface Name: %q, MAC: %q is not up", intf.Name, intf.HardwareAddr.String())).
					Build(),
			)
		}
		if interfaceHasConsistentIssue(net.FlagRunning, prevIntf, intf) {
			return m.manager.Notify(context.TODO(),
				reasons.InterfaceNotRunning.
					Builder().
					Message(fmt.Sprintf("Interface Name: %q, MAC: %q is not up", intf.Name, intf.HardwareAddr.String())).
					Build(),
			)
		}
	}
	if !hasLoopback {
		return m.manager.Notify(context.TODO(),
			reasons.MissingLoopbackInterface.
				Builder().
				Message("The loopback interface is missing from this instance. Without it, many services which depend on local connectivity will fail").
				Build(),
		)
	}
	return nil
}

func interfaceHasConsistentIssue(f net.Flags, pre net.Interface, cur net.Interface) bool {
	return cur.Flags&f == 0 && pre.Flags&f == 0
}

// ~~~~ ethtool ~~~~

// ENA driver metrics: https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/monitoring-network-performance-ena.html#network-performance-metrics
const (
	BandwidthInExceeded  = "bw_in_allowance_exceeded"
	BandwidthOutExceeded = "bw_out_allowance_exceeded"
	ConntrackExceeded    = "conntrack_allowance_exceeded"
	LinkLocalExceeded    = "linklocal_allowance_exceeded"
	PPSExceeded          = "pps_allowance_exceeded"
)

// enaResetStats are the ENA driver counters that only increase when the driver
// resets an interface, or fails to (reset_fail). The amzn-drivers ena driver
// increments total_resets on every reset, together with one counter for the
// reason, such as missing_tx_cmpl when tx completions are lost or wd_expired
// when the device misses its keep-alive. The reason counters are watched as
// well so the report says why the interface was reset.
//
// The ena driver in the upstream kernel only has tx_timeout, wd_expired and
// reset_fail, so on that driver resets for other reasons, such as lost tx
// completions, are not visible here.
//
// interface_down is left out because it also counts administrative link downs.
var enaResetStats = []string{
	"total_resets",
	"reset_fail",
	"tx_timeout",
	// reset reasons, from resets_to_stats_offset_map in the amzn-drivers ena driver.
	"wd_expired",
	"admin_to",
	"missing_tx_cmpl",
	"bad_rx_req_id",
	"bad_tx_req_id",
	"bad_rx_desc_num",
	"invalid_state",
	"os_netdev_wd",
	"missing_intr",
	"suspected_poll_starvation",
	"rx_desc_malformed",
	"tx_desc_malformed",
	"missing_admin_interrupt",
	"device_request_reset",
	"missing_first_intr",
}

// enaDriverName is the name of the ENA kernel driver, as it appears in the
// sysfs driver link of an ENA interface.
const enaDriverName = "ena"

// enaResetReNotifyInterval is how often the ENADriverReset Warning may be
// reported for an interface, separately from the allowance-exceeded Warnings.
// Every NMA Warning on a node shares one client-go spam-filter bucket, so
// reporting every tick would crowd out other Warning events.
const enaResetReNotifyInterval = 30 * time.Minute

type ethtoolMonitor struct {
	statExceededCache map[compoundStatKey]*statTracker
	// notified rate-limits the allowance-exceeded Warnings per interface. It
	// only holds interfaces that have sent a Warning.
	notified map[string]*renotify.Tracker[struct{}]
	// enaResetReported is the value of each ENA reset counter as of the last
	// ENADriverReset report, or the first reading, keyed by interface and stat.
	enaResetReported map[compoundStatKey]int
	// enaResetNotified rate-limits the ENADriverReset Warning per interface,
	// separately from the allowance-exceeded Warnings so a frequent allowance
	// spike cannot hold back a reset.
	enaResetNotified map[string]*renotify.Tracker[struct{}]
	// interfaceDriver returns the kernel driver bound to an interface, or ""
	// and the read error when it has none.
	interfaceDriver func(interfaceName string) (string, error)
	// driverLookupLogged records the interfaces whose skipped ENA reset check
	// has been logged, so each is logged only once.
	driverLookupLogged map[string]bool
	log                logr.Logger
	manager            monitor.Manager
	now                func() time.Time
}

type statTracker struct {
	recorded    int
	rateLimiter *rate.Limiter
}

var statReasons = map[string]reasons.ReasonMeta{
	BandwidthInExceeded:  reasons.BandwidthInExceeded,
	BandwidthOutExceeded: reasons.BandwidthOutExceeded,
	ConntrackExceeded:    reasons.ConntrackExceeded,
	LinkLocalExceeded:    reasons.LinkLocalExceeded,
	PPSExceeded:          reasons.PPSExceeded,
}

var statLimiterConstructors = map[string]func() *rate.Limiter{
	BandwidthInExceeded:  func() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 180) },
	BandwidthOutExceeded: func() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 100) },
	ConntrackExceeded:    func() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 100) },
	LinkLocalExceeded:    func() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 100) },
	PPSExceeded:          func() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 320) },
}

type compoundStatKey string

// maps are first keyed by interface name and then important NIC stat
func makeCompoundStatKey(interfaceName, statName string) compoundStatKey {
	return compoundStatKey(interfaceName + "-" + statName)
}

func makeEthtoolMonitor(manager monitor.Manager) *ethtoolMonitor {
	return &ethtoolMonitor{
		manager:            manager,
		statExceededCache:  make(map[compoundStatKey]*statTracker),
		notified:           make(map[string]*renotify.Tracker[struct{}]),
		enaResetReported:   make(map[compoundStatKey]int),
		enaResetNotified:   make(map[string]*renotify.Tracker[struct{}]),
		interfaceDriver:    sysfsInterfaceDriver,
		driverLookupLogged: make(map[string]bool),
		log:                logr.Discard(),
		now:                time.Now,
	}
}

// sysfsInterfaceDriver returns the kernel driver bound to the device behind
// interfaceName. It returns "" and the read error when there is none: the
// error satisfies os.IsNotExist for interfaces without a device, such as lo or
// veths.
// https://www.kernel.org/doc/Documentation/ABI/testing/sysfs-class-net
func sysfsInterfaceDriver(interfaceName string) (string, error) {
	driver, err := os.Readlink(config.ToHostPath(filepath.Join("/sys/class/net", interfaceName, "device", "driver")))
	if err != nil {
		return "", err
	}
	return filepath.Base(driver), nil
}

// logSkippedENAInterface logs, once per interface, an ENA reset check that was
// skipped for a reason other than the interface having no device. Interfaces
// such as lo and veths have no device link and no ENA stats, so they are not
// logged; a read error other than a missing link, or an interface that reports
// ENA-only stats without an ena driver, points at a problem reading sysfs.
func (m *ethtoolMonitor) logSkippedENAInterface(interfaceName, driver string, err error, stats map[string]int) {
	if m.driverLookupLogged[interfaceName] {
		return
	}
	_, hasENAStats := stats[BandwidthInExceeded]
	switch {
	case err != nil && !os.IsNotExist(err):
		m.log.Info("skipping the ENA reset check, failed to read the interface driver", "interface", interfaceName, "error", err)
	case hasENAStats:
		m.log.Info("skipping the ENA reset check, the interface reports ENA stats but is not bound to the ena driver", "interface", interfaceName, "driver", driver, "error", err)
	default:
		return
	}
	m.driverLookupLogged[interfaceName] = true
}

// ethtoolStatsReader returns ethtool stats keyed by interface name. A non-nil
// error may accompany partial results for the interfaces that succeeded.
type ethtoolStatsReader func() (map[string]map[string]int, error)

// ethtoolTickHandler returns the periodic handler that runs the ethtool check
// on each tick. The monitor is created once so its stat cache and rate
// limiters persist across ticks; otherwise every reading looks like the first
// and allowance-exceeded spikes are never detected.
func ethtoolTickHandler(mgr monitor.Manager, log logr.Logger, readStats ethtoolStatsReader) func(time.Time) error {
	m := makeEthtoolMonitor(mgr)
	m.log = log
	return func(time.Time) error { return m.handleEthtool(readStats) }
}

func (m *ethtoolMonitor) handleEthtool(readStats ethtoolStatsReader) error {
	statsByInterface, merr := readStats()
	for interfaceName, stats := range statsByInterface {
		merr = errors.Join(merr, m.checkEthtool(interfaceName, stats), m.checkENAResets(interfaceName, stats))
	}
	return merr
}

// readEthtoolStats runs `ethtool -S` on every host interface.
func readEthtoolStats() (_ map[string]map[string]int, merr error) {
	netInterfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	statsByInterface := make(map[string]map[string]int, len(netInterfaces))
	for _, netInterface := range netInterfaces {
		ethtoolCmd := []string{"ethtool", "-S", netInterface.Name}
		ethtoolOut, err := osext.NewExec(config.HostRoot()).Command(ethtoolCmd[0], ethtoolCmd[1:]...).CombinedOutput()
		if err != nil {
			// its ok for this to fail with exit code 94, which happens on an
			// interface with no stats like the loopback interface.
			if exitError, ok := err.(*exec.ExitError); !ok || exitError.ExitCode() != 94 {
				merr = errors.Join(merr, fmt.Errorf("failed command %q: %w", ethtoolCmd, err))
				continue
			}
		}
		stats, err := parseEthtool(ethtoolOut)
		if err != nil {
			merr = errors.Join(merr, err)
			continue
		}
		statsByInterface[netInterface.Name] = stats
	}
	return statsByInterface, merr
}

// checkEthtool checks whether the allowance exceeded metrics from ethtool are
// breached at an unhealthy rate.
// Warnings are reported at most once per reasons.AllowanceExceededReNotifyInterval for
// each interface; all stats exceeded on the reporting tick are included.
func (m *ethtoolMonitor) checkEthtool(interfaceName string, stats map[string]int) (merr error) {
	now := m.now()
	// an interface without a tracker has never fired a Warning, so it may
	// notify right away. trackers are only created once a Warning is sent.
	tracker, tracked := m.notified[interfaceName]
	shouldNotify, sent := !tracked || tracker.ShouldNotify(struct{}{}, now), false
	for statKey, rateLimiterConstructor := range statLimiterConstructors {
		if statValue, ok := stats[statKey]; ok {
			cacheKey := makeCompoundStatKey(interfaceName, statKey)
			if statCache, ok := m.statExceededCache[cacheKey]; ok {
				// we want to detect when these metrics could be responsible for issues on the
				// node. reporting when they increase or are non-zero gets pretty noisy and
				// doesn't directly indicate any issues. instead, the approach here is to only
				// emit the event when there is a noticeable spike in the exceeded stats.
				if exceededCntDelta := statValue - statCache.recorded; !statCache.rateLimiter.AllowN(now, exceededCntDelta) && shouldNotify {
					if err := m.manager.Notify(context.TODO(),
						statReasons[statKey].
							Builder().
							Message(fmt.Sprintf("%s increased on interface %q from %d to %d", statKey, interfaceName, statCache.recorded, statValue)).
							Severity(monitor.SeverityWarning).
							Build(),
					); err != nil {
						merr = errors.Join(merr, err)
					} else {
						sent = true
					}
				}
				statCache.recorded = statValue
			} else {
				// if we're seeing this for the first time, populate the map
				// with a new entry but don't process the value. this prevents
				// reporting a spike when the agent is deployed to a long
				// running node.
				statCacheEntry := statTracker{
					recorded:    statValue,
					rateLimiter: rateLimiterConstructor(),
				}
				m.statExceededCache[cacheKey] = &statCacheEntry
			}
		}
	}
	// only record a sent notification so a failed Notify is retried next tick.
	if sent {
		if !tracked {
			tracker = renotify.New[struct{}](reasons.AllowanceExceededReNotifyInterval)
			m.notified[interfaceName] = tracker
		}
		tracker.Notified(struct{}{}, now)
	}
	return merr
}

// checkENAResets reports ENADriverReset when an ENA reset counter has
// increased since it was last reported, meaning the driver reset the interface
// or failed to. Any increase is reported, since a healthy interface never
// resets. Only interfaces bound to the ena driver are checked.
//
// The first reading of a counter is only recorded, so resets from before the
// agent started are not reported. The recorded values are kept in memory only,
// so after the agent restarts the first reading is a new baseline and resets
// while the agent was down are not reported either. This is intended: it keeps
// every agent deploy or restart from reporting resets that are long over.
// A counter's recorded value only moves past
// an increase once that increase is reported, so resets held back by the
// re-notify interval, or by a failed Notify, are included in the next report
// rather than dropped. A counter that goes down, as when the driver reloads,
// is recorded as the new starting point.
func (m *ethtoolMonitor) checkENAResets(interfaceName string, stats map[string]int) error {
	if driver, err := m.interfaceDriver(interfaceName); driver != enaDriverName {
		m.logSkippedENAInterface(interfaceName, driver, err, stats)
		return nil
	}
	type increase struct {
		key   compoundStatKey
		value int
	}
	var increases []increase
	var details []string
	for _, stat := range enaResetStats {
		value, ok := stats[stat]
		if !ok {
			continue
		}
		key := makeCompoundStatKey(interfaceName, stat)
		if prev, seen := m.enaResetReported[key]; seen && value > prev {
			increases = append(increases, increase{key: key, value: value})
			details = append(details, fmt.Sprintf("%s increased from %d to %d", stat, prev, value))
			continue
		}
		m.enaResetReported[key] = value
	}
	if len(increases) == 0 {
		return nil
	}
	now := m.now()
	tracker, ok := m.enaResetNotified[interfaceName]
	if !ok {
		tracker = renotify.New[struct{}](enaResetReNotifyInterval)
		m.enaResetNotified[interfaceName] = tracker
	}
	if !tracker.ShouldNotify(struct{}{}, now) {
		return nil
	}
	if err := m.manager.Notify(context.TODO(),
		reasons.ENADriverReset.
			Builder().
			Message(fmt.Sprintf("ENA driver reset on interface %q: %s", interfaceName, strings.Join(details, ", "))).
			Build(),
	); err != nil {
		return err
	}
	tracker.Notified(struct{}{}, now)
	for _, inc := range increases {
		m.enaResetReported[inc.key] = inc.value
	}
	return nil
}

func parseEthtool(ethtoolOut []byte) (map[string]int, error) {
	// Input looks like any of the following:
	// ---
	// no stats available
	// ---
	// NIC statistics:
	//      total_resets: 0
	//      reset_fail: 0
	stats := make(map[string]int)
	ethtoolLines := strings.Split(string(ethtoolOut), "\n")
	for _, line := range ethtoolLines[1:] {
		if fields := strings.Split(line, ":"); len(fields) == 2 {
			if val, err := strconv.Atoi(strings.TrimSpace(fields[1])); err == nil {
				stats[strings.TrimSpace(fields[0])] = val
			}
		}
	}
	return stats, nil
}

// ~~~~ sysctl ~~~~

func (m *NetworkingMonitor) handleNetworkSysctl() error {
	ipForward, err := osext.ParseSysctl("net.ipv4.ip_forward", func(b []byte) (int, error) { return strconv.Atoi(string(b)) })
	if err != nil {
		return err
	}
	return m.checkNetworkSysctl(*ipForward)
}

// checkNetworkSysctl validates whether the current sysctl parameters are
// configured to work correctly with kubernetes.
func (m *NetworkingMonitor) checkNetworkSysctl(ipForward int) (merr error) {
	if ipForward != 1 {
		merr = errors.Join(merr, m.manager.Notify(context.TODO(),
			reasons.NetworkSysctl.
				Builder().
				Message(fmt.Sprintf("A network related sysctl parameter may be misconfigured")).
				Build(),
		))
	}
	return nil
}

// ~~~~ ip rules/routes ~~~~

const (
	IPv4 = iota
	IPv6
)

type ipMetadata struct {
	primary bool
}

// ipState is one observation of the IPs ipamd has assigned to containers and the node's
// ip rules and routes.
type ipState struct {
	mode   int
	meta   map[string]*ipMetadata
	rules  []string
	routes []string
}

func (m *NetworkingMonitor) handleIPRulesAndRoutes(ctx context.Context) error {
	if slices.Contains(m.runtimeContext.Tags(), config.Hybrid) {
		// Hybrid nodes do not have ipamd
		return nil
	}

	// IP rules/routes checks are VPC CNI-specific; skip if it's not installed.
	if !slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) {
		if _, isInstalled, err := m.isVPCCNIInstalled(); err != nil {
			return fmt.Errorf("failed to check if the VPC CNI is installed: %w", err)
		} else if !isInstalled {
			return nil
		}
	}

	state, err := m.getIPState()
	if err != nil || state == nil {
		return err
	}
	issues, err := findIPRuleAndRouteIssues(state.mode, state.meta, state.rules, state.routes)
	if err != nil || len(issues) == 0 {
		return err
	}

	// Something looked missing. Pods that were starting during the first observation may simply
	// not have had their rule/route written yet, so observe again and only report issues that are
	// still present (for IPs that are still assigned).
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(m.ipRulesRecheckDelay):
	}
	state, err = m.getIPState()
	if err == nil && state != nil {
		var again []ipRuleRouteIssue
		again, err = findIPRuleAndRouteIssues(state.mode, state.meta, state.rules, state.routes)
		if err == nil {
			return m.notifyIPRuleAndRouteIssues(reportableIPRuleAndRouteIssues(intersectIPRuleAndRouteIssues(issues, again)))
		}
	}
	if err != nil {
		// The recheck could not be done; fall back to reporting the first observation.
		return errors.Join(err, m.notifyIPRuleAndRouteIssues(reportableIPRuleAndRouteIssues(issues)))
	}
	// state == nil: no addresses are assigned any more, so nothing is missing.
	return nil
}

// readIPState reads the current ipamd assignments and the node's ip rules and routes. It returns
// a nil state when there are no assigned addresses to validate.
func (m *NetworkingMonitor) readIPState() (*ipState, error) {
	enis, err := ipamd.GetEndpoint(ipamd.EndpointEnis)
	if err != nil {
		return nil, err
	}
	rules, err := toolexec.GetRules()
	if err != nil {
		return nil, err
	}
	routes, err := toolexec.GetRoutes()
	if err != nil {
		return nil, err
	}

	// holds metadata about the ip address
	ipMeta := make(map[string]*ipMetadata)

	for _, eni := range enis.ENIs {
		for _, cidr := range eni.AvailableIPv4Cidrs {
			for _, addr := range cidr.IPAddresses {
				if addr.IPAMKey.ContainerID == "" || addr.IPAMKey.IfName == "" || addr.IPAMKey.NetworkName == "" {
					// if the IPAM data is not populated we dont need to track
					// this address or perform validations.
					continue
				}
				if _, ok := ipMeta[addr.Address]; !ok {
					ipMeta[addr.Address] = &ipMetadata{
						primary: eni.IsPrimary,
					}
				}
			}
		}
	}

	if len(ipMeta) == 0 {
		// exit early if there are no allocations to work with
		return nil, nil
	}

	// derive the ip mode using the first ip from the list.
	ipMode := IPv4
	for ip := range ipMeta {
		if net.ParseIP(ip).To4() == nil {
			ipMode = IPv6
		}
		break
	}

	return &ipState{mode: ipMode, meta: ipMeta, rules: rules, routes: routes}, nil
}

// ipRuleRouteIssue is one MissingIPRules/MissingIPRoutes/MissingDefaultRoutes finding. key
// identifies the same finding across observations; ip is set for rule and route findings.
type ipRuleRouteIssue struct {
	key       string
	ip        string
	condition monitor.Condition
}

// checkIPRulesAndRoutes reports the issues of a single observation, without a recheck. It is
// the single-observation path used by the unit tests.
func (m *NetworkingMonitor) checkIPRulesAndRoutes(ipMode int, ipMeta map[string]*ipMetadata, rules []string, routes []string) error {
	issues, err := findIPRuleAndRouteIssues(ipMode, ipMeta, rules, routes)
	if err != nil {
		return err
	}
	return m.notifyIPRuleAndRouteIssues(reportableIPRuleAndRouteIssues(issues))
}

// reportableIPRuleAndRouteIssues reports at most one issue per pod IP: a missing rule takes
// precedence over a missing route for the same IP.
func reportableIPRuleAndRouteIssues(issues []ipRuleRouteIssue) []ipRuleRouteIssue {
	missingRule := map[string]bool{}
	for _, issue := range issues {
		if issue.key == "rule/"+issue.ip {
			missingRule[issue.ip] = true
		}
	}
	var out []ipRuleRouteIssue
	for _, issue := range issues {
		if issue.key == "route/"+issue.ip && missingRule[issue.ip] {
			continue
		}
		out = append(out, issue)
	}
	return out
}

func (m *NetworkingMonitor) notifyIPRuleAndRouteIssues(issues []ipRuleRouteIssue) (merr error) {
	for _, issue := range issues {
		merr = errors.Join(merr, m.manager.Notify(context.TODO(), issue.condition))
	}
	return merr
}

// intersectIPRuleAndRouteIssues keeps the issues of the second observation that were also present
// in the first.
func intersectIPRuleAndRouteIssues(first, second []ipRuleRouteIssue) []ipRuleRouteIssue {
	seen := make(map[string]struct{}, len(first))
	for _, issue := range first {
		seen[issue.key] = struct{}{}
	}
	var out []ipRuleRouteIssue
	for _, issue := range second {
		if _, ok := seen[issue.key]; ok {
			out = append(out, issue)
		}
	}
	return out
}

// findIPRuleAndRouteIssues returns every finding of a single observation, with a missing rule and
// a missing route for the same IP as separate findings, so that each can be matched across
// observations. Use reportableIPRuleAndRouteIssues before notifying.
func findIPRuleAndRouteIssues(ipMode int, ipMeta map[string]*ipMetadata, rules []string, routes []string) (issues []ipRuleRouteIssue, err error) {
	type ipData struct {
		ipRuleExistsErr  error
		ipRouteExistsErr error
	}
	type tableData struct {
		defaultRouteExistsErr error
	}

	tables := map[string]*tableData{}
	ips := map[string]*ipData{}

	// populate the ip data with the known ips.
	for ip := range ipMeta {
		// NOTE: <dev> cannot be substituted because IPAMD only carries
		// information about the ENI ID, which is not the same as the interface
		// name from a tool like `ip addr`.
		switch ipMode {
		case IPv4:
			ips[ip] = &ipData{
				ipRuleExistsErr:  fmt.Errorf("Expected entry like `from all to %s lookup main`", ip),
				ipRouteExistsErr: fmt.Errorf("Expected entry like `%s dev <dev> scope link`", ip),
			}
		case IPv6:
			ips[ip] = &ipData{
				ipRuleExistsErr:  fmt.Errorf("Expected entry like `from all to %s lookup main`", ip),
				ipRouteExistsErr: fmt.Errorf("Expected entry like `%s dev <dev> metric 1024 pref medium`", ip),
			}
		default:
			return nil, fmt.Errorf("invalid ip mode")
		}
	}

	// ~ parse ip rules ~
	// this takes priority because it is where we discover the table names.

	// 512 and 1536 are the priorities assigned to these corresponding ip rules.
	// 512 will always be for pods on primary ENI and 1536 will always be for
	// pods on secondary ENIs.
	primaryEniRuleRegex := regexp.MustCompile(`512:\s+from all to (.+) lookup main`)
	secondaryEniRuleRegex := regexp.MustCompile(`1536:\s+from (.+) lookup (.+)`)

	for _, rule := range rules {
		if matches := primaryEniRuleRegex.FindStringSubmatch(rule); len(matches) >= 2 {
			ip := matches[1]
			if meta, ok := ips[ip]; ok {
				meta.ipRuleExistsErr = nil
			}
		} else if matches := secondaryEniRuleRegex.FindStringSubmatch(rule); len(matches) >= 3 {
			ip, table := matches[1], matches[2]
			if meta, ok := ips[ip]; ok {
				meta.ipRuleExistsErr = nil
			}
			// we only care about tracking default routes for secondary enis
			if _, ok := tables[table]; !ok {
				tables[table] = &tableData{
					defaultRouteExistsErr: fmt.Errorf("Expected entry like `default via <gateway-ip> dev <dev> table %s`", table),
				}
			}
		}
	}

	// ~ parse ip routes ~

	// Parse for either `<pod ip ipv4> dev enia2d278c49cc scope link` or `<pod ip ipv6> dev eni6f27e6b0279 metric 1024 pref medium`
	podIpIpv4 := regexp.MustCompile(`(.+) dev .+ scope link`)
	podIpIpv6 := regexp.MustCompile(`(.+) dev .+ metric 1024 pref medium`)
	// Parse for `default via <ip> dev eth1 table <table id>`
	defaultRouteRegex := regexp.MustCompile(`default via .+ dev .+ table (\w+)`)

	for _, route := range routes {
		switch ipMode {
		case IPv4:
			if matches := podIpIpv4.FindStringSubmatch(route); len(matches) >= 2 {
				ip := matches[1]
				if meta, ok := ips[ip]; ok {
					meta.ipRouteExistsErr = nil
				}
			}
			// default routes only apply in IPv4
			if matches := defaultRouteRegex.FindStringSubmatch(route); len(matches) >= 2 {
				tableName := matches[1]
				if table, ok := tables[tableName]; ok {
					table.defaultRouteExistsErr = nil
				}
			}
		case IPv6:
			if matches := podIpIpv6.FindStringSubmatch(route); len(matches) >= 2 {
				ip := matches[1]
				if meta, ok := ips[ip]; ok {
					meta.ipRouteExistsErr = nil
				}
			}
		default:
			return nil, fmt.Errorf("invalid ip mode")
		}
	}

	// ~ evaluate the results of the ips ~

	for ip, data := range ips {
		var prefix string
		if meta, ok := ipMeta[ip]; ok && meta.primary {
			prefix = "secondary "
		}
		if data.ipRuleExistsErr != nil {
			issues = append(issues, ipRuleRouteIssue{
				key: "rule/" + ip,
				ip:  ip,
				condition: reasons.MissingIPRules.
					Builder().
					Message(fmt.Sprintf("Pod IP %s is missing %srules: %s", ip, prefix, data.ipRuleExistsErr)).
					Build(),
			})
		}
		if data.ipRouteExistsErr != nil {
			issues = append(issues, ipRuleRouteIssue{
				key: "route/" + ip,
				ip:  ip,
				condition: reasons.MissingIPRoutes.
					Builder().
					Message(fmt.Sprintf("Pod IP %s is missing %sroutes: %s", ip, prefix, data.ipRouteExistsErr)).
					Build(),
			})
		}
	}

	// ~ evaluate the results of the table queries ~

	for tableName, table := range tables {
		if table.defaultRouteExistsErr != nil {
			issues = append(issues, ipRuleRouteIssue{
				key: "table/" + tableName,
				condition: reasons.MissingDefaultRoutes.
					Builder().
					Message(fmt.Sprintf("Missing default route rules for table %s: %s", tableName, table.defaultRouteExistsErr)).
					Build(),
			})
		}
	}

	return issues, nil
}

// ~~~~ ip tables ~~~~

func (m *NetworkingMonitor) handleIPTables() (merr error) {
	// parses output from iptables-save in order to assemble a list of the rules
	// which are allowing/denying packets to the instance.
	var rules []iptables.IPTablesRule
	for _, cmd := range []string{"iptables-save", "ip6tables-save"} {
		out, err := osext.NewExec(config.HostRoot()).Command(cmd).CombinedOutput()
		if err != nil {
			merr = errors.Join(merr, fmt.Errorf("failed command %q: %w", cmd, err))
			continue
		}
		var currentTable string
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "*") {
				currentTable = strings.TrimSpace(line[1:])
				continue
			}
			// only look at rule lines
			if !strings.HasPrefix(line, "-A") {
				continue
			}
			if rule, err := iptables.ParseIPTablesRule(line); err != nil {
				merr = errors.Join(merr, err)
			} else {
				rule.IptablesTable = currentTable
				rules = append(rules, *rule)
			}
		}
	}
	return errors.Join(merr,
		m.checkIPTables(rules),
	)
}

func (m *NetworkingMonitor) checkIPTables(rules []iptables.IPTablesRule) (merr error) {
	checkRejectRule := func(rule iptables.IPTablesRule) error {
		// detects whenever there is a REJECT rule in iptables which is not
		// expected. These can cause traffic to incorrectly be blocked, and are
		// often part of some security-related third-party agent.
		if rule.IsReject() && !rule.IsExpectedRejectRule(m.allowedIPTablesChains) {
			merr = errors.Join(merr, m.manager.Notify(context.TODO(),
				reasons.UnexpectedRejectRule.
					Builder().
					Message(fmt.Sprintf("Found an unexpected iptables reject rule: %q", rule.String())).
					Build(),
			))
		}
		return nil
	}

	checkPortConflict := func(rule iptables.IPTablesRule) error {
		// checks for when iptables rules are clobbering known ports on the
		// host, which has happenned in the past where the api server could not
		// reach kubelet's endpoint.
		knownPorts := map[int]string{
			10250: "kubelet",
		}
		// skip rules without dports
		if rule.DestinationPort == "" {
			return nil
		}
		dport, err := strconv.Atoi(rule.DestinationPort)
		if err != nil {
			return fmt.Errorf("parsing dport, %w", err)
		}
		if _, ok := knownPorts[dport]; ok && rule.Jump == "DNAT" {
			merr = errors.Join(merr, m.manager.Notify(context.TODO(),
				reasons.PortConflict.
					Builder().
					Message(fmt.Sprintf("Potential iptables rule conflict on port %s", rule.DestinationPort)).
					Build(),
			))
		}
		return nil
	}

	for _, rule := range rules {
		merr = errors.Join(merr,
			checkPortConflict(rule),
		)
		if !slices.Contains(m.runtimeContext.Tags(), config.Hybrid) {
			// check reject rule if it is not hybrid node
			// customer manages hybrid node, thus can have customized reject rules
			merr = errors.Join(merr,
				checkRejectRule(rule),
			)
		}
	}
	return merr
}

// ~~~~ EFA devices (EFADriverNotLoaded, EFARailCountMismatch) ~~~~

// efaReNotifyInterval is how often an unchanged EFA device Warning may be
// reported. The device counts rarely change after boot, and every NMA Warning
// on a node shares one client-go spam-filter bucket.
const efaReNotifyInterval = 30 * time.Minute

// efaRailCountMismatchChecks is how many consecutive checks must find fewer
// available EFA devices than attached ones before EFARailCountMismatch is
// reported, so a link that goes down briefly is not reported.
const efaRailCountMismatchChecks = 3

// efaDriverNotLoadedWindow is how long no attached EFA device may be bound to
// the efa driver before EFADriverNotLoaded is reported. A node in this state
// has no working EFA but stays schedulable, so on Auto Mode it is reported as
// a Fatal condition so node repair can act on it. The EFA device is present
// but the driver did not bind, which a reboot usually clears, so the intended
// repair is a reboot. Until node repair has a Reboot rule for this reason,
// NetworkingReady's default replaces the node.
// Other nodes may run an AMI without the efa driver, where repair would not
// help, so they get a Warning instead.
const efaDriverNotLoadedWindow = 15 * time.Minute

func (m *NetworkingMonitor) handleEFADevices(ctx context.Context, now time.Time) error {
	if slices.Contains(m.runtimeContext.Tags(), config.Hybrid) {
		// EFA is only available on EC2 instances.
		return nil
	}
	pciDevices, err := efa.CountEFAPCIDevices()
	if err != nil {
		return fmt.Errorf("failed to count EFA PCI devices: %w", err)
	}
	activeCount, err := efa.CountActiveEFADevices()
	if err != nil {
		return fmt.Errorf("failed to count active EFA devices: %w", err)
	}
	return m.checkEFADevices(ctx, pciDevices, activeCount, now)
}

// checkEFADevices compares the EFA devices attached to the instance, which are
// visible on the PCI bus whether or not the efa driver loads, against the ones
// that are bound to the efa driver and have an active link.
func (m *NetworkingMonitor) checkEFADevices(ctx context.Context, pciDevices efa.EFAPCIDevices, activeCount int, now time.Time) error {
	// no EFA PCI devices means the instance was launched without EFA, which is
	// a valid configuration even on EFA-capable instance types.
	if pciDevices.Attached == 0 {
		m.resetEFARailCount()
		return m.resetEFADriverNotLoaded(ctx)
	}
	if pciDevices.Bound == 0 {
		m.resetEFARailCount()
		return m.checkEFADriverNotLoaded(ctx, pciDevices.Attached, now)
	}
	if err := m.resetEFADriverNotLoaded(ctx); err != nil {
		return err
	}
	available := min(pciDevices.Bound, activeCount)
	if available >= pciDevices.Attached {
		m.resetEFARailCount()
		return nil
	}
	m.efaRailCountDegradedChecks++
	if m.efaRailCountDegradedChecks < efaRailCountMismatchChecks {
		return nil
	}
	return notifyEFADevices(ctx, m.manager, m.efaRailCountNotified, efaRailCount{available: available, attached: pciDevices.Attached}, now,
		reasons.EFARailCountMismatch.
			Builder().
			Message(fmt.Sprintf("Only %d of %d attached EFA devices are available", available, pciDevices.Attached)).
			Build(),
	)
}

// checkEFADriverNotLoaded reports EFADriverNotLoaded once no attached EFA
// device has been bound to the efa driver for efaDriverNotLoadedWindow.
func (m *NetworkingMonitor) checkEFADriverNotLoaded(ctx context.Context, attached int, now time.Time) error {
	if m.efaDriverNotLoadedSince.IsZero() {
		m.efaDriverNotLoadedSince = now
	}
	if now.Sub(m.efaDriverNotLoadedSince) < efaDriverNotLoadedWindow {
		return nil
	}
	builder := reasons.EFADriverNotLoaded.
		Builder().
		Message(fmt.Sprintf("Found %d attached EFA devices, but none have been bound to the efa driver for %s", attached, efaDriverNotLoadedWindow))
	if !slices.Contains(m.runtimeContext.Tags(), config.EKSAuto) {
		return notifyEFADevices(ctx, m.manager, m.efaDriverNotified, attached, now, builder.Severity(monitor.SeverityWarning).Build())
	}
	if err := m.manager.Notify(ctx, builder.Build()); err != nil {
		return err
	}
	m.efaDriverNotLoadedReported = true
	return nil
}

// resetEFADriverNotLoaded clears the EFADriverNotLoaded state once an EFA
// device is bound to the efa driver, resolving the condition if it was set.
func (m *NetworkingMonitor) resetEFADriverNotLoaded(ctx context.Context) error {
	m.efaDriverNotLoadedSince = time.Time{}
	m.efaDriverNotified.Reset()
	if !m.efaDriverNotLoadedReported {
		return nil
	}
	if err := m.manager.Notify(ctx, monitor.Condition{
		Reason:   reasons.EFADriverNotLoaded.Template(),
		Message:  "An attached EFA device is bound to the efa driver again",
		Severity: monitor.SeverityFatal,
		Resolved: true,
	}); err != nil {
		return err
	}
	m.efaDriverNotLoadedReported = false
	return nil
}

// resetEFARailCount clears the EFARailCountMismatch state once there is no
// mismatch to report.
func (m *NetworkingMonitor) resetEFARailCount() {
	m.efaRailCountDegradedChecks = 0
	m.efaRailCountNotified.Reset()
}

// efaRailCount is the state reported by EFARailCountMismatch.
type efaRailCount struct {
	available, attached int
}

// notifyEFADevices sends condition unless tracker has recently reported key.
func notifyEFADevices[K comparable](ctx context.Context, manager monitor.Manager, tracker *renotify.Tracker[K], key K, now time.Time, condition monitor.Condition) error {
	if !tracker.ShouldNotify(key, now) {
		return nil
	}
	if err := manager.Notify(ctx, condition); err != nil {
		return err
	}
	// only record a sent notification so a failed Notify is retried next tick.
	tracker.Notified(key, now)
	return nil
}

// efaKeepAliveStalledThreshold is how many consecutive checks must find an
// EFA device's keep_alive_rcvd unchanged before EFADeviceUnresponsive is
// reported. A healthy device keeps sending keep-alives to the driver, so a
// device that stops is not responding.
const efaKeepAliveStalledThreshold = 2

// efaDeviceHealthState is the health counter state of one EFA device.
type efaDeviceHealthState struct {
	// last is the previous reading.
	last efa.EFADeviceHealth
	// reportedNoCompletion is no_completion_cmds as of the last report, or the
	// first reading. It only advances once an increase is reported, so an
	// increase held back by the re-notify interval or a failed Notify is
	// reported later rather than dropped.
	reportedNoCompletion uint64
	// keepAliveStalledChecks counts consecutive checks that found
	// keep_alive_rcvd unchanged.
	keepAliveStalledChecks int
}

func (m *NetworkingMonitor) handleEFADeviceHealth(ctx context.Context, now time.Time) error {
	if slices.Contains(m.runtimeContext.Tags(), config.Hybrid) {
		// EFA is only available on EC2 instances.
		return nil
	}
	devices, err := efa.EFADeviceHealthCounters(ctx)
	if err != nil {
		return fmt.Errorf("failed to read EFA device health counters: %w", err)
	}
	return m.checkEFADeviceHealth(ctx, devices, now)
}

// checkEFADeviceHealth reports EFADeviceUnresponsive when an EFA device left an
// admin command unanswered (no_completion_cmds increased), or stopped sending
// keep-alives for efaKeepAliveStalledThreshold consecutive checks. Such a
// device can still be bound to the efa driver and have an ACTIVE port, so
// EFARailCountMismatch counts it as available. cmds_err is included for
// context but is not reported on its own, since applications can cause it.
//
// The first reading of a device is only recorded, so commands that went
// unanswered before the agent started are not reported. The state is kept in
// memory only, so the first reading after an agent restart is a new baseline.
// A counter that goes down, as when the driver reloads, also starts a new
// baseline.
func (m *NetworkingMonitor) checkEFADeviceHealth(ctx context.Context, devices []efa.EFADeviceHealth, now time.Time) error {
	next := make(map[string]*efaDeviceHealthState, len(devices))
	var details, problems []string
	reported := map[*efaDeviceHealthState]uint64{}
	for _, device := range devices {
		prev, seen := m.efaDeviceHealth[device.Device]
		if !seen || efaHealthCounterDecreased(prev.last, device) {
			next[device.Device] = &efaDeviceHealthState{last: device, reportedNoCompletion: valueOr(device.NoCompletionCmds, 0)}
			continue
		}
		state := &efaDeviceHealthState{last: device, reportedNoCompletion: prev.reportedNoCompletion}
		next[device.Device] = state

		var found []string
		if device.NoCompletionCmds != nil && *device.NoCompletionCmds > prev.reportedNoCompletion {
			found = append(found, fmt.Sprintf("%s increased from %d to %d", "no_completion_cmds", prev.reportedNoCompletion, *device.NoCompletionCmds))
			problems = append(problems, device.Device+":no_completion_cmds")
			reported[state] = *device.NoCompletionCmds
		}
		if device.KeepAliveRcvd != nil && prev.last.KeepAliveRcvd != nil && *device.KeepAliveRcvd == *prev.last.KeepAliveRcvd {
			state.keepAliveStalledChecks = prev.keepAliveStalledChecks + 1
		}
		if state.keepAliveStalledChecks >= efaKeepAliveStalledThreshold {
			found = append(found, fmt.Sprintf("keep_alive_rcvd stopped at %d", *device.KeepAliveRcvd))
			problems = append(problems, device.Device+":keep_alive_rcvd")
		}
		if len(found) == 0 {
			continue
		}
		if device.CmdsErr != nil && prev.last.CmdsErr != nil && *device.CmdsErr > *prev.last.CmdsErr {
			found = append(found, fmt.Sprintf("cmds_err increased from %d to %d", *prev.last.CmdsErr, *device.CmdsErr))
		}
		details = append(details, device.Device+": "+strings.Join(found, ", "))
	}
	// devices that are gone start from a new baseline if they come back.
	m.efaDeviceHealth = next
	if len(details) == 0 {
		m.efaDeviceHealthNotified.Reset()
		return nil
	}
	slices.Sort(details)
	slices.Sort(problems)
	key := strings.Join(problems, ",")
	if !m.efaDeviceHealthNotified.ShouldNotify(key, now) {
		return nil
	}
	if err := m.manager.Notify(ctx,
		reasons.EFADeviceUnresponsive.
			Builder().
			Message("EFA device unresponsive: "+strings.Join(details, "; ")).
			Build(),
	); err != nil {
		return err
	}
	m.efaDeviceHealthNotified.Notified(key, now)
	for state, value := range reported {
		state.reportedNoCompletion = value
	}
	return nil
}

// efaHealthCounterDecreased reports whether any health counter went down
// between two readings, as when the efa driver reloads.
func efaHealthCounterDecreased(prev, cur efa.EFADeviceHealth) bool {
	decreased := func(a, b *uint64) bool { return a != nil && b != nil && *b < *a }
	return decreased(prev.NoCompletionCmds, cur.NoCompletionCmds) ||
		decreased(prev.KeepAliveRcvd, cur.KeepAliveRcvd) ||
		decreased(prev.CmdsErr, cur.CmdsErr)
}

func valueOr(value *uint64, fallback uint64) uint64 {
	if value == nil {
		return fallback
	}
	return *value
}

// ~~~~ MAC Address Policy ~~~~

func (m *NetworkingMonitor) handleMACAddressPolicy() error {
	// Only check MAC address policy for VPC CNI on Ubuntu nodes
	if !m.isMACAddressPolicyCheckNeeded(m.runtimeContext) {
		m.log.Info("Skipping MAC address policy check - not needed for this OS")
		return nil
	}

	if _, isInstalled, err := m.isVPCCNIInstalled(); err != nil {
		return fmt.Errorf("failed to check if VPC CNI is installed: %v", err)
	} else if !isInstalled {
		m.log.Info("Skipping MAC address policy check - VPC CNI is not installed")
		return nil
	}

	interfaces, err := networkutils.GetNetworkInterfaces(m.exec)
	if err != nil {
		m.log.Error(err, "Failed to get network interfaces")
		return err
	}

	// Collect unique LinkFiles
	linkFiles := make(map[string]bool)
	for _, iface := range interfaces {
		if iface.LinkFile != "" {
			linkFiles[iface.LinkFile] = true
		}
	}

	m.log.Info("Processing unique LinkFiles", "count", len(linkFiles))
	for linkFile := range linkFiles {
		m.log.Info("Checking MAC address policy", "linkFile", linkFile)
		// Get the effective configuration for this link file
		configOutput, err := m.exec.Command("systemd-analyze", "cat-config", linkFile).CombinedOutput()
		if err != nil {
			m.log.Info("Failed to get config for LinkFile", "linkFile", linkFile, "error", err)
			continue
		}

		if err := m.checkMACAddressPolicy(string(configOutput), linkFile); err != nil {
			return err
		}
	}
	return nil
}

// isVPCCNIInstalled checks if AWS VPC CNI is installed by looking for aws-node pods
// returns a string containing the name of the pod and a boolean indiciating if it's present
// or an error if it could not be checked
func (m *NetworkingMonitor) isVPCCNIInstalled() (string, bool, error) {
	var candidatePodIDs []string
	dirs, err := os.ReadDir(config.PodLogsDirPath)
	if err != nil {
		return "", false, fmt.Errorf("failed to check for VPC CNI pod logs dir: %w", err)
	}
	for _, path := range dirs {
		// this is only a first filter as it may match other pods, e.g. the aws-node-termination-handler
		if strings.Contains(path.Name(), "_aws-node-") {
			if path.Name() == m.vpcCNIPodID {
				return path.Name(), true, nil
			}
			candidatePodIDs = append(candidatePodIDs, path.Name())
		}
	}

	for _, candidate := range candidatePodIDs {
		containerDirs, err := os.ReadDir(filepath.Join(config.PodLogsDirPath, candidate))
		if err != nil {
			return "", false, fmt.Errorf("failed to identify aws-node pod: %w", err)
		}
		for _, containerDir := range containerDirs {
			if containerDir.Name() == "aws-vpc-cni-init" {
				return candidate, true, nil
			}
		}
	}
	return "", false, nil
}

func (m *NetworkingMonitor) checkMACAddressPolicy(content, fileName string) error {
	currentPolicy, isHealthy := networkutils.CheckMACAddressPolicy(content)
	if !isHealthy {
		return m.manager.Notify(context.Background(),
			reasons.MACAddressPolicyMisconfigured.
				Builder().
				Message(fmt.Sprintf("MACAddressPolicy in %s is set to %q instead of 'none', which may cause network issues", fileName, currentPolicy)).
				Build(),
		)
	}
	return nil
}

// bottleRocket and Amazon Linux have a safe MAC address policy
func (m *NetworkingMonitor) isMACAddressPolicyCheckNeeded(runtimeContext *config.RuntimeContext) bool {
	return slices.Contains(runtimeContext.Tags(), config.UbuntuDistro)
}
