package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

const (
	// fastPhaseTick is the polling interval during Phase 1 (rc file watch only).
	// Fast commands (df -h, echo, etc.) complete within a few ms and are detected
	// at the next tick — no /proc overhead.
	fastPhaseTick = 50 * time.Millisecond

	// fastPhaseTimeout is how long Phase 1 runs before switching to Phase 2.
	fastPhaseTimeout = 1000 * time.Millisecond

	// slowPhaseRCTick is the completion-gate cadence during Phase 2: the rc
	// file is stat'd every tick (microseconds of cost), so a command that
	// finishes after the fast phase is still reported within ~100ms — for any
	// exit code — instead of waiting out the next /proc sample.
	slowPhaseRCTick = 100 * time.Millisecond

	// slowPhaseSampleInterval is how often /proc is sampled during Phase 2.
	// Classification (and everything derived from it: prompt debounce, status)
	// advances only on sampling ticks.
	slowPhaseSampleInterval = 1 * time.Second

	// DefaultHardDeadline bounds a command when the client does not specify a
	// per-exec timeout. Generous for ops workloads (builds, migrations); a
	// runaway command is terminated deterministically by its process group.
	DefaultHardDeadline = 10 * time.Minute

	// statusInterval is how often live status is emitted for a long command.
	statusInterval = 3 * time.Second
)

// commandHandle tracks an active command being monitored.
type commandHandle struct {
	Seq            int
	Cmd            string
	Session        *Session
	Monitor        *ProcMonitor
	StartTime      time.Time
	Encoder        *protocol.Encoder
	Cancel         context.CancelFunc
	NonInteractive bool
	Deadline       time.Duration
	Redact         RedactOptions
	timedOut       bool // set by the monitor goroutine only
	// unknownReason is why the last sample could not say what the command
	// was doing ("" when it could). A command that ends at its deadline in
	// that state says so in its result: it may have been at a prompt the
	// daemon's account is not shown. Monitor goroutine only.
	unknownReason string
	// wentOn: at its deadline the shell did not abandon the command line
	// (the line traps SIGINT) and ran the rest of it. Monitor goroutine only.
	wentOn   bool
	reported bool // the done message has been sent; monitor goroutine only
}

// RedactOptions says which masks to apply to a command's recorded output once
// it finishes (redact.go). Secrets lives in daemon memory only, for the life of
// the command.
type RedactOptions struct {
	Secrets     []string // derived from the stdin payload
	Credentials bool     // --redact: credential-shaped text
}

func (r RedactOptions) active() bool { return len(r.Secrets) > 0 || r.Credentials }

// send writes a response to the command's client. The encoder is
// connection-safe, so concurrent writers (this monitor, sibling monitors,
// the request loop) never interleave. The client may have disconnected at
// any moment; a write that fails is not an error of the command, whose
// result is on disk for a later `wait --seq` or `read`.
func (h *commandHandle) send(resp *protocol.Response) {
	_ = h.Encoder.Encode(resp)
}

// ExecCommandRedacted starts monitoring a command that ExecWith has sent to
// the shell: completion, deadline, prompts and status go to enc, and the
// masks in red are applied to the record before the done message.
func (c *Controller) ExecCommandRedacted(sess *Session, seq int, cmd string, enc *protocol.Encoder, nonInteractive bool, deadline time.Duration, red RedactOptions) {
	ctx, cancel := context.WithCancel(context.Background())

	if deadline <= 0 {
		deadline = DefaultHardDeadline
	}

	handle := &commandHandle{
		Seq:            seq,
		Cmd:            cmd,
		Session:        sess,
		Monitor:        NewProcMonitor(sess.PID()),
		StartTime:      time.Now(),
		Encoder:        enc,
		Cancel:         cancel,
		NonInteractive: nonInteractive,
		Deadline:       deadline,
		Redact:         red,
	}

	key := commandKey{sid: sess.SID, seq: seq}
	c.mu.Lock()
	c.commands[key] = handle
	c.mu.Unlock()

	go c.monitorCommand(ctx, handle, key)
}

