package diagnostic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/unix"
)

// The collectors in this file read host state directly, rather than through
// ps and df, so that their output can be ranked and filtered before it is
// trimmed to the console budget. Trimming the raw output of those commands
// keeps whatever happens to be printed last (the highest PIDs, the last
// mounts), which is rarely what a reader of a dead node's console needs.

// These are variables so that tests can point them at fixtures.
var (
	procRoot    = "/proc"
	sysClassNet = "/sys/class/net"
	// mountinfoPath is the agent's own view of the mounts. On EKS Auto the agent
	// runs on the host, so this is the host's mount namespace.
	mountinfoPath = "/proc/self/mountinfo"
)

// userHZ is the unit of the tick counts in /proc. It is 100 on every
// architecture the agent ships for, and reading it properly needs cgo.
const userHZ = 100

// ~~~~ system ~~~~

// cpuTimes is the aggregate "cpu" line of /proc/stat.
type cpuTimes struct {
	user, nice, system, idle, iowait, irq, softirq, steal uint64
}

func (c cpuTimes) total() uint64 {
	return c.user + c.nice + c.system + c.idle + c.iowait + c.irq + c.softirq + c.steal
}

func parseProcStatCPU(data []byte) (cpuTimes, int, bool) {
	var times cpuTimes
	var found bool
	ncpu := 0
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch {
		case fields[0] == "cpu" && len(fields) >= 9:
			vals := make([]uint64, 8)
			for i := range vals {
				vals[i], _ = strconv.ParseUint(fields[i+1], 10, 64)
			}
			times = cpuTimes{vals[0], vals[1], vals[2], vals[3], vals[4], vals[5], vals[6], vals[7]}
			found = true
		case strings.HasPrefix(fields[0], "cpu"):
			ncpu++
		}
	}
	return times, ncpu, found
}

// systemSummary keeps the previous /proc/stat sample so that the CPU split is
// over the last interval rather than since boot, for the same reason as
// vmstatDelta.
type systemSummary struct {
	now func() time.Time

	mu     sync.Mutex
	prev   *cpuTimes
	prevAt time.Time
}

var sharedSystem = &systemSummary{now: time.Now}

func readTrim(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

func (s *systemSummary) collect(context.Context) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out bytes.Buffer
	if uptime, err := readTrim(filepath.Join(procRoot, "uptime")); err == nil {
		if f := strings.Fields(uptime); len(f) > 0 {
			secs, _ := strconv.ParseFloat(f[0], 64)
			fmt.Fprintf(&out, "uptime=%s", formatAge(time.Duration(secs)*time.Second))
		}
	}
	if load, err := readTrim(filepath.Join(procRoot, "loadavg")); err == nil {
		if f := strings.Fields(load); len(f) >= 4 {
			fmt.Fprintf(&out, " load=%s/%s/%s runnable/threads=%s", f[0], f[1], f[2], f[3])
		}
	}
	out.WriteString("\n")

	if data, err := os.ReadFile(filepath.Join(procRoot, "stat")); err != nil {
		fmt.Fprintf(&out, "failed to read /proc/stat due to: %s\n", err)
	} else if cur, ncpu, ok := parseProcStatCPU(data); ok {
		now := s.now()
		base, window := cpuTimes{}, "since boot"
		if s.prev != nil && cur.total() >= s.prev.total() {
			base = *s.prev
			window = "last " + now.Sub(s.prevAt).Round(time.Second).String()
		}
		dt := float64(cur.total() - base.total())
		pct := func(c, p uint64) string {
			if dt <= 0 || c < p {
				return "-"
			}
			return strconv.FormatFloat(100*float64(c-p)/dt, 'f', 1, 64)
		}
		fmt.Fprintf(&out, "cpu(%s, %d cpus) user=%s%% sys=%s%% iowait=%s%% irq=%s%% steal=%s%% idle=%s%%\n",
			window, ncpu,
			pct(cur.user+cur.nice, base.user+base.nice), pct(cur.system, base.system),
			pct(cur.iowait, base.iowait), pct(cur.irq+cur.softirq, base.irq+base.softirq),
			pct(cur.steal, base.steal), pct(cur.idle, base.idle))
		s.prev, s.prevAt = &cur, now
	}

	// limits that, once hit, fail in ways that look unrelated to their cause.
	limits := []struct{ name, used, max string }{
		{name: "threads", max: "sys/kernel/threads-max"},
		{name: "pid_max", max: "sys/kernel/pid_max"},
		{name: "conntrack", used: "sys/net/netfilter/nf_conntrack_count", max: "sys/net/netfilter/nf_conntrack_max"},
	}
	var parts []string
	if load, err := readTrim(filepath.Join(procRoot, "loadavg")); err == nil {
		if f := strings.Fields(load); len(f) >= 4 {
			if _, total, ok := strings.Cut(f[3], "/"); ok {
				limits[0].used, limits[1].used = "="+total, "="+total
			}
		}
	}
	for _, l := range limits {
		used := ""
		if strings.HasPrefix(l.used, "=") {
			used = l.used[1:]
		} else if l.used != "" {
			used, _ = readTrim(filepath.Join(procRoot, l.used))
		}
		max, err := readTrim(filepath.Join(procRoot, l.max))
		if err != nil || used == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s/%s", l.name, used, max))
	}
	// file-nr is "allocated unused max".
	if fileNr, err := readTrim(filepath.Join(procRoot, "sys/fs/file-nr")); err == nil {
		if f := strings.Fields(fileNr); len(f) == 3 {
			parts = append(parts, fmt.Sprintf("fds=%s/%s", f[0], f[2]))
		}
	}
	if len(parts) > 0 {
		out.WriteString(strings.Join(parts, " ") + "\n")
	}
	return out.Bytes()
}

