package diagnostic

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShareBudget(t *testing.T) {
	t.Run("EverythingFits", func(t *testing.T) {
		assert.Equal(t, []int{10, 20, 30}, shareBudget([]int{10, 20, 30}, 100))
	})
	t.Run("SmallSectionsGiveUpTheirShare", func(t *testing.T) {
		// 100 over three is 33 each; the 10 byte section leaves 23 for the others.
		assert.Equal(t, []int{10, 45, 45}, shareBudget([]int{10, 1000, 1000}, 100))
	})
	t.Run("NeverOverBudget", func(t *testing.T) {
		shares := shareBudget([]int{5000, 7, 90000, 1200, 0}, 6000)
		total := 0
		for _, s := range shares {
			total += s
		}
		assert.LessOrEqual(t, total, 6000)
		assert.Equal(t, 7, shares[1])
		assert.Equal(t, 1200, shares[3])
		assert.InDelta(t, shares[0], shares[2], 1, "the sections that are cut get the same share, give or take rounding")
	})
	t.Run("NegativeBudget", func(t *testing.T) {
		assert.Equal(t, []int{0, 0}, shareBudget([]int{3, 4}, -10))
	})
}

func TestTrimSection(t *testing.T) {
	body := []byte(strings.Repeat("0123456789abcdef\n", 20)) // 340 bytes
	assert.Equal(t, body, trimSection(body, 1000, false))

	tail := trimSection(body, 150, false)
	assert.LessOrEqual(t, len(tail), 150)
	assert.True(t, strings.HasPrefix(string(tail), "[... "), "a cut from the start says so first")
	assert.True(t, strings.HasSuffix(string(tail), "0123456789abcdef\n"), "the newest lines are kept")

	head := trimSection(body, 150, true)
	assert.LessOrEqual(t, len(head), 150)
	assert.True(t, strings.HasPrefix(string(head), "0123456789abcdef\n"), "the first lines are kept")
	assert.Contains(t, string(head), "bytes cut to fit the console budget]")
}

// The whole cycle, headers included, must fit the budget however much the
// collectors return.
func TestRunOnceFitsBudget(t *testing.T) {
	big := func(context.Context) []byte { return bytes.Repeat([]byte("x\n"), 50_000) }
	small := func(context.Context) []byte { return []byte("small\n") }
	var buffer bytes.Buffer
	l := newTestLogger(&buffer, time.Minute,
		&producer{name: "a", fn: big},
		&producer{name: "b", fn: small},
		&producer{name: "c", fn: big, keepHead: true},
	)
	l.budget = 10_000

	l.RunOnce(context.Background())

	assert.LessOrEqual(t, buffer.Len(), 10_000)
	assert.Greater(t, buffer.Len(), 9_000, "the budget the small section leaves is used by the others")
	assert.Contains(t, buffer.String(), "small\n")
	assert.Equal(t, 3, strings.Count(buffer.String(), sectionMarker))
}

func TestAPIServerEndpointUnhealthyWritesChecks(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "[-]etcd failed: reason withheld\nlivez check failed")
	}))
	defer server.Close()

	body := string(testAPIServerEndpoint(server.URL))
	assert.Contains(t, body, ": 500 Internal Server Error in ")
	assert.Contains(t, body, "[-]etcd failed")
}

func withProcRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	original := procRoot
	procRoot = dir
	t.Cleanup(func() { procRoot = original })
	return dir
}

// writeProc writes a /proc/<pid> fixture. Fields after the command name start
// at field 3 (state); utime and stime are fields 14 and 15, starttime 22, rss 24.
func writeProc(t *testing.T, root string, pid, ppid int, comm string, state byte, flags, ticks, start, rssPages uint64, cmdline string) {
	t.Helper()
	stat := fmt.Sprintf("%d (%s) %c %d 1 1 0 -1 %d 0 0 0 0 %d 0 0 0 20 0 3 0 %d 1000 %d 0 0",
		pid, comm, state, ppid, flags, ticks, start, rssPages)
	writeFixture(t, filepath.Join(root, fmt.Sprint(pid), "stat"), stat)
	writeFixture(t, filepath.Join(root, fmt.Sprint(pid), "cmdline"), cmdline)
}

