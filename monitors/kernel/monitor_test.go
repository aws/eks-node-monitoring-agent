package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"golang.org/x/sys/unix"

	"github.com/aws/eks-node-monitoring-agent/api/monitor"
	"github.com/aws/eks-node-monitoring-agent/api/monitor/resource"
)

// mockObserver provides a simple channel-based observer for testing
type mockObserver struct {
	ch chan string
}

func newMockObserver() *mockObserver {
	return &mockObserver{
		ch: make(chan string, 100),
	}
}

func (m *mockObserver) Subscribe() <-chan string {
	return m.ch
}

func (m *mockObserver) Broadcast(source, message string) {
	m.ch <- message
}

type mockManager struct {
	err       error
	obs       *mockObserver
	res       chan monitor.Condition
	observers map[string]*mockObserver
}

func (m *mockManager) Subscribe(rType resource.Type, rParts []resource.Part) (<-chan string, error) {
	if m.err != nil {
		return nil, m.err
	}
	// Create a unique key for this subscription
	key := string(rType)
	for _, part := range rParts {
		key += "-" + string(part)
	}

	// Return existing observer or create new one
	if m.observers == nil {
		m.observers = make(map[string]*mockObserver)
	}
	if obs, exists := m.observers[key]; exists {
		return obs.Subscribe(), nil
	}

	// Create new observer for this subscription
	obs := newMockObserver()
	m.observers[key] = obs
	return obs.Subscribe(), nil
}

func (m *mockManager) Notify(ctx context.Context, condition monitor.Condition) error {
	m.res <- condition
	return nil
}

func TestKernelMonitor(t *testing.T) {
	for _, testCase := range []struct {
		log          string
		reason       string
		resourceType resource.Type
		resourcePart string
		monitor.Severity
		// only asserted when set
		message string
	}{
		{"[Mon Jan 1 12:34:56 2022] BUG: something bad happened", "KernelBug", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, ""},
		{"watchdog: BUG: soft lockup - CPU#6 stuck for 23s! [VM Thread:4054]", "SoftLockup", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, ""},
		{`.*fork/exec.*resource temporarily unavailable`, "ForkFailedOutOfPIDs", resource.ResourceTypeJournal, "kubelet", monitor.SeverityFatal, ""},
		{"failed to create new OS thread (foo; errno=11)", "ForkFailedOutOfPIDs", resource.ResourceTypeJournal, "kubelet", monitor.SeverityFatal, ""},
		{"[   32.298491][  T896] kexec[896]: segfault at 0 ip 0000000000000000 sp 00007ffeaf0ff420 error 14 in dash[561ac3c57000+4000]", "AppCrash", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, `Process "kexec" on the node has crashed`},
		{"[Wed Aug 12 19:49:58 2026] traps: chrome[1450999] trap divide error ip:5c6363ff7f04 sp:7fffb68653e0 error:0 in chrome[5c6361908000+c48d000]", "AppCrash", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, `Process "chrome" on the node has crashed`},
		{"[Wed Aug 12 19:49:58 2026] traps: app[1234] general protection fault ip:5c6363ff7f04 sp:7fffb68653e0 error:0 in app[5c6361908000+c48d000]", "AppCrash", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, `Process "app" on the node has crashed`},
		{"task foo:123 blocked for more than 20s", "AppBlocked", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, ""},
		{"nf_conntrack: nf_conntrack: table full, dropping packet", "ConntrackExceededKernel", resource.ResourceTypeDmesg, "", monitor.SeverityWarning, ""},
	} {
		t.Run(testCase.log, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			kernelMonitor := &KernelMonitor{}
			mockManager := mockManager{
				res: make(chan monitor.Condition, 5),
			}
			kernelMonitor.Register(ctx, &mockManager)
			// Give goroutines time to start
			time.Sleep(10 * time.Millisecond)

			// Get the correct observer for this resource type
			key := string(testCase.resourceType)
			if testCase.resourcePart != "" {
				key += "-" + testCase.resourcePart
			}
			obs := mockManager.observers[key]
			if obs == nil {
				t.Fatalf("observer not found for key: %s", key)
			}
			obs.Broadcast("mock", testCase.log)
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case monitorResult := <-mockManager.res:
				assert.Equal(t, testCase.reason, monitorResult.Reason)
				assert.Equal(t, testCase.Severity, monitorResult.Severity)
				if testCase.message != "" {
					assert.Equal(t, testCase.message, monitorResult.Message)
				}
			}
		})
	}

	t.Run("RapidCron", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := mockManager{
			res: make(chan monitor.Condition, 5),
		}
		mon.Register(ctx, &mockManager)
		// Give goroutines time to start
		time.Sleep(10 * time.Millisecond)

		// Get the cron file observer
		// The key will be "file-/host/var/log/cron.log" or similar
		var cronObs *mockObserver
		for key, obs := range mockManager.observers {
			if strings.Contains(key, "file") && strings.Contains(key, "cron") {
				cronObs = obs
				break
			}
		}
		if cronObs == nil {
			t.Fatal("cron observer not found")
		}

		cronObs.Broadcast("mock", "Sep 17 21:44:01 dev-dsk CROND[13867]: (root) CMD (/usr/hostidentity/bin/hostidentity_generate_aea_jwt.pl)")
		cronObs.Broadcast("mock", "Sep 17 21:44:01 dev-dsk CROND[13867]: (root) CMD (/usr/hostidentity/bin/hostidentity_generate_aea_jwt.pl)")
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, "RapidCron", monitorResult.Reason)
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
		}
	})

	t.Run("AppCrashIgnoresIntentionalTrap", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		line := "[Wed Aug 12 19:49:58 2026] traps: chrome[1450999] trap int3 ip:5c6363ff7f04 sp:7fffb68653e0 error:0 in chrome[5c6361908000+c48d000]"
		if err := mon.handleDmesg(line); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("AppCrashIgnoresInvalidOpcode", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		// __builtin_trap() lowers to ud2 and prints "trap invalid opcode", which is a
		// wrong-binary problem rather than a node problem, so it is not in the allowlist
		line := "[Wed Aug 12 19:49:58 2026] traps: app[1234] trap invalid opcode ip:5c6363ff7f04 sp:7fffb68653e0 error:0 in app[5c6361908000+c48d000]"
		if err := mon.handleDmesg(line); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("SubscribeError", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockError := fmt.Errorf("mock error")
		mockManager := &mockManager{err: mockError}
		actualError := mon.Register(ctx, mockManager)
		assert.EqualError(t, actualError, mockError.Error())
	})
}