// ~~~~ processes ~~~~

// pfKthread is PF_KTHREAD from include/linux/sched.h.
const pfKthread = 0x00200000

type procInfo struct {
	pid, ppid  int
	state      byte
	comm       string
	cmdline    string
	ticks      uint64 // utime + stime
	startTicks uint64 // since boot
	rssBytes   uint64
	threads    int
	kernel     bool

	cpuPct float64
}

// parseProcPidStat parses /proc/<pid>/stat. The command name is in
// parentheses and may itself contain spaces and parentheses, so the fields are
// read from after the last closing parenthesis.
func parseProcPidStat(data string) (procInfo, bool) {
	open, close := strings.IndexByte(data, '('), strings.LastIndexByte(data, ')')
	if open < 0 || close < open {
		return procInfo{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(data[:open]))
	if err != nil {
		return procInfo{}, false
	}
	f := strings.Fields(data[close+1:])
	// f[0] is field 3 (state); rss is field 24.
	if len(f) < 22 {
		return procInfo{}, false
	}
	atoi := func(s string) uint64 { v, _ := strconv.ParseUint(s, 10, 64); return v }
	ppid, _ := strconv.Atoi(f[1])
	threads, _ := strconv.Atoi(f[17])
	return procInfo{
		pid:        pid,
		ppid:       ppid,
		state:      f[0][0],
		comm:       data[open+1 : close],
		ticks:      atoi(f[11]) + atoi(f[12]),
		startTicks: atoi(f[19]),
		rssBytes:   atoi(f[21]) * uint64(os.Getpagesize()),
		threads:    threads,
		kernel:     atoi(f[6])&pfKthread != 0,
	}, true
}

// processTable keeps the previous per-process tick counts so that CPU use is
// reported over the last interval. ps reports the average over the process'
// whole life, which hides a process that started spinning a minute ago.
type processTable struct {
	now func() time.Time
	// baseline is how long the first collection waits between two samples
	// when there is no previous cycle to compare with. Without it, the first
	// dump (often the exit flush, or the first one after a restart) ranks
	// processes by their lifetime average, which puts anything started a
	// second ago at the top.
	baseline time.Duration

	mu     sync.Mutex
	prev   map[[2]uint64]uint64 // (pid, start) -> ticks
	prevAt time.Time
}

var sharedProcesses = &processTable{now: time.Now, baseline: time.Second}

const (
	topByCPU     = 15
	topByRSS     = 10
	maxCmdline   = 110
	maxDProcList = 30
)

func (p *processTable) collect(ctx context.Context) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.prev == nil && p.baseline > 0 {
		p.prev, p.prevAt = sampleTicks(), p.now()
		select {
		case <-time.After(p.baseline):
		case <-ctx.Done():
		}
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return []byte(fmt.Sprintf("failed to read %s due to: %s", procRoot, err))
	}
	var uptime float64
	if s, err := readTrim(filepath.Join(procRoot, "uptime")); err == nil {
		if f := strings.Fields(s); len(f) > 0 {
			uptime, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	now := p.now()
	elapsed := now.Sub(p.prevAt).Seconds()
	window := "since start"
	if p.prev != nil && elapsed > 0 {
		window = "last " + now.Sub(p.prevAt).Round(time.Second).String()
	}

	var procs []procInfo
	cur := make(map[[2]uint64]uint64)
	var nKernel, nThreads, nRunning, nZombie int
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat"))
		if err != nil {
			continue // exited while being read
		}
		info, ok := parseProcPidStat(string(data))
		if !ok {
			continue
		}
		key := [2]uint64{uint64(info.pid), info.startTicks}
		cur[key] = info.ticks
		age := uptime - float64(info.startTicks)/userHZ
		if before, seen := p.prev[key]; seen && elapsed > 0 && info.ticks >= before {
			info.cpuPct = 100 * float64(info.ticks-before) / userHZ / elapsed
		} else if age > 0 {
			info.cpuPct = 100 * float64(info.ticks) / userHZ / age
		}
		if cmd, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cmdline")); err == nil {
			info.cmdline = strings.TrimSpace(strings.ReplaceAll(string(cmd), "\x00", " "))
		}
		nThreads += info.threads
		switch info.state {
		case 'R':
			nRunning++
		case 'Z':
			nZombie++
		}
		if info.kernel {
			nKernel++
		}
		procs = append(procs, info)
	}
	p.prev, p.prevAt = cur, now

	var dState []procInfo
	var user []procInfo
	for _, info := range procs {
		// uninterruptible sleep is listed for kernel threads too: a hung
		// kworker or jbd2 thread is exactly what this is for.
		if info.state == 'D' {
			dState = append(dState, info)
		}
		if !info.kernel {
			user = append(user, info)
		}
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "procs=%d user=%d kernel=%d threads=%d running=%d uninterruptible(D)=%d zombie=%d\n",
		len(procs), len(user), nKernel, nThreads, nRunning, len(dState), nZombie)

	row := func(w *tabwriter.Writer, info procInfo) {
		cmd := info.cmdline
		if cmd == "" {
			cmd = "[" + info.comm + "]"
		}
		if len(cmd) > maxCmdline {
			cmd = cmd[:maxCmdline] + "..."
		}
		age := time.Duration(uptime-float64(info.startTicks)/userHZ) * time.Second
		fmt.Fprintf(w, "%d\t%d\t%c\t%.1f\t%s\t%d\t%s\t%s\n",
			info.pid, info.ppid, info.state, info.cpuPct, formatBytes(info.rssBytes), info.threads, formatAge(age), cmd)
	}
	table := func(title string, list []procInfo, n int) {
		if len(list) == 0 {
			return
		}
		fmt.Fprintf(&out, "-- %s --\n", title)
		w := tabwriter.NewWriter(&out, 0, 0, 1, ' ', 0)
		fmt.Fprintln(w, "PID\tPPID\tS\tCPU%\tRSS\tTHR\tAGE\tCMD")
		for i, info := range list {
			if i == n {
				break
			}
			row(w, info)
		}
		_ = w.Flush()
	}

	// written in order of importance, because this section is cut from the end.
	table(fmt.Sprintf("uninterruptible (D), %d", len(dState)), dState, maxDProcList)
	sort.SliceStable(user, func(i, j int) bool { return user[i].cpuPct > user[j].cpuPct })
	table(fmt.Sprintf("top %d by cpu (%% of one cpu, %s)", topByCPU, window), user, topByCPU)
	sort.SliceStable(user, func(i, j int) bool { return user[i].rssBytes > user[j].rssBytes })
	table(fmt.Sprintf("top %d by rss", topByRSS), user, topByRSS)
	return out.Bytes()
}

