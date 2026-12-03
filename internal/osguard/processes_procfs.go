//go:build !darwin

package osguard

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// table reads every process from /proc: the command name, and from stat the
// state, the parent, the process group, the session and the start time in
// clock ticks since boot.
func table() []Process {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []Process
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		if p, ok := parseStat(pid, string(b)); ok {
			out = append(out, p)
		}
	}
	return out
}

// parseStat reads one /proc/<pid>/stat line. The command name is in
// parentheses and may itself contain spaces and parentheses, so the fields
// are counted from the last ")".
func parseStat(pid int, stat string) (Process, bool) {
	open, end := strings.IndexByte(stat, '('), strings.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return Process{}, false
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 20 {
		return Process{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	pgid, err2 := strconv.Atoi(f[2])
	sid, err3 := strconv.Atoi(f[3])
	start, err4 := strconv.ParseUint(f[19], 10, 64) // field 22 of the line
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return Process{}, false
	}
	return Process{PID: pid, PPID: ppid, PGID: pgid, Comm: stat[open+1 : end], Start: start, Zombie: f[0] == "Z", SID: sid}, true
}

// session is the session of p, read with the rest of its stat line. The
// kernel keeps a zombie's session until it is reaped.
func session(p Process) (int, bool) {
	return p.SID, p.SID > 0
}

// arguments reads a process's argument vector, nil when it is not readable.
func arguments(pid int) []string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}
