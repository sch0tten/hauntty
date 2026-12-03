//go:build !darwin

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// coarseRunState is false where /proc gives a real R/S/D state per process
// and says which system call a sleeping one is blocked in (see
// procmon_darwin.go for the platform where it does not).
const coarseRunState = false

// procFS reads processes from a proc filesystem.
type procFS struct {
	root string // where proc is mounted
	pts  string // the directory of pty slave devices
}

// systemProcesses is the running system.
func systemProcesses() processSource { return procFS{root: "/proc", pts: "/dev/pts"} }

// readProcessState reads one process of the running system.
func readProcessState(pid int) (ProcessState, error) { return systemProcesses().state(pid) }

// state reads <root>/<pid>/{stat,io} for a single process.
func (p procFS) state(pid int) (ProcessState, error) {
	ps := ProcessState{PID: pid, Tpgid: 0}

	statData, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", p.root, pid))
	if err != nil {
		return ps, err
	}
	if err := parseStat(string(statData), &ps); err != nil {
		return ps, err
	}

	if ioData, err := os.ReadFile(fmt.Sprintf("%s/%d/io", p.root, pid)); err == nil {
		parseIO(string(ioData), &ps)
	}

	return ps, nil
}

// maxThreadsScanned bounds how many threads of one process terminalWait
// reads. A process with more is reported unreadable, not searched in part.
const maxThreadsScanned = 4096

// terminalWait says whether a sleeping process is blocked in a read of its
// controlling terminal.
//
// The evidence is <pid>/task/<tid>/syscall, which names the system call a
// blocked thread is in and its arguments, and <pid>/fd/<n>, which says what
// the descriptor it reads from is. Both are part of the kernel's interface
// to user space. The name of the kernel function the thread sleeps in
// (<pid>/wchan) is not, and does not separate the cases: a terminal read, a
// TCP receive, a TCP send and a terminal write all sleep in the same one.
//
// Every thread is looked at, because the thread that reads the terminal need
// not be the one the process started with (a Go program's is usually not).
//
// The kernel shows the syscall file only to a reader allowed to trace the
// process. That excludes a process of another user and one that is not
// dumpable; with kernel.yama.ptrace_scope at 2 or 3 it excludes everything.
// Those are waitUnreadable, as is a kernel that has no such file.
//
// The calls recognised are read, readv and splice (blockedReadFD). splice
// is there because some implementations of cat and of the other copying
// tools move their input with it and never call read.
//
// Not recognised, and reported as not waiting: a program that waits for the
// terminal with select or poll before it reads (readline does), one that
// takes its input with another call (sendfile, preadv2, io_uring), and a
// process running under another system-call numbering than this binary's (a
// 32-bit program on a 64-bit kernel, a program under user-mode emulation).
func (p procFS) terminalWait(ps ProcessState) terminalWait {
	taskDir := fmt.Sprintf("%s/%d/task", p.root, ps.PID)
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		if gone(err) {
			return waitNotTerminal // exited between two reads
		}
		return waitUnreadable
	}
	if len(tasks) > maxThreadsScanned {
		return waitUnreadable
	}
	readAny, denied := false, false
	for _, task := range tasks {
		data, err := os.ReadFile(fmt.Sprintf("%s/%s/syscall", taskDir, task.Name()))
		if err != nil {
			if !gone(err) {
				denied = true
			}
			continue
		}
		readAny = true
		fd, ok := blockedReadFD(string(data))
		if !ok {
			continue
		}
		switch p.fdIsTerminal(ps, fd) {
		case waitTerminalRead:
			return waitTerminalRead
		case waitUnreadable:
			denied = true
		}
	}
	if denied {
		return waitUnreadable
	}
	if !readAny {
		// No thread had a syscall file although the process is there: a
		// kernel built without it. Unless the process is gone by now.
		if _, err := os.Stat(fmt.Sprintf("%s/%d/stat", p.root, ps.PID)); err == nil {
			return waitUnreadable
		}
	}
	return waitNotTerminal
}