// sampleTicks returns the cpu ticks of every process, keyed like
// processTable.prev.
func sampleTicks() map[[2]uint64]uint64 {
	ticks := make(map[[2]uint64]uint64)
	entries, _ := os.ReadDir(procRoot)
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat")); err == nil {
			if info, ok := parseProcPidStat(string(data)); ok {
				ticks[[2]uint64{uint64(info.pid), info.startTicks}] = info.ticks
			}
		}
	}
	return ticks
}

// ~~~~ disk ~~~~

// pseudoFilesystems are left out of the disk section. Read-only image
// filesystems (erofs, squashfs) are left out as well: Bottlerocket's root is
// always 100% full, which would put it first in a table sorted by use. A kubelet node has one
// tmpfs per projected volume of every pod, which used to fill the section and
// push the real filesystems out of it.
var pseudoFilesystems = map[string]bool{
	"autofs": true, "binfmt_misc": true, "bpf": true, "cgroup": true, "cgroup2": true,
	"configfs": true, "debugfs": true, "devpts": true, "devtmpfs": true, "efivarfs": true, "erofs": true, "iso9660": true,
	"fusectl": true, "hugetlbfs": true, "mqueue": true, "nsfs": true, "overlay": true,
	"proc": true, "pstore": true, "ramfs": true, "rpc_pipefs": true, "securityfs": true,
	"selinuxfs": true, "squashfs": true, "sysfs": true, "tmpfs": true, "tracefs": true,
}

type mountEntry struct {
	device     string // major:minor
	mountPoint string
	fsType     string
	source     string
	others     int // further mount points of the same device
}