// monitorCommand watches a command until it has ended and been reported. It
// is the only writer of the command's ending: whichever way the command
// ends, exactly one of the functions below closes its record, writes its
// session.log and corpus lines and sends its done message.
func (c *Controller) monitorCommand(ctx context.Context, h *commandHandle, key commandKey) {
	defer func() {
		c.mu.Lock()
		delete(c.commands, key)
		c.mu.Unlock()
	}()

	cmdDir := filepath.Join(h.Session.Dir, fmt.Sprintf("cmd.%d", h.Seq))

	if !c.fastPhase(ctx, h, cmdDir) {
		c.slowPhase(ctx, h, cmdDir)
	}
	if !h.reported {
		// The monitor was cancelled: the session was killed, or the daemon
		// is stopping. The command ends with its shell.
		c.closeUnfinished(h, cmdDir, closing{
			how: endedSessionEnded,
			msg: "the session was ended while the command was running; output captured up to then is in the record",
		})
	}
}

// fastPhase polls the rc file at high frequency for fast command completion.
// It reports false when the command is still running after fastPhaseTimeout.
func (c *Controller) fastPhase(ctx context.Context, h *commandHandle, cmdDir string) bool {
	ticker := time.NewTicker(fastPhaseTick)
	defer ticker.Stop()
	timeout := time.After(fastPhaseTimeout)

	for {
		select {
		case <-ctx.Done():
			return true
		case <-timeout:
			return false
		case <-ticker.C:
			done, rc, err := h.Session.Poll(h.Seq)
			if err != nil {
				continue // transient read error: the next tick reads again
			}
			if done {
				c.handleDone(h, cmdDir, rc)
				return true
			}
		}
	}
}

// slowState is what the slow phase remembers between ticks.
type slowState struct {
	lastSampleAt   time.Time
	lastStatusAt   time.Time
	doneWithoutRC  int  // consecutive samples with the shell reading the terminal and no exit code
	notStarted     int  // consecutive samples with the shell at its prompt and no record directory
	yesSent        bool // the one automatic answer of --yes has been typed
	promptReported bool
	zombieLogged   bool
}

// slowPhase watches a command that outlived the fast phase. The completion
// gate (the rc file) and the observation of the process (/proc) run on
// separate cadences: rc on every tick, /proc once per slowPhaseSampleInterval.
func (c *Controller) slowPhase(ctx context.Context, h *commandHandle, cmdDir string) {
	ticker := time.NewTicker(slowPhaseRCTick)
	defer ticker.Stop()
	hardDeadline := time.After(h.Deadline)
	var st slowState

	for {
		select {
		case <-ctx.Done():
			return
		case <-hardDeadline:
			c.onDeadline(h, cmdDir)
			return
		case <-ticker.C:
			if c.onTick(h, cmdDir, &st) {
				return
			}
		}
	}
}

