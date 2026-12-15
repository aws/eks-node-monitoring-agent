//go:build !darwin

package nvidia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/internal/pkg/instanceinfo"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
)

// gpuDirectInstanceInfo is an instance type provider that returns fixed
// instance info or an error.
type gpuDirectInstanceInfo struct {
	info instanceinfo.InstanceInfo
	err  error
}

func (p gpuDirectInstanceInfo) GetInstanceInfo(context.Context) (*instanceinfo.InstanceInfo, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &p.info, nil
}

// setupGPUDirectHost lays out the files readGPUDirectState reads under a temp
// host root. An empty modules or version leaves that file out.
func setupGPUDirectHost(t *testing.T, efaDevices int, modules, driverVersion string) {
	root := t.TempDir()
	t.Setenv(config.HOST_ROOT_ENV, root)
	write := func(path, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(contents), 0644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "/sys/bus/pci/devices"), 0755))
	// an NVIDIA GPU and an ENA device, which are not EFA.
	write("/sys/bus/pci/devices/0000:29:00.0/vendor", "0x10de\n")
	write("/sys/bus/pci/devices/0000:29:00.0/device", "0x2941\n")
	write("/sys/bus/pci/devices/0000:04:00.0/vendor", "0x1d0f\n")
	write("/sys/bus/pci/devices/0000:04:00.0/device", "0xec20\n")
	for i := 0; i < efaDevices; i++ {
		dir := filepath.Join("/sys/bus/pci/devices", "0000:2"+string(rune('a'+i))+":00.0")
		write(filepath.Join(dir, "vendor"), "0x1d0f\n")
		write(filepath.Join(dir, "device"), "0xefa3\n")
	}
	if modules != "" {
		write("/proc/modules", modules)
	}
	if driverVersion != "" {
		write("/proc/driver/nvidia/version", driverVersion)
	}
}

const (
	modulesWithEFAPeermem = "efa_nv_peermem 12288 0 - Live 0x0000000000000000\n" +
		"nvidia_uvm 4931584 0 - Live 0x0000000000000000\n" +
		"efa 167936 1 efa_nv_peermem, Live 0x0000000000000000\n" +
		"nvidia 9682944 3 efa_nv_peermem,nvidia_uvm, Live 0x0000000000000000\n"
	modulesWithNvidiaPeermem = "nvidia_peermem 16384 0 - Live 0x0000000000000000\n" +
		"nvidia 9682944 3 nvidia_peermem, Live 0x0000000000000000\n"
	modulesWithoutPeermem = "nvidia_uvm 4931584 0 - Live 0x0000000000000000\n" +
		"efa 167936 0 - Live 0x0000000000000000\n" +
		"nvidia 9682944 2 nvidia_uvm, Live 0x0000000000000000\n"
	proprietaryDriver = "NVRM version: NVIDIA UNIX x86_64 Kernel Module  550.163.01  Tue Apr  8 12:20:11 UTC 2025\n" +
		"GCC version:  gcc version 11.5.0 20240719 (Red Hat 11.5.0-5) (GCC)\n"
	openDriver = "NVRM version: NVIDIA UNIX Open Kernel Module for aarch64  570.172.08  Release Build  (dvs-builder@U16-I1-N08-12-2)  Mon Jul  7 21:05:11 UTC 2025\n" +
		"GCC version:  gcc version 11.5.0 20240719 (Red Hat 11.5.0-5) (GCC)\n"
)