// unescapeMount undoes the octal escaping of spaces, tabs, newlines and
// backslashes in mountinfo.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseMountinfo returns the real filesystems in mountinfo, one entry per
// device. Bind mounts of the same device (Bottlerocket has many) are counted
// on the first mount point instead of being listed.
func parseMountinfo(data []byte) []mountEntry {
	var mounts []mountEntry
	byDevice := make(map[string]int)
	for _, line := range strings.Split(string(data), "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f, g := strings.Fields(pre), strings.Fields(post)
		if len(f) < 5 || len(g) < 2 || pseudoFilesystems[g[0]] {
			continue
		}
		if i, seen := byDevice[f[2]]; seen {
			mounts[i].others++
			continue
		}
		byDevice[f[2]] = len(mounts)
		mounts = append(mounts, mountEntry{device: f[2], mountPoint: unescapeMount(f[4]), fsType: g[0], source: unescapeMount(g[1])})
	}
	return mounts
}

// statfsTimeout bounds a single statfs. A hung network filesystem blocks
// statfs indefinitely; without a per-mount bound one such mount would cost the
// whole section.
const statfsTimeout = 3 * time.Second

// statfsInFlight holds the mount points whose statfs has not returned, so
// that a permanently hung mount costs one goroutine rather than one per cycle.
var statfsInFlight sync.Map

type statfsResult struct {
	st  unix.Statfs_t
	err error
}

func statfsBounded(path string) (unix.Statfs_t, error) {
	if _, busy := statfsInFlight.LoadOrStore(path, struct{}{}); busy {
		return unix.Statfs_t{}, errors.New("previous statfs has not returned")
	}
	done := make(chan statfsResult, 1)
	go func() {
		var st unix.Statfs_t
		err := unix.Statfs(path, &st)
		statfsInFlight.Delete(path)
		done <- statfsResult{st, err}
	}()
	select {
	case r := <-done:
		return r.st, r.err
	case <-time.After(statfsTimeout):
		return unix.Statfs_t{}, fmt.Errorf("statfs timed out after %s", statfsTimeout)
	}
}

func diskUsage(context.Context) []byte {
	data, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return []byte(fmt.Sprintf("failed to read %s due to: %s", mountinfoPath, err))
	}
	type row struct {
		m               mountEntry
		line            string
		usePct, inodPct float64
	}
	var rows []row
	for _, m := range parseMountinfo(data) {
		mount := m.mountPoint
		if m.others > 0 {
			mount = fmt.Sprintf("%s (+%d)", mount, m.others)
		}
		st, err := statfsBounded(m.mountPoint)
		if err != nil {
			rows = append(rows, row{m: m, usePct: 101, line: fmt.Sprintf("%s\t%s\t%s\t\t\t\t\t%s", m.source, m.fsType, err, mount)})
			continue
		}
		bsize := uint64(st.Bsize)
		size, avail, used := st.Blocks*bsize, st.Bavail*bsize, (st.Blocks-st.Bfree)*bsize
		pct := func(used, total uint64) float64 {
			if total == 0 {
				return 0
			}
			return 100 * float64(used) / float64(total)
		}
		r := row{m: m, usePct: pct(used, used+avail), inodPct: pct(st.Files-st.Ffree, st.Files)}
		inodes := "-"
		if st.Files > 0 {
			inodes = fmt.Sprintf("%.0f%%", r.inodPct)
		}
		r.line = fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%.0f%%\t%s\t%s",
			m.source, m.fsType, formatBytes(size), formatBytes(used), formatBytes(avail), r.usePct, inodes, mount)
		rows = append(rows, r)
	}
	// fullest first, by blocks or by inodes, because this section is cut from
	// the end.
	sort.SliceStable(rows, func(i, j int) bool {
		return max(rows[i].usePct, rows[i].inodPct) > max(rows[j].usePct, rows[j].inodPct)
	})
	var out bytes.Buffer
	w := tabwriter.NewWriter(&out, 0, 0, 1, ' ', 0)
	fmt.Fprintln(w, "SOURCE\tTYPE\tSIZE\tUSED\tAVAIL\tUSE%\tIUSE%\tMOUNT")
	for _, r := range rows {
		fmt.Fprintln(w, r.line)
	}
	_ = w.Flush()
	return out.Bytes()
}

// ~~~~ interfaces ~~~~

// interfaceCounters are the /sys/class/net/<if>/statistics counters written
// next to each interface when they are not zero.
var interfaceCounters = []string{"rx_dropped", "tx_dropped", "rx_errors", "tx_errors", "rx_missed_errors"}

