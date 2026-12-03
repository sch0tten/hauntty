package daemon

import (
	"bytes"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// startTestBash launches an interactive bash on a PTY (matching how Session
// runs it) and returns the pid, the PTY master, and a cleanup func. It
// returns once the shell has printed its first prompt, which is after it has
// taken the terminal; nothing reads the master after that, so what a test's
// commands print stays in the terminal's buffer.
func startTestBash(t *testing.T) (int, *os.File, func()) {
	t.Helper()
	sh := exec.Command("/bin/bash", "--norc", "--noprofile")
	sh.Env = append(os.Environ(), "PS1=$ ", "TERM=xterm-256color")
	ptmx, err := pty.Start(sh)
	if err != nil {
		t.Fatalf("pty.Start: %v", err)
	}
	pty.Setsize(ptmx, &pty.Winsize{Rows: 50, Cols: 200})
	pid := sh.Process.Pid
	cleanup := func() {
		sh.Process.Kill()
		ptmx.Close()
		sh.Wait()
	}
	prompted := make(chan struct{})
	go func() {
		var seen []byte
		buf := make([]byte, 256)
		for !bytes.Contains(seen, []byte("$ ")) {
			n, err := ptmx.Read(buf)
			if err != nil {
				return
			}
			seen = append(seen, buf[:n]...)
		}
		close(prompted)
	}()
	select {
	case <-prompted:
	case <-time.After(10 * time.Second):
		cleanup()
		t.Fatal("bash printed no prompt within 10s")
	}
	return pid, ptmx, cleanup
}

// sampleUntil polls the monitor until pred is satisfied or the deadline passes.
// Returns the last status seen.
func sampleUntil(t *testing.T, pm *ProcMonitor, within time.Duration, pred func(*CommandStatus) bool) *CommandStatus {
	t.Helper()
	deadline := time.Now().Add(within)
	var last *CommandStatus
	for time.Now().Before(deadline) {
		st, err := pm.Sample()
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		last = st
		if pred(st) {
			return st
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last
}

// settle samples until the classification has been want three times in a
// row, and fails at once if a sample is one of never: a classification the
// caller acts on must not appear even for one sample.
func settle(t *testing.T, pm *ProcMonitor, want CommandClassification, never ...CommandClassification) *CommandStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	streak := 0
	var last *CommandStatus
	for time.Now().Before(deadline) {
		st, err := pm.Sample()
		if err != nil {
			t.Fatalf("sample: %v", err)
		}
		last = st
		for _, n := range never {
			if st.Classification == n {
				t.Fatalf("classified %s (foreground %+v, shell %+v)", n, st.Foreground, st.BashState)
			}
		}
		if st.Classification == want {
			if streak++; streak == 3 {
				return st
			}
		} else {
			streak = 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("classification did not settle on %s within 10s; last %s (foreground %+v, shell %+v, reason %q)\nwhat the kernel showed:\n%s",
		want, last.Classification, last.Foreground, last.BashState, last.Reason, kernelView(last))
	return nil
}

func TestClassifyForegroundCommand(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()

	pm := NewProcMonitor(pid)
	// Prime bashPgrp.
	if _, err := pm.Sample(); err != nil {
		t.Fatalf("prime sample: %v", err)
	}

	ptmx.Write([]byte("sleep 3\n"))
	st := sampleUntil(t, pm, 2*time.Second, func(s *CommandStatus) bool {
		return s.Classification == ClassRunning || len(s.Foreground) > 0
	})
	if len(st.Foreground) == 0 {
		t.Fatalf("expected a foreground process for `sleep 3`, got class=%s fg=%v bg=%v",
			st.Classification, st.Foreground, st.Background)
	}
	if len(st.Background) != 0 {
		t.Errorf("expected no background jobs, got %v", st.BackgroundPIDs())
	}
}

func TestClassifyBackgroundJobNotForeground(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()

	pm := NewProcMonitor(pid)
	pm.Sample() // prime

	// Start a background job, then settle. bash returns to the foreground.
	ptmx.Write([]byte("sleep 30 &\n"))
	st := sampleUntil(t, pm, 2*time.Second, func(s *CommandStatus) bool {
		return len(s.Background) > 0
	})

	if len(st.Background) == 0 {
		t.Fatalf("expected the `&` job to be surfaced as background, got fg=%v bg=%v class=%s",
			st.Foreground, st.Background, st.Classification)
	}
	// The background job must NOT be counted as the foreground command, and the
	// shell should read as done/idle (foreground returned to the prompt).
	if len(st.Foreground) != 0 {
		t.Errorf("background job leaked into foreground set: %v", st.Foreground)
	}
	if st.Classification != ClassDone && st.Classification != ClassIdle {
		t.Errorf("shell with only a bg job should be done/idle, got %s", st.Classification)
	}
}

func TestClassifyReadBuiltinWaitsForInput(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("darwin does not say what a sleeping process is blocked in, so waiting_input is not detected there (procmon_darwin.go)")
	}
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()

	pm := NewProcMonitor(pid)
	pm.Sample() // prime

	// `read` is a bash builtin: no child process, bash itself blocks on the tty.
	ptmx.Write([]byte("read -p 'Q? ' x\n"))
	st := sampleUntil(t, pm, 3*time.Second, func(s *CommandStatus) bool {
		return s.Classification == ClassDone || s.Classification == ClassWaitingInput || s.Classification == ClassUnknown
	})
	skipIfUninspectable(t, st)
	// With no children and bash blocked on a tty read, classify reports
	// ClassDone (the controller's rc-file poll + debounce promotes this to a
	// prompt). The critical property: it is NOT stuck as idle/running.
	if st.Classification != ClassDone && st.Classification != ClassWaitingInput {
		t.Fatalf("read builtin should classify as done/waiting_input, got %s (fg=%v bg=%v)",
			st.Classification, st.Foreground, st.Background)
	}
}

func TestClassifyBackgroundDoesNotMaskReadPrompt(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("darwin does not say what a sleeping process is blocked in, so waiting_input is not detected there (procmon_darwin.go)")
	}
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()

	pm := NewProcMonitor(pid)
	pm.Sample() // prime

	// A lingering background job must not mask a `read` prompt that follows
	// it: the job is in another process group than the terminal's foreground.
	ptmx.Write([]byte("sleep 30 &\n"))
	sampleUntil(t, pm, 3*time.Second, func(s *CommandStatus) bool {
		return len(s.Background) > 0
	})
	ptmx.Write([]byte("read -p 'Q? ' x\n"))

	st := sampleUntil(t, pm, 3*time.Second, func(s *CommandStatus) bool {
		return s.Classification == ClassDone || s.Classification == ClassWaitingInput || s.Classification == ClassUnknown
	})
	skipIfUninspectable(t, st)
	if st.Classification != ClassDone && st.Classification != ClassWaitingInput {
		t.Fatalf("read prompt masked by background job: class=%s fg=%v bg=%v",
			st.Classification, st.Foreground, st.BackgroundPIDs())
	}
	if len(st.Background) == 0 {
		t.Errorf("expected the bg job to still be tracked as background")
	}
}

// skipIfUninspectable skips a test of prompt detection on a host that shows
// this account nothing about its own children.
func skipIfUninspectable(t *testing.T, st *CommandStatus) {
	t.Helper()
	if st.Classification == ClassUnknown {
		t.Skipf("prompt detection has nothing to read on this host: %s", st.Reason)
	}
}

func TestClassifyZombieShell(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()

	pm := NewProcMonitor(pid)
	pm.Sample() // prime

	// `exit` terminates the shell; it becomes a zombie until reaped.
	ptmx.Write([]byte("exit 3\n"))
	st := sampleUntil(t, pm, 2*time.Second, func(s *CommandStatus) bool {
		return s.Classification == ClassZombie
	})
	if st.Classification != ClassZombie {
		t.Fatalf("exited shell should classify as zombie, got %s", st.Classification)
	}
}

func TestCPUPercentNoUnderflow(t *testing.T) {
	// Synthetic check: when the foreground PID set changes between samples, the
	// per-PID delta must never produce a wrapped/huge value.
	pm := NewProcMonitor(99999)
	pm.bashPgrp = 1
	pm.prevSampleAt = time.Now().Add(-1 * time.Second)
	pm.prevCPU = map[int]uint64{100: 5000} // old PID with high jiffies

	// New foreground set has a different PID with low jiffies.
	fg := []ProcessState{{PID: 200, Utime: 10, Stime: 5}}
	pct := pm.cpuPercent(fg, time.Now())
	if pct < 0 || pct > 1000 {
		t.Fatalf("cpuPercent underflow/overflow: got %v", pct)
	}
}

// fakeProcs is a process table for the classification rules: what each
// process's state is, who descends from whom, and what the kernel would say
// each sleeping one is blocked in.
type fakeProcs struct {
	procs  map[int]ProcessState
	kids   map[int][]int
	waits  map[int]terminalWait
	hidden bool
	asked  []int // the pids terminalWait was called for, in order
	// exits lists processes that are gone by the second time the
	// descendants are listed.
	exits  map[int]bool
	listed int
}

func (f *fakeProcs) state(pid int) (ProcessState, error) {
	ps, ok := f.procs[pid]
	if !ok {
		return ProcessState{PID: pid}, os.ErrNotExist
	}
	return ps, nil
}
func (f *fakeProcs) descendants(pid int) []int {
	f.listed++
	var out []int
	for _, kid := range f.kids[pid] {
		if f.listed > 1 && f.exits[kid] {
			continue
		}
		out = append(out, kid)
	}
	return out
}
func (f *fakeProcs) terminalWait(ps ProcessState) terminalWait {
	f.asked = append(f.asked, ps.PID)
	return f.waits[ps.PID]
}
func (f *fakeProcs) hiddenInput(int) bool { return f.hidden }

// The shell is pid 10 in group 10 on terminal 34816. A foreground command
// is group 20; a background job is group 30.
func TestSampleClassifiesByWhatIsProven(t *testing.T) {
	const tty = 34816
	shell := func(state byte, tpgid int) ProcessState {
		return ProcessState{PID: 10, Pgrp: 10, TTY: tty, Tpgid: tpgid, State: state}
	}
	fg := func(pid int, state byte) ProcessState {
		return ProcessState{PID: pid, Pgrp: 20, TTY: tty, Tpgid: 20, State: state}
	}
	cases := []struct {
		name           string
		shell          ProcessState
		procs          []ProcessState
		waits          map[int]terminalWait
		hidden         bool
		want           CommandClassification
		wantUnreadable []int
		wantHidden     bool
		wantAsked      []int
	}{
		{name: "a command blocked in a read of the terminal waits for input",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S')},
			waits: map[int]terminalWait{21: waitTerminalRead},
			want:  ClassWaitingInput, wantAsked: []int{21}},
		{name: "a command sleeping in anything else is idle",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S')},
			want: ClassIdle, wantAsked: []int{21}},
		{name: "a sleeping command that cannot be inspected is unknown, never waiting and never idle",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S')},
			waits: map[int]terminalWait{21: waitUnreadable},
			want:  ClassUnknown, wantUnreadable: []int{21}, wantAsked: []int{21}},
		{name: "the terminal's no-echo line mode is reported with an unknown, as evidence",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S')},
			waits: map[int]terminalWait{21: waitUnreadable}, hidden: true,
			want: ClassUnknown, wantUnreadable: []int{21}, wantHidden: true, wantAsked: []int{21}},
		{name: "the terminal's mode alone proves nothing about a readable command",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S')}, hidden: true,
			want: ClassIdle, wantAsked: []int{21}},
		{name: "a proven terminal read beside an unreadable process is waiting",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S'), fg(22, 'S')},
			waits: map[int]terminalWait{21: waitUnreadable, 22: waitTerminalRead},
			want:  ClassWaitingInput, wantAsked: []int{21, 22}},
		{name: "a running process beside an unreadable one is running",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'S'), fg(22, 'R')},
			waits: map[int]terminalWait{21: waitUnreadable},
			want:  ClassRunning, wantAsked: []int{21}},
		{name: "a running command is not asked what it is blocked in",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'R')},
			waits: map[int]terminalWait{21: waitTerminalRead},
			want:  ClassRunning},
		{name: "the shell blocked in a read of the terminal is done (a prompt, or the read builtin)",
			shell: shell('S', 10), waits: map[int]terminalWait{10: waitTerminalRead},
			want: ClassDone, wantAsked: []int{10}},
		{name: "the shell blocked in a read of something else is idle",
			shell: shell('S', 10), want: ClassIdle, wantAsked: []int{10}},
		{name: "the shell holding the terminal and not inspectable is unknown",
			shell: shell('S', 10), waits: map[int]terminalWait{10: waitUnreadable},
			want: ClassUnknown, wantUnreadable: []int{10}, wantAsked: []int{10}},
		{name: "the shell is not asked while a command holds the terminal",
			shell: shell('S', 20), procs: []ProcessState{fg(21, 'D')},
			waits: map[int]terminalWait{10: waitTerminalRead},
			want:  ClassIOWait},
		{name: "a background job is never asked and never decides",
			shell: shell('S', 10),
			procs: []ProcessState{{PID: 31, Pgrp: 30, TTY: tty, Tpgid: 10, State: 'S'}},
			waits: map[int]terminalWait{31: waitTerminalRead},
			want:  ClassIdle, wantAsked: []int{10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &fakeProcs{procs: map[int]ProcessState{10: tc.shell}, kids: map[int][]int{}, waits: tc.waits, hidden: tc.hidden}
			for _, p := range tc.procs {
				src.procs[p.PID] = p
				src.kids[10] = append(src.kids[10], p.PID)
			}
			st, err := newProcMonitor(10, src).Sample()
			if err != nil {
				t.Fatal(err)
			}
			if st.Classification != tc.want {
				t.Errorf("classification = %s, want %s", st.Classification, tc.want)
			}
			if !reflect.DeepEqual(st.Unreadable, tc.wantUnreadable) {
				t.Errorf("unreadable = %v, want %v", st.Unreadable, tc.wantUnreadable)
			}
			if st.HiddenInput != tc.wantHidden {
				t.Errorf("hidden input = %v, want %v", st.HiddenInput, tc.wantHidden)
			}
			if !reflect.DeepEqual(src.asked, tc.wantAsked) {
				t.Errorf("asked about %v, want %v", src.asked, tc.wantAsked)
			}
			if (st.Reason != "") != (tc.want == ClassUnknown) {
				t.Errorf("reason %q for classification %s: a reason is given for unknown and for nothing else", st.Reason, st.Classification)
			}
			if tc.wantHidden != strings.Contains(st.Reason, "echo off") {
				t.Errorf("reason %q does not match hidden input = %v", st.Reason, tc.wantHidden)
			}
		})
	}
}

