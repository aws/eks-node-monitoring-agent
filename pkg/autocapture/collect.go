package autocapture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/conditions"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/collect"
	"github.com/aws/eks-node-monitoring-agent/pkg/logcollection"
)

// CategoriesFor returns Base plus the category for the failed condition.
func CategoriesFor(condition corev1.NodeConditionType) []v1alpha1.LogCategory {
	categories := []v1alpha1.LogCategory{v1alpha1.LogCategoryBase}
	switch condition {
	case conditions.AcceleratedHardwareReady:
		categories = append(categories, v1alpha1.LogCategoryDevice)
	case conditions.NetworkingReady:
		categories = append(categories, v1alpha1.LogCategoryNetworking)
	case conditions.KernelReady:
		categories = append(categories, v1alpha1.LogCategorySystem)
	case conditions.ContainerRuntimeReady:
		categories = append(categories, v1alpha1.LogCategoryRuntime)
	}
	return categories
}

const (
	// A capture often fires because the disk is filling, and writing more could
	// push the node into DiskPressure. The kubelet evicts pods at 10% free by
	// default, so staying above that keeps a capture from getting the agent evicted.
	// The check is on the filesystem that holds the step folders, which is the
	// node disk, because that is the disk the kubelet evicts on (nodefs).
	minFreePercent = 12

	// stepRootRelPath is under /var/lib so the folders sit on the node disk. On
	// Auto Mode the default temp dir is a tmpfs, which would put collected files
	// in memory and make the free-space check measure memory.
	stepRootRelPath = "var/lib/eks-node-monitoring-agent/log-capture"

	stepDirPrefix = "eks-log-collector-"

	// staleStepAge is long enough that a rolling update never deletes the old
	// pod's live folder, and short enough that a capture killed mid-run does not
	// hold the disk for long.
	staleStepAge = 1 * time.Hour

	logCaptureReportLog = "log-capture-errors.log"
	// No category prefix, so it cannot collide with a "<category>/<type>" name.
	triggerStepName   = "capture-trigger"
	skipReasonLowDisk = "low disk"
)

// ErrLowDisk means too little free disk to collect logs; only the trigger note is written.
var ErrLowDisk = errors.New("not enough free disk space to collect logs")

// Step is one finished collector. Dir is removed once the handler returns.
type Step struct {
	// Name is "<category>/<type>": the same collector type can appear in
	// several categories.
	Name     string
	Dir      string
	Failed   bool
	Files    int
	Bytes    int64
	Duration time.Duration
}

// StepFunc receives each finished collector while its folder still exists.
type StepFunc func(ctx context.Context, step Step) error

// Skipped is a collector that never ran, and why.
type Skipped struct {
	Name   string
	Reason string
}

// Summary describes a capture. Steps counts collectors only, not the trigger.
type Summary struct {
	Steps        int
	Failed       int
	HandleErrors int
	Skipped      []Skipped
	Files        int
	Bytes        int64
}

// collectDeps are the host-touching pieces, faked in tests.
type collectDeps struct {
	// stepRoot holds the per-step folders.
	stepRoot   string
	freeDisk   func(dir string) (free, total uint64, err error)
	collectors func(categories ...v1alpha1.LogCategory) []collect.Collector
}

// CollectSteps runs the categories' collectors one at a time in a fixed order.
// Each gets its own folder on the node disk, removed after handle, so only one output is on disk.
func CollectSteps(ctx context.Context, runtimeContext *config.RuntimeContext, categories []v1alpha1.LogCategory, trigger Trigger, handle StepFunc) (Summary, error) {
	return collectSteps(ctx, runtimeContext, categories, trigger, handle, collectDeps{
		stepRoot:   defaultStepRoot(),
		freeDisk:   freeDiskBytes,
		collectors: logcollection.GetCollectors,
	})
}