func listNetworkInterfaces(ctx context.Context) []byte {
	interfaces, err := net.Interfaces()
	if err != nil {
		return []byte(fmt.Sprintf("failed to get network interfaces due to: %s", err))
	}
	var out bytes.Buffer
	var ethtoolErr error
	for _, i := range interfaces {
		addrs, _ := i.Addrs()
		fmt.Fprintf(&out, "%d %s", i.Index, i.Name)
		for _, addr := range addrs {
			fmt.Fprintf(&out, " %s", addr)
		}
		if len(i.HardwareAddr) > 0 {
			fmt.Fprintf(&out, " MAC: %s", i.HardwareAddr)
		}
		fmt.Fprintf(&out, " MTU: %d Flags: %s", i.MTU, i.Flags)
		for _, counter := range interfaceCounters {
			if v, err := readTrim(filepath.Join(sysClassNet, i.Name, "statistics", counter)); err == nil && v != "0" {
				fmt.Fprintf(&out, " %s=%s", counter, v)
			}
		}
		if i.Flags&net.FlagLoopback == 0 {
			allowances, err := ethtoolAllowances(ctx, i.Name)
			if err != nil && ethtoolErr == nil {
				ethtoolErr = err
			}
			for _, a := range allowances {
				fmt.Fprintf(&out, " %s", a)
			}
		}
		fmt.Fprintln(&out)
	}
	if ethtoolErr != nil {
		fmt.Fprintf(&out, "ethtool: %s\n", ethtoolErr)
	}
	return out.Bytes()
}

// ethtoolAllowances returns the non-zero ENA "*_allowance_exceeded" counters of
// an interface. They count packets the instance dropped or queued for going
// over an EC2 network allowance, which nothing else on the node shows.
func ethtoolAllowances(ctx context.Context, name string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "ethtool", "-S", name)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		// exit code 94 is an interface without stats, such as a veth.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 94 {
			return nil, nil
		}
		return nil, err
	}
	var allowances []string
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(scanner.Text()), ":")
		if !ok || !strings.HasSuffix(key, "_allowance_exceeded") {
			continue
		}
		if value = strings.TrimSpace(value); value != "0" {
			allowances = append(allowances, fmt.Sprintf("%s=%s", key, value))
		}
	}
	return allowances, nil
}

// ~~~~ apiserver ~~~~

// testAPIServerEndpoint checks that the API server is reachable from the node.
// A healthy result is a single line; the verbose check list is only written
// when the server reports itself unhealthy, which is the only time it says
// something the status code does not.
func testAPIServerEndpoint(host string) []byte {
	url := fmt.Sprintf("%s/livez?verbose", host)
	var remote string
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil {
				remote = info.Conn.RemoteAddr().String()
			}
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, url, nil)
	if err != nil {
		return []byte(fmt.Sprintf("failed to build request due to: %s\n", err))
	}
	start := time.Now()
	r, err := apiServerClient.Do(req)
	if err != nil {
		return []byte(fmt.Sprintf("failed to make request endpoint due to: %s\n", err))
	}
	// the body must be closed for the connection to be released, whether or not
	// it is read successfully below.
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	latency := time.Since(start).Round(time.Millisecond)
	if err != nil {
		return []byte(fmt.Sprintf("GET %s: %s after %s from %s, failed to read body due to: %s\n", url, r.Status, latency, remote, err))
	}
	line := fmt.Sprintf("GET %s: %s in %s from %s\n", url, r.Status, latency, remote)
	if r.StatusCode == http.StatusOK {
		return []byte(line)
	}
	return append([]byte(line), body...)
}

// ~~~~ dmesg ~~~~

const dmesgRecentLines = 20

// dmesg writes the kernel warnings and errors, followed by the most recent
// lines at any level. Hotplug and driver chatter at info level otherwise fills
// the section and pushes an OOM kill or a hung task report out of it.
func dmesg(ctx context.Context) []byte {
	var out bytes.Buffer
	warnings, err := commandOutputErr(ctx, "dmesg", "--level=emerg,alert,crit,err,warn")
	switch {
	case err != nil:
		fmt.Fprintf(&out, "failed to call dmesg --level due to: %s\n", err)
	case len(bytes.TrimSpace(warnings)) == 0:
		out.WriteString("no warnings or errors in the kernel ring buffer\n")
	default:
		out.Write(warnings)
	}
	all, err := commandOutputErr(ctx, "dmesg")
	if err != nil {
		fmt.Fprintf(&out, "failed to call dmesg due to: %s\n", err)
		return out.Bytes()
	}
	fmt.Fprintf(&out, "-- last %d lines, all levels --\n", dmesgRecentLines)
	out.Write(lastLines(all, dmesgRecentLines))
	return out.Bytes()
}

