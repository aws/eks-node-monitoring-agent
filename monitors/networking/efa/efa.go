package efa

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
)

const (
	EFA_VENDOR_ID        = "0x1d0f"
	EFA_DEVICE_ID_PREFIX = "0xefa"

	// https://www.kernel.org/doc/Documentation/ABI/stable/sysfs-class-infiniband
	infinibandSysfsPath = "/sys/class/infiniband"

	// https://www.kernel.org/doc/Documentation/ABI/testing/sysfs-bus-pci
	pciDevicesSysfsPath = "/sys/bus/pci/devices"
	efaDriverName       = "efa"
)

func NewEFASystem() *efaSystem {
	return &efaSystem{
		// see: https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/efa-working-monitor.html#efa-driver-metrics
		counterConstructors: map[string]func(string, string) *deviceCounterTracker{
			"rx_drops": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
			"rdma_write_wr_err": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
			"rdma_read_wr_err": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
			"unresponsive_remote_events": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
			"impaired_remote_conn_events": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
			"retrans_bytes": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 1_000_000),
				}
			},
			"retrans_pkts": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 1_000),
				}
			},
			"retrans_timeout_events": func(deviceName, port string) *deviceCounterTracker {
				return &deviceCounterTracker{
					name:        deviceName,
					port:        port,
					rateLimiter: rate.NewLimiter(rate.Every(time.Second), 100),
				}
			},
		},
		counterTrackers: map[counterKey]*deviceCounterTracker{},
	}
}

type efaSystem struct {
	counterConstructors map[string]func(string, string) *deviceCounterTracker
	counterTrackers     map[counterKey]*deviceCounterTracker
}

type counterKey struct {
	deviceName  string
	portNumber  string
	counterName string
}

func (efa *efaSystem) HardwareCounters(ctx context.Context) ([]monitor.Condition, error) {
	pathPattern := config.ToHostPath(filepath.Join(infinibandSysfsPath, "/*/ports/*/hw_counters/"))
	paths, err := filepath.Glob(pathPattern)
	if err != nil {
		return nil, err
	}

	// NOTE: the index is discovered dynamically based on the pattern, but is
	// dependent on where the host path is mounted (eg. the pod form-factor of
	// the agent mounts it as '/host', making the index an additonal +1).
	deviceNameIndex := globIndex(pathPattern, 0)
	if deviceNameIndex < 0 {
		return nil, fmt.Errorf("failed to find glob at index %d within pattern: %q", 0, pathPattern)
	}
	portNumberIndex := globIndex(pathPattern, 1)
	if portNumberIndex < 0 {
		return nil, fmt.Errorf("failed to find glob at index %d within pattern: %q", 1, pathPattern)
	}

	var conditions []monitor.Condition
	for _, counterPath := range paths {
		var (
			pathParts  = strings.Split(counterPath, string(os.PathSeparator))
			deviceName = pathParts[deviceNameIndex]
			portNumber = pathParts[portNumberIndex]
		)

		logger := log.FromContext(ctx).WithValues("device", deviceName, "port", portNumber)

		vendorId, deviceId, err := readInfinibandDeviceInfo(deviceName)
		if err != nil {
			logger.V(4).Info("skipping device after failure reading device info", "error", err)
			continue
		}
		if vendorId != EFA_VENDOR_ID || !strings.HasPrefix(deviceId, EFA_DEVICE_ID_PREFIX) {
			logger.V(6).Info("skipping non-efa device", "vendorId", vendorId, "deviceId", deviceId)
			continue
		}

		filepath.WalkDir(counterPath, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return fs.SkipDir
			}
			// skip the counter directory itself
			if path == counterPath {
				return nil
			}
			// dont recurse into subfolders
			if entry.IsDir() {
				return fs.SkipDir
			}

			// the counter metric name maps to the filename
			counterName := entry.Name()
			// the key must be unique for each metric across each of the
			// hardware devices.
			counterKey := counterKey{
				deviceName:  deviceName,
				portNumber:  portNumber,
				counterName: counterName,
			}

			tracker, ok := efa.counterTrackers[counterKey]
			if !ok {
				trackerConstructor, exists := efa.counterConstructors[counterName]
				// if we can't key the counter name into the constructor map,
				// then this metric is not one that we measure.
				if !exists {
					logger.V(6).Info("skipping hardware counter without handler", "path", path, "counterName", counterName)
					return nil
				}
				// initialize the counter handler using the device information
				tracker = trackerConstructor(deviceName, portNumber)
				efa.counterTrackers[counterKey] = tracker
			}
			counterValue, err := osext.ReadInt(path)
			if err != nil {
				logger.V(4).Info("failed to read hardware counter", "error", err, "path", path)
				return nil
			}

			conditions = append(conditions, tracker.Process(counterName, counterValue)...)
			return nil
		})
	}
	return conditions, nil
}

