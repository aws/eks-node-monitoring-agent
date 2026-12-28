package diagnostic

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type Settings struct {
	LogInterval       time.Duration
	ApiServerEndpoint string
	// CollectorTimeout bounds how long a single collector may take before its
	// section is emitted as a timeout notice and the cycle moves on. It should
	// stay comfortably below LogInterval so that a slow collector does not
	// consume the whole cycle. Defaults to defaultCollectorTimeout.
	CollectorTimeout time.Duration
}

// NOTE: the functions in this logger don't check the host root path, which is
// not necessary unless you plan to run the logging outside of EKS Auto.

// diagnosticLogger is a routine that writes system logs regarding node health
// to a file handle.
type diagnosticLogger struct {
	settings Settings
	writer   io.Writer
	// producers are built once and reused for every cycle so that they can
	// track whether a previous run of themselves is still outstanding.
	producers []*producer
	// budget is the number of bytes one cycle may write, headers included.
	budget int
}

// producer emits the body of one console section.
type producer struct {
	name string
	fn   func(context.Context) []byte
	// keepHead trims the section from the end instead of the start. It is set
	// for sections that are ranked most important first, such as the process
	// and disk tables; log sections keep their newest lines instead.
	keepHead bool

	// running reports whether a previous cycle's run of this producer has not
	// returned yet. A collector blocked in uninterruptible sleep never returns,
	// so without this the loop would start a fresh copy every cycle and
	// accumulate stuck processes and goroutines for the life of the node.
	running atomic.Bool
	// startedAt is the unix nano timestamp of the outstanding run, and is only
	// meaningful while running is true.
	startedAt atomic.Int64
}

const (
	sectionMarker = "NMA::LOG"
	// defaultCollectorTimeout bounds a single collector. Collectors read host
	// state that can block indefinitely (a 'df' on an unresponsive NFS or EFS
	// mount is enough), and the cycle is sequential, so an unbounded collector
	// silently stops every later section as well.
	defaultCollectorTimeout = 30 * time.Second
	// maxTailReadBytes bounds how much of a large file is read into memory.
	// It is generously larger than any per-section console budget, so the
	// tail-trimmed output is unchanged while memory stays bounded.
	maxTailReadBytes = 256 * 1024
	// cycleBudget is the number of bytes one cycle writes at most. EC2 keeps
	// the last 64 KiB of console output; the rest of that is left for the
	// kernel and systemd lines around the cycle, such as a shutdown, so that a
	// full cycle is still in the window after the instance stops.
	cycleBudget = 56_000
	// journalMaxLines bounds journalctl output; without a limit the entire
	// unit journal is buffered into memory each cycle and grows unbounded
	// over the node's lifetime. Chosen to comfortably exceed the section budget.
	journalMaxLines = "2000"

	// Pace console writes below the serial device's drain rate so a diagnostic
	// cycle cannot monopolize the line and stall co-located workloads' network
	// path. Set under the ~40 KB/s observed on a 2-vCPU node.
	consoleBytesPerSecond = 32 * 1024
	// Bound each contiguous write so no single write is large enough to stall
	// the line, independent of section size.
	consoleWriteChunk = 2 * 1024
)

// consoleWriteTimeout bounds each console write so a console that stops
// draining cannot block the logger forever. A var so tests can shorten it.
var consoleWriteTimeout = 10 * time.Second

// pacedWriter wraps an io.Writer (the /dev/console handle) and feeds bytes
// through at a fixed rate in small chunks, so a large diagnostic cycle is
// spread over time rather than written as one blocking burst.
type pacedWriter struct {
	w       io.Writer
	limiter *rate.Limiter
	chunk   int
}

// newPacedWriter returns a writer that hands bytes to w at bytesPerSecond in
// chunks of at most chunkBytes. The limiter's burst equals chunkBytes so the
// allowance never accumulates enough to permit a large instantaneous write.
func newPacedWriter(w io.Writer, bytesPerSecond, chunkBytes int) *pacedWriter {
	return &pacedWriter{
		w:       w,
		limiter: rate.NewLimiter(rate.Limit(bytesPerSecond), chunkBytes),
		chunk:   chunkBytes,
	}
}