// onDeadline ends a command whose -t deadline has passed: the whole command
// line, not only the process in the foreground (stop.go).
func (c *Controller) onDeadline(h *commandHandle, cmdDir string) {
	secs := h.Deadline.Seconds()
	// Still queued behind another command: the foreground belongs to that
	// command, so there is nothing of this one to stop, and the shell must
	// not be interrupted. It is withdrawn instead.
	if !h.Session.isOldestRunning(h.Seq) && h.Session.withdraw(h.Seq) {
		log.Printf("hard timeout (%.0fs) for seq %d while queued; withdrawn, nothing interrupted", secs, h.Seq)
		c.closeUnfinished(h, cmdDir, closing{
			how: endedWithdrawn, timedOut: true, wrapperWillFinish: true,
			msg: fmt.Sprintf("hard timeout: the command waited %.0fs behind another command on this session and never started; nothing was interrupted", secs),
		})
		return
	}
	log.Printf("hard timeout (%.0fs) for seq %d (cmd: %s); stopping the command line", secs, h.Seq, clipCommand(h.Cmd))
	stop := h.Session.stopLine(h.Seq)
	switch stop.outcome {
	case stopNotStarted:
		c.closeUnfinished(h, cmdDir, closing{
			how: endedWithdrawn, timedOut: true, wrapperWillFinish: true,
			msg: fmt.Sprintf("hard timeout: the session shell had not started the command when its %.0fs deadline passed; it was withdrawn and never ran, nothing was interrupted", secs),
		})
		return
	case stopNoShell:
		if !h.Session.shellRunning() {
			c.onShellDeath(h, cmdDir)
			return
		}
	case stopFinished:
		// The line ended on its own as the deadline passed; the wrapper is
		// writing its exit code.
		if c.awaitRecord(h, cmdDir) {
			return
		}
	case stopStopped:
		log.Printf("seq %d stopped at its deadline (rc %d)", h.Seq, stop.rc)
		h.timedOut = true
		if c.awaitRecord(h, cmdDir) {
			return
		}
	}
	if !h.Session.shellRunning() {
		c.onShellDeath(h, cmdDir)
		return
	}
	// The shell did not come back to its prompt: the line keeps a trap of
	// its own on SIGINT and goes on, or the shell cannot be stopped. The
	// only way left to end the line is to end the shell.
	log.Printf("seq %d: the shell did not return to its prompt after the stop; replacing it", h.Seq)
	h.Session.rebuild("the shell did not return to its prompt after a deadline")
	c.closeUnfinished(h, cmdDir, closing{
		how: endedTimedOut, timedOut: true,
		msg: fmt.Sprintf("hard timeout: command exceeded %.0fs; its processes were stopped, but the session shell did not return to its prompt (the command line may trap SIGINT), so the shell was replaced to end the line, and its cwd and environment are lost. Statements after the stopped one may have run until then. Output captured up to then is readable by seq", secs),
	})
}

// awaitRecord waits, for at most stopSettle, for the shell to close the
// record of a command it was told to abandon, and reports the command when
// it does. It reports false when the record was not closed in that time or
// the shell exited.
func (c *Controller) awaitRecord(h *commandHandle, cmdDir string) bool {
	for end := time.Now().Add(stopSettle); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if done, rc, err := h.Session.Poll(h.Seq); err == nil && done {
			if _, err := os.Lstat(filepath.Join(cmdDir, wentOnFileName)); err == nil {
				h.wentOn = true
			}
			c.handleDone(h, cmdDir, rc)
			return true
		}
		if !h.Session.shellRunning() {
			return false
		}
	}
	return false
}

// onTick is one tick of the slow phase. It reports true when the command has
// ended and been reported.
func (c *Controller) onTick(h *commandHandle, cmdDir string, st *slowState) bool {
	done, rc, err := h.Session.Poll(h.Seq)
	if err != nil {
		return false
	}
	if done {
		c.handleDone(h, cmdDir, rc)
		return true
	}
	if h.Session.orphaned(h.Seq) {
		c.onShellReplaced(h, cmdDir)
		return true
	}

	// Commands of a session run one after another. While an earlier one is
	// running, this one is queued in the shell: /proc would show the other
	// command's foreground, so nothing is sampled and no status is sent. The
	// deadline counts the wait too: it is a budget of wall-clock time.
	if !h.Session.isOldestRunning(h.Seq) {
		return false
	}
	if time.Since(st.lastSampleAt) < slowPhaseSampleInterval {
		return false
	}
	st.lastSampleAt = time.Now()

	status, err := h.Monitor.Sample()
	// Only the shell's exit counts as its death (shellRunning is fed by the
	// goroutine that waits for the process). A sample that fails, or that
	// looks like death (tpgid -1) on a live shell, is not acted on.
	if !h.Session.shellRunning() {
		c.onShellDeath(h, cmdDir)
		return true
	}
	if err != nil {
		return false
	}
	h.unknownReason = ""
	if status.Classification == ClassUnknown {
		h.unknownReason = status.Reason
	}
	if status.Classification == ClassZombie {
		if !st.zombieLogged {
			log.Printf("seq %d: /proc sample looked like shell death (state %c, tpgid %d) but the shell is alive; ignoring",
				h.Seq, status.BashState.State, status.BashState.Tpgid)
			st.zombieLogged = true
		}
		return false
	}

	if c.neverStarted(h, cmdDir, status, st) {
		return true
	}
	if st.notStarted > 0 {
		return false // not a prompt: the shell may not have run the command at all
	}
	if c.answerPrompt(h, status, st) {
		return false
	}
	c.sendStatus(h, status, st)
	return false
}