func TestReadGPUDirectState(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		provider      gpuDirectInstanceInfo
		efaDevices    int
		modules       string
		driverVersion string
		want          gpuDirectState
		wantErr       bool
	}{
		{
			// g4dn supports EFA but not GPUDirect RDMA, so nothing else is read.
			name: "UnsupportedInstanceType", provider: gpuDirectInstanceInfo{info: instanceinfo.InstanceInfo{InstanceType: "g4dn.8xlarge", NvidiaGPUCount: 1}},
			efaDevices: 1, modules: modulesWithoutPeermem, driverVersion: proprietaryDriver,
			want: gpuDirectState{},
		},
		{
			name: "UnknownInstanceType", provider: gpuDirectInstanceInfo{err: fmt.Errorf("%w: p9.48xlarge", instanceinfo.ErrUnknownInstanceType)},
			efaDevices: 1, modules: modulesWithoutPeermem, driverVersion: proprietaryDriver,
			want: gpuDirectState{},
		},
		{
			name: "InstanceTypeUnavailable", provider: gpuDirectInstanceInfo{err: errors.New("IMDS unavailable")},
			want: gpuDirectState{}, wantErr: true,
		},
		{
			name:          "NoEFA",
			modules:       modulesWithoutPeermem,
			driverVersion: proprietaryDriver,
			want:          gpuDirectState{supported: true},
		},
		{
			name: "EFAPeermemLoaded", efaDevices: 4, modules: modulesWithEFAPeermem, driverVersion: proprietaryDriver,
			want: gpuDirectState{supported: true, efaAttached: true, peermemModule: "efa_nv_peermem", driverLoaded: true},
		},
		{
			name: "NvidiaPeermemLoaded", efaDevices: 1, modules: modulesWithNvidiaPeermem, driverVersion: proprietaryDriver,
			want: gpuDirectState{supported: true, efaAttached: true, peermemModule: "nvidia_peermem", driverLoaded: true},
		},
		{
			name: "OpenKernelModuleWithoutPeermem", efaDevices: 1, modules: modulesWithoutPeermem, driverVersion: openDriver,
			want: gpuDirectState{supported: true, efaAttached: true, driverLoaded: true, openKernelModule: true},
		},
		{
			name: "NoPathAvailable", efaDevices: 2, modules: modulesWithoutPeermem, driverVersion: proprietaryDriver,
			want: gpuDirectState{supported: true, efaAttached: true, driverLoaded: true},
		},
		{
			name: "DriverNotLoaded", efaDevices: 1, modules: modulesWithoutPeermem,
			want: gpuDirectState{supported: true, efaAttached: true},
		},
		{
			name: "ModulesUnreadable", efaDevices: 1, driverVersion: proprietaryDriver,
			want: gpuDirectState{supported: true, efaAttached: true}, wantErr: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			setupGPUDirectHost(t, testCase.efaDevices, testCase.modules, testCase.driverVersion)
			provider := testCase.provider
			if provider == (gpuDirectInstanceInfo{}) {
				provider.info = instanceinfo.InstanceInfo{InstanceType: "p5.48xlarge", NvidiaGPUCount: 8, GPUDirectRDMA: true}
			}
			got, err := readGPUDirectState(context.TODO(), provider)
			if testCase.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestLoadedModule(t *testing.T) {
	assert.Equal(t, "efa_nv_peermem", loadedModule([]byte(modulesWithEFAPeermem), peermemModules))
	assert.Equal(t, "nvidia_peermem", loadedModule([]byte(modulesWithNvidiaPeermem), peermemModules))
	assert.Empty(t, loadedModule([]byte(modulesWithoutPeermem), peermemModules))
	// a module name that only contains a peer memory module name is not it.
	assert.Empty(t, loadedModule([]byte("my_nvidia_peermem_helper 1 0 - Live 0x0\n"), peermemModules))
	assert.Empty(t, loadedModule(nil, peermemModules))
}

// failingGPUDirectManager fails every Notify.
type failingGPUDirectManager struct{ recordingManager }

func (m *failingGPUDirectManager) Notify(context.Context, monitor.Condition) error {
	return errors.New("notify failed")
}

func TestGPUDirectChecker(t *testing.T) {
	noPath := gpuDirectState{supported: true, efaAttached: true, driverLoaded: true}
	newManager := func() *recordingManager { return &recordingManager{conds: make(chan monitor.Condition, 10)} }
	drain := func(mgr *recordingManager) []monitor.Condition {
		var got []monitor.Condition
		for len(mgr.conds) > 0 {
			got = append(got, <-mgr.conds)
		}
		return got
	}
	checkerFor := func(state *gpuDirectState) *gpuDirectChecker {
		return newGPUDirectChecker(func(context.Context) (gpuDirectState, error) { return *state, nil })
	}

	t.Run("ReportsAfterConsecutiveChecks", func(t *testing.T) {
		mgr, state, now := newManager(), noPath, time.Now()
		checker := checkerFor(&state)
		for i := 1; i < gpuDirectUnavailableThreshold; i++ {
			require.NoError(t, checker.check(context.TODO(), mgr, now))
			assert.Empty(t, drain(mgr), "check %d should not report yet", i)
		}
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		got := drain(mgr)
		require.Len(t, got, 1)
		assert.Equal(t, "GPUDirectRDMAUnavailable", got[0].Reason)
		assert.Equal(t, monitor.SeverityWarning, got[0].Severity)
		assert.Equal(t, "EFA is attached, but GPUDirect RDMA is unavailable: neither efa_nv_peermem nor nvidia_peermem is loaded, and the NVIDIA driver is not the open kernel module needed for dma-buf", got[0].Message)
	})

	for _, healthy := range []struct {
		name  string
		state gpuDirectState
	}{
		{"UnsupportedInstanceType", gpuDirectState{efaAttached: true, driverLoaded: true}},
		{"NoEFA", gpuDirectState{supported: true, driverLoaded: true}},
		{"PeermemLoaded", gpuDirectState{supported: true, efaAttached: true, driverLoaded: true, peermemModule: "efa_nv_peermem"}},
		{"OpenKernelModule", gpuDirectState{supported: true, efaAttached: true, driverLoaded: true, openKernelModule: true}},
		{"DriverNotLoaded", gpuDirectState{supported: true, efaAttached: true}},
	} {
		t.Run("DoesNotReport"+healthy.name, func(t *testing.T) {
			mgr, state, now := newManager(), healthy.state, time.Now()
			checker := checkerFor(&state)
			for i := 0; i < gpuDirectUnavailableThreshold+2; i++ {
				require.NoError(t, checker.check(context.TODO(), mgr, now))
			}
			assert.Empty(t, drain(mgr))
		})
	}

	t.Run("ModuleLoadingLateRestartsTheCount", func(t *testing.T) {
		mgr, state, now := newManager(), noPath, time.Now()
		checker := checkerFor(&state)
		for i := 1; i < gpuDirectUnavailableThreshold; i++ {
			require.NoError(t, checker.check(context.TODO(), mgr, now))
		}
		state.peermemModule = "efa_nv_peermem"
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		state.peermemModule = ""
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		assert.Empty(t, drain(mgr), "a path that appeared should need consecutive checks again")
	})

	t.Run("RateLimitsUnchangedReport", func(t *testing.T) {
		mgr, state, now := newManager(), noPath, time.Now()
		checker := checkerFor(&state)
		for i := 0; i < gpuDirectUnavailableThreshold; i++ {
			require.NoError(t, checker.check(context.TODO(), mgr, now))
		}
		require.Len(t, drain(mgr), 1)

		now = now.Add(gpuDirectCheckInterval)
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		assert.Empty(t, drain(mgr), "an unchanged report should wait for the re-notify interval")

		now = now.Add(gpuDirectReNotifyInterval)
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		assert.Len(t, drain(mgr), 1, "an unchanged report should be sent again after the re-notify interval")
	})

	t.Run("RetriesAfterFailedNotify", func(t *testing.T) {
		state, now := noPath, time.Now()
		checker := checkerFor(&state)
		failing := &failingGPUDirectManager{}
		for i := 1; i < gpuDirectUnavailableThreshold; i++ {
			require.NoError(t, checker.check(context.TODO(), failing, now))
		}
		require.Error(t, checker.check(context.TODO(), failing, now))

		mgr := newManager()
		require.NoError(t, checker.check(context.TODO(), mgr, now))
		assert.Len(t, drain(mgr), 1, "a failed Notify should be retried on the next check")
	})

	t.Run("ReturnsReadErrors", func(t *testing.T) {
		checker := newGPUDirectChecker(func(context.Context) (gpuDirectState, error) { return gpuDirectState{}, errors.New("read failed") })
		assert.Error(t, checker.check(context.TODO(), newManager(), time.Now()))
	})
}
