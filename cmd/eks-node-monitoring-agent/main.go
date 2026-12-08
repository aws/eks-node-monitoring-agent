package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/spf13/pflag"
	zapraw "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	crmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/internal/version"
	"github.com/aws/eks-node-monitoring-agent/pkg/autocapture"
	"github.com/aws/eks-node-monitoring-agent/pkg/conditions"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/controllers"
	"github.com/aws/eks-node-monitoring-agent/pkg/diagnostic"
	"github.com/aws/eks-node-monitoring-agent/pkg/manager"
	"github.com/aws/eks-node-monitoring-agent/pkg/monitor/registry"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"

	// Import monitor packages to trigger auto-registration via init()
	_ "github.com/aws/eks-node-monitoring-agent/monitors/kernel"
	_ "github.com/aws/eks-node-monitoring-agent/monitors/networking"
	_ "github.com/aws/eks-node-monitoring-agent/monitors/neuron"
	_ "github.com/aws/eks-node-monitoring-agent/monitors/nitrosandbox"
	_ "github.com/aws/eks-node-monitoring-agent/monitors/nvidia"
	_ "github.com/aws/eks-node-monitoring-agent/monitors/storage"

	// Import monitors that require explicit registration (can't use init())
	"github.com/aws/eks-node-monitoring-agent/monitors/runtime"
	// Import observer packages to register observers
	_ "github.com/aws/eks-node-monitoring-agent/pkg/observer"
)

var (
	enableConsoleDiagnostics     bool
	controllerHealthProbeAddress string
	controllerMetricsAddress     string
	controllerPprofAddress       string
	hostname                     string
	verbosity                    int

	legacyNodeRBAC bool
)

const (
	envNodeName = "MY_NODE_NAME"

	// consoleFlushTimeout bounds the final diagnostic cycle written on exit, so
	// that a collector blocked on host I/O cannot hold up the process teardown.
	consoleFlushTimeout = 30 * time.Second
)

func init() {
	utilruntime.Must(v1alpha1.SchemeBuilder.AddToScheme(scheme.Scheme))
}

func main() {
	// Enable gopsutil boot time caching to fix CPU inefficiency
	// See: https://github.com/shirou/gopsutil/issues/1283
	// Fix released in: https://github.com/shirou/gopsutil/pull/1579
	process.EnableBootTimeCache(true)

	// setup a deferred routing to write errors to the instance device console
	// so that we have visibility when the agent is crashing on instance.
	defer func() {
		if enableConsoleDiagnostics {
			f, _ := openDevConsole()
			defer f.Close()
			// ensures that at least one run of the diagnostic is always
			// completed and written to console before exiting. RunOnce emits a
			// single cycle and returns; Start would block on its ticker and keep
			// a crashing agent from ever exiting. The bound keeps a collector
			// that is wedged on host I/O from delaying the exit indefinitely.
			flushCtx, cancelFlush := context.WithTimeout(context.Background(), consoleFlushTimeout)
			defer cancelFlush()
			diagnostic.NewDiagnosticLogger(f, diagnostic.Settings{}).RunOnce(flushCtx)

			// increase visibility on errors/panics propagated from main.
			if r := recover(); r != nil {
				fmt.Fprintf(f, "eks-node-monitoring-agent: %s", r)
				os.Exit(1)
			}
		}
	}()

	utilruntime.Must(run())
}