func TestParseProcPidStat(t *testing.T) {
	info, ok := parseProcPidStat("42 (my (weird) proc) S 1 42 42 0 -1 4194560 0 0 0 0 150 50 0 0 20 0 7 0 1234 5000 300 0")
	require.True(t, ok)
	assert.Equal(t, 42, info.pid)
	assert.Equal(t, 1, info.ppid)
	assert.Equal(t, "my (weird) proc", info.comm)
	assert.Equal(t, byte('S'), info.state)
	assert.Equal(t, uint64(200), info.ticks)
	assert.Equal(t, uint64(1234), info.startTicks)
	assert.Equal(t, 7, info.threads)
	assert.Equal(t, uint64(300*os.Getpagesize()), info.rssBytes)
	assert.False(t, info.kernel)

	_, ok = parseProcPidStat("garbage")
	assert.False(t, ok)
}

func TestProcessTable(t *testing.T) {
	root := withProcRoot(t)
	writeFixture(t, filepath.Join(root, "uptime"), "1000.00 1500.00\n")
	writeProc(t, root, 1, 0, "systemd", 'S', 0, 500, 0, 1000, "/sbin/init\x00")
	writeProc(t, root, 2, 0, "kthreadd", 'S', pfKthread, 0, 0, 0, "")
	writeProc(t, root, 77, 2, "jbd2/nvme0n1", 'D', pfKthread, 10, 100, 0, "")
	writeProc(t, root, 300, 1, "kubelet", 'S', 0, 1000, 50000, 20000, "/usr/bin/kubelet\x00--config\x00/etc/k\x00")
	writeProc(t, root, 400, 1, "spinner", 'R', 0, 100, 90000, 10, "/bin/spinner\x00")

	start := time.Now()
	p := &processTable{now: func() time.Time { return start }}
	first := string(p.collect(context.Background()))
	assert.Contains(t, first, "procs=5 user=3 kernel=2")
	assert.Contains(t, first, "uninterruptible(D)=1")
	assert.Contains(t, first, "since start")
	assert.Contains(t, first, "[jbd2/nvme0n1]", "D state kernel threads are listed")
	assert.NotContains(t, first, "[kthreadd]", "kernel threads are not in the top lists")
	assert.Contains(t, first, "/usr/bin/kubelet --config /etc/k")
	assert.Less(t, strings.Index(first, "uninterruptible (D)"), strings.Index(first, "top 15 by cpu"), "D state is written first")

	// 60s later the spinner used 60s of cpu, kubelet none.
	writeProc(t, root, 400, 1, "spinner", 'R', 0, 100+6000, 90000, 10, "/bin/spinner\x00")
	writeFixture(t, filepath.Join(root, "uptime"), "1060.00 1500.00\n")
	p.now = func() time.Time { return start.Add(time.Minute) }
	second := string(p.collect(context.Background()))
	assert.Contains(t, second, "last 1m0s")
	cpuTable := second[strings.Index(second, "top 15 by cpu"):]
	firstRow := strings.Split(cpuTable, "\n")[2]
	assert.True(t, strings.HasPrefix(firstRow, "400 "), "the busiest process over the interval is first, got %q", firstRow)
	assert.Contains(t, firstRow, " 100.0 ")
}

func TestSystemSummary(t *testing.T) {
	root := withProcRoot(t)
	writeFixture(t, filepath.Join(root, "uptime"), "7260.5 100\n")
	writeFixture(t, filepath.Join(root, "loadavg"), "0.50 0.40 0.30 3/412 999\n")
	writeFixture(t, filepath.Join(root, "stat"), "cpu  100 0 100 700 50 0 0 50 0 0\ncpu0 1 1 1 1\ncpu1 1 1 1 1\nintr 1\n")
	writeFixture(t, filepath.Join(root, "sys/kernel/pid_max"), "4194304\n")
	writeFixture(t, filepath.Join(root, "sys/kernel/threads-max"), "30000\n")
	writeFixture(t, filepath.Join(root, "sys/net/netfilter/nf_conntrack_count"), "120\n")
	writeFixture(t, filepath.Join(root, "sys/net/netfilter/nf_conntrack_max"), "131072\n")
	writeFixture(t, filepath.Join(root, "sys/fs/file-nr"), "2048\t0\t9223372036854775807\n")

	start := time.Now()
	s := &systemSummary{now: func() time.Time { return start }}
	out := string(s.collect(context.Background()))
	assert.Contains(t, out, "uptime=2h1m load=0.50/0.40/0.30 runnable/threads=3/412")
	assert.Contains(t, out, "cpu(since boot, 2 cpus) user=10.0% sys=10.0% iowait=5.0% irq=0.0% steal=5.0% idle=70.0%")
	assert.Contains(t, out, "threads=412/30000 pid_max=412/4194304 conntrack=120/131072 fds=2048/9223372036854775807")

	// all of the next 100 ticks are steal.
	writeFixture(t, filepath.Join(root, "stat"), "cpu  100 0 100 700 50 0 0 150 0 0\n")
	s.now = func() time.Time { return start.Add(5 * time.Minute) }
	assert.Contains(t, string(s.collect(context.Background())), "cpu(last 5m0s, 0 cpus) user=0.0% sys=0.0% iowait=0.0% irq=0.0% steal=100.0% idle=0.0%")
}

