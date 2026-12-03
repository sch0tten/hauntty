//go:build !darwin

package daemon

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// encodeTTY is the inverse of decodeTTY: a device number as the tty_nr field
// of <pid>/stat carries it.
func encodeTTY(major, minor uint32) int {
	return int((minor & 0xff) | (major << 8) | ((minor &^ 0xff) << 12))
}

func TestDecodeTTY(t *testing.T) {
	for _, tc := range []struct {
		nr           int
		major, minor uint32
	}{
		{34816, 136, 0},
		{34817, 136, 1},
		{0x8800 | 0xff | 1<<20, 136, 0x1ff},
		{1025, 4, 1},
		{0, 0, 0},
	} {
		major, minor := decodeTTY(tc.nr)
		if major != tc.major || minor != tc.minor {
			t.Errorf("decodeTTY(%d) = %d:%d, want %d:%d", tc.nr, major, minor, tc.major, tc.minor)
		}
		if got := encodeTTY(tc.major, tc.minor); got != tc.nr {
			t.Errorf("encodeTTY(%d, %d) = %d, want %d", tc.major, tc.minor, got, tc.nr)
		}
	}
}

func TestBlockedReadFD(t *testing.T) {
	read, readv, write := strconv.Itoa(unix.SYS_READ), strconv.Itoa(unix.SYS_READV), strconv.Itoa(unix.SYS_WRITE)
	splice, sendfile := strconv.Itoa(unix.SYS_SPLICE), strconv.Itoa(unix.SYS_SENDFILE)
	for _, tc := range []struct {
		data string
		fd   int
		ok   bool
	}{
		{read + " 0x0 0x7ffc7f6b4a40 0x400 0x0 0x0 0x0 0x7ffc7f6b4a08 0x7f3e7a8fd1ce\n", 0, true},
		{read + " 0x17 0x55d0 0x1 0x0 0x0 0x0 0x7ffc 0x7f3e\n", 23, true},
		{readv + " 0x3 0x7ffc 0x2 0x0 0x0 0x0 0x7ffc 0x7f3e\n", 3, true},
		{write + " 0x1 0x7ffc 0x400 0x0 0x0 0x0 0x7ffc 0x7f3e\n", 0, false},
		// As a cat that copies with splice shows it: input 0, a pipe as output.
		{splice + " 0x0 0x0 0x4 0x0 0x100000 0x0 0x7fff8e56ca90 0x7cb5982a8356\n", 0, true},
		{sendfile + " 0x1 0x0 0x0 0x10000 0x0 0x0 0x7ffc 0x7f3e\n", 0, false},
		{"running\n", 0, false},
		{"-1 0x7ffc7f6b4a08 0x7f3e7a8fd1ce\n", 0, false},
		{read + " 0xffffffffffffffff 0x0 0x0 0x0 0x0 0x0 0x0 0x0\n", 0, false},
		{read + " zero 0x0\n", 0, false},
		{read + "\n", 0, false},
		{"", 0, false},
		{"read 0x0 0x0\n", 0, false},
	} {
		fd, ok := blockedReadFD(tc.data)
		if fd != tc.fd || ok != tc.ok {
			t.Errorf("blockedReadFD(%q) = %d, %v; want %d, %v", tc.data, fd, ok, tc.fd, tc.ok)
		}
	}
}

// procFixture is a proc tree on disk for one process.
type procFixture struct {
	t    *testing.T
	root string
	pid  int
}

