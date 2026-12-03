package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// How a deadline ends a command line.
//
// An inline command runs in the session shell itself, so that `cd` and
// `export` persist. Ending the process in the foreground is therefore not
// enough: the shell would go on with the next statement of the same line
// (`sleep 30; touch x` would touch x after the deadline), and would record
// that statement's exit code. So the stop ends the line, in this order:
//
//  1. The session shell is frozen (SIGSTOP). From here no statement of the
//     line can start, whatever the foreground processes do when signalled.
//  2. With the shell still, what it was running is read fresh: the
//     terminal's foreground process group, or the shell's own group when a
//     builtin holds the terminal. A command the shell had not reached yet is
//     withdrawn; a line the wrapper had already finished is left to it.
//  3. The forks of the session shell in that group are killed at once
//     (SIGKILL): a subshell, a pipeline's loop, a command substitution, the
//     subshell of `--script`. They carry the rest of the line, and a TERM
//     trap in one of them would run it. The other processes get SIGTERM and
//     the grace (killGrace) to end, then SIGKILL: the grace is what lets
//     `sudo` relay the signal to the command it runs.
//  4. The exit code that says how the line ended is written to cmd.N/stop:
//     143 when SIGTERM ended what ran, 137 when something had to be killed,
//     130 when nothing but the shell itself was running (a builtin).
//  5. The shell gets SIGINT and is thawed (SIGCONT). An interactive bash
//     that receives SIGINT abandons the whole command line, the wrapper
//     included, and returns to its prompt. Before the prompt it runs the
//     wrapper's prompt hook, which closes the record: it writes the cwd the
//     shell is really in and the exit code from cmd.N/stop (wrapper.go).
//
// The terminal is never written to: an interrupt typed there (Ctrl-C) would
// also flush the line of a command queued behind. Jobs the line put in the
// background (`&`) have process groups of their own and are not stopped.
//
// A line that set its own trap on SIGINT in the session shell takes the
// interrupt over: bash runs the trap and goes on. The wrapper then reaches
// its own end with cmd.N/stop present, records that it went on
// (cmd.N/went-on), and the result says so. If the shell does not come back
// within stopSettle it is replaced (monitor.go, onDeadline).

// Exit codes a stop records: 128 plus the signal that ended the line.
const (
	rcStopTerm = 128 + int(syscall.SIGTERM) // 143: SIGTERM ended what ran
	rcStopKill = 128 + int(syscall.SIGKILL) // 137: something had to be killed
	rcStopInt  = 128 + int(syscall.SIGINT)  // 130: only the shell was running; it was interrupted
)

const (
	// defaultKillGrace is how long the processes of a stopped line get
	// between SIGTERM and SIGKILL (Session.killGrace).
	defaultKillGrace = 5 * time.Second
	// freezeWait bounds the wait for the shell to be seen stopped.
	freezeWait = 2 * time.Second
	// stopSettle is how long the shell gets, once thawed, to abandon the
	// line and close its record before it is replaced.
	stopSettle = 5 * time.Second
	// stopFileName and wentOnFileName are written in the command's record:
	// the exit code the stop chose, and the mark the wrapper leaves when the
	// shell went on with the line instead of abandoning it.
	stopFileName   = "stop"
	wentOnFileName = "went-on"
)

// stopOutcome is what stopLine found when it had the shell still.
type stopOutcome int

const (
	// stopStopped: the line's processes were ended and the shell was
	// interrupted; the shell closes the record (rc from cmd.N/stop).
	stopStopped stopOutcome = iota
	// stopFinished: the wrapper was already past the command; it writes the
	// exit code itself. Nothing was signalled.
	stopFinished
	// stopNotStarted: the shell had not reached the command; it is
	// withdrawn and never runs. Nothing was signalled.
	stopNotStarted
	// stopNoShell: the shell has exited, or could not be frozen.
	stopNoShell
)

// lineStop is the result of stopLine.
type lineStop struct {
	outcome stopOutcome
	rc      int // the exit code written to cmd.N/stop (stopStopped)
}