// gone reports whether an error from proc means the process or thread has
// exited, which is not a refusal.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH)
}

// blockedReadFD parses one <tid>/syscall file. For a thread blocked in
// read(2), readv(2) or splice(2) it returns the descriptor the call takes
// its input from, which is the first argument of all three. The file reads
// "running" for a thread that is not blocked, "-1 …" for one blocked outside
// a system call, and otherwise the call's number and its six arguments in
// hexadecimal.
//
// A splice sleeps either for input or for room in the pipe it writes to, and
// the file does not say which. With a terminal as its input it is counted as
// waiting for the terminal: the command takes what is typed in both cases.
func blockedReadFD(data string) (int, bool) {
	fields := strings.Fields(data)
	if len(fields) < 2 {
		return 0, false
	}
	nr, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || (nr != unix.SYS_READ && nr != unix.SYS_READV && nr != unix.SYS_SPLICE) {
		return 0, false
	}
	fd, err := strconv.ParseUint(strings.TrimPrefix(fields[1], "0x"), 16, 31)
	if err != nil {
		return 0, false
	}
	return int(fd), true
}

// devTTY is the device number of /dev/tty, which is whatever terminal the
// process that opens it has as its controlling terminal.
const devTTYMajor, devTTYMinor = 5, 0

// fdIsTerminal says whether descriptor fd of the process is its controlling
// terminal. Stat through <pid>/fd/<n> describes the open file without
// opening it.
func (p procFS) fdIsTerminal(ps ProcessState, fd int) terminalWait {
	if ps.TTY == 0 {
		return waitNotTerminal
	}
	var st unix.Stat_t
	if err := unix.Stat(fmt.Sprintf("%s/%d/fd/%d", p.root, ps.PID, fd), &st); err != nil {
		if gone(err) {
			return waitNotTerminal
		}
		return waitUnreadable
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return waitNotTerminal
	}
	major, minor := unix.Major(st.Rdev), unix.Minor(st.Rdev)
	ttyMajor, ttyMinor := decodeTTY(ps.TTY)
	if (major == ttyMajor && minor == ttyMinor) || (major == devTTYMajor && minor == devTTYMinor) {
		return waitTerminalRead
	}
	return waitNotTerminal
}

// decodeTTY splits the tty_nr field of <pid>/stat into major and minor: the
// minor's low byte in bits 0-7, the major in bits 8-19, the rest of the
// minor from bit 20.
func decodeTTY(nr int) (major, minor uint32) {
	n := uint32(nr & 0xffffffff) // a device number: 32 bits, as the kernel writes it
	return (n >> 8) & 0xfff, (n & 0xff) | ((n >> 12) & 0xfff00)
}

// ptsMajorFirst and ptsMajorLast are the majors of pty slave devices.
// The minor is the number of the device under /dev/pts.
const ptsMajorFirst, ptsMajorLast = 136, 143

// hiddenInput reports whether the pty slave with that device number is in
// canonical mode with echo off: a line is being read and what is typed is
// not shown. The mode is read from the slave, opened without making it
// anyone's controlling terminal; a terminal that is not a pty slave, or
// cannot be opened, is reported as not hiding input.
func (p procFS) hiddenInput(tty int) bool {
	major, minor := decodeTTY(tty)
	if major < ptsMajorFirst || major > ptsMajorLast {
		return false
	}
	index := (major-ptsMajorFirst)<<20 | minor
	fd, err := unix.Open(fmt.Sprintf("%s/%d", p.pts, index), unix.O_RDONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer closeFD(fd)
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return false
	}
	return t.Lflag&unix.ICANON != 0 && t.Lflag&unix.ECHO == 0
}

// closeFD closes a descriptor that was only used to read a terminal's mode:
// there is nothing to do about a failure.
func closeFD(fd int) { _ = unix.Close(fd) }

