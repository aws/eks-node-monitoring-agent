package collect

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

const (
	defaultName = "/usr/bin/aws-eks-na-cli"
	published   = "/run/aws-network-policy-agent/aws-eks-na-cli"
)

// TestChooseNetworkPolicyCLI pins the selection table: use a binary only when the
// family is confirmed (NPA symlink) or a single binary is installed (EC2); with both
// binaries and no symlink (Auto Mode), skip.
func TestChooseNetworkPolicyCLI(t *testing.T) {
	tests := []struct {
		name          string
		havePublished bool
		haveDefault   bool
		haveV6Named   bool
		wantCLI       string
		wantOK        bool
		reasonHas     string
	}{
		{
			name:          "published symlink present -> use it",
			havePublished: true,
			haveDefault:   true,
			haveV6Named:   true,
			wantCLI:       published,
			wantOK:        true,
			reasonHas:     "NPA-published family-correct symlink present",
		},
		{
			name:          "published symlink present, single binary (EC2 + NPA link) -> use it",
			havePublished: true,
			haveDefault:   true,
			haveV6Named:   false,
			wantCLI:       published,
			wantOK:        true,
			reasonHas:     "NPA-published family-correct symlink present",
		},
		{
			name:        "no CLI installed -> skip",
			haveDefault: false,
			haveV6Named: false,
			wantCLI:     "",
			wantOK:      false,
			reasonHas:   "not installed",
		},
		{
			name:        "EC2 (only default-named, no symlink) -> use it",
			haveDefault: true,
			haveV6Named: false,
			wantCLI:     defaultName,
			wantOK:      true,
			reasonHas:   "single binary",
		},
		{
			name:        "only v6-named present (unexpected layout) -> skip",
			haveDefault: false,
			haveV6Named: true,
			wantCLI:     "",
			wantOK:      false,
			reasonHas:   "family unconfirmed",
		},
		{
			name:        "Auto (both binaries, no symlink) -> skip, family unconfirmed",
			haveDefault: true,
			haveV6Named: true,
			wantCLI:     "",
			wantOK:      false,
			reasonHas:   "no NPA-published symlink",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCLI, reason, gotOK := chooseNetworkPolicyCLI(published, tt.havePublished, defaultName, tt.haveDefault, tt.haveV6Named)
			if gotCLI != tt.wantCLI {
				t.Errorf("cliPath = %q, want %q", gotCLI, tt.wantCLI)
			}
			if gotOK != tt.wantOK {
				t.Errorf("ok = %v, want %v", gotOK, tt.wantOK)
			}
			if !strings.Contains(reason, tt.reasonHas) {
				t.Errorf("reason %q does not contain %q", reason, tt.reasonHas)
			}
		})
	}
}

// policyMapIDs must route cp_* maps apart from every other map (they decode with
// different na-cli subcommands), dedup, drop blank IDs, and sort so the bundle is
// deterministic.
func TestPolicyMapIDs(t *testing.T) {
	loaded := strings.Join([]string{
		"Map Name:  egress_map",
		"Map ID:  9",
		"Map Name:  ingress_map",
		"Map ID:  21",
		"Map Name:  aws_conntrack_map",
		"Map ID:  18",
		"Map Name:  cp_egress_map",
		"Map ID:  30",
		"Map Name:  policy_events",
		"Map ID:  19",
		"Map Name:  ingress_pod_state_map",
		"Map ID:  12",
		"Map Name:  cp_ingress_map",
		"Map ID:  25",
		"Map Name:  ingress_map", // same map referenced again
		"Map ID:  21",
		"Map ID:  77", // no preceding name (consumed by the line above): dump-maps
		"garbage line with no id",
		"Map Name:  ingress_map",
		"Map ID:  ", // blank id, must be skipped
	}, "\n")
	maps, cpMaps := policyMapIDs(loaded)
	if want := []string{"12", "18", "19", "21", "77", "9"}; !reflect.DeepEqual(maps, want) {
		t.Errorf("maps = %v, want %v", maps, want)
	}
	if want := []string{"25", "30"}; !reflect.DeepEqual(cpMaps, want) {
		t.Errorf("cpMaps = %v, want %v", cpMaps, want)
	}
}

