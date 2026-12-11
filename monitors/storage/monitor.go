package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/monitor/resource"
	"github.com/aws/eks-node-monitoring-agent/monitors/storage/ebs"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/osext"
	"github.com/aws/eks-node-monitoring-agent/pkg/reasons"
	"github.com/aws/eks-node-monitoring-agent/pkg/util"
	fileutil "github.com/aws/eks-node-monitoring-agent/pkg/util/file"
	"github.com/aws/eks-node-monitoring-agent/pkg/util/renotify"
	"github.com/go-logr/logr"
	"github.com/moby/sys/mountinfo"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ monitor.Monitor = (*StorageMonitor)(nil)

const (
	IODelayCacheDefaultExpirationTime = 15 * time.Minute
)

type processIODetails struct {
	id    string
	name  string
	delay int
}

type StorageMonitor struct {
	manager    monitor.Manager
	log        logr.Logger
	delayCache cache.Store

	partitionWarnings map[deviceNumber]*renotify.Tracker[string]
	partitionUsage    func(path string) (spaceUsed, inodesUsed float64, err error)
	now               func() time.Time

	xfsFreeSpace xfsFreeSpaceFunc
	xfsRunning   map[string]<-chan struct{}
}

func buildIODelayCacheKey(id string, name string) string {
	return fmt.Sprintf("%s-%s", id, name)
}

func delayCacheFunc(obj interface{}) (string, error) {
	return buildIODelayCacheKey(obj.(processIODetails).id, obj.(processIODetails).name), nil
}

func NewStorageMonitor() *StorageMonitor {
	return &StorageMonitor{
		delayCache:        cache.NewTTLStore(delayCacheFunc, IODelayCacheDefaultExpirationTime),
		partitionWarnings: map[deviceNumber]*renotify.Tracker[string]{},
		partitionUsage:    measurePartition,
		now:               time.Now,
		xfsFreeSpace:      xfsFreeSpace,
		xfsRunning:        map[string]<-chan struct{}{},
	}
}

func (m *StorageMonitor) Name() string {
	return "storage"
}

func (m *StorageMonitor) Conditions() []monitor.Condition {
	return []monitor.Condition{}
}

func (m *StorageMonitor) Register(ctx context.Context, mgr monitor.Manager) error {
	m.manager = mgr
	m.log = log.FromContext(ctx)

	var_log_messages, err := mgr.Subscribe(resource.ResourceTypeFile, []resource.Part{resource.Part(config.SystemMessagesPath)})
	if err != nil {
		return err
	}

	kubelet_logs, err := mgr.Subscribe(resource.ResourceTypeJournal, []resource.Part{"kubelet"})
	if err != nil {
		return err
	}

	dmesg, err := mgr.Subscribe(resource.ResourceTypeDmesg, []resource.Part{})
	if err != nil {
		return err
	}

	for _, handler := range []interface{ Start(context.Context) error }{
		util.NewChannelHandler(m.handleVarLogMessages, var_log_messages),
		util.NewChannelHandler(m.handleKubeletLogs, kubelet_logs),
		util.NewChannelHandler(m.handleBlockDeviceIOErrors, dmesg),
		util.NewChannelHandler(func(time.Time) error { return m.handleXFS(ctx) }, util.TimeTickWithJitterContext(ctx, 10*time.Minute)),
		util.NewChannelHandler(func(time.Time) error { return m.handleIODelays() }, util.TimeTickWithJitterContext(ctx, 10*time.Minute)),
		util.NewChannelHandler(func(time.Time) error { return m.handlePartitionUsage() }, util.TimeTickWithJitterContext(ctx, 10*time.Minute)),
	} {
		go handler.Start(ctx)
	}

	// Periodic cache cleanup to trigger lazy TTL expiration
	// This prevents unbounded growth from dead processes that are never accessed again
	go func() {
		for range util.TimeTickWithJitterContext(ctx, IODelayCacheDefaultExpirationTime) {
			m.delayCache.List()
		}
	}()

	// EBS NVMe throttling monitoring (runs on all nodes with NVMe devices)
	ebsSystem := ebs.NewEBSSystem()
	go func() {
		for range util.TimeTickWithJitterContext(ctx, 10*time.Minute) {
			conditions, err := ebsSystem.NVMeThrottles(ctx)
			if err != nil {
				m.log.Error(err, "failed to check EBS NVMe throttles")
				continue
			}
			for _, condition := range conditions {
				if err := m.manager.Notify(ctx, condition); err != nil {
					m.log.Error(err, "failed to notify EBS condition")
				}
			}
		}
	}()

	return nil
}

var etcHostsIsDirRegexp = regexp.MustCompile(`error mounting.*etc-hosts.*to rootfs.*/etc/hosts`)