// newProcFixture writes <root>/<pid>/stat for a sleeping process whose
// controlling terminal has device number tty.
func newProcFixture(t *testing.T, pid, tty int) procFixture {
	t.Helper()
	f := procFixture{t: t, root: t.TempDir(), pid: pid}
	f.mkdir("task")
	f.mkdir("fd")
	stat := fmt.Sprintf("%d (a b) c) S 1 %d %d %d %d 4194304 0 0 0 0 7 3 0 0 20 0 1 0 100 0 0\n", pid, pid, pid, tty, pid)
	if err := os.WriteFile(filepath.Join(f.dir(), "stat"), []byte(stat), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f procFixture) dir() string { return filepath.Join(f.root, strconv.Itoa(f.pid)) }

func (f procFixture) mkdir(name string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.dir(), name), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// thread adds a thread whose syscall file has that content.
func (f procFixture) thread(tid int, syscallLine string) string {
	f.t.Helper()
	f.mkdir(filepath.Join("task", strconv.Itoa(tid)))
	p := filepath.Join(f.dir(), "task", strconv.Itoa(tid), "syscall")
	if err := os.WriteFile(p, []byte(syscallLine+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// fd makes descriptor n of the process the file at target.
func (f procFixture) fd(n int, target string) {
	f.t.Helper()
	if err := os.Symlink(target, filepath.Join(f.dir(), "fd", strconv.Itoa(n))); err != nil {
		f.t.Fatal(err)
	}
}

func (f procFixture) wait() terminalWait {
	f.t.Helper()
	src := procFS{root: f.root, pts: "/dev/pts"}
	ps, err := src.state(f.pid)
	if err != nil {
		f.t.Fatal(err)
	}
	return src.terminalWait(ps)
}

// rdevOf is the device number of a character device, as a tty_nr.
func rdevOf(t *testing.T, path string) int {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
		t.Skipf("%s is not a character device here (%v)", path, err)
	}
	return encodeTTY(unix.Major(st.Rdev), unix.Minor(st.Rdev))
}

// A syscall file as the kernel writes it: the number, six arguments, the
// stack pointer and the program counter.
func syscallLine(nr int, arg0 string) string {
	return fmt.Sprintf("%d %s 0x7ffc7f6b4a40 0x400 0x0 0x0 0x0 0x7ffc7f6b4a08 0x7f3e7a8fd1ce", nr, arg0)
}

// The fixtures' process is pid 4242. /dev/null stands for its controlling
// terminal where a row needs a descriptor that is that terminal: the rule
// compares device numbers, and /dev/null is a character device every system
// has.
const fixturePID = 4242

// A thread asleep in something that is not a read.
const futexLine = "98 0x55d0 0x80 0x0 0x0 0x0 0x0 0x7ffc 0x7f3e"

type waitCase struct {
	name  string
	tty   int
	build func(f procFixture)
	want  terminalWait
}

func runWaitCases(t *testing.T, cases []waitCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newProcFixture(t, fixturePID, tc.tty)
			tc.build(f)
			if got := f.wait(); got != tc.want {
				t.Errorf("terminalWait = %d, want %d", got, tc.want)
			}
		})
	}
}

