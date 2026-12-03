package osguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// ErrRefused is wrapped by the error of a call this package did not make.
var ErrRefused = errors.New("refused")

// Process is one process of this machine.
type Process struct {
	PID  int
	PPID int
	PGID int
	Comm string
	// Args is the argument vector, read only for the processes Processes
	// returns. Empty when the kernel does not show it to this account.
	Args []string
	// Start orders processes by age on one machine: larger is younger. It
	// is only compared, never shown.
	Start uint64
	// Zombie is true for a process that has exited and not been reaped. No
	// signal reaches it.
	Zombie bool
	// SID is the session where the process table carries it (Linux). It is
	// 0 on macOS, whose table does not: there session asks the kernel.
	SID int
}

// confinement is the state of a test binary: the private directory of its
// run and its own pid. nil in production.
type confinement struct {
	root, realRoot string
	self           int
	mu             sync.Mutex // serialises appends to the violations file
}

var confined *confinement

// Confine restricts this process to what its test run created, for the rest
// of its life. root is the run's private directory. Only internal/testenv
// calls it, before the first test.
func Confine(root string) error {
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("osguard: %q is not an absolute directory", root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("osguard: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(root, adoptedDir), 0o700); err != nil {
		return fmt.Errorf("osguard: %w", err)
	}
	confined = &confinement{root: filepath.Clean(root), realRoot: real, self: os.Getpid()}
	return nil
}

// violationsFile collects, under the run's root, what was refused because of
// confinement. It is a file and not a variable because the helper processes
// a test binary starts from itself are confined to the same root, and what
// one of them was refused has to fail the run as well.
const violationsFile = "osguard-violations"

// Violations returns what was refused because of confinement in this test
// run, one line per call. A run that has any did something only a wrong
// program does.
func Violations() []string {
	c := confined
	if c == nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(c.root, violationsFile))
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func (c *confinement) refuse(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintln(os.Stderr, "osguard: refused in a test binary:", msg)
	c.mu.Lock()
	if f, err := os.OpenFile(filepath.Join(c.root, violationsFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "pid %d: %s\n", c.self, strings.ReplaceAll(msg, "\n", " "))
		f.Close()
	}
	c.mu.Unlock()
	return fmt.Errorf("%w: %s", ErrRefused, msg)
}

// adoptedDir holds, under the run's root, one file per adopted process,
// named by pid and holding its start value: a pid that was reused by another
// process is not the one that was adopted.
const adoptedDir = "osguard-adopted"

// Adopt registers a process that a test started and that is no longer a
// descendant of the test binary (it detached, or the process that started
// it has exited). Without it Processes does not list the process and Signal
// refuses it. Outside a test binary it does nothing.
func Adopt(pid int) error {
	c := confined
	if c == nil {
		return nil
	}
	for _, p := range table() {
		if p.PID == pid {
			return os.WriteFile(filepath.Join(c.root, adoptedDir, strconv.Itoa(pid)), []byte(strconv.FormatUint(p.Start, 10)), 0o600)
		}
	}
	return fmt.Errorf("osguard: no process %d to adopt", pid)
}

// owns reports whether pid is the run's, by the process table tbl: the test
// binary, one of its descendants, an adopted process, or a member of a
// session whose leader is one of those three.
//
// The last rule is what keeps an orphan recognisable. A process whose parent
// has exited is reparented to init (or a subreaper) and is nobody's
// descendant any more, but it stays in its session. Every member of a
// session descends by fork from the process that created it, the leader: a
// session starts with the leader alone, a fork stays in its parent's
// session, setsid leaves for a new one and nothing joins an existing one. So
// when the leader is the run's, so is every member. The leader must be alive
// and must be the run's by the first three rules: while a session has a
// member the kernel does not give its number to another process, so the
// live process with that pid that leads a session with that number is the
// one that created it. A session whose leader has exited proves nothing.
func (c *confinement) owns(pid int, tbl map[int]Process) bool {
	if c.started(pid, tbl) {
		return true
	}
	sid, ok := session(tbl[pid])
	if !ok || sid <= 1 || sid == pid {
		return false
	}
	leader, ok := tbl[sid]
	if !ok {
		return false
	}
	if lsid, ok := session(leader); !ok || lsid != sid {
		return false
	}
	return c.started(sid, tbl)
}

// started reports whether pid is the test binary, one of its descendants,
// or an adopted process, by the process table tbl.
func (c *confinement) started(pid int, tbl map[int]Process) bool {
	p, ok := tbl[pid]
	if !ok {
		return false
	}
	if pid == c.self {
		return true
	}
	if b, err := os.ReadFile(filepath.Join(c.root, adoptedDir, strconv.Itoa(pid))); err == nil && string(b) == strconv.FormatUint(p.Start, 10) {
		return true
	}
	for hops := 0; hops < 64; hops++ {
		if p.PPID == c.self {
			return true
		}
		if p, ok = tbl[p.PPID]; !ok || p.PID <= 1 {
			return false
		}
	}
	return false
}

func byPID(procs []Process) map[int]Process {
	m := make(map[int]Process, len(procs))
	for _, p := range procs {
		m[p.PID] = p
	}
	return m
}

// Processes lists the processes of the calling account (by real user ID)
// whose command name is comm, with their arguments. It is the list a caller
// chooses a process to signal from, which is why another account's process
// is never in it, and a test binary gets only the processes its run started.
func Processes(comm string) []Process {
	all := table()
	var tbl map[int]Process
	if confined != nil {
		tbl = byPID(all)
	}
	var out []Process
	for _, p := range all {
		if p.Comm != comm || !ownedByCaller(p.PID) {
			continue
		}
		if confined != nil && !confined.owns(p.PID, tbl) {
			continue
		}
		p.Args = arguments(p.PID)
		out = append(out, p)
	}
	return out
}

// GroupMembers reads process group pgid from one look at the process table.
// mine is the members that have not exited and belong to the calling account
// (by real user ID), with their arguments: the ones a caller may choose to
// signal one by one. In a test binary mine holds only processes the run
// started. live counts every member that has not exited, of any account: a
// group is over when live is 0, even while its exited members wait for a
// parent to reap them (a stopped parent cannot).
func GroupMembers(pgid int) (mine []Process, live int) {
	if pgid <= 1 {
		return nil, 0
	}
	all := table()
	var tbl map[int]Process
	if confined != nil {
		tbl = byPID(all)
	}
	for _, p := range all {
		if p.PGID != pgid || p.Zombie {
			continue
		}
		live++
		if !ownedByCaller(p.PID) || confined != nil && !confined.owns(p.PID, tbl) {
			continue
		}
		p.Args = arguments(p.PID)
		mine = append(mine, p)
	}
	return mine, live
}

// Signal sends sig to one process. It refuses pid 0 and 1, a negative pid
// (a group is SignalGroup's to address, and -1 is every process the account
// may signal) and the calling process.
func Signal(pid int, sig syscall.Signal) error {
	if pid <= 1 || pid == os.Getpid() {
		return fmt.Errorf("%w: signal %d to pid %d", ErrRefused, int(sig), pid)
	}
	if c := confined; c != nil {
		tbl := byPID(table())
		if p, ok := tbl[pid]; !ok {
			return syscall.ESRCH
		} else if !c.owns(pid, tbl) {
			return c.refuse("signal %d to pid %d (%s), which this test run did not start", int(sig), pid, p.Comm)
		}
	}
	return syscall.Kill(pid, sig)
}

// SignalGroup sends sig to every process of a process group. It refuses
// group 0 and 1 and the calling process's own group. Signal 0 asks whether
// the group still has a process.
func SignalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 || pgid == syscall.Getpgrp() {
		return fmt.Errorf("%w: signal %d to process group %d", ErrRefused, int(sig), pgid)
	}
	if c := confined; c != nil {
		members, stranger := c.group(pgid, table())
		if stranger != nil {
			return c.refuse("signal %d to process group %d: pid %d (%s) in it is not of this test run", int(sig), pgid, stranger.PID, stranger.Comm)
		}
		if members == 0 {
			return syscall.ESRCH
		}
	}
	return syscall.Kill(-pgid, sig)
}

