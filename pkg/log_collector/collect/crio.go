package collect

import (
	"errors"
	"path/filepath"
)

type CRIO struct{}

var _ Collector = (*CRIO)(nil)

func (c *CRIO) Collect(acc *Accessor) error {
	if !acc.cfg.hasAnyTag(TagCRIO) {
		return nil
	}
	return errors.Join(
		acc.CommandOutput([]string{"journalctl", "-o", "short-iso-precise", "-u", "crio", "--since", "10 days ago"}, "crio/crio-log.txt", CommandOptionsNone),
		// 'crio version' and 'crio config' log config loading to stderr; keep
		// only stdout.
		acc.CommandOutput([]string{"crio", "version"}, "crio/crio-version.txt", CommandOptionsNoStderr),
		acc.CommandOutput([]string{"crio", "config"}, "crio/crio-config.txt", CommandOptionsNoStderr),
		acc.CopyDir(filepath.Join(acc.cfg.Root, "/etc/crio"), "crio/etc"),
		acc.CommandOutput(crictl("info"), "crio/crictl-info.txt", CommandOptionsNone),
		acc.CommandOutput(crictl("pods", "--verbose"), "crio/crictl-pods.txt", CommandOptionsNone),
		acc.CommandOutput(crictl("ps", "--all", "--verbose"), "crio/crictl-ps.txt", CommandOptionsNone),
		acc.CommandOutput(crictl("images"), "crio/crictl-images.txt", CommandOptionsNone),
		acc.CommandOutput(crictl("stats", "--all"), "crio/crictl-stats.txt", CommandOptionsNone),
	)
}

// crictl builds a crictl command pinned to CRI-O's socket. Without the
// endpoint, crictl tries containerd's socket first, which is wrong on CRI-O
// nodes that also run containerd, for example for Docker.
func crictl(args ...string) []string {
	return append([]string{"crictl", "--runtime-endpoint=unix:///run/crio/crio.sock"}, args...)
}