// neverStarted detects a command line the shell did not run: the shell sits
// at its own prompt and the record directory, which the wrapper makes before
// anything else, does not exist. That happens when the wrapper function is
// gone from the shell (the command `unset` it, or replaced the shell with
// `exec bash`), and when an interrupt typed for an earlier command flushed
// this command's line out of the terminal's input queue. Seen on two
// consecutive samples, the command is reported as not run and the wrapper is
// loaded again; nothing is interrupted, because the shell is idle.
func (c *Controller) neverStarted(h *commandHandle, cmdDir string, status *CommandStatus, st *slowState) bool {
	bash := status.BashState
	atPrompt := len(status.Foreground) == 0 && bash.Tpgid > 0 && bash.Tpgid == bash.Pgrp
	if _, err := os.Stat(cmdDir); !atPrompt || !os.IsNotExist(err) {
		st.notStarted = 0
		return false
	}
	st.notStarted++
	if st.notStarted < 2 {
		return false
	}
	log.Printf("seq %d: the shell is at its prompt and never ran the command; loading the wrapper again", h.Seq)
	h.Session.reloadWrapper()
	c.closeUnfinished(h, cmdDir, closing{
		how: endedNotStarted,
		msg: "the session shell did not run this command: its exec wrapper was missing or the command line was lost to an interrupt. The wrapper has been loaded again; the command did not run and can be sent again",
	})
	return true
}

// answerPrompt handles a command that waits for terminal input: a foreground
// process sleeping in a terminal read, or the shell itself in a `read`
// builtin (the shell reading the terminal with no exit code written, on two
// consecutive samples). It reports whether the command is waiting.
func (c *Controller) answerPrompt(h *commandHandle, status *CommandStatus, st *slowState) bool {
	if status.Classification == ClassDone {
		st.doneWithoutRC++
	} else {
		st.doneWithoutRC = 0
	}
	if status.Classification != ClassWaitingInput && st.doneWithoutRC < 2 {
		return false
	}
	switch {
	case h.NonInteractive && !st.yesSent:
		log.Printf("seq %d waiting for input, auto-answering (non-interactive)", h.Seq)
		h.Session.nudge([]byte("yes\n")...)
		st.yesSent = true
	case !h.NonInteractive && !st.promptReported:
		log.Printf("seq %d waiting for input, reporting to client", h.Seq)
		h.send(&protocol.Response{
			Op:     protocol.OpPrompt,
			Seq:    h.Seq,
			Prompt: "process waiting for terminal input (detected via /proc)",
			State:  protocol.StateWaitingInput,
		})
		st.promptReported = true
	}
	return true
}

// sendStatus emits the periodic status of a long command.
func (c *Controller) sendStatus(h *commandHandle, status *CommandStatus, st *slowState) {
	if time.Since(h.StartTime) <= fastPhaseTimeout || time.Since(st.lastStatusAt) < statusInterval {
		return
	}
	childPID := 0
	if len(status.Foreground) > 0 {
		childPID = status.Foreground[0].PID
	}
	h.send(&protocol.Response{
		Op:             protocol.OpStatus,
		Seq:            h.Seq,
		State:          string(status.Classification),
		StateReason:    status.Reason,
		CPU:            status.CPUPct,
		IOBytes:        status.IOReadBytes + status.IOWriteBytes,
		Elapsed:        time.Since(h.StartTime).Seconds(),
		ChildPID:       childPID,
		BackgroundPIDs: status.BackgroundPIDs(),
	})
	st.lastStatusAt = time.Now()
}

