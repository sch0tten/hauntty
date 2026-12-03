package daemon

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CommandClassification describes the observed state of a running command.
type CommandClassification string

// The classifications. They describe the terminal's foreground process
// group, which is the command, and never the shell's other children.
//
// ClassWaitingInput is a statement the caller may act on by typing into the
// terminal, so it is made only on proof: a foreground process is blocked in
// a read of the terminal (terminalWait). A sleeping process that cannot be
// inspected is ClassUnknown, never a guess in either direction.
const (
	ClassRunning      CommandClassification = "running"       // CPU or I/O active in the foreground group
	ClassWaitingInput CommandClassification = "waiting_input" // a foreground process is blocked in a read of the terminal
	ClassIOWait       CommandClassification = "io_wait"       // kernel disk I/O wait (state D)
	ClassIdle         CommandClassification = "idle"          // foreground sleeping, and not in a read of the terminal
	ClassZombie       CommandClassification = "zombie"        // shell exited / zombie
	ClassDone         CommandClassification = "done"          // the shell holds the terminal and is blocked reading it
	ClassUnknown      CommandClassification = "unknown"       // the command's processes cannot be inspected; CommandStatus.Reason says why
)

// terminalWait is what a sleeping process's blocked system call says about
// its terminal.
type terminalWait int

const (
	// waitNotTerminal: no thread of the process is blocked in a read of its
	// controlling terminal. The zero value, so a process that was not asked
	// about (running, stopped) carries it.
	waitNotTerminal terminalWait = iota
	// waitTerminalRead: a thread of the process is blocked in read(2) or
	// readv(2) on its controlling terminal.
	waitTerminalRead
	// waitUnreadable: the kernel does not show this daemon what the process
	// is blocked in. That is the case for a process of another user (sudo,
	// su and passwd are setuid), for one that is not dumpable, and for every
	// process on a host whose ptrace policy admits no unprivileged reader.
	waitUnreadable
)

// ProcessState is what is read about a single process.
type ProcessState struct {
	PID     int
	Pgrp    int          // process group id (field 5 of /proc/<pid>/stat)
	TTY     int          // controlling terminal's device number as the kernel encodes it (field 7); 0 if none
	Tpgid   int          // controlling-terminal foreground pgrp (field 8); -1 if no tty
	State   byte         // R, S, D, Z, T from /proc/<pid>/stat
	Wait    terminalWait // for a sleeping process the monitor asked about: what it is blocked in
	Utime   uint64       // user CPU jiffies from /proc/<pid>/stat
	Stime   uint64       // system CPU jiffies from /proc/<pid>/stat
	IORead  int64        // bytes read from /proc/<pid>/io
	IOWrite int64        // bytes written from /proc/<pid>/io
}

// CommandStatus is the high-level status returned by Sample().
type CommandStatus struct {
	Classification CommandClassification
	Foreground     []ProcessState // processes in the terminal foreground group — the running command
	Background     []ProcessState // lingering background jobs (started with &) under this shell
	BashState      ProcessState
	CPUPct         float64       // estimated CPU% across the foreground group
	IOReadBytes    int64         // total I/O read across the foreground group
	IOWriteBytes   int64         // total I/O write across the foreground group
	Elapsed        time.Duration // since the monitor started

	// Unreadable lists the sleeping processes whose blocked system call the
	// kernel would not show (waitUnreadable). It is what makes a status
	// ClassUnknown, unless something else in the group is provably waiting
	// for the terminal, running or in disk wait.
	Unreadable []int
	// Hidden lists descendants of the shell that exist and cannot be read
	// at all, when a command holds the terminal and no process of its group
	// could be read: the other way a status is ClassUnknown.
	Hidden []int
	// HiddenInput is set with ClassUnknown when the terminal is reading a
	// whole line with echo off. That is the mode a password prompt sets
	// (getpass, sudo, su, ssh), so it is evidence of one; it is not proof,
	// and nothing may be typed on the strength of it.
	HiddenInput bool
	// Reason says, for ClassUnknown, what could not be read and what the
	// terminal's mode suggests. Empty for every other classification.
	Reason string
}

// BackgroundPIDs returns the PIDs of lingering background jobs.
func (s *CommandStatus) BackgroundPIDs() []int {
	pids := make([]int, 0, len(s.Background))
	for _, p := range s.Background {
		pids = append(pids, p.PID)
	}
	return pids
}

// processSource is where a monitor reads processes from: the running system
// (procmon_procfs.go, procmon_darwin.go), or a fixture in tests.
type processSource interface {
	// state reads one process. It does not fill ProcessState.Wait.
	state(pid int) (ProcessState, error)
	// descendants lists every descendant of pid.
	descendants(pid int) []int
	// terminalWait says what a sleeping process is blocked in.
	terminalWait(ps ProcessState) terminalWait
	// hiddenInput reports whether the terminal with that device number is
	// reading a whole line with echo off.
	hiddenInput(tty int) bool
}