// Write splits p into chunks and blocks before each one until the rate limiter
// permits it, so the aggregate throughput to the underlying writer stays at or
// below the configured bytes-per-second.
func (pw *pacedWriter) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		end := written + pw.chunk
		if end > len(p) {
			end = len(p)
		}
		// context.Background: this path has no cancellation signal, and a bounded
		// cycle stays well under the flush grace, so a paced write is not worth
		// making abortable.
		if err := pw.limiter.WaitN(context.Background(), end-written); err != nil {
			return written, err
		}
		if f, ok := pw.w.(*os.File); ok {
			_ = f.SetWriteDeadline(time.Now().Add(consoleWriteTimeout))
		}
		n, err := pw.w.Write(p[written:end])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func NewDiagnosticLogger(writer io.Writer, settings Settings) diagnosticLogger {
	if writer == nil {
		writer = os.Stdout
	}
	// Rate-limit console writes; see consoleBytesPerSecond.
	writer = newPacedWriter(writer, consoleBytesPerSecond, consoleWriteChunk)
	if settings.LogInterval <= 0 {
		settings.LogInterval = 5 * time.Minute
	}
	if settings.CollectorTimeout <= 0 {
		settings.CollectorTimeout = defaultCollectorTimeout
	}
	if settings.ApiServerEndpoint == "" {
		config, err := clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
		if err == nil {
			settings.ApiServerEndpoint = config.Host
		}
	}

	window := journalWindow(settings.LogInterval)
	// sections are written in this order. Each one is collected before any is
	// written, so that the budget can be shared out by what each one needs.
	producers := []*producer{
		{name: "system", fn: sharedSystem.collect},
		{name: "memory", fn: memoryUsage},
		{name: "pressure", fn: pressure},
		{name: "vmstat", fn: sharedVmstat.collect},
		{name: "cpu", fn: sharedProcesses.collect, keepHead: true},
		{name: "disk", fn: diskUsage, keepHead: true},
		{name: "interfaces", fn: listNetworkInterfaces, keepHead: true},
		{name: "apiserver", fn: func(context.Context) []byte { return testAPIServerEndpoint(settings.ApiServerEndpoint) }},
		{name: "systemd", fn: systemdStatus, keepHead: true},
		{name: "healthchecker", fn: sharedHealthchecker.collect, keepHead: true},
		{name: "dmesg", fn: dmesg},
		{name: "ipamd", fn: func(context.Context) []byte { return ipamdLog() }},
		{name: "agents", fn: func(ctx context.Context) []byte { return journalSection(ctx, window, agentUnits...) }},
		{name: "kubelet", fn: func(ctx context.Context) []byte { return journalSection(ctx, window, "kubelet") }},
		{name: "containerd", fn: func(ctx context.Context) []byte { return journalSection(ctx, window, "containerd") }},
	}

	return diagnosticLogger{
		settings:  settings,
		writer:    writer,
		producers: producers,
		budget:    cycleBudget,
	}
}

func (l diagnosticLogger) Start(ctx context.Context) error {
	ticker := time.NewTicker(l.settings.LogInterval)
	defer ticker.Stop()

	for {
		l.RunOnce(ctx)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			log.FromContext(ctx).Info("Stopping diagnostics logger")
			return ctx.Err()
		}
	}
}