// dumpMaps must run the given subcommand per ID. A failing dump must be recorded
// in the output file (not discarded) without failing the capture, keeping its
// partial output and only the first line of its stderr; a dump with no output
// must be recorded as such rather than left as a bare header.
func TestDumpMapsRecordsFailure(t *testing.T) {
	bin, dest := t.TempDir(), t.TempDir()
	cli := filepath.Join(bin, "na-cli")
	script := "#!/bin/sh\n" +
		"[ \"$2\" = dump-cp-maps ] || exit 3\n" + // only the cp subcommand is valid here
		// map 2 crashes like a Go runtime fatal error: partial stdout, then a
		// one-line reason and a traceback on stderr
		"if [ \"$3\" = 2 ]; then echo \"partial 2\"; echo \"fatal error: boom\" >&2; echo \"goroutine 1 [running]:\" >&2; exit 2; fi\n" +
		"[ \"$3\" = 3 ] && exit 0\n" + // map 3 succeeds with no output
		"echo \"dumped $3\"\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Root "/" so the stub runs without a chroot, as in accessor_test.go.
	acc, err := NewAccessor(context.Background(), Config{Root: "/", Destination: dest, CommandTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	var logged []string
	acc.logger = funcr.New(func(prefix, args string) { logged = append(logged, args) }, funcr.Options{})

	if err := dumpMaps(acc, cli, "dump-cp-maps", []string{"1", "2", "3"}, ebpfCPMapsDataFile); err != nil {
		t.Fatalf("a failed dump must be best-effort (recorded, not returned); got %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, ebpfCPMapsDataFile))
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	// the failure must also reach the agent log, not only the bundle
	if len(logged) != 1 || !strings.Contains(logged[0], "map dump failed") || !strings.Contains(logged[0], `"mapID"="2"`) {
		t.Errorf("want exactly one 'map dump failed' log for map 2, got %q", logged)
	}
	for _, want := range []string{
		"*** EBPF map data for Map ID: 1 ***\ndumped 1\n",
		"*** EBPF map data for Map ID: 2 ***\npartial 2\n" + mapDumpFailedLinePrefix + " Map ID: 2: exit status 2: fatal error: boom ***\n",
		"*** EBPF map data for Map ID: 3 ***\n" + mapDumpNoOutputLinePrefix + " dump-cp-maps for Map ID: 3 ***\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "goroutine") || strings.Contains(strings.Join(logged, "\n"), "goroutine") {
		t.Errorf("the stderr traceback past its first line must be left out; got:\n%s\nlog: %q", got, logged)
	}
}

// dumpNetworkPolicyMaps must send cp_ingress_map/cp_egress_map to dump-cp-maps and
// every other listed map, including non-policy ones, to dump-maps, each into its
// own file.
func TestDumpNetworkPolicyMapsRoutesBySubcommand(t *testing.T) {
	bin, dest := t.TempDir(), t.TempDir()
	cli := filepath.Join(bin, "na-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho \"$2 $3\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Root "/" so the stub runs without a chroot, as in accessor_test.go.
	acc := &Accessor{
		cfg:    Config{Root: "/", Destination: dest, CommandTimeout: 5 * time.Second},
		ctx:    context.Background(),
		logger: logr.Discard(),
	}
	loaded := strings.Join([]string{
		"Map Name:  ingress_map",
		"Map ID:  21",
		"Map Name:  cp_egress_map",
		"Map ID:  30",
		"Map Name:  ingress_pod_state_map",
		"Map ID:  12",
		"Map Name:  aws_conntrack_map",
		"Map ID:  18",
		"Map Name:  cp_ingress_map",
		"Map ID:  25",
	}, "\n")
	if err := dumpNetworkPolicyMaps(acc, cli, loaded); err != nil {
		t.Fatal(err)
	}

	for file, want := range map[string]string{
		ebpfMapsDataFile: "*** EBPF map data for Map ID: 12 ***\ndump-maps 12\n" +
			"*** EBPF map data for Map ID: 18 ***\ndump-maps 18\n" +
			"*** EBPF map data for Map ID: 21 ***\ndump-maps 21\n",
		ebpfCPMapsDataFile: "*** EBPF map data for Map ID: 25 ***\ndump-cp-maps 25\n" +
			"*** EBPF map data for Map ID: 30 ***\ndump-cp-maps 30\n",
	} {
		data, err := os.ReadFile(filepath.Join(dest, file))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("%s =\n%s\nwant:\n%s", file, data, want)
		}
	}
}

// TestFindPublishedNetworkPolicyCLI exercises the filesystem seam: link and target
// are resolved under acc.cfg.Root, and a dangling link reads as absent (the skip
// fail-safe).
func TestFindPublishedNetworkPolicyCLI(t *testing.T) {
	// Layout under a fake Root:
	//   <root>/usr/bin/aws-eks-na-cli-v6        (the family target build)
	//   <root>/run/aws-network-policy-agent/aws-eks-na-cli -> /usr/bin/aws-eks-na-cli-v6 (abs)
	newRoot := func(t *testing.T, target string, linkTo string) string {
		t.Helper()
		root := t.TempDir()
		binDir := filepath.Join(root, "usr", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if target != "" {
			if err := os.WriteFile(filepath.Join(binDir, target), []byte("stub"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		linkDir := filepath.Join(root, "run", "aws-network-policy-agent")
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if linkTo != "" {
			// Absolute target, exactly as NPA's PublishFamilyCLILink writes it.
			if err := os.Symlink(linkTo, filepath.Join(linkDir, naCLIDefault)); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	t.Run("valid link with existing target resolved under Root -> found", func(t *testing.T) {
		root := newRoot(t, naCLIv6Named, "/usr/bin/"+naCLIv6Named)
		acc := &Accessor{cfg: Config{Root: root}}
		got, ok := findPublishedNetworkPolicyCLI(acc)
		if !ok {
			t.Fatal("want found for a valid link whose target exists under Root")
		}
		if want := filepath.Join(root, naCLIPublishedDir, naCLIDefault); got != want {
			t.Errorf("cliPath = %q, want the Root-prefixed link path %q", got, want)
		}
	})

	t.Run("dangling link (target missing under Root) -> absent", func(t *testing.T) {
		// Link points at /usr/bin/aws-eks-na-cli-v6 but that file is not created.
		root := newRoot(t, "", "/usr/bin/"+naCLIv6Named)
		acc := &Accessor{cfg: Config{Root: root}}
		if _, ok := findPublishedNetworkPolicyCLI(acc); ok {
			t.Error("dangling link must read as absent so map decoding is skipped")
		}
	})

	t.Run("no link at all -> absent", func(t *testing.T) {
		root := newRoot(t, naCLIv6Named, "")
		acc := &Accessor{cfg: Config{Root: root}}
		if _, ok := findPublishedNetworkPolicyCLI(acc); ok {
			t.Error("want absent when no published link exists")
		}
	})

	t.Run("absolute target resolves under Root, not NMA's own /usr/bin", func(t *testing.T) {
		// The link's absolute target /usr/bin/aws-eks-na-cli-v6 exists ONLY under
		// the fake Root, never at the process's real /usr/bin — so a Root-correct
		// resolver finds it and a Root-blind os.Stat(link) would not.
		root := newRoot(t, naCLIv6Named, "/usr/bin/"+naCLIv6Named)
		acc := &Accessor{cfg: Config{Root: root}}
		if _, ok := findPublishedNetworkPolicyCLI(acc); !ok {
			t.Error("absolute link target must be resolved under Root")
		}
	})
}

// TestNetworkPolicyEbpfInfoRecordsExecFailure checks that when a selected binary
// cannot be executed, the failure is recorded in the bundle as a
// cliExecFailedLinePrefix line and is best-effort: it is not returned as an error,
// so a denied exec does not fail the whole capture.
func TestNetworkPolicyEbpfInfoRecordsExecFailure(t *testing.T) {
	root, dest := t.TempDir(), t.TempDir()
	binDir := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A single non-executable stub: selected as family-correct, but the exec then
	// fails — the state under test.
	if err := os.WriteFile(filepath.Join(binDir, naCLIDefault), []byte("not a binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A hand-built accessor must set ctx, or the context-bound CombinedOutput panics.
	acc := &Accessor{
		cfg:    Config{Root: root, Destination: dest, CommandTimeout: 5 * time.Second},
		ctx:    context.Background(),
		logger: logr.Discard(),
	}
	if err := networkPolicyEbpfInfo(acc); err != nil {
		t.Fatalf("a failed exec must be best-effort (recorded, not returned); got %v", err)
	}

	data, readErr := os.ReadFile(filepath.Join(dest, ebpfDataFile))
	if readErr != nil {
		t.Fatalf("reading %s: %v", ebpfDataFile, readErr)
	}
	var found bool
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, cliExecFailedLinePrefix) {
			found = true
		}
	}
	if !found {
		t.Errorf("%s must contain a line starting with %q; got:\n%s", ebpfDataFile, cliExecFailedLinePrefix, data)
	}
}