func run() error {
	if err := parseFlags(); err != nil {
		return err
	}
	if err := ensureHostname(); err != nil {
		return err
	}

	logger := newLogger(verbosity).WithValues("hostname", hostname)
	log.SetLogger(logger)

	logger.Info("starting eks-node-monitoring-agent", "version", version.String())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	runtimeContext := config.GetRuntimeContext()
	logger.V(2).Info("fetched runtime context", "value", runtimeContext)

	// NOTE: this hack is needed when we are trying to use a dbus client
	// connected to the host without having chroot onto the host root. Therefore
	// its only necessary when the host root is not default.
	if config.HostRoot() != "" {
		// normally '/var/run/dbus/system_bus_socket' would be the correct path,
		// but normally there is a symlink that maps /var/run -> /run. This is
		// done with a relative path  -> ../run on Amazon Linux. but on
		// bottlerocket this is the absolute path, which results in the
		// container looking back it its own filesystem rather than the host's.
		dbusAddress := "unix:path=" + config.ToHostPath("/run/dbus/system_bus_socket")
		os.Setenv("DBUS_SYSTEM_BUS_ADDRESS", dbusAddress)
	}

	logger.Info("initializing controller manager")
	mgr, err := controllerruntime.NewManager(controllerruntime.GetConfigOrDie(), controllerruntime.Options{
		Logger:                 log.FromContext(ctx),
		Scheme:                 scheme.Scheme,
		HealthProbeBindAddress: controllerHealthProbeAddress,
		BaseContext:            func() context.Context { return ctx },
		Metrics:                server.Options{BindAddress: controllerMetricsAddress},
		PprofBindAddress:       controllerPprofAddress,
		// Component-aware event correlation (aggregation keyed on the owning
		// component; spam filter as a backstop above the exporter's own
		// budgets). controller-runtime does not shut down a user-provided
		// broadcaster; this one intentionally lives for the process
		// lifetime.
		EventBroadcaster: manager.NewEventBroadcaster(),
	})
	if err != nil {
		logger.Error(err, "failed to create controller manager")
		return err
	}

	// Create node template for Kubernetes integration
	nodeTemplate := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: hostname}}

	monitorCfg := rest.CopyConfig(mgr.GetConfig())

	// EKS Auto has a special user impersonation flow that implicitly relies
	// on the base rest config from kubelet.
	if slices.Contains(runtimeContext.Tags(), config.EKSAuto) {
		restCfg, err := NewAutoRestConfigProvider(monitorCfg).Provide()
		if err != nil {
			logger.Error(err, "failed to provide rest config", "mode", "eks-auto")
		} else {
			monitorCfg = restCfg
		}
	} else {
		// the legacy permission model involves broader access to patch
		// node/status resources. this provider uses kubeconfig from the host
		// node in order to authenticate for self-targetted node access.
		if !legacyNodeRBAC {
			if restCfg, err := NewPodRestConfigProvider().Provide(); err != nil {
				logger.Error(err, "failed to provide rest config", "mode", "pod")
			} else {
				monitorCfg = restCfg
			}
		}
	}

	if enableConsoleDiagnostics {
		apiServerEndpoint := ""
		if slices.Contains(runtimeContext.Tags(), config.EKSAuto) {
			apiServerEndpoint = monitorCfg.Host
		}
		startConsoleDiagnostics(ctx, apiServerEndpoint)
	}

	monitoringEventRecorder := mgr.GetEventRecorderFor("eks-node-monitoring-agent")
	monitoringKubeClient, err := client.New(monitorCfg, client.Options{})
	if err != nil {
		return err
	}

	// Register runtime monitor plugin manually (requires node and kubeClient dependencies)
	runtimePlugin := runtime.NewPlugin(nodeTemplate.DeepCopy(), monitoringKubeClient)
	if err := registry.ValidateAndRegister(runtimePlugin); err != nil {
		logger.Error(err, "failed to register runtime monitor plugin")
		return err
	}

	// captureCh carries one request per healthy-to-failing condition
	// transition from the node exporter to the auto log capture worker. It is
	// buffered so the exporter's non-blocking send rarely drops a request;
	// the worker drains it. The worker reads NodeDiagnostics through the
	// manager's cached client.
	captureCh := make(chan manager.CaptureRequest, 4)
	captureWorker := autocapture.NewWorker(captureCh, mgr.GetClient(),
		config.ToHostPath("/run/eks-node-monitoring-agent/auto-log-capture-cooldown.json"),
		logger.WithName("auto-log-capture"))
	if err := mgr.Add(crmanager.RunnableFunc(captureWorker.Start)); err != nil {
		logger.Error(err, "failed to add auto log capture worker")
		return err
	}

	// registered is closed once monitor registration completes. Observer startup
	// cannot gate readiness: fileObserver.Init polls indefinitely for absent
	// sources such as /var/log/cron.log, which never appears on Bottlerocket.
	// Observer failures surface in MonitorManager.Start's logs.
	registered := make(chan struct{})

	// The bootstrap poll below is unbounded, so the startup path runs as a manager
	// Runnable: the manager serves its health probes before starting any Runnable,
	// which keeps the liveness probe answerable throughout startup. Bootstrap,
	// registration and Start share one Runnable because Register mutates state that
	// Start reads, and monitors read bootstrap-derived tags.
	if err := mgr.Add(crmanager.RunnableFunc(func(ctx context.Context) error {
		for _, bootstrapper := range []Bootstrapper{
			NewHybridNodesBootstrapper(monitoringKubeClient, nodeTemplate.DeepCopy()),
		} {
			if err := bootstrapper.Bootstrap(ctx); err != nil {
				// Not fatal: the agent monitors without the bootstrapped tags.
				logger.Error(err, "failed to bootstrap node information")
			}
		}

		// Load monitor configuration from ConfigMap mount
		allPlugins := registry.GlobalRegistry().List()
		monitorConfig, configFound, err := config.LoadMonitorConfig(config.DefaultConfigPath, pluginNames(allPlugins))
		if err != nil {
			logger.Error(err, "failed to load monitor configuration")
			return err
		}
		if !configFound {
			logger.Info("monitor config file not found, all monitors will be enabled by default", "path", config.DefaultConfigPath)
		}

		// Filter plugins by configuration and log effective state
		var enabledMonitors []monitor.Monitor
		var disabledNames []string

		for _, plugin := range allPlugins {
			enabled := monitorConfig.IsMonitorEnabled(plugin.Name())
			logger.Info("monitor configuration", "plugin", plugin.Name(), "enabled", enabled)
			if !enabled {
				disabledNames = append(disabledNames, plugin.Name())
				continue
			}
			enabledMonitors = append(enabledMonitors, plugin.Monitors()...)
		}

		if len(disabledNames) > 0 {
			logger.Info("monitors disabled by configuration", "plugins", disabledNames)
		}

		// Inject per-monitor configuration into monitors that support it
		if chains := monitorConfig.GetAllowedIPTablesChains(); len(chains) > 0 {
			for _, mon := range enabledMonitors {
				type chainConfigurable interface {
					SetAllowedIPTablesChains([]string)
				}
				if c, ok := mon.(chainConfigurable); ok {
					c.SetAllowedIPTablesChains(chains)
					logger.Info("configured allowed iptables chains", "monitor", mon.Name(), "chains", chains)
				}
			}
		}

		if threshold := monitorConfig.GetNvidiaDCGMPowerThresholdWatts(); threshold != nil {
			for _, mon := range enabledMonitors {
				type dcgmPowerThresholdConfigurable interface {
					SetDCGMPowerThresholdWatts(uint32)
				}
				if c, ok := mon.(dcgmPowerThresholdConfigurable); ok {
					c.SetDCGMPowerThresholdWatts(*threshold)
					logger.Info("configured DCGM power policy threshold", "monitor", mon.Name(), "watts", *threshold)
				}
			}
		}

		if exprs := monitorConfig.GetExcludedInterfaceNameRegexps(); len(exprs) > 0 {
			for _, mon := range enabledMonitors {
				type interfaceExcludable interface {
					SetExcludedInterfaceNameRegexps([]string) error
				}
				if c, ok := mon.(interfaceExcludable); ok {
					if err := c.SetExcludedInterfaceNameRegexps(exprs); err != nil {
						logger.Error(err, "failed to configure excluded interface name regexps", "monitor", mon.Name())
						return err
					}
					logger.Info("configured excluded interface name regexps", "monitor", mon.Name(), "regexps", exprs)
				}
			}
		}

		if len(enabledMonitors) == 0 {
			logger.Info("all monitors are disabled by configuration, NMA will not perform any monitoring")
		} else {
			logger.Info("enabled monitors", "count", len(enabledMonitors))
			for _, mon := range enabledMonitors {
				logger.Info("monitor available", "name", mon.Name())
			}
		}

		// Build condition configs for node exporter, only for enabled monitors.
		// NodeExporter unconditionally sets all provided conditions to ConditionTrue,
		// so we must exclude conditions for disabled monitors to avoid falsely
		// reporting health for subsystems that are not being monitored.
		conditionConfigs := make(map[corev1.NodeConditionType]manager.NodeConditionConfig)
		if monitorConfig.IsMonitorEnabled("kernel-monitor") {
			conditionConfigs[conditions.KernelReady] = manager.NodeConditionConfig{
				ReadyReason:  "KernelIsReady",
				ReadyMessage: "Monitoring for the Kernel system is active",
			}
		}
		if monitorConfig.IsMonitorEnabled("storage-monitor") {
			conditionConfigs[conditions.StorageReady] = manager.NodeConditionConfig{
				ReadyReason:  "DiskIsReady",
				ReadyMessage: "Monitoring for the Disk system is active",
			}
		}
		if monitorConfig.IsMonitorEnabled("runtime") {
			conditionConfigs[conditions.ContainerRuntimeReady] = manager.NodeConditionConfig{
				ReadyReason:  "ContainerRuntimeIsReady",
				ReadyMessage: "Monitoring for the ContainerRuntime system is active",
			}
		}
		if monitorConfig.IsMonitorEnabled("networking") {
			conditionConfigs[conditions.NetworkingReady] = manager.NodeConditionConfig{
				ReadyReason:  "NetworkingIsReady",
				ReadyMessage: "Monitoring for the Networking system is active",
			}
		}

		switch runtimeContext.AcceleratedHardware() {
		case config.AcceleratedHardwareNvidia:
			if monitorConfig.IsMonitorEnabled("nvidia") {
				conditionConfigs[conditions.AcceleratedHardwareReady] = manager.NodeConditionConfig{
					ReadyReason:  "NvidiaGPUIsReady",
					ReadyMessage: "Monitoring for the Nvidia GPU system is active",
				}
			}
		case config.AcceleratedHardwareNeuron:
			if monitorConfig.IsMonitorEnabled("neuron") {
				conditionConfigs[conditions.AcceleratedHardwareReady] = manager.NodeConditionConfig{
					ReadyReason:  "NeuronAcceleratedHardwareIsReady",
					ReadyMessage: "Monitoring for the Neuron AcceleratedHardware system is active",
				}
			}
		}

		// Initialize node exporter
		logger.Info("initializing node exporter")
		nodeExporter := manager.NewNodeExporter(
			nodeTemplate.DeepCopy(),
			monitoringKubeClient,
			monitoringEventRecorder,
			conditionConfigs,
		)
		nodeExporter.SetCaptureChannel(captureCh)
		go nodeExporter.Run(ctx)

		// Initialize monitoring manager
		logger.Info("initializing monitoring manager")
		monitorMgr := manager.NewMonitorManager(hostname, nodeExporter)

		// Every monitor name must be a declared component in reasons.yaml: the
		// monitor name is the fallback event-budget key for reasons that cannot
		// be resolved by name (parameterized templates render to unregistered
		// strings), so an undeclared monitor would emit outside the component
		// capacity ledger and break the derived node-ceiling arithmetic.
		monitorNames := make([]string, 0, len(enabledMonitors))
		for _, mon := range enabledMonitors {
			monitorNames = append(monitorNames, mon.Name())
		}
		if err := reasons.ValidateMonitorComponents(monitorNames...); err != nil {
			logger.Error(err, "monitor component validation failed")
			return err
		}

		// Register all monitors with the manager
		for _, mon := range enabledMonitors {
			monCtx := log.IntoContext(ctx, logger.WithValues("monitor", mon.Name()))
			var conditionType corev1.NodeConditionType
			switch mon.Name() {
			case "kernel":
				conditionType = conditions.KernelReady
			case "storage":
				conditionType = conditions.StorageReady
			case "container-runtime":
				conditionType = conditions.ContainerRuntimeReady
			case "networking":
				conditionType = conditions.NetworkingReady
			case "nitro-sandbox":
				// The sandbox runtime's faults are claims about whether this
				// node can run pods, which is what ContainerRuntimeReady
				// already covers. The monitor stays silent on nodes without the
				// runtime, so no condition config of its own is needed.
				conditionType = conditions.ContainerRuntimeReady
			case "nvidia":
				if runtimeContext.AcceleratedHardware() != config.AcceleratedHardwareNvidia {
					logger.Info("skipping monitor registration: no nvidia hardware detected", "monitor", mon.Name())
					continue
				}
				conditionType = conditions.AcceleratedHardwareReady
			case "neuron":
				if runtimeContext.AcceleratedHardware() != config.AcceleratedHardwareNeuron {
					logger.Info("skipping monitor registration: no neuron hardware detected", "monitor", mon.Name())
					continue
				}
				conditionType = conditions.AcceleratedHardwareReady
			default:
				conditionType = conditions.KernelReady // Default fallback
			}
			if err := monitorMgr.Register(monCtx, mon, conditionType); err != nil {
				logger.Error(err, "failed to register monitor", "name", mon.Name())
				return err
			}
			logger.Info("registered monitor with manager", "name", mon.Name(), "conditionType", conditionType)
		}

		close(registered)

		return monitorMgr.Start(ctx)
	})); err != nil {
		logger.Error(err, "failed to add monitor startup runnable")
		return err
	}

	// Initialize and register NodeDiagnostic controller for log collection
	logger.Info("initializing node diagnostic controller")
	diagnosticController := controllers.NewNodeDiagnosticController(mgr.GetClient(), hostname, runtimeContext)
	if err := diagnosticController.Register(ctx, mgr); err != nil {
		logger.Error(err, "failed to register diagnostic controller")
		return err
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error(err, "failed to set up health check")
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", registeredCheck(registered)); err != nil {
		logger.Error(err, "failed to set up ready check")
		return err
	}

	logger.Info("starting controller manager")
	return mgr.Start(ctx)
}

