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

// EFARail is the transmit and retransmit counters of one EFA rail: one port
// of an EFA device. The counters only increase while the driver is loaded.
type EFARail struct {
	// Name identifies the rail as "<device>:<port>", for example "rdmap16s27:1".
	Name string
	// TxPkts is tx_pkts: the packets the rail has sent.
	TxPkts uint64
	// RetransPkts is retrans_pkts: the packets the rail has sent again because
	// they were not acknowledged.
	RetransPkts uint64
	// RetransTimeoutEvents is retrans_timeout_events: the times a
	// retransmission was triggered by a timeout.
	RetransTimeoutEvents uint64
}

// EFARailSkip is a rail, or a device when its ids can't be read, that
// EFARailCounters left out because a file it needs couldn't be read.
type EFARailSkip struct {
	// Name is "<device>:<port>" for a rail, or "<device>" for a device.
	Name string
	// Err says which file couldn't be read, and why.
	Err error
}

// EFARailCounters returns the counters of each EFA rail whose port is ACTIVE
// and LinkUp, and the rails and devices it left out because their counters or
// ids couldn't be read. Inactive ports and non-EFA devices are left out
// without being returned as skipped.
func EFARailCounters() ([]EFARail, []EFARailSkip, error) {
	entries, err := os.ReadDir(config.ToHostPath(infinibandSysfsPath))
	if err != nil {
		// nodes without any rdma devices do not have the infiniband class.
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var rails []EFARail
	var skipped []EFARailSkip
	for _, entry := range entries {
		// NOTE: entries are symlinks into the pci device tree, so we don't
		// filter on entry.IsDir().
		vendorId, deviceId, err := readInfinibandDeviceInfo(entry.Name())
		if err != nil {
			skipped = append(skipped, EFARailSkip{Name: entry.Name(), Err: fmt.Errorf("failed to read the device's vendor and device ids: %w", err)})
			continue
		}
		if vendorId != EFA_VENDOR_ID || !strings.HasPrefix(deviceId, EFA_DEVICE_ID_PREFIX) {
			continue
		}
		portDirs, err := filepath.Glob(config.ToHostPath(filepath.Join(infinibandSysfsPath, entry.Name(), "ports", "*")))
		if err != nil {
			skipped = append(skipped, EFARailSkip{Name: entry.Name(), Err: fmt.Errorf("failed to list the device's ports: %w", err)})
			continue
		}
		for _, portDir := range portDirs {
			if readPortState(filepath.Join(portDir, "state")) != "ACTIVE" || readPortState(filepath.Join(portDir, "phys_state")) != "LinkUp" {
				continue
			}
			name := entry.Name() + ":" + filepath.Base(portDir)
			counters := filepath.Join(portDir, "hw_counters")
			rail := EFARail{Name: name}
			var readErr error
			for _, counter := range []struct {
				name  string
				value *uint64
			}{{"tx_pkts", &rail.TxPkts}, {"retrans_pkts", &rail.RetransPkts}, {"retrans_timeout_events", &rail.RetransTimeoutEvents}} {
				if *counter.value, err = readUintCounter(counters, counter.name); err != nil {
					readErr = err
					break
				}
			}
			if readErr != nil {
				skipped = append(skipped, EFARailSkip{Name: name, Err: readErr})
				continue
			}
			rails = append(rails, rail)
		}
	}
	return rails, skipped, nil
}

// readUintCounter reads a counter file, returning an error that names the
// counter if it is missing or not a number.
func readUintCounter(dir, name string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, fmt.Errorf("failed to read %s: %w", name, err)
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse %s: %w", name, err)
	}
	return value, nil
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