// CountActiveEFADevices returns the number of EFA devices under
// /sys/class/infiniband with a port that is ACTIVE and LinkUp. Being registered
// there only means the driver set the device up, not that its link works.
func CountActiveEFADevices() (int, error) {
	entries, err := os.ReadDir(config.ToHostPath(infinibandSysfsPath))
	if err != nil {
		// nodes without any rdma devices do not have the infiniband class.
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		// NOTE: entries are symlinks into the pci device tree, so we don't
		// filter on entry.IsDir().
		vendorId, deviceId, err := readInfinibandDeviceInfo(entry.Name())
		if err != nil {
			continue
		}
		if vendorId == EFA_VENDOR_ID && strings.HasPrefix(deviceId, EFA_DEVICE_ID_PREFIX) && hasActivePort(entry.Name()) {
			count++
		}
	}
	return count, nil
}

// hasActivePort reports whether any port of the infiniband device has a
// logical state of ACTIVE and a physical state of LinkUp.
func hasActivePort(deviceName string) bool {
	portDirs, err := filepath.Glob(config.ToHostPath(filepath.Join(infinibandSysfsPath, deviceName, "ports", "*")))
	if err != nil {
		return false
	}
	for _, portDir := range portDirs {
		if readPortState(filepath.Join(portDir, "state")) == "ACTIVE" && readPortState(filepath.Join(portDir, "phys_state")) == "LinkUp" {
			return true
		}
	}
	return false
}

// readPortState returns the name from a port state file, which contains a
// value like "4: ACTIVE" or "5: LinkUp", or an empty string if it can't be read.
func readPortState(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	_, name, _ := strings.Cut(string(data), ":")
	return strings.TrimSpace(name)
}

// EFAPCIDevices summarizes the EFA PCI devices on the node.
type EFAPCIDevices struct {
	// Attached is the number of EFA PCI devices. The instance exposes one for
	// each EFA interface attached at launch, whether or not the efa driver
	// loads, so zero means EFA was not requested.
	Attached int
	// Bound is the number of those devices bound to the efa driver.
	Bound int
}

// CountEFAPCIDevices returns the EFA PCI devices on the node and how many of
// them are bound to the efa driver.
func CountEFAPCIDevices() (EFAPCIDevices, error) {
	var devices EFAPCIDevices
	entries, err := os.ReadDir(config.ToHostPath(pciDevicesSysfsPath))
	if err != nil {
		if os.IsNotExist(err) {
			return devices, nil
		}
		return devices, err
	}
	for _, entry := range entries {
		// NOTE: entries are symlinks into the pci device tree, so we don't
		// filter on entry.IsDir().
		deviceDir := config.ToHostPath(filepath.Join(pciDevicesSysfsPath, entry.Name()))
		vendorId, deviceId, err := readDeviceInfo(deviceDir)
		if err != nil {
			continue
		}
		if vendorId != EFA_VENDOR_ID || !strings.HasPrefix(deviceId, EFA_DEVICE_ID_PREFIX) {
			continue
		}
		devices.Attached++
		// the driver link only exists while a driver is bound to the device.
		if driver, err := os.Readlink(filepath.Join(deviceDir, "driver")); err == nil && filepath.Base(driver) == efaDriverName {
			devices.Bound++
		}
	}
	return devices, nil
}

type deviceCounterTracker struct {
	counterValue int
	rateLimiter  *rate.Limiter
	name         string
	port         string
}