// ProcMonitor watches a bash process and its foreground process group via /proc
// (sysctl kern.proc + proc_pid_rusage on darwin, procmon_darwin.go).
//
// The key signal is the controlling terminal's foreground process group
// (tpgid). When a command runs in the foreground, tpgid points at that
// command's process group; background jobs (started with &) live in other
// groups and never become the foreground. Sampling only that group is what
// keeps a background job, or a child left over from an earlier command, from
// being taken for the command.
type ProcMonitor struct {
	bashPID   int
	bashPgrp  int // cached on first successful sample
	startTime time.Time
	src       processSource

	// Per-PID cumulative CPU jiffies from the previous sample, for delta calc.
	prevCPU      map[int]uint64
	prevSampleAt time.Time
}

// NewProcMonitor creates a monitor for the given bash PID.
func NewProcMonitor(bashPID int) *ProcMonitor {
	return newProcMonitor(bashPID, systemProcesses())
}

func newProcMonitor(bashPID int, src processSource) *ProcMonitor {
	return &ProcMonitor{
		bashPID:   bashPID,
		startTime: time.Now(),
		src:       src,
		prevCPU:   make(map[int]uint64),
	}
}

// Sample reads current process state and classifies the command.
func (pm *ProcMonitor) Sample() (*CommandStatus, error) {
	now := time.Now()

	bashState, err := pm.src.state(pm.bashPID)
	if err != nil {
		return nil, fmt.Errorf("read bash state: %w", err)
	}

	// The shell's own process group, kept from the first sample that has it.
	if pm.bashPgrp == 0 && bashState.Pgrp > 0 {
		pm.bashPgrp = bashState.Pgrp
	}

	status := &CommandStatus{
		BashState: bashState,
		Elapsed:   now.Sub(pm.startTime),
	}

	// Shell has exited / is a zombie.
	if bashState.State == 'Z' || bashState.Tpgid == -1 {
		status.Classification = ClassZombie
		pm.prevCPU = map[int]uint64{}
		pm.prevSampleAt = now
		return status, nil
	}

	// What the shell itself is blocked in matters only while it holds the
	// terminal: that is where a `read` builtin shows.
	if pm.shellHoldsTerminal(bashState) && sleeping(bashState) {
		bashState.Wait = pm.src.terminalWait(bashState)
		status.BashState = bashState
	}

	// Enumerate the shell's descendants once and partition by process group.
	descs := pm.src.descendants(pm.bashPID)
	fgPgrp := bashState.Tpgid
	var unread []int // descendants that were listed and could not be read
	for _, pid := range descs {
		ps, err := pm.src.state(pid)
		if err != nil {
			unread = append(unread, pid)
			continue
		}
		switch {
		case ps.Pgrp == fgPgrp && fgPgrp != pm.bashPgrp:
			// A real foreground command (its own group, distinct from bash).
			if sleeping(ps) {
				ps.Wait = pm.src.terminalWait(ps)
			}
			status.Foreground = append(status.Foreground, ps)
		case ps.Pgrp != pm.bashPgrp:
			// Different group from both bash and (current) foreground → a
			// detached background job spawned with &.
			status.Background = append(status.Background, ps)
		}
	}

	// CPU% and I/O are attributed to the foreground group only.
	status.CPUPct = pm.cpuPercent(status.Foreground, now)
	for _, c := range status.Foreground {
		status.IOReadBytes += c.IORead
		status.IOWriteBytes += c.IOWrite
	}

	status.Classification = pm.classify(bashState, status.Foreground)
	if len(status.Foreground) == 0 && !pm.shellHoldsTerminal(bashState) {
		// A command holds the terminal and none of its processes was read.
		// Either it has just exited, or its processes are hidden from this
		// account (a proc mounted with hidepid). Hidden ones are still
		// listed as descendants after their read failed.
		if status.Hidden = pm.stillHidden(unread); len(status.Hidden) > 0 {
			status.Classification = ClassUnknown
		}
	}
	if status.Classification == ClassUnknown {
		pm.explainUnknown(status)
	}
	// Where the kernel cannot tell runnable from sleeping (coarseRunState),
	// CPU consumed since the previous sample is the evidence that the
	// foreground group is running rather than idle.
	if coarseRunState && status.Classification == ClassIdle &&
		len(status.Foreground) > 0 && status.CPUPct >= 1 {
		status.Classification = ClassRunning
	}
	pm.prevSampleAt = now
	return status, nil
}

// sleeping reports whether a process is in a state in which it can be
// blocked on its terminal.
func sleeping(ps ProcessState) bool { return ps.State == 'S' || ps.State == 'I' }

// shellHoldsTerminal reports whether the shell, and not a command, is the
// terminal's foreground group.
func (pm *ProcMonitor) shellHoldsTerminal(bash ProcessState) bool {
	return bash.Tpgid == pm.bashPgrp || bash.Tpgid <= 0
}

