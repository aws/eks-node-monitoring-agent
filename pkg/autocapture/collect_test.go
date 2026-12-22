package autocapture

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/aws/eks-node-monitoring-agent/api/v1alpha1"
	"github.com/aws/eks-node-monitoring-agent/pkg/conditions"
	"github.com/aws/eks-node-monitoring-agent/pkg/config"
	"github.com/aws/eks-node-monitoring-agent/pkg/log_collector/collect"
	"github.com/aws/eks-node-monitoring-agent/pkg/logcollection"
)

// Step names come from the collector's type name, so each fake gets its own type.
type fakeCollector struct{ fn func(*collect.Accessor) error }

func (f *fakeCollector) Collect(acc *collect.Accessor) error {
	if f.fn == nil {
		return nil
	}
	return f.fn(acc)
}

type (
	alpha   struct{ fakeCollector }
	bravo   struct{ fakeCollector }
	charlie struct{ fakeCollector }
	delta   struct{ fakeCollector }
)

// A round total makes the percentage limit an exact number of bytes.
const (
	testTotal = 100 << 30
	testLimit = testTotal * minFreePercent / 100
)

var baseAndNetworking = []v1alpha1.LogCategory{v1alpha1.LogCategoryBase, v1alpha1.LogCategoryNetworking}

// delta is in both categories, like the real collectors that are shared.
func fixture() map[v1alpha1.LogCategory][]collect.Collector {
	return map[v1alpha1.LogCategory][]collect.Collector{
		v1alpha1.LogCategoryBase:       {&alpha{}, &bravo{}, &delta{}},
		v1alpha1.LogCategoryNetworking: {&charlie{}, &delta{}},
	}
}

func fakeGet(byCategory map[v1alpha1.LogCategory][]collect.Collector) func(...v1alpha1.LogCategory) []collect.Collector {
	return func(categories ...v1alpha1.LogCategory) (out []collect.Collector) {
		for _, category := range categories {
			out = append(out, byCategory[category]...)
		}
		return out
	}
}

// testDeps fakes the host and returns the step root, an empty folder, so tests
// can check that no step folder is left behind. TMPDIR points at another empty
// folder so a step folder in the wrong place cannot go unnoticed.
func testDeps(t *testing.T, byCategory map[v1alpha1.LogCategory][]collect.Collector) (collectDeps, string) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	stepRoot := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(tmp, "none")) // keep NewAccessor off the developer's AWS config
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(tmp, "none"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return collectDeps{
		stepRoot:   stepRoot,
		freeDisk:   func(string) (uint64, uint64, error) { return testTotal, testTotal, nil },
		collectors: fakeGet(byCategory),
	}, stepRoot
}

var testTrigger = Trigger{
	Condition:  conditions.NetworkingReady,
	Reason:     "InterfaceDown",
	Message:    "eth0 is down",
	At:         time.Date(2024, 3, 15, 10, 30, 0, 0, time.UTC),
	Node:       "node-1",
	NMAVersion: "v1",
}

func runSteps(ctx context.Context, deps collectDeps, handle StepFunc) (Summary, error) {
	return collectSteps(ctx, &config.RuntimeContext{}, baseAndNetworking, testTrigger, handle, deps)
}

func requireEmptyDir(t *testing.T, dir string) {
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "no step folder may be left behind")
}

func orderedNames(get func(...v1alpha1.LogCategory) []collect.Collector, categories []v1alpha1.LogCategory) (out []string) {
	for _, c := range orderedCollectors(get, categories) {
		out = append(out, c.name)
	}
	return out
}

func TestOrderedCollectors_FollowsCategoryOrder(t *testing.T) {
	// Equal to this list also proves the names are unique.
	want := []string{"Base/alpha", "Base/bravo", "Base/delta", "Networking/charlie", "Networking/delta"}
	assert.Equal(t, want, orderedNames(fakeGet(fixture()), baseAndNetworking))
}

// Only the real registry has the map iteration that makes GetCollectors random.
func TestOrderedCollectors_RealRegistryIsStable(t *testing.T) {
	categories := CategoriesFor(conditions.NetworkingReady)
	first := orderedNames(logcollection.GetCollectors, categories)
	for i := 0; i < 100; i++ {
		require.Equal(t, first, orderedNames(logcollection.GetCollectors, categories), "run %d", i)
	}
}