func lastLines(data []byte, n int) []byte {
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// ~~~~ systemd ~~~~

var systemdShowProperties = []string{
	"Id", "ActiveState", "SubState", "Result", "NRestarts", "ExecMainPID",
	"ExecMainStatus", "ActiveEnterTimestamp", "MemoryCurrent",
}

// systemdStatus writes one line per service that is running, failed, or
// between states, with its restart count. It replaces 'systemctl status' for
// a fixed pair of units, which was mostly drop-in paths and ExecStartPre lines
// and did not cover the other node agents at all.
func systemdStatus(ctx context.Context) []byte {
	list, err := commandOutputErr(ctx, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		return []byte(fmt.Sprintf("failed to call systemctl list-units due to: %s", err))
	}
	var units []string
	for _, line := range strings.Split(string(list), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		unit, active, sub := f[0], f[2], f[3]
		// boot-time oneshots that completed, and units that never ran.
		if active == "inactive" || (active == "active" && sub == "exited") {
			continue
		}
		units = append(units, unit)
	}
	if len(units) == 0 {
		return []byte("no running or failed services")
	}
	args := []string{"show", "--no-pager", "-p", strings.Join(systemdShowProperties, ",")}
	shown, err := commandOutputErr(ctx, "systemctl", append(args, units...)...)
	if err != nil {
		return []byte(fmt.Sprintf("failed to call systemctl show due to: %s", err))
	}
	return formatSystemdShow(shown)
}

type unitState struct {
	props    map[string]string
	restarts int
	problem  bool
}

func formatSystemdShow(data []byte) []byte {
	var states []unitState
	for _, block := range strings.Split(strings.TrimSpace(string(data)), "\n\n") {
		props := make(map[string]string)
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				props[k] = v
			}
		}
		if props["Id"] == "" {
			continue
		}
		restarts, _ := strconv.Atoi(props["NRestarts"])
		problem := props["ActiveState"] != "active" || props["SubState"] != "running" ||
			(props["Result"] != "" && props["Result"] != "success")
		states = append(states, unitState{props: props, restarts: restarts, problem: problem})
	}
	// problems first, then the most restarted, because this section is cut
	// from the end.
	sort.SliceStable(states, func(i, j int) bool {
		if states[i].problem != states[j].problem {
			return states[i].problem
		}
		if states[i].restarts != states[j].restarts {
			return states[i].restarts > states[j].restarts
		}
		return states[i].props["Id"] < states[j].props["Id"]
	})
	var out bytes.Buffer
	for _, s := range states {
		p := s.props
		fmt.Fprintf(&out, "%s %s/%s restarts=%d", strings.TrimSuffix(p["Id"], ".service"), p["ActiveState"], p["SubState"], s.restarts)
		if r := p["Result"]; r != "" && r != "success" {
			fmt.Fprintf(&out, " result=%s status=%s", r, p["ExecMainStatus"])
		}
		if ts := p["ActiveEnterTimestamp"]; ts != "" {
			// drop the weekday
			if _, rest, ok := strings.Cut(ts, " "); ok {
				ts = rest
			}
			fmt.Fprintf(&out, " since=%q", ts)
		}
		if pid := p["ExecMainPID"]; pid != "" && pid != "0" {
			fmt.Fprintf(&out, " pid=%s", pid)
		}
		if mem, err := strconv.ParseUint(p["MemoryCurrent"], 10, 64); err == nil && mem != ^uint64(0) {
			fmt.Fprintf(&out, " mem=%s", formatBytes(mem))
		}
		out.WriteString("\n")
	}
	return out.Bytes()
}

// ~~~~ journal ~~~~

// agentUnits are the node agents whose warnings and errors are written to the
// "agents" section. kubelet and containerd have sections of their own.
var agentUnits = []string{
	"ipamd", "aws-network-policy-agent", "eks-pod-identity-agent",
	"eks-healthchecker", "eks-ebs-csi-driver", "eks-node-monitoring-agent",
}

const maxJournalLine = 600

type journalEntry struct {
	Message json.RawMessage `json:"MESSAGE"`
	Unit    string          `json:"_SYSTEMD_UNIT"`
	// UNIT is set on systemd's own messages about a unit, whose _SYSTEMD_UNIT
	// is init.scope.
	AboutUnit string `json:"UNIT"`
	Priority  string `json:"PRIORITY"`
	Realtime  string `json:"__REALTIME_TIMESTAMP"`
}

// message decodes MESSAGE, which journald stores as a byte array when it is
// not valid UTF-8.
func (e journalEntry) message() string {
	var s string
	if err := json.Unmarshal(e.Message, &s); err == nil {
		return s
	}
	var raw []byte
	var ints []int
	if err := json.Unmarshal(e.Message, &ints); err == nil {
		for _, i := range ints {
			raw = append(raw, byte(i))
		}
	}
	return strings.ToValidUTF8(string(raw), "?")
}

func (e journalEntry) time() time.Time {
	usec, _ := strconv.ParseInt(e.Realtime, 10, 64)
	return time.UnixMicro(usec).UTC()
}