// RunOnce writes exactly one cycle of diagnostic sections and returns. Every
// section is emitted, whether or not its collector produced anything, and the
// cycle is bounded by CollectorTimeout per collector.
//
// All sections are collected before any is written, and the cycle budget is
// then shared out by what each section needs: bytes a small section does not
// use go to the sections that would otherwise be cut, instead of every
// section getting the same fixed share.
func (l diagnosticLogger) RunOnce(ctx context.Context) {
	type section struct {
		header string
		body   []byte
	}
	sections := make([]section, len(l.producers))
	needs := make([]int, len(l.producers))
	bodyBudget := l.budget
	for i, producer := range l.producers {
		timestamp := time.Now().UTC().Format(time.RFC3339)
		sections[i].header = strings.Join([]string{sectionMarker, timestamp, producer.name}, "|")
		sections[i].body = l.collect(ctx, producer)
		needs[i] = len(sections[i].body)
		// the header line and the newline after the body
		bodyBudget -= len(sections[i].header) + 2
	}
	shares := shareBudget(needs, bodyBudget)
	for i, producer := range l.producers {
		data := trimSection(sections[i].body, shares[i], producer.keepHead)
		if _, err := fmt.Fprintf(l.writer, "%s\n%s\n", sections[i].header, data); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				log.FromContext(ctx).Error(err, "console write timed out; skipping rest of diagnostic cycle", "section", producer.name)
				return
			}
			log.FromContext(ctx).Error(err, "error logging to writer")
		}
	}
}

// shareBudget splits budget between sections that need the given number of
// bytes, so that no section gets more than it needs and the sections that are
// cut all get the same share (max-min fairness).
func shareBudget(needs []int, budget int) []int {
	shares := make([]int, len(needs))
	order := make([]int, len(needs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return needs[order[a]] < needs[order[b]] })
	remaining := max(budget, 0)
	for n, i := range order {
		fair := remaining / (len(order) - n)
		shares[i] = min(needs[i], fair)
		remaining -= shares[i]
	}
	return shares
}

// truncatedMarker is written in place of the bytes a section was cut by.
const truncatedMarker = "[... %d bytes cut to fit the console budget]"

// trimSection cuts body to at most n bytes at a line boundary, from the start
// or from the end, and says how much it cut.
func trimSection(body []byte, n int, keepHead bool) []byte {
	if len(body) <= n {
		return body
	}
	room := max(n-len(truncatedMarker)-8, 0)
	if keepHead {
		head := headx(body, room)
		return append(append([]byte{}, head...), fmt.Sprintf(truncatedMarker, len(body)-len(head))...)
	}
	tail := tailx(body, room)
	return append([]byte(fmt.Sprintf(truncatedMarker+"\n", len(body)-len(tail))), tail...)
}

// headx returns up to the first n bytes of buf, cut after the last line feed
// within them if there is one.
func headx(buf []byte, n int) []byte {
	if len(buf) <= n {
		return buf
	}
	if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
		return buf[:i+1]
	}
	return buf[:n]
}

// collect returns the producer's output, or a notice to emit in its place when
// the producer does not finish in time. It never blocks for longer than
// CollectorTimeout, which is what keeps the cycle — and therefore every later
// section — making progress when a collector wedges.
//
// The collector runs on its own goroutine, which is abandoned rather than waited
// on once the bound is hit. The context handed to the collector is cancelled at
// the same deadline, so a killable child is terminated; a child in
// uninterruptible sleep is not, and its goroutine stays outstanding. That is
// what the running flag is for: while a run is outstanding the producer is
// skipped instead of started again, so a single permanently wedged collector
// costs one goroutine and one process rather than a fresh pair every cycle.
func (l diagnosticLogger) collect(ctx context.Context, p *producer) []byte {
	if !p.running.CompareAndSwap(false, true) {
		// zero means the winning caller has claimed the slot but has not stored its
		// start time yet, so there is no duration to report. Reporting one anyway
		// would measure from the epoch.
		if startedAt := p.startedAt.Load(); startedAt == 0 {
			return []byte(fmt.Sprintf("collector %q has not returned and is skipped until it does", p.name))
		} else {
			blocked := time.Since(time.Unix(0, startedAt)).Truncate(time.Second)
			return []byte(fmt.Sprintf(
				"collector %q has not returned after %s and is skipped until it does", p.name, blocked))
		}
	}
	// stored by the caller that claimed the slot, so the timestamp belongs to the
	// outstanding run. Storing it before the claim would let every skipped caller
	// overwrite it with the time of its own attempt, which reads back as zero
	// elapsed; the skip path above handles the not-yet-stored case instead.
	p.startedAt.Store(time.Now().UnixNano())

	collectCtx, cancel := context.WithTimeout(ctx, l.settings.CollectorTimeout)
	// cancelled here rather than by the collector goroutine. Cancelling from the
	// goroutine would make collectCtx.Done ready as soon as the collector
	// finished, so the select below would pick between a real result and a
	// spurious timeout at random.
	defer cancel()

	// buffered so that an abandoned collector can still publish and exit.
	done := make(chan []byte, 1)
	go func() {
		data := p.fn(collectCtx)
		// released before publishing, so that a caller which receives the result
		// always observes the producer as free again. Only the goroutine that
		// claimed the slot ever releases it, and only once, so an abandoned
		// collector cannot free a later run's claim: while it is outstanding the
		// flag stays set and every other caller is skipped without claiming.
		p.running.Store(false)
		done <- data
	}()

	select {
	case data := <-done:
		return data
	case <-collectCtx.Done():
		if err := ctx.Err(); err != nil {
			return []byte(fmt.Sprintf("collector %q did not finish before shutdown", p.name))
		}
		return []byte(fmt.Sprintf("collector %q timed out after %s", p.name, l.settings.CollectorTimeout))
	}
}