// Only a thread blocked in read(2) or readv(2) on the controlling terminal
// is a terminal read.
func TestTerminalWaitFromSyscallAndDescriptor(t *testing.T) {
	const pid = fixturePID
	term := rdevOf(t, "/dev/null")
	regular := filepath.Join(t.TempDir(), "not-a-device")
	if err := os.WriteFile(regular, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	runWaitCases(t, []waitCase{
		{"read(2) on the controlling terminal", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_READ, "0x0"))
			f.fd(0, "/dev/null")
		}, waitTerminalRead},
		{"readv(2) on the controlling terminal", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_READV, "0x5"))
			f.fd(5, "/dev/null")
		}, waitTerminalRead},
		{"read on /dev/tty, which is the controlling terminal by another name", 34816, func(f procFixture) {
			rdevOf(f.t, "/dev/tty")
			f.thread(pid, syscallLine(unix.SYS_READ, "0x3"))
			f.fd(3, "/dev/tty")
		}, waitTerminalRead},
		{"read on /dev/tty by a process that has no controlling terminal", 0, func(f procFixture) {
			rdevOf(f.t, "/dev/tty")
			f.thread(pid, syscallLine(unix.SYS_READ, "0x3"))
			f.fd(3, "/dev/tty")
		}, waitNotTerminal},
		{"the read is on a thread other than the first", term, func(f procFixture) {
			f.thread(pid, futexLine)
			f.thread(pid+1, futexLine)
			f.thread(pid+2, syscallLine(unix.SYS_READ, "0x0"))
			f.fd(0, "/dev/null")
		}, waitTerminalRead},
		{"read on a descriptor that is not a device (a socket, a pipe, a file)", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_READ, "0x0"))
			f.fd(0, regular)
		}, waitNotTerminal},
		{"read on a character device that is not the terminal", term, func(f procFixture) {
			rdevOf(f.t, "/dev/zero")
			f.thread(pid, syscallLine(unix.SYS_READ, "0x0"))
			f.fd(0, "/dev/zero")
		}, waitNotTerminal},
		{"write(2) to the terminal: blocked on a full terminal, not waiting for input", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_WRITE, "0x1"))
			f.fd(1, "/dev/null")
		}, waitNotTerminal},
		{"a sleep, whose first argument reads like descriptor 0", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_NANOSLEEP, "0x0"))
			f.fd(0, "/dev/null")
		}, waitNotTerminal},
		{"not blocked", term, func(f procFixture) {
			f.thread(pid, "running")
			f.fd(0, "/dev/null")
		}, waitNotTerminal},
		{"blocked outside a system call", term, func(f procFixture) {
			f.thread(pid, "-1 0x7ffc7f6b4a08 0x7f3e7a8fd1ce")
			f.fd(0, "/dev/null")
		}, waitNotTerminal},
		{"the descriptor was closed between the two reads", term, func(f procFixture) {
			f.thread(pid, syscallLine(unix.SYS_READ, "0x9"))
		}, waitNotTerminal},
	})
}

// What the kernel refuses to show is unreadable: never "not waiting".
func TestTerminalWaitRefusedIsUnreadable(t *testing.T) {
	const pid = fixturePID
	term := rdevOf(t, "/dev/null")
	runWaitCases(t, []waitCase{
		{"the kernel refuses the syscall file", term, func(f procFixture) {
			skipIfRoot(f.t)
			if err := os.Chmod(f.thread(pid, syscallLine(unix.SYS_READ, "0x0")), 0); err != nil {
				f.t.Fatal(err)
			}
			f.fd(0, "/dev/null")
		}, waitUnreadable},
		{"one thread readable and idle, another refused", term, func(f procFixture) {
			skipIfRoot(f.t)
			f.thread(pid, futexLine)
			if err := os.Chmod(f.thread(pid+1, syscallLine(unix.SYS_READ, "0x0")), 0); err != nil {
				f.t.Fatal(err)
			}
			f.fd(0, "/dev/null")
		}, waitUnreadable},
		{"the kernel refuses the descriptor table", term, func(f procFixture) {
			skipIfRoot(f.t)
			f.thread(pid, syscallLine(unix.SYS_READ, "0x0"))
			f.fd(0, "/dev/null")
			fdDir := filepath.Join(f.dir(), "fd")
			if err := os.Chmod(fdDir, 0); err != nil {
				f.t.Fatal(err)
			}
			f.t.Cleanup(func() { os.Chmod(fdDir, 0o755) })
		}, waitUnreadable},
		{"the kernel refuses the thread list", term, func(f procFixture) {
			skipIfRoot(f.t)
			taskDir := filepath.Join(f.dir(), "task")
			if err := os.Chmod(taskDir, 0); err != nil {
				f.t.Fatal(err)
			}
			f.t.Cleanup(func() { os.Chmod(taskDir, 0o755) })
		}, waitUnreadable},
		{"a kernel with no syscall file", term, func(f procFixture) {
			f.mkdir(filepath.Join("task", strconv.Itoa(pid)))
			f.fd(0, "/dev/null")
		}, waitUnreadable},
		{"more threads than are scanned", term, func(f procFixture) {
			for tid := pid; tid <= pid+maxThreadsScanned; tid++ {
				f.mkdir(filepath.Join("task", strconv.Itoa(tid)))
			}
		}, waitUnreadable},
	})
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is refused nothing: the case cannot be built from file modes")
	}
}