// onShellDeath handles the session shell exiting under the command (it ran
// `exit`, or `set -e` tripped): the shell is rebuilt so the session ID stays
// usable, and the caller is told that cwd and environment are gone.
func (c *Controller) onShellDeath(h *commandHandle, cmdDir string) {
	log.Printf("seq %d: shell for session %s exited; restarting", h.Seq, h.Session.SID)
	msg := "shell process exited (the command may have called 'exit', or 'set -e' tripped); session shell was reset — cwd and environment are lost. Any output captured before the exit is readable with: hauntty read --seq N"
	if err := h.Session.restart(); err != nil {
		h.Session.markDead()
		log.Printf("session %s restart failed: %v", h.Session.SID, err)
		msg = "shell process exited and could not be restarted; spawn a new session"
	}
	c.closeUnfinished(h, cmdDir, closing{how: endedShellExited, msg: msg})
}

// onShellReplaced ends a command whose shell was replaced by another
// command's monitor. If the wrapper had started it, it was running when the
// shell went away; otherwise it was still queued and never ran.
func (c *Controller) onShellReplaced(h *commandHandle, cmdDir string) {
	if _, err := os.Stat(cmdDir); err == nil {
		c.closeUnfinished(h, cmdDir, closing{
			how: endedShellExited,
			msg: "the session shell exited or was replaced while the command was running; the shell was reset — cwd and environment are lost. Output captured up to then is readable by seq",
		})
		return
	}
	c.closeUnfinished(h, cmdDir, closing{
		how: endedNotStarted,
		msg: "the session shell exited while this command was waiting behind another one; the command did not run. The shell was reset — cwd and environment are lost",
	})
}

// handleDone reports a command whose exit code the wrapper wrote.
func (c *Controller) handleDone(h *commandHandle, cmdDir string, rc int) {
	cwd := h.Session.LoadCWD(h.Seq)
	redactions := c.finalizeOutput(h, cmdDir)
	stdoutLines := CountLines(filepath.Join(cmdDir, "stdout"))
	stderrLines := CountLines(filepath.Join(cmdDir, "stderr"))

	// Background jobs the command left running are named in the result, so
	// the caller has pids to wait on instead of guessing.
	var bgPIDs []int
	if status, err := h.Monitor.Sample(); err == nil {
		bgPIDs = status.BackgroundPIDs()
	}

	how := endedExit
	if h.timedOut {
		how = endedTimedOut
	}
	c.record(h, rc, cwd, stdoutLines, stderrLines, how)

	h.reported = true
	h.send(&protocol.Response{
		Op:             protocol.OpDone,
		Seq:            h.Seq,
		RC:             &rc,
		StdoutLines:    stdoutLines,
		StderrLines:    stderrLines,
		CWD:            cwd,
		BackgroundPIDs: bgPIDs,
		Redactions:     redactions,
		TimedOut:       h.timedOut,
		Error:          timeoutNote(h, rc),
	})
}

// closing describes a command the daemon closes itself because the wrapper
// did not, or will not, write its exit code.
type closing struct {
	how      ending
	msg      string // the error text of the done message
	timedOut bool
	// wrapperWillFinish: the command line is still in the shell's queue and
	// the wrapper will write the record when it reaches it (a withdrawn
	// command), so the pending text is left for it.
	wrapperWillFinish bool
}

// closeUnfinished ends a command that has no exit code of its own. It masks
// what was captured, completes the record on disk with rc -1 (so `wait`,
// `poll` and `read` find a finished command like any other), writes the
// session.log and corpus lines, and sends the done message. The line counts
// are those of the record: what the command wrote before it ended is on disk
// and readable by seq.
func (c *Controller) closeUnfinished(h *commandHandle, cmdDir string, cl closing) {
	rc := -1
	redactions := c.finalizeOutput(h, cmdDir)
	stdoutLines := CountLines(filepath.Join(cmdDir, "stdout"))
	stderrLines := CountLines(filepath.Join(cmdDir, "stderr"))
	cwd := h.Session.GetCWD()
	if err := h.Session.closeRecord(h.Seq, rc, h.Cmd, cl.wrapperWillFinish); err != nil {
		log.Printf("seq %d: the record could not be completed: %v", h.Seq, err)
	}
	h.Session.markDone(h.Seq, rc)
	c.record(h, rc, cwd, stdoutLines, stderrLines, cl.how)

	h.reported = true
	h.send(&protocol.Response{
		Op:          protocol.OpDone,
		Seq:         h.Seq,
		RC:          &rc,
		StdoutLines: stdoutLines,
		StderrLines: stderrLines,
		Redactions:  redactions,
		TimedOut:    cl.timedOut,
		Error:       cl.msg,
		CWD:         cwd,
	})
}