func (m *StorageMonitor) handleVarLogMessages(line string) error {
	if etcHostsIsDirRegexp.MatchString(line) {
		return m.manager.Notify(context.Background(),
			reasons.EtcHostsMountFailed.
				Builder().
				Message("Mounting of the kubelet generated /etc/hosts failed").
				Build(),
		)
	}
	return nil
}

var diskUsageSlow = regexp.MustCompile(`fs: disk usage and inodes count on following dirs took`)

func (m *StorageMonitor) handleKubeletLogs(line string) error {
	if diskUsageSlow.MatchString(line) {
		return m.manager.Notify(context.Background(),
			reasons.KubeletDiskUsageSlow.
				Builder().
				Message("Kubelet is reporting slow disk usage, which may indicate a misconfigured filesystem or insufficient disk I/O").
				Build(),
		)
	}
	return nil
}

// Regex patterns for detecting I/O errors on block devices
// Matches patterns like:
// - "end_request: I/O error, dev sde, sector 52428288"
// - "Buffer I/O error on device md0, logical block 209713024"
// - "blk_update_request: I/O error, dev nvme1n1, sector 12345"
var (
	ioErrorEndRequest = regexp.MustCompile(`end_request: I/O error, dev ([a-z0-9-]+), sector ([0-9]+)`)
	ioErrorBufferIO   = regexp.MustCompile(`Buffer I/O error on device ([a-z0-9-]+), logical block ([0-9]+)`)
	ioErrorBlkUpdate  = regexp.MustCompile(`blk_update_request: I/O error, dev ([a-z0-9-]+), sector ([0-9]+)`)
)

func (m *StorageMonitor) handleBlockDeviceIOErrors(line string) error {
	var device string
	var location string

	if matches := ioErrorEndRequest.FindStringSubmatch(line); len(matches) > 2 {
		device = matches[1]
		location = fmt.Sprintf("sector %s", matches[2])
	} else if matches := ioErrorBufferIO.FindStringSubmatch(line); len(matches) > 2 {
		device = matches[1]
		location = fmt.Sprintf("logical block %s", matches[2])
	} else if matches := ioErrorBlkUpdate.FindStringSubmatch(line); len(matches) > 2 {
		device = matches[1]
		location = fmt.Sprintf("sector %s", matches[2])
	} else {
		return nil
	}

	return m.manager.Notify(context.Background(),
		reasons.BlockDeviceIOError.
			Builder().
			Message(fmt.Sprintf("I/O error detected on block device %s at %s, indicating a failed physical drive or EBS volume", device, location)).
			Build(),
	)
}

// ~~~~ XFS ~~~~

var avgFreeExtent = regexp.MustCompile(`average free extent size ([-+]?[0-9]*\.?[0-9]+([eE][-+]?[0-9]+)?)`)

const xfsCheckTimeout = 30 * time.Second

// xfsFreeSpaceFunc returns the free space summary and a channel closed when the process exits.
type xfsFreeSpaceFunc func(ctx context.Context, mountpoint string) ([]byte, <-chan struct{}, error)

// xfs_spaceman reads the mounted filesystem, unlike xfs_db on the device,
// which forces a full filesystem sync that can block for minutes under load.
func xfsFreeSpace(ctx context.Context, mountpoint string) ([]byte, <-chan struct{}, error) {
	return osext.NewExec(config.HostRoot()).OutputTracked(ctx, xfsCheckTimeout, "xfs_spaceman", "-c", "freesp -s", mountpoint)
}

// xfsMountpoints returns one host-relative mountpoint per XFS device. Any
// mount gives the same answer, but a top-level mount is preferred over a bind
// mount of a subdirectory or file.
func xfsMountpoints(infos []*mountinfo.Info, hostRoot string) map[string]string {
	paths := map[string]string{}
	topLevel := map[string]bool{}
	for _, info := range infos {
		path, ok := hostRelative(info.Mountpoint, hostRoot)
		if !ok {
			continue
		}
		if _, seen := paths[info.Source]; seen && (topLevel[info.Source] || info.Root != "/") {
			continue
		}
		paths[info.Source], topLevel[info.Source] = path, info.Root == "/"
	}
	return paths
}