func collectSteps(ctx context.Context, runtimeContext *config.RuntimeContext, categories []v1alpha1.LogCategory, trigger Trigger, handle StepFunc, deps collectDeps) (Summary, error) {
	logger := log.FromContext(ctx)
	var summary Summary

	// The folder is on the host disk, so a capture killed by an OOM kill or a
	// panic leaves it behind. Only folders older than staleStepAge go, so a
	// rolling update does not delete the old pod's live folder.
	cleanStaleStepDirs(logger, deps.stepRoot, time.Now())

	// Stop instead of finishing a run no one will use.
	if err := ctx.Err(); err != nil {
		return summary, err
	}

	// Written even on a full disk: a replaced node takes its logs with it, so
	// this note may be the only record that a capture fired.
	lowDisk := diskIsLow(logger, deps)
	if lowDisk {
		trigger.SkipReason = skipReasonLowDisk
	}
	runTriggerStep(ctx, logger, deps.stepRoot, trigger, handle, &summary)
	if lowDisk {
		return summary, ErrLowDisk
	}

	queue := orderedCollectors(deps.collectors, categories)
	for i, next := range queue {
		if err := ctx.Err(); err != nil {
			// Recorded so the caller can name what a cancel cut off, with its cause.
			for _, rest := range queue[i:] {
				summary.Skipped = append(summary.Skipped, Skipped{Name: rest.name, Reason: context.Cause(ctx).Error()})
			}
			return summary, err
		}

		if diskIsLow(logger, deps) {
			// A partial capture still helps, so this is not a failure.
			for _, rest := range queue[i:] {
				summary.Skipped = append(summary.Skipped, Skipped{Name: rest.name, Reason: skipReasonLowDisk})
			}
			return summary, nil
		}

		summary.Steps++
		runStep(ctx, logger, runtimeContext, deps, next, handle, &summary)
	}
	return summary, nil
}

// diskIsLow counts a failed check as fine, so it cannot block an urgent capture.
func diskIsLow(logger logr.Logger, deps collectDeps) bool {
	dir := deps.stepRoot
	// The check must see the disk the folders go on, so make sure it exists.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		dir = os.TempDir()
	}
	free, total, err := deps.freeDisk(dir)
	if err != nil {
		logger.Error(err, "failed to check free disk space, continuing")
		return false
	}
	return free < total*minFreePercent/100
}

// runTriggerStep is best effort: a failed note must never block the capture.
// It is its own function so the deferred RemoveAll runs even on panic.
func runTriggerStep(ctx context.Context, logger logr.Logger, root string, trigger Trigger, handle StepFunc, summary *Summary) {
	started := time.Now()

	dir, err := newStepDir(logger, root)
	if err != nil {
		logger.Error(err, "failed to create temp directory", "step", triggerStepName)
		return
	}
	defer os.RemoveAll(dir)

	if err := recoverToError(logger, triggerStepName, func() error { return writeTrigger(dir, trigger) }); err != nil {
		logger.Error(err, "failed to write capture trigger", "step", triggerStepName)
		return
	}
	finishStep(ctx, logger, Step{Name: triggerStepName, Dir: dir}, started, handle, summary)
}

// runStep is its own function so the deferred RemoveAll runs even on panic.
func runStep(ctx context.Context, logger logr.Logger, runtimeContext *config.RuntimeContext, deps collectDeps, next namedCollector, handle StepFunc, summary *Summary) {
	started := time.Now()

	dir, err := newStepDir(logger, deps.stepRoot)
	if err != nil {
		logger.Error(err, "failed to create temp directory", "step", next.name)
		summary.Failed++
		return
	}
	defer os.RemoveAll(dir)

	step := Step{Name: next.name, Dir: dir}
	// One failed collector must not stop the loop: record it and keep going.
	collectErr := recoverToError(logger, next.name, func() error {
		return collectInto(ctx, runtimeContext, next.collector, dir)
	})
	if err := collectErr; err != nil {
		logger.Error(err, "failed collection task", "step", next.name)
		report := fmt.Sprintf("--- Errors in collector %q ---\n%s\n", next.name, err)
		if err := os.WriteFile(filepath.Join(dir, logCaptureReportLog), []byte(report), 0644); err != nil {
			logger.Error(err, "failed to write capture errors", "step", next.name)
		}
		step.Failed = true
		summary.Failed++
	}
	finishStep(ctx, logger, step, started, handle, summary)
}

// A handler failure loses only this step, so the caller keeps going.
func finishStep(ctx context.Context, logger logr.Logger, step Step, started time.Time, handle StepFunc, summary *Summary) {
	var err error
	step.Files, step.Bytes, err = dirSize(step.Dir)
	if err != nil {
		logger.Error(err, "failed to measure collected logs", "step", step.Name)
	}
	step.Duration = time.Since(started)
	summary.Files += step.Files
	summary.Bytes += step.Bytes

	handleErr := recoverToError(logger, step.Name, func() error { return handle(ctx, step) })
	if err := handleErr; err != nil {
		logger.Error(err, "failed to handle collected step", "step", step.Name)
		summary.HandleErrors++
	}
}

// defaultStepRoot is where step folders go on the host disk.
func defaultStepRoot() string {
	return filepath.Join(config.HostRoot(), stepRootRelPath)
}