func pluginNames(plugins []registry.MonitorPlugin) []string {
	names := make([]string, 0, len(plugins))
	for _, plugin := range plugins {
		names = append(names, plugin.Name())
	}
	return names
}

// registeredCheck reports ready only once registered is closed, so a node still
// waiting for its Node object is not reported ready. Readiness covers bootstrap,
// configuration and registration only — see registered in run().
func registeredCheck(registered <-chan struct{}) healthz.Checker {
	return func(_ *http.Request) error {
		select {
		case <-registered:
			return nil
		default:
			return errors.New("monitor registration in progress")
		}
	}
}

// newLogger builds the JSON logger used by the agent. logr's V(n) maps to zap level -n, so a
// higher verbosity flag enables more verbose lines. zap only names levels down to debug (-1), so
// anything more verbose (V(2)+ -> -2 and below) would otherwise render as "Level(-2)"; clampLevel
// labels those as "debug". The level threshold still controls which V(n) lines are emitted.
func newLogger(verbosity int) logr.Logger {
	clampLevel := func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
		if l < zapcore.DebugLevel {
			l = zapcore.DebugLevel
		}
		enc.AppendString(l.String())
	}
	return zap.New(
		zap.Level(zapraw.NewAtomicLevelAt(zapcore.Level(-verbosity))),
		zap.JSONEncoder(func(ec *zapcore.EncoderConfig) { ec.EncodeLevel = clampLevel }),
	)
}