func (dct *deviceCounterTracker) Process(counterName string, counterValue int) []monitor.Condition {
	// update the current counter value after the check is complete
	defer func() { dct.counterValue = counterValue }()

	// only propagated errors onces they burst over an expected threshold.
	// we might expect that slow creep in errors is not fatal, so this
	// mechanism is used while we dont have an authoritative approach.
	if delta := counterValue - dct.counterValue; !dct.rateLimiter.AllowN(time.Now(), delta) {
		return []monitor.Condition{
			reasons.EFAErrorMetric.
				Builder().
				Message(fmt.Sprintf("%s increased from %d to %d for device:port [%s:%s]", counterName, dct.counterValue, counterValue, dct.name, dct.port)).
				Build(),
		}
	}
	return nil
}

// globIndex splits a path by the path separator and returns the index into the
// slices corresponding to the i'th glob (i.e. '*') in the pattern. if the i'th
// glob cannot be found, globIndex will return -1.
func globIndex(pathPattern string, index int) int {
	count := 0
	for i, part := range strings.Split(pathPattern, string(os.PathSeparator)) {
		if part == "*" {
			if count == index {
				return i
			}
			count++
		}
	}
	return -1
}

func readInfinibandDeviceInfo(deviceName string) (string, string, error) {
	return readDeviceInfo(config.ToHostPath(filepath.Join(infinibandSysfsPath, deviceName, "/device")))
}

// readDeviceInfo reads the vendor and device ids of the pci device at deviceDir.
func readDeviceInfo(deviceDir string) (string, string, error) {
	vendor, err := os.ReadFile(filepath.Join(deviceDir, "vendor"))
	if err != nil {
		return "", "", err
	}
	device, err := os.ReadFile(filepath.Join(deviceDir, "device"))
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(string(vendor)), strings.TrimSpace(string(device)), nil
}

// EFA device-level counters that show whether the device still responds to
// the efa driver. They live under /sys/class/infiniband/<dev>/hw_counters/,
// next to the per-port counters read by HardwareCounters.
// https://github.com/torvalds/linux/blob/master/drivers/infiniband/hw/efa/efa_verbs.c
const (
	// noCompletionCmdsCounter counts admin commands the device never answered.
	// The driver closes the admin queue when this happens, so every later
	// command fails until the device is reset.
	noCompletionCmdsCounter = "no_completion_cmds"
	// keepAliveRcvdCounter counts keep-alive notifications from the device.
	keepAliveRcvdCounter = "keep_alive_rcvd"
	// cmdsErrCounter counts admin commands that failed. Applications can cause
	// these too, for example by running out of resources, so it only adds
	// context to a report.
	cmdsErrCounter = "cmds_err"
)

// EFADeviceHealth is the device-level health counters of one EFA device. A
// counter the driver does not expose is nil.
type EFADeviceHealth struct {
	// Device is the infiniband device name, for example rdmap0s31.
	Device           string
	NoCompletionCmds *uint64
	KeepAliveRcvd    *uint64
	CmdsErr          *uint64
}

// EFADeviceHealthCounters returns the device-level health counters of each EFA
// device.
func EFADeviceHealthCounters(ctx context.Context) ([]EFADeviceHealth, error) {
	entries, err := os.ReadDir(config.ToHostPath(infinibandSysfsPath))
	if err != nil {
		// nodes without any rdma devices do not have the infiniband class.
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var devices []EFADeviceHealth
	for _, entry := range entries {
		// NOTE: entries are symlinks into the pci device tree, so we don't
		// filter on entry.IsDir().
		vendorId, deviceId, err := readInfinibandDeviceInfo(entry.Name())
		if err != nil || vendorId != EFA_VENDOR_ID || !strings.HasPrefix(deviceId, EFA_DEVICE_ID_PREFIX) {
			continue
		}
		counterDir := config.ToHostPath(filepath.Join(infinibandSysfsPath, entry.Name(), "hw_counters"))
		device := EFADeviceHealth{
			Device:           entry.Name(),
			NoCompletionCmds: readCounter(counterDir, noCompletionCmdsCounter),
			KeepAliveRcvd:    readCounter(counterDir, keepAliveRcvdCounter),
			CmdsErr:          readCounter(counterDir, cmdsErrCounter),
		}
		if device.NoCompletionCmds == nil && device.KeepAliveRcvd == nil {
			log.FromContext(ctx).V(4).Info("skipping EFA device without device-level health counters", "device", entry.Name())
			continue
		}
		devices = append(devices, device)
	}
	return devices, nil
}

// readCounter reads a counter file, or returns nil if it is missing or not a
// number.
func readCounter(dir, name string) *uint64 {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return nil
	}
	return &value
}