// A process that exited between the stat read and this one is not a refusal.
func TestTerminalWaitOfAProcessThatIsGone(t *testing.T) {
	src := procFS{root: t.TempDir(), pts: "/dev/pts"}
	if got := src.terminalWait(ProcessState{PID: 4242, TTY: 34816, State: 'S'}); got != waitNotTerminal {
		t.Errorf("terminalWait of a process with no proc entry = %d, want %d (not terminal)", got, waitNotTerminal)
	}
}

func TestStateReadsTheControllingTerminal(t *testing.T) {
	f := newProcFixture(t, 4242, 34817)
	ps, err := procFS{root: f.root}.state(4242)
	if err != nil {
		t.Fatal(err)
	}
	want := ProcessState{PID: 4242, Pgrp: 4242, TTY: 34817, Tpgid: 4242, State: 'S', Utime: 7, Stime: 3}
	if !reflect.DeepEqual(ps, want) {
		t.Errorf("state = %+v, want %+v", ps, want)
	}
}

func TestHiddenInputIsCanonicalModeWithEchoOff(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(slave.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	major, minor := unix.Major(st.Rdev), unix.Minor(st.Rdev)
	tty := encodeTTY(major, minor)
	src := procFS{root: "/proc", pts: "/dev/pts"}

	set := func(echo, canon bool) {
		t.Helper()
		tio, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		tio.Lflag &^= unix.ECHO | unix.ICANON
		if echo {
			tio.Lflag |= unix.ECHO
		}
		if canon {
			tio.Lflag |= unix.ICANON
		}
		if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, tio); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		echo, canon, want bool
		what              string
	}{
		{true, true, false, "a terminal a command reads lines from, echoing"},
		{false, true, true, "a line read with echo off: a password prompt's mode"},
		{false, false, false, "raw mode: an editor, a line editor, a relay"},
		{true, false, false, "character mode with echo"},
	} {
		set(tc.echo, tc.canon)
		if got := src.hiddenInput(tty); got != tc.want {
			t.Errorf("%s (echo %v, canonical %v): hiddenInput = %v, want %v", tc.what, tc.echo, tc.canon, got, tc.want)
		}
	}
	set(false, true)
	if src.hiddenInput(encodeTTY(4, minor)) {
		t.Error("a device that is not a pty slave was reported as hiding input")
	}
	if (procFS{root: "/proc", pts: t.TempDir()}).hiddenInput(tty) {
		t.Error("a terminal that cannot be opened was reported as hiding input")
	}
}

// The tests below put a real command in the foreground of a real shell and
// ask the running kernel. Each says what the command is blocked in.

// silentListener accepts TCP connections and never writes to them. The
// channel receives once per connection.
func silentListener(t *testing.T) (host, port string, accepted <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on the loopback: %v", err)
	}
	ch := make(chan struct{}, 4)
	var held []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
			ch <- struct{}{}
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
		for _, c := range held {
			c.Close()
		}
	})
	host, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port, ch
}

func awaitConnection(t *testing.T, accepted <-chan struct{}) {
	t.Helper()
	select {
	case <-accepted:
	case <-time.After(10 * time.Second):
		t.Skip("the shell did not connect: this bash has no /dev/tcp redirection")
	}
}

