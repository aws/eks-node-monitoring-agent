package util

import "bytes"

// LargeEnvironmentThreshold is the environment variable count above which a
// process is considered to have a large environment.
const LargeEnvironmentThreshold = 1000

// EnvironCount returns the number of variables in the contents of a
// /proc/<pid>/environ file: the NUL-separated entries, not counting empty ones.
// see: https://www.man7.org/linux/man-pages/man7/environ.7.html
func EnvironCount(environ []byte) int {
	count := 0
	for _, entry := range bytes.Split(environ, []byte{0}) {
		if len(entry) > 0 {
			count++
		}
	}
	return count
}
