package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestHardTimeoutKeepsPartialOutput(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	res := runCmd(t, c, sess, 1, "for i in 1 2 3; do echo line$i; done; sleep 30", false, 2*time.Second)
	done := waitDone(t, res, 15*time.Second)
	if !done.TimedOut {
		t.Fatalf("expected timed_out, got %+v", done)
	}
	if done.StdoutLines != 3 {
		t.Fatalf("output printed before the deadline must be reported: stdout_lines=%d (done=%+v)", done.StdoutLines, done)
	}
}

// corpusOf returns the corpus lines of one command of one session.
func corpusOf(t *testing.T, c *Controller, sid string, seq int) []CorpusEntry {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.baseDir, "corpus.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []CorpusEntry
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e CorpusEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.SID == sid && e.Seq == seq {
			out = append(out, e)
		}
	}
	return out
}

// wantRecorded holds one ended command to everything an auditor and a later
// `wait`, `poll` or `read` rely on: exactly one corpus line that says how it
// ended, a session.log entry that says the same, and a finished record.
func wantRecorded(t *testing.T, c *Controller, sess *Session, seq, rc int, how ending) {
	t.Helper()
	var lines []CorpusEntry
	eventually(t, 10*time.Second, fmt.Sprintf("a corpus line for seq %d", seq), func() bool {
		lines = corpusOf(t, c, sess.SID, seq)
		return len(lines) > 0
	})
	if len(lines) != 1 {
		t.Fatalf("seq %d has %d corpus lines, want 1: %+v", seq, len(lines), lines)
	}
	if lines[0].RC != rc || lines[0].Ended != string(how) {
		t.Errorf("corpus line of seq %d: rc=%d ended=%q, want rc=%d ended=%q", seq, lines[0].RC, lines[0].Ended, rc, how)
	}

	log, _ := os.ReadFile(filepath.Join(sess.Dir, "session.log"))
	entry := ""
	for _, e := range strings.Split(string(log), "---\n") {
		if strings.HasPrefix(e, fmt.Sprintf("seq: %d\n", seq)) {
			entry = e
		}
	}
	if entry == "" {
		t.Fatalf("session.log has no entry for seq %d:\n%s", seq, log)
	}
	if how == endedExit && strings.Contains(entry, "ended:") {
		t.Errorf("session.log marks an ordinary exit as cut short:\n%s", entry)
	}
	if how != endedExit && !strings.Contains(entry, "ended: "+string(how)+"\n") {
		t.Errorf("session.log entry of seq %d does not say %q:\n%s", seq, how, entry)
	}

	done, gotRC, err := sess.Poll(seq)
	if err != nil || !done || gotRC != rc {
		t.Errorf("the record of seq %d is not finished on disk: done=%v rc=%d err=%v, want rc %d", seq, done, gotRC, err, rc)
	}
	if got := sess.tableSize(); got != 0 {
		t.Errorf("after seq %d ended the table holds %d entries", seq, got)
	}
}