// primedMonitor returns a monitor of the shell that has taken its first
// sample. It skips the test on a host that shows this account nothing about
// its own children, where every sleeping process is unknown.
func primedMonitor(t *testing.T, pid int) *ProcMonitor {
	t.Helper()
	if _, err := os.ReadFile(fmt.Sprintf("/proc/%d/syscall", pid)); err != nil {
		t.Skipf("the kernel does not show this account what its own child is blocked in (kernel.yama.ptrace_scope?): %v", err)
	}
	pm := NewProcMonitor(pid)
	if _, err := pm.Sample(); err != nil {
		t.Fatalf("prime sample: %v", err)
	}
	return pm
}

func TestSampleChildReadingTheTerminalWaitsForInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	ptmx.Write([]byte("cat\n"))
	st := settle(t, pm, ClassWaitingInput)
	if len(st.Foreground) != 1 || st.Foreground[0].Wait != waitTerminalRead {
		t.Errorf("foreground = %+v, want one process blocked in a read of the terminal", st.Foreground)
	}
}

// A blocking TCP receive sleeps in the same kernel function as a terminal
// read. With auto-answer on, calling it waiting_input types into the
// terminal of a command that asked nothing.
func TestSampleChildReadingASocketIsNotWaitingForInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)
	host, port, accepted := silentListener(t)

	fmt.Fprintf(ptmx, "bash -c 'exec 3<>/dev/tcp/%s/%s; exec cat <&3'\n", host, port)
	awaitConnection(t, accepted)
	st := settle(t, pm, ClassIdle, ClassWaitingInput)
	if len(st.Foreground) == 0 {
		t.Errorf("no foreground process although the command is blocked on its socket: %+v", st)
	}
}

// The shell itself, in a `read` builtin whose input is a socket: it holds
// the terminal and sleeps in a read, and is not at a prompt.
func TestSampleReadBuiltinOnASocketIsNotAPrompt(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)
	host, port, accepted := silentListener(t)

	fmt.Fprintf(ptmx, "read line </dev/tcp/%s/%s\n", host, port)
	awaitConnection(t, accepted)
	settle(t, pm, ClassIdle, ClassDone, ClassWaitingInput)
}

// A command that writes faster than its terminal is read sleeps in a write
// to the terminal. Nothing reads the master here, so `yes` blocks as soon as
// the terminal's buffer is full.
func TestSampleChildBlockedWritingTheTerminalIsNotWaitingForInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	ptmx.Write([]byte("yes\n"))
	st := settle(t, pm, ClassIdle, ClassWaitingInput)
	if len(st.Foreground) != 1 || st.Foreground[0].State != 'S' {
		t.Errorf("foreground = %+v, want `yes` asleep in its write", st.Foreground)
	}
}

// The environment variable that turns the test binary into the command of
// TestSampleReadOnAnotherThreadWaitsForInput.
const blockedReaderEnv = "HAUNTTY_TEST_BLOCKED_READER"

// TestHelperBlockedReader is not a test: started with blockedReaderEnv set,
// it blocks in read(2) on its standard input, on a thread that is not the
// one the process started with.
func TestHelperBlockedReader(t *testing.T) {
	if os.Getenv(blockedReaderEnv) == "" {
		return
	}
	done := make(chan struct{})
	var read func()
	read = func() {
		runtime.LockOSThread()
		if unix.Gettid() == unix.Getpid() {
			// The first thread: keep it, so the next goroutine gets another.
			go read()
			select {}
		}
		buf := make([]byte, 1)
		unix.Read(0, buf)
		close(done)
	}
	go read()
	<-done
}

// The environment variable that turns the test binary into the command of
// TestSampleSpliceFromTheTerminalWaitsForInput.
const blockedSplicerEnv = "HAUNTTY_TEST_BLOCKED_SPLICER"

// TestHelperBlockedSplicer is not a test: started with blockedSplicerEnv
// set, it moves its standard input into a pipe with splice(2) and so sleeps
// in that call until something is typed. A kernel that cannot splice from a
// terminal makes it leave with status 3.
func TestHelperBlockedSplicer(t *testing.T) {
	if os.Getenv(blockedSplicerEnv) == "" {
		return
	}
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		os.Exit(3)
	}
	runtime.LockOSThread()
	if _, err := unix.Splice(0, nil, p[1], nil, 1<<16, 0); err != nil {
		fmt.Fprintln(os.Stderr, "splice from the terminal:", err)
		os.Exit(3)
	}
}

