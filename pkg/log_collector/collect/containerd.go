package collect

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aws/eks-node-monitoring-agent/pkg/pathlib"
)

type Containerd struct{}

var _ Collector = (*CommonLogs)(nil)

func (c *Containerd) Collect(acc *Accessor) error {
	return errors.Join(
		ctrdlogs(acc),
		acc.CommandOutput([]string{"containerd", "config", "dump"}, "containerd/containerd-config.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"journalctl", "-o", "short-iso-precise", "-u", "containerd"}, "containerd/containerd-log.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "version"}, "containerd/containerd-version.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "namespaces", "list"}, "containerd/containerd-namespaces.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "--namespace", "k8s.io", "images", "list"}, "containerd/containerd-images.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "--namespace", "k8s.io", "containers", "list"}, "containerd/containerd-containers.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "--namespace", "k8s.io", "tasks", "list"}, "containerd/containerd-tasks.txt", CommandOptionsNone),
		acc.CommandOutput([]string{"ctr", "--namespace", "k8s.io", "plugins", "list"}, "containerd/containerd-plugins.txt", CommandOptionsNone),
		sociSnapshotter(acc),
	)
}

// sociSnapshotter collects the SOCI snapshotter's unit status, journal and
// configuration when the soci-snapshotter unit is active or has failed.
func sociSnapshotter(acc *Accessor) error {
	// systemctl is only called where systemd() and kubelet() call it: not on
	// Bottlerocket outside EKS Auto Mode, because of 'Access Denied' errors.
	// The unit state is unknown there, so nothing is collected.
	if !acc.cfg.hasAnyTag(TagBottlerocket) || acc.cfg.hasAnyTag(TagEKSAuto) {
		if sociUnitActiveOrFailed(acc) {
			return errors.Join(sociUnit(acc), sociConfig(acc))
		}
		acc.logger.Info("soci-snapshotter unit neither active nor failed, skipping SOCI log collection")
	}
	return nil
}

// sociUnit collects the soci-snapshotter unit's status and journal.
func sociUnit(acc *Accessor) error {
	var merr error
	output, err := acc.CombinedOutput("systemctl", "status", "soci-snapshotter")
	// 'systemctl status' exits 3 when the unit is not active, which includes a
	// failed unit. Its output is still the unit status, so it is kept.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
		err = nil
	}
	if err != nil {
		merr = fmt.Errorf("executing command %q: %w", "systemctl status soci-snapshotter", err)
	} else {
		merr = acc.WriteOutput("containerd/soci-snapshotter/soci-snapshotter-status.txt", output)
	}
	return errors.Join(merr,
		acc.CommandOutput([]string{"journalctl", "-o", "short-iso-precise", "-u", "soci-snapshotter", "--since", "10 days ago"}, "containerd/soci-snapshotter/soci-snapshotter-log.txt", CommandOptionsNone),
	)
}

// sociConfig copies the SOCI snapshotter configuration, if it exists.
func sociConfig(acc *Accessor) error {
	if configPath := pathlib.ResolvePathOption(acc.cfg.Root, filepath.Join(acc.cfg.Root, "/etc/soci-snapshotter-grpc/config.toml")); len(configPath) > 0 {
		return acc.CopyFile(configPath, "containerd/soci-snapshotter/config.toml")
	}
	return nil
}

// sociUnitActiveOrFailed reports whether the soci-snapshotter unit is active
// or has failed. 'systemctl is-active' prints the unit state whatever its exit
// code, so its exit status is not checked.
func sociUnitActiveOrFailed(acc *Accessor) bool {
	output, _ := acc.Output("systemctl", "is-active", "soci-snapshotter")
	state := strings.TrimSpace(string(output))
	return state == "active" || state == "failed"
}

func ctrdlogs(acc *Accessor) error {
	containerLogs, err := filepath.Glob(filepath.Join(acc.cfg.Root, "/tmp/containerd.*.stacks.log"))
	if err != nil {
		return err
	}
	var merr error
	for _, logPath := range containerLogs {
		merr = errors.Join(merr, acc.CopyFile(logPath, filepath.Join("containerd", filepath.Base(logPath))))
	}
	return merr
}