// stopLine ends the command line of seq at its deadline (see above).
func (s *Session) stopLine(seq int) lineStop {
	s.mu.Lock()
	var proc *os.Process
	var args []string
	if s.shell != nil {
		proc, args = s.shell.Process, s.shell.Args
	}
	s.mu.Unlock()
	if proc == nil || !s.shellRunning() || proc.Signal(syscall.SIGSTOP) != nil {
		return lineStop{outcome: stopNoShell}
	}
	thawed := false
	thaw := func() {
		if !thawed {
			thawed = true
			_ = proc.Signal(syscall.SIGCONT)
		}
	}
	defer thaw()
	sh, ok := awaitFrozen(proc.Pid)
	if !ok {
		return lineStop{outcome: stopNoShell}
	}

	rec := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq))
	if _, err := os.Stat(rec); os.IsNotExist(err) && s.withdraw(seq) {
		return lineStop{outcome: stopNotStarted}
	}
	// The wrapper writes cwd first thing after the command returns.
	if _, err := os.Lstat(filepath.Join(rec, "cwd")); err == nil {
		return lineStop{outcome: stopFinished}
	}

	// A fork of the shell has the shell's argument vector, as the process
	// table shows it: compared with what the table says of the shell itself,
	// not with what it was started with, because what the table shows can
	// differ (an emulator such as qemu-user puts its own path in front).
	args = tableArgs(sh.Pgrp, proc.Pid, args)
	rc := rcStopInt
	if sh.Tpgid > 1 && sh.Tpgid != sh.Pgrp {
		rc = s.endGroup(sh.Tpgid, proc.Pid, args, true)
	} else if r := s.endGroup(sh.Pgrp, proc.Pid, args, false); r != 0 {
		rc = r // a process ran in the shell's own group (a command substitution)
	}
	if err := os.WriteFile(filepath.Join(rec, stopFileName), []byte(strconv.Itoa(rc)+"\n"), stateFileMode); err != nil {
		// Without the file the shell records the status bash gives an
		// interrupted line (130); the line is stopped all the same.
		rc = rcStopInt
	}
	_ = proc.Signal(syscall.SIGINT)
	thaw()
	return lineStop{outcome: stopStopped, rc: rc}
}

// awaitFrozen waits until the shell is seen stopped and returns its state
// then: the foreground group read while nothing in the shell can change it.
func awaitFrozen(pid int) (ProcessState, bool) {
	end := time.Now().Add(freezeWait)
	for {
		st, err := readProcessState(pid)
		switch {
		case err == nil && st.State == 'Z':
			return st, false // it exited
		case err == nil && (st.State == 'T' || st.State == 't'):
			return st, true
		case time.Now().After(end):
			// A shell that is not seen stopped in time is still stopped as
			// well as can be, from the state read now.
			return st, err == nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tableArgs is the argument vector the process table shows for the shell
// (pid, in group pgrp), or started when the table does not show it.
func tableArgs(pgrp, pid int, started []string) []string {
	mine, _ := osguard.GroupMembers(pgrp)
	for _, p := range mine {
		if p.PID == pid && len(p.Args) > 0 {
			return p.Args
		}
	}
	return started
}

// endGroup ends the processes of process group pgid other than the session
// shell (shell): it kills the forks of the shell, then signals the rest
// SIGTERM, then SIGKILL after the grace. whole says the group is the
// command's own and may be signalled as one; otherwise it is the shell's
// group and its members are signalled one by one. It returns the exit code
// that says how they ended, or 0 when there was nothing to end.
func (s *Session) endGroup(pgid, shell int, shellArgs []string, whole bool) int {
	members := func() (mine []osguard.Process, live int) {
		all, n := osguard.GroupMembers(pgid)
		for _, p := range all {
			if p.PID == shell {
				n--
				continue
			}
			mine = append(mine, p)
		}
		return mine, n
	}
	// The forks of the shell first. A fork can fork again, so look until
	// none is left (each round kills what the last one could have made).
	killedShells := false
	for round := 0; round < 8; round++ {
		mine, _ := members()
		n := 0
		for _, p := range mine {
			if len(shellArgs) > 0 && slices.Equal(p.Args, shellArgs) {
				_ = osguard.Signal(p.PID, syscall.SIGKILL) // gone already is as good: the next round looks again
				n++
			}
		}
		if n == 0 {
			break
		}
		killedShells = true
		time.Sleep(10 * time.Millisecond)
	}

	// A signal that finds nothing to reach is not an error here: whether
	// anything is left is what gone() reads.
	signal := func(sig syscall.Signal) {
		if whole {
			_ = osguard.SignalGroup(pgid, sig)
			return
		}
		mine, _ := members()
		for _, p := range mine {
			_ = osguard.Signal(p.PID, sig)
		}
	}
	gone := func() bool { _, n := members(); return n <= 0 }

	if gone() {
		if killedShells {
			return rcStopKill
		}
		return 0
	}
	signal(syscall.SIGTERM)
	for end := time.Now().Add(s.killGrace); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if gone() {
			return rcStopTerm
		}
	}
	signal(syscall.SIGKILL)
	for end := time.Now().Add(time.Second); time.Now().Before(end) && !gone(); time.Sleep(20 * time.Millisecond) {
	}
	return rcStopKill
}