func TestCollectSteps_TriggerIsTheFirstStepInItsOwnFolder(t *testing.T) {
	deps, tmp := testDeps(t, fixture())

	var names, dirs []string
	summary, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
		assert.NotContains(t, dirs, step.Dir, "the trigger needs a folder of its own")
		names, dirs = append(names, step.Name), append(dirs, step.Dir)
		if step.Name == triggerStepName {
			got, err := os.ReadFile(filepath.Join(step.Dir, triggerFileName))
			require.NoError(t, err)
			assert.Equal(t, testTrigger.Render(), string(got))
			assert.Equal(t, 1, step.Files)
			assert.Equal(t, int64(len(got)), step.Bytes)
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"capture-trigger", "Base/alpha", "Base/bravo", "Base/delta", "Networking/charlie", "Networking/delta"}, names)
	for _, dir := range dirs {
		assert.NoDirExists(t, dir)
	}
	requireEmptyDir(t, tmp)
	assert.Equal(t, 5, summary.Steps, "Steps counts collectors only")
	assert.Equal(t, 1, summary.Files, "the trigger file counts toward Files")
}

func TestCollectSteps_EachStepGetsOwnFolderRemovedAfterHandle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		handleErr error
	}{
		{name: "handle succeeds"},
		{name: "handle fails and loop continues", handleErr: errors.New("handle boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, root := testDeps(t, fixture())

			var dirs []string
			summary, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
				assert.DirExists(t, step.Dir, "the folder must exist while handle runs")
				assert.NotContains(t, dirs, step.Dir, "each step needs its own folder")
				dirs = append(dirs, step.Dir)
				return tc.handleErr
			})

			require.NoError(t, err)
			assert.Len(t, dirs, 6, "the trigger plus five collectors")
			for _, dir := range dirs {
				assert.NoDirExists(t, dir, "the folder must be gone after handle returns")
			}
			requireEmptyDir(t, root)
			assert.Equal(t, 5, summary.Steps)
			if tc.handleErr != nil {
				assert.Equal(t, 6, summary.HandleErrors)
			}
		})
	}
}

func TestCollectSteps_FailingCollectorIsRecordedInItsOwnFolder(t *testing.T) {
	deps, _ := testDeps(t, map[v1alpha1.LogCategory][]collect.Collector{
		v1alpha1.LogCategoryBase: {
			&alpha{fakeCollector{func(acc *collect.Accessor) error { return acc.WriteOutput("a.txt", []byte("12345")) }}},
			&bravo{fakeCollector{func(*collect.Accessor) error { return errors.New("bravo boom") }}},
			&charlie{},
		},
	})

	var steps []Step
	var reports []string
	summary, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
		if step.Name == triggerStepName {
			return nil
		}
		report, _ := os.ReadFile(filepath.Join(step.Dir, logCaptureReportLog))
		steps, reports = append(steps, step), append(reports, string(report))
		return nil
	})

	require.NoError(t, err)
	require.Len(t, steps, 3, "a failing collector must not stop the loop")
	assert.Equal(t, []bool{false, true, false}, []bool{steps[0].Failed, steps[1].Failed, steps[2].Failed})
	assert.Contains(t, reports[1], "bravo boom")
	assert.Contains(t, reports[1], "Base/bravo")
	assert.Empty(t, reports[0]+reports[2], "a failure must not leak into another step's folder")
	assert.Equal(t, 1, summary.Failed)
	assert.Equal(t, 3, summary.Files, "a.txt, the error report and the trigger file")
}

func TestCollectSteps_CancelledContextStopsBeforeNextCollector(t *testing.T) {
	deps, _ := testDeps(t, fixture())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var got []string
	summary, err := runSteps(ctx, deps, func(_ context.Context, step Step) error {
		got = append(got, step.Name)
		cancel()
		return nil
	})

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"capture-trigger"}, got, "no collector may start after cancellation")
	assert.Equal(t, 0, summary.Steps, "the partial summary must be returned")
	assert.Len(t, summary.Skipped, 5, "every collector a cancel cut off is listed")
}