// Every command that ends leaves a corpus line and a session.log entry,
// whichever way it ends. These are the endings without an exit code of the
// command's own.
func TestEveryEndingIsRecorded(t *testing.T) {
	t.Parallel()
	t.Run("returned", func(t *testing.T) {
		c, sess := newTestController(t)
		waitDone(t, runCmd(t, c, sess, 1, "bash -c 'exit 4'", false, 10*time.Second), 8*time.Second)
		wantRecorded(t, c, sess, 1, 4, endedExit)
	})

	t.Run("deadline on a process", func(t *testing.T) {
		c, sess := newTestController(t)
		done := waitDone(t, runCmd(t, c, sess, 1, "sleep 30", false, 2*time.Second), 15*time.Second)
		if !done.TimedOut || done.RC == nil || *done.RC != 143 {
			t.Fatalf("want the signalled exit code with timed_out: %+v", done)
		}
		wantRecorded(t, c, sess, 1, 143, endedTimedOut)
	})

	t.Run("deadline on a builtin", func(t *testing.T) {
		c, sess := newTestController(t)
		done := waitDone(t, runCmd(t, c, sess, 1, "echo partial; read answer", false, 2*time.Second), 15*time.Second)
		if !done.TimedOut || done.RC == nil || *done.RC != 130 {
			t.Fatalf("want rc 130 (the shell was interrupted) with timed_out: %+v", done)
		}
		wantRecorded(t, c, sess, 1, 130, endedTimedOut)
		if e := corpusOf(t, c, sess.SID, 1)[0]; e.StdoutLines != 1 || e.Cmd != "echo partial; read answer" {
			t.Errorf("corpus line: %+v", e)
		}
	})

	t.Run("shell exited", func(t *testing.T) {
		c, sess := newTestController(t)
		done := waitDone(t, runCmd(t, c, sess, 1, "echo last-words; exit 3", false, 10*time.Second), 10*time.Second)
		if done.RC == nil || *done.RC != -1 || done.StdoutLines != 1 {
			t.Fatalf("want rc -1 and the line written before the exit: %+v", done)
		}
		wantRecorded(t, c, sess, 1, -1, endedShellExited)
	})

	t.Run("withdrawn while queued", func(t *testing.T) {
		c, sess := newTestController(t)
		cmd, release := held(t)
		running := runCmd(t, c, sess, 1, cmd, false, 30*time.Second)
		started(t, sess, 1)
		queued := runCmd(t, c, sess, 2, "echo must-never-run", false, 1*time.Second)
		if q := waitDone(t, queued, 10*time.Second); !q.TimedOut {
			t.Fatalf("the queued command should report its deadline: %+v", q)
		}
		// Recorded when it is reported, not when the shell gets to its line.
		if got := readRecord(t, sess, 2, "cmdline"); got != "echo must-never-run" {
			t.Errorf("the withdrawn command's record does not say what it was: cmdline = %q", got)
		}
		if lines := corpusOf(t, c, sess.SID, 2); len(lines) != 1 || lines[0].Ended != string(endedWithdrawn) || lines[0].RC != -1 {
			t.Fatalf("corpus lines of the withdrawn command: %+v", lines)
		}
		release()
		waitDone(t, running, 15*time.Second)
		wantRecorded(t, c, sess, 1, 0, endedExit)
		wantRecorded(t, c, sess, 2, -1, endedWithdrawn)
	})

	t.Run("session killed", func(t *testing.T) {
		c, sess := newTestController(t)
		res := runCmd(t, c, sess, 1, "sleep 30", false, 60*time.Second)
		eventually(t, 10*time.Second, "seq 1 is running", func() bool { n, _ := sess.RunningBefore(); return n == 1 })
		if err := c.RemoveSession(sess.SID); err != nil {
			t.Fatal(err)
		}
		done := waitDone(t, res, 5*time.Second)
		if done.RC == nil || *done.RC != -1 || !strings.Contains(done.Error, "session was ended") {
			t.Fatalf("a client blocked on a command of a killed session must be told: %+v", done)
		}
		wantRecorded(t, c, sess, 1, -1, endedSessionEnded)
	})
}

// A command line the shell did not run (here: the wrapper function is gone)
// has no record directory while the shell sits at its prompt. It is reported
// as not run, well before its deadline, and nothing is typed at the prompt
// on its behalf: with --yes, an answer typed there would be run as a command.
func TestCommandTheShellNeverRanIsReported(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	waitDone(t, runCmd(t, c, sess, 1, "unset -f __hauntty_exec", false, 10*time.Second), 8*time.Second)

	lost := runCmdWith(t, c, sess, 2, "echo never-printed", ExecOptions{Stdin: []byte("a-payload-nobody-read")}, RedactOptions{}, true, 60*time.Second)
	done := waitDone(t, lost, 12*time.Second)
	if done.RC == nil || *done.RC != -1 || done.TimedOut || !protocol.SaysNeverRan(done.Error) {
		t.Fatalf("want an honest 'did not run', got %+v", done)
	}
	for _, r := range lost.all() {
		if r.Op == protocol.OpPrompt {
			t.Errorf("a command that never ran was reported as waiting for input: %+v", r)
		}
	}
	wantRecorded(t, c, sess, 2, -1, endedNotStarted)
	if _, err := os.Stat(filepath.Join(sess.Dir, "cmd.2.stdin")); !os.IsNotExist(err) {
		t.Errorf("the stdin payload of a command that never ran is still on disk: %v", err)
	}
	if got := readRecord(t, sess, 2, "cmdline"); got != "echo never-printed" {
		t.Errorf("the record does not say which command it was: cmdline = %q", got)
	}

	// The wrapper is back, and no stray answer was run as a command.
	next := waitDone(t, runCmd(t, c, sess, 3, "echo back", false, 10*time.Second), 10*time.Second)
	if next.RC == nil || *next.RC != 0 || readRecord(t, sess, 3, "stdout") != "back\n" {
		t.Fatalf("the session is not usable after the wrapper was reloaded: %+v", next)
	}
	if screen := strings.Join(sess.Peek(200), "\n"); strings.Contains(screen, "\ny\ny\n") {
		t.Errorf("an automatic answer was typed at the shell prompt and run as `yes`")
	}
}