func hostRelative(path, hostRoot string) (string, bool) {
	if hostRoot == "/" || hostRoot == "" {
		return path, true
	}
	rel, err := filepath.Rel(hostRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return filepath.Join("/", rel), true
}

func (m *StorageMonitor) handleXFS(ctx context.Context) error {
	xfsInfo, err := mountinfo.GetMounts(func(info *mountinfo.Info) (skip, stop bool) {
		return info.FSType != "xfs", false
	})
	if err != nil {
		return err
	}
	return m.checkXFSMounts(ctx, xfsInfo, config.HostRoot())
}

func (m *StorageMonitor) checkXFSMounts(ctx context.Context, xfsInfo []*mountinfo.Info, hostRoot string) error {
	var merr error
	for source, mountpoint := range xfsMountpoints(xfsInfo, hostRoot) {
		if exited, ok := m.xfsRunning[source]; ok {
			select {
			case <-exited:
				delete(m.xfsRunning, source)
			default:
				// a timed out run is still stuck, don't stack another.
				m.log.Info("skipping XFS check, previous run still outstanding", "source", source)
				continue
			}
		}
		out, exited, err := m.xfsFreeSpace(ctx, mountpoint)
		if err != nil {
			if exited != nil {
				m.xfsRunning[source] = exited
			}
			merr = errors.Join(merr, fmt.Errorf("checking XFS free space on %s (%s): %w", source, mountpoint, err))
			continue
		}
		matches := avgFreeExtent.FindSubmatch(out)
		if matches == nil {
			continue
		}
		avgSize, err := strconv.ParseFloat(string(matches[1]), 64)
		if err != nil {
			continue
		}
		m.checkXFS(avgSize)
	}
	return merr
}

func (m *StorageMonitor) checkXFS(avgSize float64) error {
	// TODO: collect data to get an accurate value here, for now we're starting
	// with a lower threshold to avoid noise.
	if avgSize < 16 {
		return m.manager.Notify(context.Background(),
			reasons.XFSSmallAverageClusterSize.
				Builder().
				Message("The XFS Average Cluster size is small, which may prevent new files from being created due to free space fragmentation").
				Build(),
		)
	}
	return nil
}

// ~~~~ IO ~~~~

// see https://man7.org/linux/man-pages/man5/proc.5.html
const (
	colPid = iota
	colComm
	colState
	colPpid
	colPgrp
	colSession
	colTtyNr
	colTgpid
	colFlags
	colMinflt
	colCminflt
	colMajflt
	colCmajflt
	colUtime
	colStime
	colCutime
	colCstime
	colPriority
	colNice
	colNumThreads
	colItrealvalue
	colStarttime
	colVsize
	colRss
	colRssLim
	colSTartcode
	colEndcode
	colStartstack
	colKstkesp
	colKstkeip
	colSignal
	colBlocked
	colSigignore
	colSigcatch
	colWchan
	colNswap
	colCnswap
	colExitsignal
	colProcessor
	colRtpriority
	colPolicy
	colDelayacct_blkio_ticks
)

const (
	// delay is measured in clock ticks (centiseconds).
	centisecondsPerSecond = 100

	ioDelayThresholdSeconds = 10
)

func (m *StorageMonitor) handleIODelays() (merr error) {
	if procPaths, err := filepath.Glob(config.ToHostPath("/proc/[0-9]*/stat")); err != nil {
		merr = errors.Join(merr, err)
	} else {
		for _, entry := range procPaths {
			fBytes, err := os.ReadFile(entry)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					// SAFETY: some processes may be ephemeral and will not appear
					// during iteration. we can safely skip these.
					continue
				}
				merr = errors.Join(merr, err)
				continue
			}
			merr = errors.Join(merr, m.checkIODelays(fBytes))
		}
	}
	return merr
}

func (m *StorageMonitor) checkIODelays(procBytes []byte) error {
	segments := strings.Fields(string(procBytes))
	if len(segments) < colDelayacct_blkio_ticks /* last field index */ {
		return fmt.Errorf("number of field in proc file should be at least %d", colDelayacct_blkio_ticks+1)
	}
	currentDelay, err := strconv.Atoi(segments[colDelayacct_blkio_ticks])
	if err != nil {
		return fmt.Errorf("failed to parse block I/O delay: %s", err)
	}
	previousDelay, exists, _ := m.delayCache.GetByKey(buildIODelayCacheKey(segments[colPid], segments[colComm]))
	m.delayCache.Add(processIODetails{
		id:    segments[colPid],
		name:  segments[colComm],
		delay: currentDelay,
	})
	if !exists {
		// We're seeing this process for the first time, so we can't calculate
		// a delta and return.
		return nil
	}
	delay := currentDelay - previousDelay.(processIODetails).delay
	delayInSeconds := float64(delay) / float64(centisecondsPerSecond)
	// ignore anything below threshold
	if delayInSeconds < ioDelayThresholdSeconds {
		return nil
	}
	return m.manager.Notify(context.TODO(),
		reasons.IODelays.
			Builder().
			Message(fmt.Sprintf("Process %s (PID %s) incurred %0.1f seconds of I/O delay", segments[colComm], segments[colPid], delayInSeconds)).
			Build(),
	)
}

// ~~~~ Partition usage ~~~~