func TestParseMountinfo(t *testing.T) {
	data := []byte(strings.Join([]string{
		`24 1 259:3 / / ro,relatime shared:1 - ext4 /dev/root ro`,
		`30 24 0:25 / /run rw shared:2 - tmpfs tmpfs rw`,
		`40 24 259:7 / /local rw shared:3 - xfs /dev/nvme1n1p1 rw`,
		`41 24 259:7 /var /var rw shared:3 - xfs /dev/nvme1n1p1 rw`,
		`42 24 259:7 /opt /opt rw shared:3 - xfs /dev/nvme1n1p1 rw`,
		`50 40 0:60 / /var/lib/kubelet/pods/x/volumes/kubernetes.io~projected/kube-api-access-1 rw - tmpfs tmpfs rw`,
		`51 40 0:61 / /mnt/my\040share rw - nfs4 fs-1.efs:/ rw`,
		`52 40 0:62 / /sys/fs/cgroup rw - cgroup2 cgroup2 rw`,
	}, "\n"))
	mounts := parseMountinfo(data)
	require.Len(t, mounts, 3)
	assert.Equal(t, mountEntry{device: "259:3", mountPoint: "/", fsType: "ext4", source: "/dev/root"}, mounts[0])
	assert.Equal(t, mountEntry{device: "259:7", mountPoint: "/local", fsType: "xfs", source: "/dev/nvme1n1p1", others: 2}, mounts[1])
	assert.Equal(t, "/mnt/my share", mounts[2].mountPoint)
	assert.Equal(t, "nfs4", mounts[2].fsType)
}

func TestDiskUsage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mountinfo")
	writeFixture(t, path, fmt.Sprintf("24 1 259:3 / %s rw - ext4 /dev/test rw\n30 1 0:2 / /dev/shm rw - tmpfs tmpfs rw\n", dir))
	original := mountinfoPath
	mountinfoPath = path
	t.Cleanup(func() { mountinfoPath = original })

	out := string(diskUsage(context.Background()))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, out)
	assert.True(t, strings.HasPrefix(lines[0], "SOURCE"))
	assert.Contains(t, lines[1], "/dev/test")
	assert.Contains(t, lines[1], dir)
}

func TestFormatSystemdShow(t *testing.T) {
	out := string(formatSystemdShow([]byte(strings.Join([]string{
		"Id=kubelet.service\nActiveState=active\nSubState=running\nResult=success\nNRestarts=0\nExecMainPID=2174\nExecMainStatus=0\nActiveEnterTimestamp=Fri 2026-11-27 17:06:29 UTC\nMemoryCurrent=170393600",
		"Id=ipamd.service\nActiveState=active\nSubState=running\nResult=success\nNRestarts=4\nExecMainPID=99\nExecMainStatus=0\nActiveEnterTimestamp=Fri 2026-11-27 18:00:00 UTC\nMemoryCurrent=[not set]",
		"Id=coredns.service\nActiveState=activating\nSubState=auto-restart\nResult=core-dump\nNRestarts=35\nExecMainPID=0\nExecMainStatus=6\nActiveEnterTimestamp=\nMemoryCurrent=18446744073709551615",
	}, "\n\n"))))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, "coredns activating/auto-restart restarts=35 result=core-dump status=6", lines[0], "a unit in trouble is first")
	assert.Equal(t, `ipamd active/running restarts=4 since="2026-11-27 18:00:00 UTC" pid=99`, lines[1], "then the most restarted")
	assert.Equal(t, `kubelet active/running restarts=0 since="2026-11-27 17:06:29 UTC" pid=2174 mem=162.5M`, lines[2])
}

func journalLine(t *testing.T, unit, priority string, at time.Time, msg string) string {
	t.Helper()
	return fmt.Sprintf(`{"MESSAGE":%q,"PRIORITY":%q,"_SYSTEMD_UNIT":%q,"__REALTIME_TIMESTAMP":"%d"}`, msg, priority, unit, at.UnixMicro())
}

