package autocapture

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
)

// loadCooldowns reads the saved capture times. A bad file must never stop the
// agent from starting, so every failure yields an empty map. Entries in the
// future (the clock moved back) or past the window are dropped: they keep the
// file small and stop a clock jump from silencing captures for hours.
func loadCooldowns(path string, now time.Time, window time.Duration, log logr.Logger) map[corev1.NodeConditionType]time.Time {
	out := make(map[corev1.NodeConditionType]time.Time)
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Info("ignoring unreadable auto log capture cooldown file", "path", path, "error", err.Error())
		}
		return out
	}
	var saved map[corev1.NodeConditionType]time.Time
	if err := json.Unmarshal(data, &saved); err != nil {
		log.Info("ignoring corrupt auto log capture cooldown file", "path", path, "error", err.Error())
		return out
	}
	for cond, at := range saved {
		if at.After(now) || now.Sub(at) >= window {
			continue
		}
		out[cond] = at
	}
	return out
}

// saveCooldowns replaces the file in one rename so that a kill mid-write can
// never leave a half-written file behind.
func saveCooldowns(path string, m map[corev1.NodeConditionType]time.Time) (err error) {
	utc := make(map[corev1.NodeConditionType]time.Time, len(m))
	for cond, at := range m {
		utc[cond] = at.UTC()
	}
	data, err := json.Marshal(utc)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