var (
	// klog: "E1128 11:10:32.142063    2174 pod_workers.go:1338] msg"
	klogRe = regexp.MustCompile(`^([IWEF])\d{4} \d{2}:\d{2}:\d{2}\.\d+\s+\d+ ([^\]]+)\] ?(.*)$`)
	// logrus: time="..." level=info msg="..."
	logrusLevelRe = regexp.MustCompile(`\blevel=(\w+)`)
	logrusMsgRe   = regexp.MustCompile(`\bmsg="((?:[^"\\]|\\.)*)"`)
	// CoreDNS plugins: "[INFO] 172.20.0.10:54715 - 21090 ..."
	bracketLevelRe = regexp.MustCompile(`^\[(DEBUG|INFO|WARNING|ERROR|FATAL)\] `)
	// systemd's messages about a unit that are worth keeping; the rest
	// (Starting, Started, Stopped, Consumed ...) only restate the systemd
	// section.
	systemdNoteworthyRe = regexp.MustCompile(`(?i)fail|exited|watchdog|restart|killed|dumped|timed out|oom`)
	// digits and hex ids, masked to group lines that differ only by them.
	variableRe = regexp.MustCompile(`0x[0-9a-fA-F]+|[0-9a-f]{8,}|\d+`)
)

// severity levels, ordered.
const (
	sevDebug = iota
	sevInfo
	sevUnknown
	sevWarning
	sevError
)

// classify returns the severity of a log line and the key it is grouped by.
// The key leaves out what varies between repeats of the same problem (the
// pod, the timestamp, ids), so that one failure hitting fifty pods is written
// once with a count instead of fifty times.
func classify(msg, priority string) (int, string) {
	if m := klogRe.FindStringSubmatch(msg); m != nil {
		sev := map[string]int{"I": sevInfo, "W": sevWarning, "E": sevError, "F": sevError}[m[1]]
		text := m[3]
		// structured klog: the message is the first quoted string.
		if strings.HasPrefix(text, `"`) {
			if end := strings.Index(text[1:], `"`); end >= 0 {
				text = text[:end+2]
			}
		}
		return sev, m[2] + " " + variableRe.ReplaceAllString(text, "#")
	}
	if m := logrusLevelRe.FindStringSubmatch(msg); m != nil {
		key := msg
		if mm := logrusMsgRe.FindStringSubmatch(msg); mm != nil {
			key = mm[1]
		}
		return levelSeverity(m[1]), variableRe.ReplaceAllString(key, "#")
	}
	if m := bracketLevelRe.FindStringSubmatch(msg); m != nil {
		return levelSeverity(m[1]), variableRe.ReplaceAllString(msg, "#")
	}
	if strings.HasPrefix(msg, "{") {
		var fields map[string]any
		if json.Unmarshal([]byte(msg), &fields) == nil {
			level, _ := fields["level"].(string)
			text, _ := fields["msg"].(string)
			if level != "" {
				return levelSeverity(level), variableRe.ReplaceAllString(text, "#")
			}
		}
	}
	// lines without a level of their own, such as a panic or systemd's own
	// messages, keep the journal priority. Unknown lines are kept: a Go panic
	// trace is written at the default priority.
	sev := sevUnknown
	if p, err := strconv.Atoi(priority); err == nil && p <= 4 {
		sev = sevWarning
	}
	return sev, variableRe.ReplaceAllString(msg, "#")
}

func levelSeverity(level string) int {
	switch strings.ToLower(level) {
	case "trace", "debug":
		return sevDebug
	case "info", "notice":
		return sevInfo
	case "warn", "warning":
		return sevWarning
	case "error", "err", "fatal", "panic", "crit", "critical", "dpanic":
		return sevError
	}
	return sevUnknown
}

// journalWindow is how far back the journal sections read. Older entries are
// covered by the previous cycle's dump, and a service that has stopped
// logging is visible in the systemd section.
func journalWindow(interval time.Duration) time.Duration {
	return max(2*interval, 10*time.Minute)
}

// journalSection writes the warnings and errors that the units logged within
// the window, grouped by message, oldest group first so that the section cut
// from the start keeps the newest. Info and debug lines are counted, not
// written: they are most of the volume, and on a healthy containerd they are
// its startup lines from hours earlier.
func journalSection(ctx context.Context, window time.Duration, units ...string) []byte {
	args := []string{"-o", "json", "--output-fields=MESSAGE,PRIORITY,_SYSTEMD_UNIT,UNIT",
		"--since", fmt.Sprintf("-%ds", int(window.Seconds())), "--lines", journalMaxLines, "--no-pager"}
	for _, unit := range units {
		args = append(args, "--unit", unit)
	}
	data, err := commandOutputErr(ctx, "journalctl", args...)
	if err != nil {
		return []byte(fmt.Sprintf("failed to call journalctl due to: %s", err))
	}
	return formatJournal(data, window, len(units) > 1)
}