func TestFormatJournal(t *testing.T) {
	at := time.Date(2026, 11, 28, 11, 10, 0, 0, time.UTC)
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, journalLine(t, "kubelet.service", "6", at.Add(time.Duration(i)*time.Second),
			fmt.Sprintf(`E1128 11:10:%02d.142063    2174 pod_workers.go:1338] "Error syncing pod, skipping" err="unmounted volumes=[storage]: context deadline exceeded" pod="ns/demo-%d" podUID="uid-%d"`, i, i, i)))
	}
	lines = append(lines,
		journalLine(t, "kubelet.service", "6", at.Add(time.Minute), `I1128 11:11:00.000000    2174 kubelet.go:100] "SyncLoop UPDATE" source="api"`),
		journalLine(t, "kubelet.service", "6", at.Add(2*time.Minute), `W1128 11:12:00.000000    2174 reflector.go:500] watch of *v1.Pod ended`),
		journalLine(t, "kubelet.service", "6", at.Add(3*time.Minute), `panic: runtime error: invalid memory address`),
		`{"MESSAGE":[104,105,255],"PRIORITY":"3","_SYSTEMD_UNIT":"kubelet.service","__REALTIME_TIMESTAMP":"1"}`,
		`not json`,
	)

	out := string(formatJournal([]byte(strings.Join(lines, "\n")), 10*time.Minute, false))
	assert.Equal(t, 1, strings.Count(out, "Error syncing pod"), "repeats are written once:\n%s", out)
	assert.Contains(t, out, `pod="ns/demo-19"`, "the last occurrence is the one written")
	assert.Contains(t, out, "[x20 since 11:10:00]")
	assert.NotContains(t, out, "SyncLoop UPDATE", "info lines are not written")
	assert.Contains(t, out, "watch of *v1.Pod ended")
	assert.Contains(t, out, "11:13:00 panic: runtime error", "a line without a level is kept, with a time")
	assert.Contains(t, out, "hi?", "a non UTF-8 message is decoded")
	assert.True(t, strings.HasSuffix(out, "-- last 10m0s: 24 entries, 1 info/debug not shown, 4 warning/error groups --\n"), out)
	assert.Less(t, strings.Index(out, "Error syncing pod"), strings.Index(out, "panic:"), "oldest group first")
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		msg, priority string
		sev           int
	}{
		{`time="2026-11-27T17:06:28Z" level=info msg="loading plugin" id=io.containerd.grpc.v1.tasks`, "6", sevInfo},
		{`time="2026-11-27T17:06:28Z" level=error msg="failed to pull image" image=foo`, "6", sevError},
		{`{"level":"debug","ts":"2026-11-28T11:10:34.654Z","msg":"Successfully checked cidrs releasing"}`, "6", sevDebug},
		{`{"level":"warn","msg":"failed to reach IMDS"}`, "6", sevWarning},
		{`Started kubelet.`, "6", sevUnknown},
		{`kubelet.service: Watchdog timeout (limit 30s)!`, "2", sevWarning},
	} {
		sev, _ := classify(tc.msg, tc.priority)
		assert.Equal(t, tc.sev, sev, tc.msg)
	}
	// repeats of a logrus line with different ids share a key.
	_, a := classify(`time="1" level=error msg="failed to start container 1234abcd5678" id=1`, "6")
	_, b := classify(`time="2" level=error msg="failed to start container 9999eeee0000" id=2`, "6")
	assert.Equal(t, a, b)
}

func TestFormatHelpers(t *testing.T) {
	assert.Equal(t, "512B", formatBytes(512))
	assert.Equal(t, "1.5K", formatBytes(1536))
	assert.Equal(t, "2.0G", formatBytes(2<<30))
	assert.Equal(t, "45s", formatAge(45*time.Second))
	assert.Equal(t, "18h3m", formatAge(18*time.Hour+3*time.Minute))
	assert.Equal(t, "3d", formatAge(80*time.Hour))
	assert.Equal(t, "b\nc\n", string(lastLines([]byte("a\nb\nc\n"), 2)))
}