// A command holds the terminal (group 20) and none of its processes can be
// read. On a host that hides other users' processes that is the lasting
// state of `sudo` at its prompt; anywhere it is also the instant after a
// command exited. The two differ in whether the process is still listed.
func TestSampleCommandWhoseProcessesAreHiddenIsUnknown(t *testing.T) {
	shell := ProcessState{PID: 10, Pgrp: 10, TTY: 34816, Tpgid: 20, State: 'S'}

	hidden := &fakeProcs{procs: map[int]ProcessState{10: shell}, kids: map[int][]int{10: {21}}}
	st, err := newProcMonitor(10, hidden).Sample()
	if err != nil {
		t.Fatal(err)
	}
	if st.Classification != ClassUnknown || !reflect.DeepEqual(st.Hidden, []int{21}) || !strings.Contains(st.Reason, "21") {
		t.Errorf("a listed process that cannot be read: %s, hidden %v, reason %q; want unknown naming 21", st.Classification, st.Hidden, st.Reason)
	}

	exited := &fakeProcs{procs: map[int]ProcessState{10: shell}, kids: map[int][]int{10: {21}}, exits: map[int]bool{21: true}}
	st, err = newProcMonitor(10, exited).Sample()
	if err != nil {
		t.Fatal(err)
	}
	if st.Classification != ClassIdle || st.Reason != "" || len(st.Hidden) != 0 {
		t.Errorf("a process that exited after it was listed: %s, hidden %v, reason %q; want idle", st.Classification, st.Hidden, st.Reason)
	}

	none := &fakeProcs{procs: map[int]ProcessState{10: shell}, kids: map[int][]int{}}
	st, err = newProcMonitor(10, none).Sample()
	if err != nil {
		t.Fatal(err)
	}
	if st.Classification != ClassIdle || none.listed != 1 {
		t.Errorf("no descendants: %s after %d listings; want idle after one", st.Classification, none.listed)
	}
}