func TestKernelPeriodic(t *testing.T) {
	t.Run("MaxOpenFilesNoop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkOpenedFiles(1, 10); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("MaxOpenFilesWarning", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkOpenedFiles(8, 10); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "ApproachingMaxOpenFiles", monitorResult.Reason)
		}
	})

	t.Run("KernelPidMaxNoop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkPids(0, 10); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("KernelPidMaxWarning", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkPids(8, 10); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "ApproachingKernelPidMax", monitorResult.Reason)
		}
	})

	t.Run("ExcessiveZombieProcessesNoop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkZombies(0); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("ExcessiveZombieProcesses", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkZombies(20); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "ExcessiveZombieProcesses", monitorResult.Reason)
		}
	})

	t.Run("LargeEnvironment", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		var envs []byte
		for i := range 1001 {
			envs = append(envs, []byte(fmt.Sprintf("%d\x00", i))...)
		}
		if err := mon.checkEnvironment(envs, 0); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "LargeEnvironment", monitorResult.Reason)
		}
	})

	t.Run("LargeEnvironmentAtThreshold", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		var envs []byte
		for i := range 1000 {
			envs = append(envs, []byte(fmt.Sprintf("%d\x00", i))...)
		}
		if err := mon.checkEnvironment(envs, 0); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("LargeEnvironmentNull", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{obs: newMockObserver(), res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		var envs []byte
		for range 5000 {
			envs = append(envs, 0)
		}
		if err := mon.checkEnvironment(envs, 0); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("ZramHighUsageNoop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)

		if err := mon.checkZram(10*1024*1024, 5*1024*1024, 1024*1024*1024, "zram0"); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))

		if err := mon.checkZram(50*1024*1024, 25*1024*1024, 1024*1024*1024, "zram1"); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))

		if err := mon.checkZram(99*1024*1024, 50*1024*1024, 1000*1024*1024, "zram2"); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("ClockUnsynchronized", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		if err := mon.checkClockSync(unix.STA_UNSYNC); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "ClockUnsynchronized", monitorResult.Reason)
		}
	})

	t.Run("ClockSynchronizedNoop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		// STA_UNSYNC clear (clock disciplined) plus an unrelated flag set must not fire.
		if err := mon.checkClockSync(unix.STA_PLL); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, 0, len(mockManager.res))
	})

	t.Run("ZramHighUsageWarning", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		mon := &KernelMonitor{}
		mockManager := &mockManager{res: make(chan monitor.Condition, 5)}
		mon.Register(ctx, mockManager)
		// 15% usage - above 10% threshold
		origSize := int64(150 * 1024 * 1024)
		compSize := int64(75 * 1024 * 1024)
		diskSize := int64(1024 * 1024 * 1024)
		if err := mon.checkZram(origSize, compSize, diskSize, "zram0"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case monitorResult := <-mockManager.res:
			assert.Equal(t, monitor.SeverityWarning, monitorResult.Severity)
			assert.Equal(t, "ZramHighUsage", monitorResult.Reason)
			assert.Contains(t, monitorResult.Message, "zram0")
			assert.Contains(t, monitorResult.Message, "capacity")
		}
	})
}