func TestCollectSteps_DiskChecks(t *testing.T) {
	tests := []struct {
		name         string
		free         func(call int) (uint64, error)
		breakTrigger bool // make the trigger step's temp folder fail
		wantRan      int
		wantHandled  int  // steps handed to the callback, trigger included
		wantNote     bool // trigger file says the collection was skipped
		wantErr      error
		wantSkipped  []string
	}{
		{
			name:        "low at start only writes the trigger note",
			free:        func(int) (uint64, error) { return testLimit - 1, nil },
			wantHandled: 1,
			wantNote:    true,
			wantErr:     ErrLowDisk,
		},
		{
			name:         "low at start still skips when the trigger step fails",
			free:         func(int) (uint64, error) { return testLimit - 1, nil },
			breakTrigger: true,
			wantErr:      ErrLowDisk,
		},
		{
			name:         "a failed trigger step does not stop the collectors",
			free:         func(int) (uint64, error) { return testTotal, nil },
			breakTrigger: true,
			wantRan:      5,
			wantHandled:  5,
		},
		{
			name: "low after two collectors skips the rest",
			free: func(call int) (uint64, error) {
				if call <= 3 { // the start check, then one before each collector
					return 2 * testLimit, nil
				}
				return testLimit - 1, nil
			},
			wantRan:     2,
			wantHandled: 3,
			wantSkipped: []string{"Base/delta", "Networking/charlie", "Networking/delta"},
		},
		{
			name:        "exactly at the limit keeps going",
			free:        func(int) (uint64, error) { return testLimit, nil },
			wantRan:     5,
			wantHandled: 6,
		},
		{
			name:        "free disk error does not block the capture",
			free:        func(int) (uint64, error) { return 0, errors.New("statfs boom") },
			wantRan:     5,
			wantHandled: 6,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps, root := testDeps(t, fixture())
			calls := 0
			// The first disk check runs after the root check and before the
			// trigger step, so a file swapped in there fails only the trigger.
			breakRoot := func() {
				require.NoError(t, os.Remove(root))
				require.NoError(t, os.WriteFile(root, nil, 0o600))
			}
			restoreRoot := func() {
				if info, err := os.Stat(root); err == nil && !info.IsDir() {
					require.NoError(t, os.Remove(root))
					require.NoError(t, os.Mkdir(root, 0o700))
				}
			}
			deps.freeDisk = func(dir string) (uint64, uint64, error) {
				assert.Equal(t, root, dir, "the check must look at the disk the step folders use")
				calls++
				if tc.breakTrigger {
					if calls == 1 {
						breakRoot()
					} else {
						restoreRoot()
					}
				}
				free, err := tc.free(calls)
				return free, testTotal, err
			}

			handled := 0
			var note string
			summary, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
				handled++
				if step.Name == triggerStepName {
					got, err := os.ReadFile(filepath.Join(step.Dir, triggerFileName))
					require.NoError(t, err)
					note = string(got)
				}
				return nil
			})

			restoreRoot()
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err, "stopping early is not a failure")
			}
			assert.Equal(t, tc.wantRan, summary.Steps)
			assert.Equal(t, tc.wantHandled, handled)
			if tc.wantNote {
				assert.Contains(t, note, "collection: skipped (low disk)")
			} else {
				assert.NotContains(t, note, "collection:")
			}
			var skipped []string
			for _, s := range summary.Skipped {
				assert.Equal(t, "low disk", s.Reason)
				skipped = append(skipped, s.Name)
			}
			assert.Equal(t, tc.wantSkipped, skipped)
			requireEmptyDir(t, root)
		})
	}
}

func TestCollectSteps_StepFoldersAreUnderStepRoot(t *testing.T) {
	deps, root := testDeps(t, fixture())
	var dirs []string
	_, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
		dirs = append(dirs, step.Dir)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, dirs, 6, "the trigger plus five collectors")
	for _, dir := range dirs {
		assert.Equal(t, root, filepath.Dir(dir))
		assert.Contains(t, filepath.Base(dir), stepDirPrefix)
		assert.NoDirExists(t, dir)
	}
	requireEmptyDir(t, root)
}