// group counts the members of process group pgid in the process table all,
// and returns the first one that is not the run's. A member that has already
// exited (a zombie) is counted but needs no proof: no signal reaches it, and
// once its parent is gone its session can no longer be read on every
// platform.
func (c *confinement) group(pgid int, all []Process) (members int, stranger *Process) {
	tbl := byPID(all)
	for i := range all {
		p := &all[i]
		if p.PGID != pgid {
			continue
		}
		members++
		if !p.Zombie && !c.owns(p.PID, tbl) {
			return members, p
		}
	}
	return members, nil
}

// inRoot reports whether path, with the links in its directory resolved,
// lies inside the run's root. The last element is not resolved: removing or
// renaming a link acts on the link.
func (c *confinement) inRoot(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(dir, filepath.Base(abs))
	}
	for _, r := range []string{c.root, c.realRoot} {
		if strings.HasPrefix(abs, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (c *confinement) checkPath(op, path string) error {
	if c.inRoot(path) {
		return nil
	}
	return c.refuse("%s %s, which is outside this test run's directory %s", op, path, c.root)
}

// Remove is os.Remove.
func Remove(path string) error {
	if c := confined; c != nil {
		if err := c.checkPath("remove", path); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

// RemoveAll is os.RemoveAll.
func RemoveAll(path string) error {
	if c := confined; c != nil {
		if err := c.checkPath("remove all of", path); err != nil {
			return err
		}
	}
	return os.RemoveAll(path)
}

// Rename is os.Rename. Both names are checked: the old one stops existing
// and the new one is replaced.
func Rename(oldpath, newpath string) error {
	if c := confined; c != nil {
		for _, p := range []string{oldpath, newpath} {
			if err := c.checkPath("rename", p); err != nil {
				return err
			}
		}
	}
	return os.Rename(oldpath, newpath)
}