// A command need not call read to take its input from the terminal: the cat
// of some distributions moves it with splice. Such a cat waiting for a line
// was classified idle, and the caller was not told that it waits. The helper
// makes the case the same on every distribution.
func TestSampleSpliceFromTheTerminalWaitsForInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(ptmx, "%s=1 %s -test.run='^TestHelperBlockedSplicer$'\n", blockedSplicerEnv, self)
	st := settle(t, pm, ClassWaitingInput)
	spliced := false
	for _, p := range st.Foreground {
		if p.Wait != waitTerminalRead {
			continue
		}
		tasks, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", p.PID))
		for _, task := range tasks {
			data, _ := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/syscall", p.PID, task.Name()))
			if strings.HasPrefix(string(data), strconv.Itoa(unix.SYS_SPLICE)+" ") {
				spliced = true
			}
		}
	}
	if !spliced {
		t.Errorf("no foreground process is in splice (%+v): the case is not the one meant", st.Foreground)
	}
}

// The thread that reads the terminal need not be the first: a Go program's
// read of its standard input usually is not.
func TestSampleReadOnAnotherThreadWaitsForInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(ptmx, "%s=1 %s -test.run='^TestHelperBlockedReader$'\n", blockedReaderEnv, self)
	st := settle(t, pm, ClassWaitingInput)
	for _, p := range st.Foreground {
		if p.Wait != waitTerminalRead {
			continue
		}
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/syscall", p.PID))
		if err != nil {
			t.Fatal(err)
		}
		if _, isRead := blockedReadFD(string(data)); isRead {
			t.Errorf("the helper's first thread is the one reading the terminal (%q): the case is not the one meant", strings.TrimSpace(string(data)))
		}
	}
}

// sealedCat copies `cat` to a file its owner can execute and not read. The
// kernel makes a process started from such a file non-dumpable, and shows
// what a non-dumpable process is blocked in only to a privileged reader: the
// same refusal an unprivileged daemon meets for sudo, su or passwd, without
// needing another account.
func sealedCat(t *testing.T) string {
	t.Helper()
	skipIfRoot(t)
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Skipf("no cat: %v", err)
	}
	data, err := os.ReadFile(cat)
	if err != nil {
		t.Skipf("cannot copy cat: %v", err)
	}
	sealed := filepath.Join(t.TempDir(), "sealed-cat")
	if err := os.WriteFile(sealed, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sealed, 0o100); err != nil {
		t.Fatal(err)
	}
	probe := exec.Command(sealed)
	if err := probe.Run(); err != nil {
		t.Skipf("cannot execute a file from the temporary directory: %v", err)
	}
	return sealed
}