// descendants returns all descendant PIDs of the given PID (children,
// grandchildren, ...). It prefers the cheap <pid>/task/<tid>/children
// interface and falls back to a single scan that builds a ppid map.
func (p procFS) descendants(pid int) []int {
	seen := make(map[int]bool)
	var out []int

	// BFS via the children files (available on modern Linux: CONFIG_PROC_CHILDREN).
	if p.walkChildrenFiles(pid, seen, &out) {
		return out
	}

	// Fallback: one pass over proc to build ppid -> children, then BFS.
	childrenOf := p.buildPPIDMap()
	queue := append([]int(nil), childrenOf[pid]...)
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
		queue = append(queue, childrenOf[c]...)
	}
	return out
}

// walkChildrenFiles does a BFS using <pid>/task/<tid>/children. Returns
// false if the children interface is unavailable (so the caller can fall back).
func (p procFS) walkChildrenFiles(root int, seen map[int]bool, out *[]int) bool {
	available := false
	queue := []int{root}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]

		taskDir := fmt.Sprintf("%s/%d/task", p.root, pid)
		tasks, err := os.ReadDir(taskDir)
		if err != nil {
			continue
		}
		for _, task := range tasks {
			data, err := os.ReadFile(fmt.Sprintf("%s/%s/children", taskDir, task.Name()))
			if err != nil {
				continue
			}
			available = true
			for _, f := range strings.Fields(string(data)) {
				if c, err := strconv.Atoi(f); err == nil && !seen[c] {
					seen[c] = true
					*out = append(*out, c)
					queue = append(queue, c)
				}
			}
		}
	}
	return available
}

// buildPPIDMap scans proc once and returns a map of ppid -> child pids.
func (p procFS) buildPPIDMap() map[int][]int {
	m := make(map[int][]int)
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return m
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		statData, err := os.ReadFile(fmt.Sprintf("%s/%d/stat", p.root, pid))
		if err != nil {
			continue
		}
		closeIdx := strings.LastIndex(string(statData), ")")
		if closeIdx < 0 {
			continue
		}
		fields := strings.Fields(string(statData)[closeIdx+2:])
		if len(fields) < 2 {
			continue
		}
		if ppid, err := strconv.Atoi(fields[1]); err == nil {
			m[ppid] = append(m[ppid], pid)
		}
	}
	return m
}

// parseStat extracts fields from /proc/<pid>/stat.
// Layout after "(comm) ": state(0) ppid(1) pgrp(2) session(3) tty_nr(4)
// tpgid(5) flags(6) minflt(7) cminflt(8) majflt(9) cmajflt(10) utime(11)
// stime(12) ...
func parseStat(data string, ps *ProcessState) error {
	// comm can contain spaces and parens, so split on the LAST ')'.
	closeIdx := strings.LastIndex(data, ")")
	if closeIdx < 0 || closeIdx+2 > len(data) {
		return fmt.Errorf("malformed stat: no closing paren")
	}

	fields := strings.Fields(data[closeIdx+2:])
	if len(fields) < 13 {
		return fmt.Errorf("malformed stat: too few fields after comm")
	}

	if len(fields[0]) > 0 {
		ps.State = fields[0][0]
	}
	ps.Pgrp, _ = strconv.Atoi(fields[2])
	ps.TTY, _ = strconv.Atoi(fields[4])
	ps.Tpgid, _ = strconv.Atoi(fields[5])
	ps.Utime, _ = strconv.ParseUint(fields[11], 10, 64)
	ps.Stime, _ = strconv.ParseUint(fields[12], 10, 64)
	return nil
}

// parseIO extracts read_bytes and write_bytes from /proc/<pid>/io.
func parseIO(data string, ps *ProcessState) {
	for _, line := range strings.Split(data, "\n") {
		if strings.HasPrefix(line, "read_bytes:") {
			ps.IORead, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "read_bytes:")), 10, 64)
		} else if strings.HasPrefix(line, "write_bytes:") {
			ps.IOWrite, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "write_bytes:")), 10, 64)
		}
	}
}