// commandOutput runs a command bound to ctx and returns its standard output, or
// the failure as the section body, matching the convention of reporting a
// collector's problem as its content rather than dropping the section.
//
// The command is run in the foreground and is deliberately not wrapped in
// osext.Output: the caller (diagnosticLogger.collect) already bounds this
// collector, and it needs the collector to stay outstanding for as long as its
// child does. Returning early here instead would let the next cycle start
// another copy of a command that can never be killed.
func commandOutput(ctx context.Context, name string, arg ...string) []byte {
	cmd := exec.CommandContext(ctx, name, arg...)
	// bound the wait for the child's pipes to close after it is killed, so that
	// a grandchild holding stdout open cannot keep this collector outstanding.
	cmd.WaitDelay = 5 * time.Second
	if out, err := cmd.Output(); err != nil {
		return []byte(fmt.Sprintf("failed to call %s due to: %s", name, err))
	} else {
		return out
	}
}

func memoryUsage(context.Context) []byte {
	if out, err := os.ReadFile("/proc/meminfo"); err != nil {
		return []byte(fmt.Sprintf("failed to read /pro/meminfo due to: %s", err))
	} else {
		return out
	}
}

// procPressureDir and procVmstatPath are variables so that tests can point
// them at fixtures.
var (
	procPressureDir = "/proc/pressure"
	procVmstatPath  = "/proc/vmstat"
)

// pressureResources is the order in which the PSI files are written. Memory
// comes first because it is the one most often read after a node failure.
var pressureResources = []string{"memory", "io", "cpu"}

// pressure returns the node-level pressure stall information, one line per
// "some" and "full" entry, prefixed with the resource name. PSI carries its own
// 10, 60 and 300 second averages, so a single sample already shows the recent
// state and no delta is needed.
func pressure(context.Context) []byte {
	var out bytes.Buffer
	for _, resource := range pressureResources {
		path := procPressureDir + "/" + resource
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(&out, "%s failed to read %s due to: %s\n", resource, path, err)
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			fmt.Fprintf(&out, "%s %s\n", resource, line)
		}
	}
	return out.Bytes()
}

// vmstatFields is the subset of /proc/vmstat written to the console. All of
// them are counters since boot; together they show whether the node was
// reclaiming, swapping or refaulting, which /proc/meminfo does not.
var vmstatFields = []string{
	"pgmajfault",
	"pswpin",
	"pswpout",
	"workingset_refault_file",
	"workingset_refault_anon",
	"pgscan_direct",
	"pgsteal_direct",
	"allocstall_normal",
	"allocstall_movable",
	"compact_stall",
	"compact_fail",
	"thp_fault_alloc",
	"thp_fault_fallback",
	"oom_kill",
}