// stillHidden returns those of pids that are descendants of the shell now
// and still cannot be read. A process that exited after it was listed is no
// longer a descendant; one that is hidden from this account stays one.
func (pm *ProcMonitor) stillHidden(pids []int) []int {
	if len(pids) == 0 {
		return nil
	}
	listed := make(map[int]bool)
	for _, pid := range pm.src.descendants(pm.bashPID) {
		listed[pid] = true
	}
	var hidden []int
	for _, pid := range pids {
		if !listed[pid] {
			continue
		}
		if _, err := pm.src.state(pid); err != nil {
			hidden = append(hidden, pid)
		}
	}
	return hidden
}

// explainUnknown fills in why a status is ClassUnknown: which processes
// could not be inspected, and whether the terminal's mode is that of a
// password prompt.
func (pm *ProcMonitor) explainUnknown(status *CommandStatus) {
	if len(status.Hidden) > 0 {
		status.Reason = fmt.Sprintf("a command holds the terminal and the kernel shows this account none of its processes (pid %s: another user's, on a host that hides them), so its state is not known",
			joinPIDs(status.Hidden))
	} else {
		subject := "the shell"
		if status.BashState.Wait == waitUnreadable {
			status.Unreadable = append(status.Unreadable, status.BashState.PID)
		}
		for _, c := range status.Foreground {
			if c.Wait == waitUnreadable {
				status.Unreadable = append(status.Unreadable, c.PID)
				subject = "the foreground command"
			}
		}
		status.Reason = fmt.Sprintf("%s is sleeping and the kernel does not show this account what it is blocked in (pid %s: another user's process, one that is not dumpable, or a host whose ptrace policy admits no reader), so whether it waits for terminal input is not known",
			subject, joinPIDs(status.Unreadable))
	}
	if pm.src.hiddenInput(status.BashState.TTY) {
		status.HiddenInput = true
		status.Reason += "; the terminal is reading a line with echo off, as a password prompt does"
	}
}

func joinPIDs(pids []int) string {
	parts := make([]string, len(pids))
	for i, p := range pids {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ", ")
}

// cpuPercent computes CPU% from per-PID jiffy deltas. The delta is taken per
// process because the set of foreground processes changes between samples:
// the difference of two group totals can be negative, which wraps a uint64.
func (pm *ProcMonitor) cpuPercent(fg []ProcessState, now time.Time) float64 {
	cur := make(map[int]uint64, len(fg))
	var jiffyDelta uint64
	for _, c := range fg {
		total := c.Utime + c.Stime
		cur[c.PID] = total
		if prev, ok := pm.prevCPU[c.PID]; ok && total >= prev {
			jiffyDelta += total - prev
		}
		// A pid first seen in this sample contributes 0: there is no earlier
		// reading to measure it against.
	}

	var pct float64
	if !pm.prevSampleAt.IsZero() {
		wall := now.Sub(pm.prevSampleAt).Seconds()
		if wall > 0 {
			pct = (float64(jiffyDelta) / 100.0 / wall) * 100.0 // 100 Hz jiffies
		}
	}
	pm.prevCPU = cur

	if pct < 0 {
		pct = 0
	}
	// Allow >100% for multi-core foreground groups, but cap defensively.
	if pct > 100*float64(len(fg)+1) {
		pct = 100 * float64(len(fg)+1)
	}
	return pct
}

// classify determines the command state from the bash state and the foreground
// process group.
func (pm *ProcMonitor) classify(bash ProcessState, fg []ProcessState) CommandClassification {
	if bash.State == 'Z' {
		return ClassZombie
	}

	// Bash itself owns the terminal foreground → no external command is running.
	if pm.shellHoldsTerminal(bash) {
		// Blocked in a read of the terminal: either at the prompt waiting for
		// the next command (the rc-file poll decides "done"), or in a `read`
		// builtin. The controller debounces and consults the rc file to tell
		// these apart. A builtin blocked in a read of anything else (a
		// socket, a pipe) is not waiting for the terminal.
		switch bash.Wait {
		case waitTerminalRead:
			return ClassDone
		case waitUnreadable:
			return ClassUnknown
		}
		return ClassIdle
	}

	// A foreground command is running in group bash.Tpgid.
	if len(fg) == 0 {
		// Brief window: the command just exited but bash hasn't reclaimed the
		// terminal yet. Treat as transitioning, not done.
		return ClassIdle
	}

	hasRunning, hasIOWait, hasTTYWait, hasUnreadable, hasZombie := false, false, false, false, false
	for _, c := range fg {
		switch c.State {
		case 'R':
			hasRunning = true
		case 'D':
			hasIOWait = true
		case 'Z':
			hasZombie = true
		case 'S', 'I':
			switch c.Wait {
			case waitTerminalRead:
				hasTTYWait = true
			case waitUnreadable:
				hasUnreadable = true
			}
		}
	}

	// What is proven comes first. A group with nothing proven and a sleeping
	// process that cannot be inspected is unknown: calling it idle would
	// hide a prompt, calling it waiting would have input typed at it.
	switch {
	case hasTTYWait:
		return ClassWaitingInput
	case hasRunning:
		return ClassRunning
	case hasIOWait:
		return ClassIOWait
	case hasUnreadable:
		return ClassUnknown
	case hasZombie:
		return ClassZombie
	default:
		return ClassIdle
	}
}