func parseFlags() error {
	flagSet := pflag.NewFlagSet(os.Args[0], pflag.ExitOnError)
	flagSet.AddGoFlagSet(flag.CommandLine)
	flagSet.StringVar(&hostname, "hostname-override", os.Getenv(envNodeName), "Override the default hostname for the node resource")
	flagSet.BoolVarP(&enableConsoleDiagnostics, "console-diagnostics", "d", false, "Enable the console diagnostics logger to periodically write logs to /dev/console")
	flagSet.BoolVar(&legacyNodeRBAC, "legacy-node-rbac", false, "Enable the legacy rbac permissions for accessing node resources")
	flagSet.StringVar(&controllerHealthProbeAddress, "probe-address", ":8081", "Address for the controller runtime health probe endpoints")
	flagSet.StringVar(&controllerMetricsAddress, "metrics-address", ":8080", "Address for the controller runtime metrics endpoint")
	flagSet.StringVar(&controllerPprofAddress, "pprof-address", "", "Address for the controller runtime pprof endpoint (default disabled)")
	flagSet.IntVarP(&verbosity, "verbosity", "v", 2, "Logging verbosity level")
	return flagSet.Parse(os.Args[1:])
}

func ensureHostname() (err error) {
	if len(hostname) > 0 {
		return nil
	}
	// fallback to OS hostname
	hostname, err = os.Hostname()
	return err
}

func openDevConsole() (*os.File, error) {
	return os.OpenFile("/dev/console", os.O_APPEND|os.O_WRONLY, 0o600)
}

func startConsoleDiagnostics(ctx context.Context, apiServerEndpoint string) {
	logger := log.FromContext(ctx)

	go func() {
		f, err := openDevConsole()
		if err != nil {
			logger.Error(err, "failed to open /dev/console for diagnostics logger")
			return
		}
		defer f.Close()
		settings := diagnostic.Settings{LogInterval: 5 * time.Minute, ApiServerEndpoint: apiServerEndpoint}
		logger.Info("initializing console diagnostic logger", "settings", settings)
		if err := diagnostic.NewDiagnosticLogger(f, settings).Start(ctx); err != nil {
			logger.Error(err, "failed to start diagnostic logger")
		}
	}()
}