func TestCleanStaleStepDirs(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) string {
		path := filepath.Join(root, name)
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "f"), []byte("x"), 0o600))
		mtime := now.Add(-age)
		require.NoError(t, os.Chtimes(path, mtime, mtime))
		return path
	}
	old := mk(stepDirPrefix+"old", 2*time.Hour)
	fresh := mk(stepDirPrefix+"fresh", 5*time.Minute)
	other := mk("something-else", 48*time.Hour)

	cleanStaleStepDirs(logr.Discard(), root, now)

	assert.NoDirExists(t, old, "an old step folder is left from a killed capture")
	assert.DirExists(t, fresh, "a young folder may belong to a live capture")
	assert.DirExists(t, other, "only step folders are ours to delete")

	assert.NotPanics(t, func() {
		cleanStaleStepDirs(logr.Discard(), filepath.Join(root, "missing"), now)
	})
}

func TestCollectSteps_FreeDiskIsCheckedOnStepRoot(t *testing.T) {
	deps, _ := testDeps(t, fixture())
	deps.stepRoot = filepath.Join(t.TempDir(), "not", "yet", "there")
	var asked []string
	deps.freeDisk = func(dir string) (uint64, uint64, error) {
		require.DirExists(t, dir, "the check must run on the created step root")
		asked = append(asked, dir)
		return testTotal, testTotal, nil
	}
	_, err := runSteps(context.Background(), deps, func(context.Context, Step) error { return nil })
	require.NoError(t, err)
	require.NotEmpty(t, asked)
	for _, dir := range asked {
		assert.Equal(t, deps.stepRoot, dir)
		assert.NotEqual(t, os.TempDir(), dir)
	}
}

func TestCollectSteps_UnusableStepRootSkipsTheCapture(t *testing.T) {
	deps, _ := testDeps(t, fixture())
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	deps.stepRoot = filepath.Join(blocker, "steps")
	var asked []string
	deps.freeDisk = func(dir string) (uint64, uint64, error) {
		asked = append(asked, dir)
		return testTotal, testTotal, nil
	}
	handled := 0
	summary, err := runSteps(context.Background(), deps, func(context.Context, Step) error {
		handled++
		return nil
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), deps.stepRoot)
	assert.Zero(t, summary.Steps)
	assert.Zero(t, handled)
	assert.Empty(t, asked, "the disk check must not move to another filesystem")
	requireEmptyDir(t, os.TempDir())
}

func TestCollectSteps_ReadOnlyStepRootSkipsTheCapture(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	deps, root := testDeps(t, fixture())
	require.NoError(t, os.Chmod(root, 0o500))
	t.Cleanup(func() { os.Chmod(root, 0o700) })

	summary, err := runSteps(context.Background(), deps, func(context.Context, Step) error { return nil })
	require.Error(t, err)
	assert.Zero(t, summary.Steps)
}

func TestFreeDiskBytes(t *testing.T) {
	free, total, err := freeDiskBytes(os.TempDir())
	require.NoError(t, err)
	assert.NotZero(t, total)
	assert.LessOrEqual(t, free, total)

	_, _, err = freeDiskBytes(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}

func TestCategoriesFor(t *testing.T) {
	tests := []struct {
		name      string
		condition corev1.NodeConditionType
		want      []v1alpha1.LogCategory
	}{
		{
			name:      "accelerated hardware -> Device",
			condition: conditions.AcceleratedHardwareReady,
			want:      []v1alpha1.LogCategory{v1alpha1.LogCategoryBase, v1alpha1.LogCategoryDevice},
		},
		{
			name:      "networking -> Networking",
			condition: conditions.NetworkingReady,
			want:      []v1alpha1.LogCategory{v1alpha1.LogCategoryBase, v1alpha1.LogCategoryNetworking},
		},
		{
			name:      "kernel -> System",
			condition: conditions.KernelReady,
			want:      []v1alpha1.LogCategory{v1alpha1.LogCategoryBase, v1alpha1.LogCategorySystem},
		},
		{
			name:      "container runtime -> Runtime",
			condition: conditions.ContainerRuntimeReady,
			want:      []v1alpha1.LogCategory{v1alpha1.LogCategoryBase, v1alpha1.LogCategoryRuntime},
		},
		{
			name:      "unknown -> Base only",
			condition: corev1.NodeConditionType("SomethingUnknown"),
			want:      []v1alpha1.LogCategory{v1alpha1.LogCategoryBase},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CategoriesFor(tc.condition)
			assert.Equal(t, v1alpha1.LogCategory(v1alpha1.LogCategoryBase), got[0], "Base must always be first")
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("12345"), 0644)) // 5 bytes
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b"), []byte("678"), 0644))   // 3 bytes
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "c"), []byte("90"), 0644)) // 2 bytes

	files, size, err := dirSize(dir)
	require.NoError(t, err)
	assert.Equal(t, 3, files)
	assert.Equal(t, int64(10), size)
}