const (
	kubeletRootDir    = "/var/lib/kubelet"
	containerdRootDir = "/var/lib/containerd"

	// kubelet's default nodefs hard eviction thresholds, applied to the
	// partitions kubelet does not monitor.
	partitionSpaceUsedThreshold  = 0.90
	partitionInodesUsedThreshold = 0.95

	partitionWarningReNotifyInterval = 30 * time.Minute
)

// systemPaths are the node paths whose partitions are checked.
var systemPaths = []string{"/", "/var", "/var/log", "/var/lib/cni"}

type deviceNumber struct {
	major, minor int
}

type partition struct {
	device deviceNumber
	source string
	// mountpoint is where the agent sees the partition mounted.
	mountpoint string
	// paths are the system paths the partition holds.
	paths []string
}

func measurePartition(path string) (float64, float64, error) {
	spaceUsed, err := fileutil.CheckDiskSpace(path)
	if err != nil {
		return 0, 0, err
	}
	inodesUsed, err := fileutil.CheckInodeUsage(path)
	return spaceUsed, inodesUsed, err
}

func (m *StorageMonitor) handlePartitionUsage() error {
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return err
	}
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return !errors.Is(err, os.ErrNotExist)
	}
	var merr error
	for _, p := range selectPartitions(mounts, config.HostRoot(), exists) {
		merr = errors.Join(merr, m.checkPartition(p))
	}
	return merr
}

// selectPartitions returns the writable partitions holding the system paths,
// one per device, in system path order. It skips the partitions holding the
// kubelet root directory and the container runtime's, for which kubelet
// reports disk pressure.
func selectPartitions(mounts []*mountinfo.Info, hostRoot string, exists func(path string) bool) []partition {
	mountFor := func(path string) *mountinfo.Info {
		path = filepath.Join(hostRoot, path)
		if !exists(path) {
			return nil
		}
		var found *mountinfo.Info
		for _, mount := range mounts {
			// a later mount at the same mount point is mounted over the earlier one
			if isWithin(path, mount.Mountpoint) && (found == nil || len(mount.Mountpoint) >= len(found.Mountpoint)) {
				found = mount
			}
		}
		return found
	}
	monitored := map[deviceNumber]bool{}
	for _, dir := range []string{kubeletRootDir, containerdRootDir} {
		if mount := mountFor(dir); mount != nil {
			monitored[deviceNumber{mount.Major, mount.Minor}] = true
		}
	}
	var partitions []partition
	index := map[deviceNumber]int{}
	for _, path := range systemPaths {
		mount := mountFor(path)
		if mount == nil || isReadOnly(mount) {
			continue
		}
		device := deviceNumber{mount.Major, mount.Minor}
		if monitored[device] {
			continue
		}
		if i, ok := index[device]; ok {
			partitions[i].paths = append(partitions[i].paths, path)
			continue
		}
		index[device] = len(partitions)
		partitions = append(partitions, partition{device: device, source: mount.Source, mountpoint: mount.Mountpoint, paths: []string{path}})
	}
	return partitions
}

// isReadOnly reports whether the filesystem is read-only. Mount options are
// ignored, so a read-only view of a writable filesystem is still measured.
func isReadOnly(mount *mountinfo.Info) bool {
	return slices.Contains(strings.Split(mount.VFSOptions, ","), "ro")
}

func isWithin(path, dir string) bool {
	return dir == "/" || path == dir || strings.HasPrefix(path, dir+"/")
}

func (m *StorageMonitor) checkPartition(p partition) error {
	spaceUsed, inodesUsed, err := m.partitionUsage(p.mountpoint)
	if err != nil {
		return fmt.Errorf("failed to check usage of %s: %w", p.mountpoint, err)
	}
	var crossed, free []string
	if spaceUsed > partitionSpaceUsedThreshold {
		crossed = append(crossed, "space")
		free = append(free, fmt.Sprintf("%.1f%% of its space", (1-spaceUsed)*100))
	}
	if inodesUsed > partitionInodesUsedThreshold {
		crossed = append(crossed, "inodes")
		free = append(free, fmt.Sprintf("%.1f%% of its inodes", (1-inodesUsed)*100))
	}
	if len(crossed) == 0 {
		delete(m.partitionWarnings, p.device)
		return nil
	}
	tracker, ok := m.partitionWarnings[p.device]
	if !ok {
		tracker = renotify.New[string](partitionWarningReNotifyInterval)
		m.partitionWarnings[p.device] = tracker
	}
	key, now := strings.Join(crossed, ","), m.now()
	if !tracker.ShouldNotify(key, now) {
		return nil
	}
	if err := m.manager.Notify(context.Background(),
		reasons.PartitionNearlyFull.
			Builder().
			Message(fmt.Sprintf("%s holding %s has %s free", p.source, strings.Join(p.paths, ", "), strings.Join(free, " and "))).
			Build(),
	); err != nil {
		return err
	}
	tracker.Notified(key, now)
	return nil
}