// vmstatDelta writes the vmstatFields with their total and their change since
// the previous cycle.
//
// The fields are counters since boot, so one sample cannot tell a node that is
// thrashing now from one that thrashed hours ago. The console keeps only about
// one cycle, so a reader cannot subtract two samples either. The previous
// sample is kept here instead, and the difference over the interval is written
// next to the total.
type vmstatDelta struct {
	path string
	now  func() time.Time

	mu     sync.Mutex
	prev   map[string]uint64
	prevAt time.Time
}

// sharedVmstat is used by every diagnostic logger in the agent, so the exit flush in
// main.go writes the delta since the running logger's last cycle.
var sharedVmstat = &vmstatDelta{now: time.Now}

func newVmstatDelta(path string) *vmstatDelta {
	return &vmstatDelta{path: path, now: time.Now}
}

func (v *vmstatDelta) collect(context.Context) []byte {
	// The lock covers the read as well, so two loggers that collect at the same
	// time store their samples in the order they were taken.
	v.mu.Lock()
	defer v.mu.Unlock()

	path := v.path
	if path == "" {
		path = procVmstatPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return []byte(fmt.Sprintf("failed to read %s due to: %s", path, err))
	}
	cur := parseVmstat(data)
	now := v.now()

	var out bytes.Buffer
	w := tabwriter.NewWriter(&out, 0, 0, 1, ' ', 0)
	if v.prev == nil {
		fmt.Fprintln(w, "field\ttotal\tdelta")
	} else {
		fmt.Fprintf(w, "field\ttotal\tdelta_%ds\n", int(now.Sub(v.prevAt).Round(time.Second).Seconds()))
	}
	for _, field := range vmstatFields {
		total, ok := cur[field]
		if !ok {
			// Not every kernel has every field; a missing one is left out.
			continue
		}
		delta := "-"
		if before, seen := v.prev[field]; seen && total >= before {
			delta = strconv.FormatUint(total-before, 10)
		}
		fmt.Fprintf(w, "%s\t%d\t%s\n", field, total, delta)
	}
	_ = w.Flush()

	v.prev = cur
	v.prevAt = now
	return out.Bytes()
}

// parseVmstat reads the "name value" lines of /proc/vmstat. Lines that do not
// parse are ignored.
func parseVmstat(data []byte) map[string]uint64 {
	values := make(map[string]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		values[name] = n
	}
	return values
}

// readFileTail returns up to the last n bytes of the file at path without
// reading the whole file into memory. Large logs (which grow over the node's
// lifetime) would otherwise be fully buffered on every cycle; the caller still
// trims the result to the section budget via tailx, so the emitted output is
// unchanged.
func readFileTail(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return []byte(fmt.Sprintf("failed to read %s due to: %s", path, err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return []byte(fmt.Sprintf("failed to stat %s due to: %s", path, err))
	}
	if info.Size() > n {
		if _, err := f.Seek(info.Size()-n, io.SeekStart); err != nil {
			return []byte(fmt.Sprintf("failed to seek %s due to: %s", path, err))
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return []byte(fmt.Sprintf("failed to read %s due to: %s", path, err))
	}
	return buf
}

// apiServerClient is built once and reused for every check. A client and
// transport per call would give each check its own connection pool, so every
// cycle would pay a fresh TCP connect and TLS handshake for the life of the node.
var apiServerClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			// Skipping TLS verification is ok as we are just validating the
			// connectivity to the API server
			InsecureSkipVerify: true,
		},
		// A hand-built transport leaves this at zero, which means no limit, so
		// idle connections would only ever be reclaimed by the peer closing them.
		// Matches http.DefaultTransport and the API server's own idle timeout.
		IdleConnTimeout: 90 * time.Second,
	},
}

// tailx returns up to n bytes of the buffer truncated at the point where the
// last line feed exists (if one exists).
func tailx(buf []byte, n int) []byte {
	headOfWindow := max(0, len(buf)-n)
	if headOfWindow == 0 {
		return buf[headOfWindow:]
	}
	lfIndex := headOfWindow
	for {
		if lfIndex >= len(buf) {
			return buf[headOfWindow:]
		}
		if buf[lfIndex-1] == '\n' {
			return buf[lfIndex:]
		}
		lfIndex += 1
	}
}
