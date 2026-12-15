//go:build !darwin

package nvidia

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/internal/pkg/instanceinfo"
	"github.com/aws/eks-node-monitoring-agent/monitors/networking/efa"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/renotify"
)

// GPUDirect RDMA lets EFA read and write GPU memory directly. It needs either
// a peer memory module, efa_nv_peermem on EKS AMIs or nvidia_peermem, or
// dma-buf memory registration, which the NVIDIA open kernel module provides.
// Without either, NCCL over EFA stages GPU traffic through host memory, or
// falls back to sockets, without reporting an error.
const (
	// gpuDirectCheckInterval is how often the GPUDirect RDMA path is checked.
	gpuDirectCheckInterval = 5 * time.Minute
	// gpuDirectUnavailableThreshold is how many consecutive checks must find
	// no GPUDirect RDMA path before GPUDirectRDMAUnavailable is reported, so
	// a peer memory module that is still loading at boot is not reported.
	gpuDirectUnavailableThreshold = 3
	// gpuDirectReNotifyInterval is how often an unchanged
	// GPUDirectRDMAUnavailable Warning may be reported. Every NMA Warning on a
	// node shares one client-go spam-filter bucket.
	gpuDirectReNotifyInterval = 30 * time.Minute
)

// peermemModules are the kernel modules that provide GPUDirect RDMA through
// the peer memory interface.
var peermemModules = []string{"efa_nv_peermem", "nvidia_peermem"}

// gpuDirectState is what the GPUDirect RDMA check reads from the node.
type gpuDirectState struct {
	// supported reports whether the instance type supports GPUDirect RDMA.
	supported bool
	// efaAttached reports whether any EFA device is attached to the instance.
	efaAttached bool
	// peermemModule is the loaded peer memory module, or "" if none is.
	peermemModule string
	// driverLoaded reports whether the NVIDIA driver version could be read,
	// which it can only be while the driver is loaded.
	driverLoaded bool
	// openKernelModule reports whether the NVIDIA driver is the open kernel
	// module, which supports dma-buf memory registration.
	openKernelModule bool
}

// readGPUDirectState reads the state of the GPUDirect RDMA path. EFA, the
// modules and the driver are only read on instance types that support
// GPUDirect RDMA, which the instance type data records by hand since EC2
// doesn't report it, and the modules and driver only when EFA is attached. An
// instance type that isn't in the data is treated as unsupported.
func readGPUDirectState(ctx context.Context, provider instanceinfo.InstanceTypeInfoProvider) (gpuDirectState, error) {
	info, err := provider.GetInstanceInfo(ctx)
	if errors.Is(err, instanceinfo.ErrUnknownInstanceType) {
		log.FromContext(ctx).V(4).Info("instance type not in embedded lookup, skipping the GPUDirect RDMA check", "error", err)
		return gpuDirectState{}, nil
	}
	if err != nil {
		return gpuDirectState{}, fmt.Errorf("failed to get the instance type: %w", err)
	}
	state := gpuDirectState{supported: info.GPUDirectRDMA}
	if !state.supported {
		return state, nil
	}
	pciDevices, err := efa.CountEFAPCIDevices()
	if err != nil {
		return state, fmt.Errorf("failed to count EFA PCI devices: %w", err)
	}
	state.efaAttached = pciDevices.Attached > 0
	if !state.efaAttached {
		return state, nil
	}
	modules, err := os.ReadFile(config.ToHostPath("/proc/modules"))
	if err != nil {
		return state, fmt.Errorf("failed to read loaded kernel modules: %w", err)
	}
	state.peermemModule = loadedModule(modules, peermemModules)
	// https://download.nvidia.com/XFree86/Linux-x86_64/latest/README/kernel_open.html
	if version, err := os.ReadFile(config.ToHostPath("/proc/driver/nvidia/version")); err == nil {
		state.driverLoaded = true
		state.openKernelModule = bytes.Contains(version, []byte("Open Kernel Module"))
	}
	return state, nil
}

// loadedModule returns the first of names that is loaded, according to the
// contents of /proc/modules, or "" if none is.
func loadedModule(procModules []byte, names []string) string {
	loaded := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(procModules))
	for scanner.Scan() {
		if fields := strings.Fields(scanner.Text()); len(fields) > 0 {
			loaded[fields[0]] = true
		}
	}
	for _, name := range names {
		if loaded[name] {
			return name
		}
	}
	return ""
}

// gpuDirectChecker reports GPUDirectRDMAUnavailable on GPU nodes with EFA
// attached when no GPUDirect RDMA path is available.
type gpuDirectChecker struct {
	readState func(context.Context) (gpuDirectState, error)
	// unavailableChecks counts consecutive checks that found no path.
	unavailableChecks int
	notified          *renotify.Tracker[struct{}]
}

func newGPUDirectChecker(readState func(context.Context) (gpuDirectState, error)) *gpuDirectChecker {
	return &gpuDirectChecker{
		readState: readState,
		notified:  renotify.New[struct{}](gpuDirectReNotifyInterval),
	}
}

// check reports GPUDirectRDMAUnavailable once, on an instance type that
// supports GPUDirect RDMA, EFA has been attached, the NVIDIA driver loaded,
// and neither a peer memory module loaded nor the open kernel module in use,
// for gpuDirectUnavailableThreshold consecutive checks. Other instance types
// cannot use GPUDirect RDMA, nodes without EFA have no RDMA to accelerate, and
// a node whose driver is not loaded has no usable GPUs, which other checks
// report.
func (c *gpuDirectChecker) check(ctx context.Context, mgr monitor.Manager, now time.Time) error {
	state, err := c.readState(ctx)
	if err != nil {
		return err
	}
	if !state.supported || !state.efaAttached || !state.driverLoaded || state.peermemModule != "" || state.openKernelModule {
		c.unavailableChecks = 0
		c.notified.Reset()
		return nil
	}
	c.unavailableChecks++
	if c.unavailableChecks < gpuDirectUnavailableThreshold || !c.notified.ShouldNotify(struct{}{}, now) {
		return nil
	}
	if err := mgr.Notify(ctx,
		reasons.GPUDirectRDMAUnavailable.
			Builder().
			Message(fmt.Sprintf("EFA is attached, but GPUDirect RDMA is unavailable: neither %s is loaded, and the NVIDIA driver is not the open kernel module needed for dma-buf", strings.Join(peermemModules, " nor "))).
			Build(),
	); err != nil {
		return err
	}
	// only record a sent notification so a failed Notify is retried next check.
	c.notified.Notified(struct{}{}, now)
	return nil
}

// registerGPUDirect checks the GPUDirect RDMA path periodically.
func (m *nvidiaMonitor) registerGPUDirect(ctx context.Context, mgr monitor.Manager) {
	logger := log.FromContext(ctx)
	readState := m.gpuDirectState
	if readState == nil {
		readState = func(ctx context.Context) (gpuDirectState, error) {
			return readGPUDirectState(ctx, m.instanceTypeInfoProvider)
		}
	}
	checker := newGPUDirectChecker(readState)
	go func() {
		for now := range m.tickFunc(ctx, gpuDirectCheckInterval) {
			if err := checker.check(ctx, mgr, now); err != nil {
				logger.Error(err, "failed to check the GPUDirect RDMA path")
			}
		}
	}()
}
