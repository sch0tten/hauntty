//go:build !darwin

package osguard

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// realUID reads the real user ID from /proc/<pid>/status. The status file is
// read rather than the owner of /proc/<pid>: the directory belongs to root
// for a process that made itself non-dumpable.
func realUID(pid int) (int, bool) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	return parseStatusUID(string(b))
}

// parseStatusUID returns the first of the four IDs on the "Uid:" line of a
// status file (real, effective, saved, file system).
func parseStatusUID(status string) (int, bool) {
	for _, line := range strings.Split(status, "\n") {
		rest, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return 0, false
		}
		uid, err := strconv.Atoi(f[0])
		if err != nil || uid < 0 {
			return 0, false
		}
		return uid, true
	}
	return 0, false
}