// record writes the command's line to session.log and to the corpus. Both
// are written for every command that ends, however it ends: a record of what
// ran that left out the commands that were cut short would leave out the
// ones most worth finding. A failed write is logged; it does not change the
// command's result.
func (c *Controller) record(h *commandHandle, rc int, cwd string, stdoutLines, stderrLines int, how ending) {
	if err := appendSessionLog(h.Session.Dir, h.Seq, h.Cmd, rc, cwd, stdoutLines, stderrLines, how); err != nil {
		log.Printf("session.log write error for seq %d: %v", h.Seq, err)
	}
	if err := appendCorpusEntry(c.baseDir, h.Session, h.Seq, h.Cmd, rc, cwd, stdoutLines, stderrLines, time.Since(h.StartTime), how); err != nil {
		log.Printf("corpus write error for seq %d: %v", h.Seq, err)
	}
}

func timeoutNote(h *commandHandle, rc int) string {
	if !h.timedOut {
		return ""
	}
	secs := h.Deadline.Seconds()
	var note string
	if h.wentOn {
		note = fmt.Sprintf("hard timeout: command exceeded %.0fs and its processes were stopped, but the command line keeps its own trap on SIGINT in the session shell, so the shell %s after the deadline: those statements ran, and rc is the last one's. Output captured up to then is readable by seq", secs, protocol.DeadlineWentOn)
	} else {
		how := "the shell was interrupted: nothing else was running"
		switch rc {
		case rcStopTerm:
			how = "its processes ended on SIGTERM"
		case rcStopKill:
			how = "its processes had to be killed (SIGKILL)"
		}
		note = fmt.Sprintf("hard timeout: command exceeded %.0fs and was stopped (%s); the rest of the command line was not run. Output captured up to then is readable by seq", secs, how)
	}
	if h.unknownReason != "" {
		note += "; whether it was waiting for input could not be told: " + h.unknownReason
	}
	return note
}

// finalizeOutput applies the command's output masks to its recorded stdout and
// stderr, before any done message tells a client the record is ready.
func (c *Controller) finalizeOutput(h *commandHandle, cmdDir string) int {
	if !h.Redact.active() {
		h.Session.markMasked(h.Seq) // nothing to mask: nothing to withhold
		return 0
	}
	n, err1 := redactFile(filepath.Join(cmdDir, "stdout"), h.Redact.Secrets, h.Redact.Credentials)
	m, err2 := redactFile(filepath.Join(cmdDir, "stderr"), h.Redact.Secrets, h.Redact.Credentials)
	n += m
	if err1 != nil || err2 != nil {
		// Masking failed, so the record may still hold the secret. It stays
		// marked unmasked and read refuses it: closed, not open.
		log.Printf("seq %d: masking the recorded output failed (stdout: %v, stderr: %v); the output will not be served", h.Seq, err1, err2)
		return n
	}
	h.Session.markMasked(h.Seq)
	if n > 0 {
		log.Printf("seq %d: masked %d credential occurrence(s) in the recorded output", h.Seq, n)
	}
	return n
}

// waitMonitorDone blocks (bounded) until no monitor goroutine is handling
// sid/seq any more — i.e. its output masks are applied and its verdict sent.
func (c *Controller) waitMonitorDone(sid string, seq int, max time.Duration) {
	if c == nil {
		return
	}
	key := commandKey{sid: sid, seq: seq}
	end := time.Now().Add(max)
	for time.Now().Before(end) {
		c.mu.RLock()
		_, busy := c.commands[key]
		c.mu.RUnlock()
		if !busy {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