func TestCollectSteps_PanickingCollectorFailsOnlyItsStep(t *testing.T) {
	ran := map[string]bool{}
	deps, root := testDeps(t, map[v1alpha1.LogCategory][]collect.Collector{
		v1alpha1.LogCategoryBase: {
			&alpha{fakeCollector{func(*collect.Accessor) error { ran["alpha"] = true; return nil }}},
			&bravo{fakeCollector{func(*collect.Accessor) error { panic("bravo exploded") }}},
			&charlie{fakeCollector{func(*collect.Accessor) error { ran["charlie"] = true; return nil }}},
		},
	})
	var steps []Step
	var reports []string
	summary, err := runSteps(context.Background(), deps, func(_ context.Context, step Step) error {
		report, _ := os.ReadFile(filepath.Join(step.Dir, logCaptureReportLog))
		steps, reports = append(steps, step), append(reports, string(report))
		return nil
	})
	require.NoError(t, err)
	require.Len(t, steps, 4, "the trigger plus three collectors; a panic must not stop the loop")
	assert.True(t, steps[2].Failed)
	assert.Equal(t, 1, summary.Failed)
	assert.True(t, ran["alpha"] && ran["charlie"], "the other collectors must still run")
	assert.Contains(t, reports[2], "panic: bravo exploded")
	assert.NotContains(t, reports[2], "goroutine", "the stack belongs in the agent log only")
	requireEmptyDir(t, root)
}

func TestCollectSteps_PanickingHandlerCountsAsHandleError(t *testing.T) {
	deps, root := testDeps(t, fixture())
	handled := 0
	summary, err := runSteps(context.Background(), deps, func(context.Context, Step) error {
		handled++
		if handled == 2 {
			panic("handler exploded")
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 6, handled, "the loop must go on after a handler panic")
	assert.Equal(t, 1, summary.HandleErrors)
	assert.Zero(t, summary.Failed)
	requireEmptyDir(t, root)
}

func TestTrigger_Render(t *testing.T) {
	at := time.Date(2024, 3, 15, 10, 30, 0, 0, time.FixedZone("EST", -5*60*60))
	tests := []struct {
		name string
		t    Trigger
		want string
	}{
		{
			name: "all fields set",
			t: Trigger{
				Condition:  "NetworkingReady",
				Reason:     "InterfaceDown",
				Message:    "eth0 is down",
				At:         at,
				Node:       "node-1",
				NMAVersion: "v1.2.3 (abc123)",
			},
			want: "condition: NetworkingReady\n" +
				"reason: InterfaceDown\n" +
				"message: eth0 is down\n" +
				"time: 2024-03-15T15:30:00Z\n" +
				"node: node-1\n" +
				"nma: v1.2.3 (abc123)\n",
		},
		{
			name: "zero time renders unknown",
			t:    Trigger{Condition: "KernelReady", Reason: "Oops", Message: "oops", Node: "node-2", NMAVersion: "v1"},
			want: "condition: KernelReady\n" +
				"reason: Oops\n" +
				"message: oops\n" +
				"time: unknown\n" +
				"node: node-2\n" +
				"nma: v1\n",
		},
		{
			name: "newlines and carriage returns in the message are flattened",
			t:    Trigger{Condition: "StorageReady", Reason: "Full", Message: "one\ntwo\r\nthree", At: at, Node: "node-3", NMAVersion: "v1"},
			want: "condition: StorageReady\n" +
				"reason: Full\n" +
				"message: one two  three\n" +
				"time: 2024-03-15T15:30:00Z\n" +
				"node: node-3\n" +
				"nma: v1\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.t.Render())
		})
	}
}