// uninspectable waits for the sealed command to be the foreground process,
// asleep, and skips the test where the kernel shows it to this account
// after all (fs.suid_dumpable other than 0).
func uninspectable(t *testing.T, pm *ProcMonitor) {
	t.Helper()
	isSealed := func(s *CommandStatus) bool {
		if len(s.Foreground) != 1 || s.Foreground[0].State != 'S' {
			return false
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", s.Foreground[0].PID))
		return err == nil && strings.Contains(string(stat), "(sealed-cat)")
	}
	st := sampleUntil(t, pm, 10*time.Second, isSealed)
	if st == nil || !isSealed(st) {
		t.Fatalf("the sealed command did not become the foreground process: %+v", st)
	}
	if _, err := os.ReadFile(fmt.Sprintf("/proc/%d/syscall", st.Foreground[0].PID)); err == nil {
		t.Skip("this kernel shows a process started from an unreadable file to its owner (fs.suid_dumpable)")
	}
}

func TestSampleForegroundThatCannotBeInspectedIsUnknown(t *testing.T) {
	sealed := sealedCat(t)
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	fmt.Fprintf(ptmx, "%s\n", sealed)
	uninspectable(t, pm)
	st := settle(t, pm, ClassUnknown, ClassWaitingInput, ClassIdle)
	if len(st.Unreadable) != 1 || st.Unreadable[0] != st.Foreground[0].PID {
		t.Errorf("unreadable = %v, want the foreground process %d", st.Unreadable, st.Foreground[0].PID)
	}
	if st.HiddenInput {
		t.Errorf("hidden input reported on a terminal that echoes (reason %q)", st.Reason)
	}
	if !strings.Contains(st.Reason, strconv.Itoa(st.Foreground[0].PID)) || !strings.Contains(st.Reason, "not known") {
		t.Errorf("reason %q does not name the process and say that its wait is not known", st.Reason)
	}
}

// What a password prompt of another user's program looks like from here:
// the process cannot be inspected, and the terminal reads a line with echo
// off.
func TestSampleUninspectableForegroundWithEchoOffReportsHiddenInput(t *testing.T) {
	sealed := sealedCat(t)
	if _, err := exec.LookPath("stty"); err != nil {
		t.Skipf("no stty: %v", err)
	}
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := primedMonitor(t, pid)

	fmt.Fprintf(ptmx, "stty -echo; %s\n", sealed)
	uninspectable(t, pm)
	st := settle(t, pm, ClassUnknown, ClassWaitingInput, ClassIdle)
	if !st.HiddenInput || !strings.Contains(st.Reason, "echo off") {
		t.Errorf("hidden input = %v, reason %q; want the terminal's no-echo line mode reported", st.HiddenInput, st.Reason)
	}
}

// kernelView is what /proc says about the foreground processes of a status,
// for the message of a classification that did not settle: the system call
// each thread is in, what its descriptors 0 to 2 are, and whether this
// process may read that at all. A failure that depends on the kernel or its
// settings cannot be understood from the classification alone.
func kernelView(st *CommandStatus) string {
	var b strings.Builder
	if v, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope"); err == nil {
		fmt.Fprintf(&b, "  yama.ptrace_scope=%s\n", strings.TrimSpace(string(v)))
	} else {
		fmt.Fprintf(&b, "  yama.ptrace_scope: %v\n", err)
	}
	if st == nil {
		return b.String()
	}
	pids := []int{st.BashState.PID}
	for _, f := range st.Foreground {
		pids = append(pids, f.PID)
	}
	for _, pid := range pids {
		comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		fmt.Fprintf(&b, "  pid %d (%s)\n", pid, strings.TrimSpace(string(comm)))
		tasks, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
		if err != nil {
			fmt.Fprintf(&b, "    task: %v\n", err)
			continue
		}
		for _, task := range tasks {
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/syscall", pid, task.Name()))
			if err != nil {
				fmt.Fprintf(&b, "    tid %s syscall: %v\n", task.Name(), err)
			} else {
				fmt.Fprintf(&b, "    tid %s syscall: %s\n", task.Name(), strings.TrimSpace(string(data)))
			}
		}
		for fd := 0; fd <= 2; fd++ {
			link, lerr := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", pid, fd))
			var s unix.Stat_t
			serr := unix.Stat(fmt.Sprintf("/proc/%d/fd/%d", pid, fd), &s)
			fmt.Fprintf(&b, "    fd %d -> %q (%v) mode=%o rdev=%d:%d (%v)\n", fd, link, lerr, s.Mode, unix.Major(s.Rdev), unix.Minor(s.Rdev), serr)
		}
	}
	fmt.Fprintf(&b, "  SYS_READ=%d SYS_READV=%d\n", unix.SYS_READ, unix.SYS_READV)
	return b.String()
}