// A command queued behind one that takes the shell down never runs. It is
// closed when the shell is replaced, not at its own deadline, and its stdin
// payload does not stay on disk.
func TestCommandQueuedBehindAShellExitIsClosed(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	cmd, release := held(t)
	first := runCmd(t, c, sess, 1, cmd+"; exit 3", false, 30*time.Second)
	started(t, sess, 1)
	queued := runCmdWith(t, c, sess, 2, "echo never-ran", ExecOptions{Stdin: []byte("queued-secret-payload")}, RedactOptions{}, false, 120*time.Second)

	release() // the shell exits with the line of seq 2 queued behind
	if ended := waitDone(t, first, 15*time.Second); protocol.SaysNeverRan(ended.Error) {
		t.Errorf("a command that ran is said not to have: %+v", ended)
	}
	done := waitDone(t, queued, 10*time.Second)
	if done.RC == nil || *done.RC != -1 || done.TimedOut || !protocol.SaysNeverRan(done.Error) {
		t.Fatalf("the queued command should be closed as not run: %+v", done)
	}
	wantRecorded(t, c, sess, 1, -1, endedShellExited)
	wantRecorded(t, c, sess, 2, -1, endedNotStarted)
	if _, err := os.Stat(filepath.Join(sess.Dir, "cmd.2.stdin")); !os.IsNotExist(err) {
		t.Errorf("the queued command's stdin payload is still on disk: %v", err)
	}

	next := waitDone(t, runCmd(t, c, sess, 3, "echo fresh-shell", false, 10*time.Second), 10*time.Second)
	if next.RC == nil || *next.RC != 0 {
		t.Fatalf("the rebuilt session is not usable: %+v", next)
	}
}

// A command waiting in a session's queue has a deadline of its own. When it
// passes, the command that is RUNNING must not pay for it: the queued one is
// withdrawn and reported as never started.
func TestQueuedDeadlineDoesNotInterruptTheRunningCommand(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	cmd, release := held(t)
	running := runCmd(t, c, sess, 1, cmd+"; echo survived", false, 60*time.Second)
	started(t, sess, 1)
	queued := runCmd(t, c, sess, 2, "echo must-never-run", false, 1*time.Second)

	q := waitDone(t, queued, 15*time.Second)
	if !q.TimedOut {
		t.Fatalf("the queued command should report its deadline: %+v", q)
	}
	if !protocol.SaysNeverRan(q.Error) {
		t.Errorf("the report should say it never ran: %q", q.Error)
	}
	release()

	r := waitDone(t, running, 30*time.Second)
	if r.RC == nil || *r.RC != 0 || r.TimedOut {
		t.Fatalf("the running command was disturbed: rc=%v timed_out=%v error=%q", r.RC, r.TimedOut, r.Error)
	}
	if out, _ := readOutput(sess, 1, "stdout", 0, 0); len(out) != 1 || out[0] != "survived" {
		t.Fatalf("the running command did not finish its work: %q", out)
	}

	// The session carries on, and the withdrawn command left no output.
	next := runCmd(t, c, sess, 3, "echo after", false, 10*time.Second)
	if d := waitDone(t, next, 10*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("the session is not usable afterwards: %+v", d)
	}
	if out, _ := readOutput(sess, 2, "stdout", 0, 0); len(out) != 0 {
		t.Errorf("the withdrawn command produced output: %q", out)
	}
	if out, _ := readOutput(sess, 3, "stdout", 0, 0); len(out) != 1 || out[0] != "after" {
		t.Errorf("seq 3 output: %q", out)
	}
}

// A command whose processes the daemon's account is not shown is reported
// as "unknown" with the reason, in the status it sends while the command
// runs and in the result of one that ran into its deadline in that state.
// Without the reason a caller cannot tell "nothing to see" from "could not
// look", and a password prompt of another user's program is the second.
func TestUnknownStateCarriesItsReason(t *testing.T) {
	const why = "the foreground command is sleeping and the kernel does not show this account what it is blocked in"
	var wire bytes.Buffer
	h := &commandHandle{Seq: 7, StartTime: time.Now().Add(-time.Minute), Encoder: protocol.NewEncoder(&wire), Deadline: 30 * time.Second}
	(&Controller{}).sendStatus(h, &CommandStatus{Classification: ClassUnknown, Reason: why}, &slowState{})
	var status protocol.Response
	if err := json.Unmarshal(wire.Bytes(), &status); err != nil {
		t.Fatalf("status frame %q: %v", wire.String(), err)
	}
	if status.Op != protocol.OpStatus || status.State != "unknown" || status.StateReason != why {
		t.Errorf("status = %+v, want state unknown with its reason", status)
	}

	if note := timeoutNote(h, rcStopTerm); note != "" {
		t.Errorf("a command that has not timed out has a timeout note: %q", note)
	}
	h.timedOut = true
	if note := timeoutNote(h, rcStopTerm); !strings.Contains(note, "hard timeout") || strings.Contains(note, "could not be told") {
		t.Errorf("a timeout in a known state: %q", note)
	}
	h.unknownReason = why
	if note := timeoutNote(h, rcStopTerm); !strings.Contains(note, "whether it was waiting for input could not be told: "+why) {
		t.Errorf("a timeout in an unknown state does not say so: %q", note)
	}
}