// newStepDir creates a step folder under root. A capture is worth more than
// the disk placement, so an unusable root falls back to the temp dir.
func newStepDir(logger logr.Logger, root string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		logger.Info("cannot create the log capture folder, falling back to os.TempDir()", "root", root, "error", err.Error())
		root = ""
	}
	return os.MkdirTemp(root, stepDirPrefix+"*")
}

// cleanStaleStepDirs removes step folders under root that are older than staleStepAge.
func cleanStaleStepDirs(logger logr.Logger, root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Info("failed to list old log capture folders", "root", root, "error", err.Error())
		}
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), stepDirPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) <= staleStepAge {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			logger.Info("failed to remove an old log capture folder", "path", path, "error", err.Error())
		}
	}
}

// recoverToError turns a panic in fn into an error, so one broken collector or
// handler fails its own step instead of exiting the agent. After a restart
// every condition is reported healthy again, so the fault that started the
// capture would be lost. The stack goes to the agent log only.
func recoverToError(logger logr.Logger, step string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			logger.Error(err, "recovered a panic", "step", step, "stack", string(debug.Stack()))
		}
	}()
	return fn()
}

// collectInto runs one collector with its output written to dir.
func collectInto(ctx context.Context, runtimeContext *config.RuntimeContext, collector collect.Collector, dir string) error {
	// Fresh slice: appending to Tags() could write into the shared backing array.
	tags := append([]string{}, runtimeContext.Tags()...)
	tags = append(tags, runtimeContext.OSDistro(), runtimeContext.AcceleratedHardware())
	acc, err := collect.NewAccessor(ctx, collect.Config{
		Root:        config.HostRoot(),
		Destination: dir,
		Tags:        tags,
	})
	if err != nil {
		return fmt.Errorf("failed to create accessor: %w", err)
	}
	return collector.Collect(acc)
}

type namedCollector struct {
	name      string
	collector collect.Collector
}

// orderedCollectors calls get per category because its order across several
// categories is random.
func orderedCollectors(get func(...v1alpha1.LogCategory) []collect.Collector, categories []v1alpha1.LogCategory) []namedCollector {
	var queue []namedCollector
	for _, category := range categories {
		for _, collector := range get(category) {
			queue = append(queue, namedCollector{
				name:      fmt.Sprintf("%s/%s", category, reflect.TypeOf(collector).Elem().Name()),
				collector: collector,
			})
		}
	}
	return queue
}

// freeDiskBytes returns the space unprivileged writers can use under dir, and
// the filesystem's total size, so the limit can be a share of the disk.
func freeDiskBytes(dir string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("failed to stat filesystem %q: %w", dir, err)
	}
	// Field types differ between linux and darwin, so convert explicitly.
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Blocks) * uint64(st.Bsize), nil
}

// dirSize counts the regular files under dir and their total size.
func dirSize(dir string) (files int, size int64, err error) {
	err = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			files++
			size += info.Size()
		}
		return nil
	})
	return files, size, err
}

// triggerFileName records why a capture happened: the Node condition goes with
// the node, and the API server audit log is off by default.
const triggerFileName = "capture-trigger.txt"

// Trigger keeps the condition's own words: scoped capture can miss the log
// line that raised the alarm.
type Trigger struct {
	Condition  corev1.NodeConditionType
	Reason     string
	Message    string
	At         time.Time
	Node       string
	NMAVersion string
	// SkipReason is set when nothing was collected, so the note says so.
	SkipReason string
}

func (t Trigger) Render() string {
	at := "unknown"
	if !t.At.IsZero() {
		at = t.At.UTC().Format(time.RFC3339)
	}
	// A newline in the message would look like an extra field.
	message := strings.NewReplacer("\n", " ", "\r", " ").Replace(t.Message)

	var b strings.Builder
	b.WriteString("condition: " + string(t.Condition) + "\n")
	b.WriteString("reason: " + t.Reason + "\n")
	b.WriteString("message: " + message + "\n")
	b.WriteString("time: " + at + "\n")
	b.WriteString("node: " + t.Node + "\n")
	b.WriteString("nma: " + t.NMAVersion + "\n")
	if t.SkipReason != "" {
		b.WriteString("collection: skipped (" + t.SkipReason + ")\n")
	}
	return b.String()
}

func writeTrigger(dir string, t Trigger) error {
	return os.WriteFile(filepath.Join(dir, triggerFileName), []byte(t.Render()), 0644)
}