type journalGroup struct {
	last       string
	unit       string
	count      int
	first, end time.Time
}

func formatJournal(data []byte, window time.Duration, withUnit bool) []byte {
	var groups []*journalGroup
	byKey := make(map[string]*journalGroup)
	total, dropped := 0, 0
	var last *journalGroup
	var lastKept bool
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e journalEntry
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		total++
		msg := strings.TrimRight(e.message(), "\n")
		// a multi-line message (a klog err=<...> block, a stack trace) arrives
		// one journal entry per line; the continuation lines belong to the
		// entry before them, kept or dropped with it.
		if continuation(msg) && last != nil {
			if lastKept && len(last.last) < maxJournalLine {
				last.last += "\n  " + strings.TrimSpace(msg)
			}
			continue
		}
		unit := e.Unit
		systemdNote := e.AboutUnit != "" && (unit == "init.scope" || unit == "")
		if systemdNote {
			unit = e.AboutUnit
		}
		sev, key := classify(msg, e.Priority)
		if systemdNote {
			sev = sevInfo
			if systemdNoteworthyRe.MatchString(msg) {
				sev = sevWarning
			}
		}
		if sev < sevUnknown {
			dropped++
			lastKept = false
			continue
		}
		key = unit + "\x00" + key
		g, ok := byKey[key]
		if !ok {
			g = &journalGroup{first: e.time(), unit: strings.TrimSuffix(unit, ".service")}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.count++
		g.last, g.end = msg, e.time()
		last, lastKept = g, true
	}
	// oldest last occurrence first.
	slices.SortStableFunc(groups, func(a, b *journalGroup) int { return a.end.Compare(b.end) })

	var out bytes.Buffer
	for _, g := range groups {
		msg := g.last
		if len(msg) > maxJournalLine {
			msg = msg[:maxJournalLine] + "..."
		}
		// klog and logrus lines carry their own time; the rest get one.
		if !klogRe.MatchString(msg) && !strings.Contains(msg, `time="`) {
			msg = g.end.Format("15:04:05") + " " + msg
		}
		if withUnit {
			msg = g.unit + ": " + msg
		}
		out.WriteString(msg)
		if g.count > 1 {
			fmt.Fprintf(&out, " [x%d since %s]", g.count, g.first.Format("15:04:05"))
		}
		out.WriteString("\n")
	}
	// the summary goes last so that cutting from the start keeps it.
	fmt.Fprintf(&out, "-- last %s: %d entries, %d info/debug not shown, %d warning/error groups --\n",
		window, total, dropped, len(groups))
	return out.Bytes()
}

// continuation reports whether a journal line continues the entry before it.
func continuation(msg string) bool {
	return strings.HasPrefix(msg, "\t") || strings.HasPrefix(msg, " >") || msg == ">"
}

// ~~~~ ipamd ~~~~

// ipamdLog writes ipamd's log without its debug lines, with repeats grouped.
// A starting ipamd writes mostly debug lines, which filled the section.
func ipamdLog() []byte {
	data := readFileTail("/var/log/aws-routed-eni/ipamd.log", maxTailReadBytes)
	return filterLogLines(data)
}

// filterLogLines drops the debug lines of a plain log file and groups repeats
// of the rest, keeping file order by last occurrence.
func filterLogLines(data []byte) []byte {
	type group struct {
		line  string
		count int
		order int
	}
	byKey := make(map[string]*group)
	var groups []*group
	total, dropped := 0, 0
	for i, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		total++
		sev, key := classify(line, "")
		if sev == sevDebug {
			dropped++
			continue
		}
		g, ok := byKey[key]
		if !ok {
			g = &group{}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.line, g.order = line, i
		g.count++
	}
	slices.SortStableFunc(groups, func(a, b *group) int { return a.order - b.order })
	var out bytes.Buffer
	for _, g := range groups {
		out.WriteString(g.line)
		if g.count > 1 {
			fmt.Fprintf(&out, " [x%d]", g.count)
		}
		out.WriteString("\n")
	}
	fmt.Fprintf(&out, "-- %d lines read, %d debug not shown --\n", total, dropped)
	return out.Bytes()
}

// ~~~~ helpers ~~~~

// commandOutputErr is commandOutput that returns the failure as an error
// instead of as the section body, for collectors that combine several
// commands.
func commandOutputErr(ctx context.Context, name string, arg ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(bytes.TrimSpace(exitErr.Stderr)) > 0 {
		err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exitErr.Stderr))
	}
	return out, err
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%dB", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(b)/float64(div), "KMGTPE"[exp])
}

func formatAge(d time.Duration) string {
	switch {
	case d < 0:
		return "-"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