func TestFormatJournalNoise(t *testing.T) {
	at := time.Date(2026, 12, 1, 22, 5, 0, 0, time.UTC)
	systemd := func(unit, msg string) string {
		return fmt.Sprintf(`{"MESSAGE":%q,"PRIORITY":"6","_SYSTEMD_UNIT":"init.scope","UNIT":%q,"__REALTIME_TIMESTAMP":"%d"}`, msg, unit, at.UnixMicro())
	}
	lines := []string{
		journalLine(t, "coredns.service", "6", at, `[INFO] 172.20.0.10:54715 - 21090 "A IN foo.svc.cluster.local. udp 93 false 1232" NXDOMAIN qr,aa,rd 175 0.000210616s`),
		journalLine(t, "coredns.service", "6", at, `[ERROR] plugin/errors: 2 example.com. A: read udp 10.0.0.1:1->10.0.0.2:53: i/o timeout`),
		systemd("ipamd.service", "Stopping aws k8s agent IPAMD..."),
		systemd("ipamd.service", "ipamd.service: Consumed 1.647s CPU time, 200.3M memory peak."),
		systemd("ipamd.service", "ipamd.service: Scheduled restart job, restart counter is at 3."),
		systemd("ipamd.service", "ipamd.service: Main process exited, code=dumped, status=6/ABRT"),
		journalLine(t, "kubelet.service", "6", at, `E1201 22:04:59.141348    1736 plugin.go:418] "Failed to provide credentials for image" err=<`),
		journalLine(t, "kubelet.service", "6", at, "\tfailed to get credential from external registry credential provider"),
		journalLine(t, "kubelet.service", "6", at, ` > provider="ecr-credential-provider"`),
		journalLine(t, "kubelet.service", "6", at, `I1201 22:05:00.000000    1736 kubelet.go:1] "info with a block" err=<`),
		journalLine(t, "kubelet.service", "6", at, "\tthis continuation belongs to a dropped line"),
	}
	out := string(formatJournal([]byte(strings.Join(lines, "\n")), 10*time.Minute, true))
	assert.NotContains(t, out, "NXDOMAIN", "coredns query logs are info")
	assert.Contains(t, out, "coredns: 22:05:00 [ERROR] plugin/errors")
	assert.NotContains(t, out, "Stopping aws k8s agent")
	assert.NotContains(t, out, "Consumed 1.647s")
	assert.Contains(t, out, "ipamd: 22:05:00 ipamd.service: Scheduled restart job", "systemd's notes are labelled with their unit")
	assert.Contains(t, out, "Main process exited, code=dumped")
	assert.NotContains(t, out, "init.scope")
	assert.Contains(t, out, "err=<\n  failed to get credential from external registry credential provider\n  > provider=\"ecr-credential-provider\"\n",
		"continuation lines are attached to their entry")
	assert.NotContains(t, out, "belongs to a dropped line")
}

func TestFilterLogLines(t *testing.T) {
	data := strings.Join([]string{
		`{"level":"debug","ts":"2026-12-01T22:05:41.1Z","msg":"Successfully checked cidrs releasing, next attempt is in 2m0s"}`,
		`{"level":"info","ts":"2026-12-01T22:05:41.2Z","msg":"Sweeper found total /32 cidrs (8) less than or equal to bufferSize (16), skip release"}`,
		`{"level":"error","ts":"2026-12-01T22:05:42.0Z","msg":"failed to attach ENI eni-0123456789abcdef0"}`,
		`{"level":"info","ts":"2026-12-01T22:07:41.2Z","msg":"Sweeper found total /32 cidrs (9) less than or equal to bufferSize (16), skip release"}`,
	}, "\n")
	out := string(filterLogLines([]byte(data)))
	assert.NotContains(t, out, "Successfully checked cidrs")
	assert.Equal(t, 1, strings.Count(out, "Sweeper found"))
	assert.Contains(t, out, `(9) less than or equal to bufferSize (16), skip release"} [x2]`)
	assert.Less(t, strings.Index(out, "failed to attach"), strings.Index(out, "Sweeper found"), "ordered by last occurrence")
	assert.True(t, strings.HasSuffix(out, "-- 4 lines read, 1 debug not shown --\n"))
}

func TestProcessTableBaseline(t *testing.T) {
	root := withProcRoot(t)
	writeFixture(t, filepath.Join(root, "uptime"), "1000.00 1500.00\n")
	writeProc(t, root, 300, 1, "kubelet", 'S', 0, 1000, 50000, 20000, "/usr/bin/kubelet\x00")
	p := &processTable{now: time.Now, baseline: 50 * time.Millisecond}
	out := string(p.collect(context.Background()))
	assert.Contains(t, out, "(% of one cpu, last ", "the first collection compares with a baseline sample")
	assert.NotContains(t, out, "since start")
}
