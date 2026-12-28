package cli

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A step whose end was not seen: the machine is neither changed nor undone,
// it is unknown, and stays so until an undo that was asked for.

// A guest's command past its deadline goes on in the guest: undoing under it
// would let it land on a machine reported undone.
func TestAGuestStepPastItsDeadlineIsUnknown(t *testing.T) {
	for _, step := range []string{"apply", "undo"} {
		t.Run(step, func(t *testing.T) {
			_, fe := ensureFleet(t)
			h, before := twoFilesPlan(t, fe)
			b := fe.boxes["hv1/app-1"]
			b.hang[step] = true
			b.fail["check after"] = false
			if step == "undo" {
				b.fail["apply"] = true
			}
			out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
			if exitCodeOf(err) != 1 {
				t.Errorf("exit %d", exitCodeOf(err))
			}
			censustest.MustContain(t, out, "1/2 unknown at apply", "may still be running", "on: hv1/app-1\n",
				"1/2 not started reason=\"stopped: hv1/app-1 is unknown, and what was sent may still be running there (--max-fail does not count it)\"   on: hv1/app-2\n")
			censustest.MustNotContain(t, out, ", undone")
			if steps := fe.steps("hv1/app-1"); step == "apply" && slices.Contains(steps[len(steps)-3:], "undo") {
				t.Errorf("an undo ran under a command that may still run: %v", steps)
			}
			if st := recordedMachines(t, rolloutRecord(t)); st["hv1/app-1"] != "unknown" {
				t.Errorf("the record: %v", st)
			}
			// It ends later, and the undo asked for then takes it back.
			b.hang, b.fail = map[string]bool{}, map[string]bool{}
			fe.settle("hv1/app-1")
			censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}"), "may still be running there: hv1/app-1")
			censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone"+unseenEdit+"   on: hv1/app-1\n")
			if ok, diff := sameBytes(before["hv1/app-1"], b.snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// The same in a rehearsal, and in an undo that was asked for.
func TestAnUnknownRehearsalAndAnUnknownUndo(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	seedTwo(b)
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, twoFiles))
	b.hang["apply"] = true
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	censustest.MustContain(t, out, "# not rehearsed: failed at apply", "undo: not undone: ", "hauntty undo ")
	id := ""
	for _, d := range recordDirs(t) {
		id = filepath.Base(d)
	}
	b.hang["apply"] = false
	b.hang["undo"] = true
	fe.settle("hv1/app-1")
	out, _, err := runCLI(t, "undo", id, "--yes")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/1 unknown at undo")
	b.hang["undo"] = false
	fe.settle("hv1/app-1")
	censustest.MustContain(t, mustCLI(t, "undo", id, "--yes"), "1/1 undone"+unseenEdit+"   on: hv1/app-1\n")
}

// A machine that was unknown stays the undo's: the late command can land
// after an undo that found it as before. A later undo compares again, and
// says there is nothing to do, or that it differs; --again takes it back.
func TestAMachineThatWasUnknownCanBeUndoneAgain(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	b := fe.boxes["hv1/app-1"]
	b.hang["apply"] = true
	runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	b.hang["apply"] = false
	out := mustCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, out, "1/1 undone; ", "hv1/app-1 was unknown once, and what was sent may still land there")
	// Nothing landed yet: compared, and left alone.
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}"), "undone, and once unknown: ", ": hv1/app-1\n")
	n := len(fe.steps("hv1/app-1"))
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 already as it was found: nothing to do   on: hv1/app-1\n")
	for _, s := range fe.steps("hv1/app-1")[n:] {
		if strings.HasPrefix(s, "write") || strings.HasPrefix(s, "undo") {
			t.Errorf("a machine as it was found was touched: %s", s)
		}
	}
	// The apply lands.
	fe.settle("hv1/app-1")
	if ok, _ := sameBytes(before["hv1/app-1"], b.snapshot()); ok {
		t.Fatal("the test's own premise: the apply landed")
	}
	// It cannot be read: said, and nothing is restored blind.
	b.readErrs["/etc/a.conf"] = errors.New("input/output error")
	out, _, err := runCLI(t, "undo", "{{c1}}", "--yes")
	if exitCodeOf(err) != 3 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/1 unread reason=")
	delete(b.readErrs, "/etc/a.conf")
	// An undo that fails there leaves it to be undone, not "undone".
	b.fail["undo"] = true
	runCLI(t, "undo", "{{c1}}", "--again", "--yes")
	if st := recordedMachines(t, rolloutRecord(t)); st["hv1/app-1"] == "undone" {
		t.Errorf("the record: %v", st)
	}
	b.fail["undo"] = false
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone; ")
	if ok, diff := sameBytes(before["hv1/app-1"], b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// A client that died while a step ran never saw its end: the machine it left
// in progress is one that was unknown.
func TestAMachineLeftInProgressCanBeUndoneAgain(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	b := fe.boxes["hv1/app-1"]
	var was map[string][]byte
	var dir string
	var stopped *fakeBox
	fe.before = func(m, s string) {
		if m == "hv1/app-1" && s == "apply" {
			dir = rolloutRecord(t)
			was, stopped = dirBytes(t, dir), b.clone()
		}
	}
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	fe.before = nil
	putBack(t, was)
	*b = *stopped
	id := filepath.Base(dir)
	mustCLI(t, "undo", id, "--yes")
	b.kv["v"] = "1" // the apply lands
	censustest.MustContain(t, mustCLI(t, "undo", id, "--again", "--yes"), "undone again; ")
	if ok, diff := sameBytes(before["hv1/app-1"], b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// A check that never ran says nothing: the machine is not one that would
// change, and an undo is not shown by it. So is one the shell could not run.
func TestACheckThatNeverRanIsNoAnswer(t *testing.T) {
	spec := []string{"--check", "probe", "--apply", "kv-set v 1", "--undo", "kv-set v 0", "--not-shown", "x"}
	for name, c := range map[string]struct {
		m, why string
		rc     int
	}{"the shell ended": {"hv1", "the command did not run", -1}, "not found": {"hv1/app-1", "could not be run: rc=127", 127}, "not executable": {"hv1", "could not be run: rc=126", 126}} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			b := fe.boxes[c.m]
			b.kv["v"] = "0"
			broken := true
			fe.cmds["probe"] = func(b *fakeBox, _ string) (int, []string) {
				if broken {
					return c.rc, []string{"2>sh: probe: no"}
				}
				return interpret(b, "kv-is v 1", "")
			}
			b.dead["check"] = c.rc < 0
			out, _, err := runCLI(t, append([]string{"ensure", "@x-" + c.m}, spec...)...)
			if exitCodeOf(err) != 3 {
				t.Errorf("exit %d", exitCodeOf(err))
			}
			censustest.MustContain(t, out, "1 cannot check reason=", c.why)
			// The same after an undo that restored nothing.
			broken, b.dead["check"] = false, false
			_, h := planOf(t, append([]string{"@x-" + c.m}, spec...)...)
			fe.cmds["kv-set v 0"] = func(*fakeBox, string) (int, []string) { broken = true; return 0, nil }
			b.dead["check after undo"] = c.rc < 0
			out, _, _ = runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			censustest.MustContain(t, out, "undo failed: after the undo the machine could not be read: ", c.why)
			censustest.MustNotContain(t, out, "undo: undone", "# rehearsed")
		})
	}
}

// A step with no result may still run, on a host too, where its shell went
// away under it. One that never ran failed, and the reason is the daemon's.
func TestAStepWithNoResult(t *testing.T) {
	rc := -1
	host := stepOf(eachResult{Via: "session", RC: &rc, Error: "the shell went away"}, time.Now())
	if host.ok() || !host.MayRun || host.RC != nil || host.why() != "the shell went away" {
		t.Errorf("a host: %+v", host)
	}
	if s := stepOf(eachResult{Via: "guest-agent", RC: &rc}, time.Now()); s.ok() || !s.MayRun || s.RC != nil {
		t.Errorf("a guest: %+v", s)
	}
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1"]
	seedTwo(b)
	_, h := planOf(t, "@x-hv1", "--spec", writeSpec(t, twoFiles))
	b.dead["apply"] = true
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	censustest.MustContain(t, out, "\napply: the session shell exited", "failed at apply reason=\"the session shell exited", "undo: undone")
}

// A host's session that ends under an apply does not end the apply: what
// ignores the hangup goes on. Nothing is undone under it.
func TestAHostsSessionThatEndsUnderAStepIsUnknown(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1"]
	seedTwo(b)
	before := b.snapshot()
	_, h := planOf(t, "@x-hv1", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	b.cut["apply"] = true
	n := len(fe.steps("hv1"))
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/1 unknown at apply", "reason=\"the session was ended while the command was running")
	if slices.Contains(fe.steps("hv1")[n:], "undo") {
		t.Error("an undo ran under a command that may still run")
	}
	if st := recordedMachines(t, rolloutRecord(t)); st["hv1"] != "unknown" {
		t.Errorf("the record: %v", st)
	}
	b.cut["apply"] = false
	fe.settle("hv1")
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone"+unseenEdit, "hv1 was unknown once")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// Over the wire: of a command the daemon closed with no exit code, only one it
// says never ran is known not to be running. The texts are the daemon's.
func TestAHostStepWithNoExitCodeMayRunUnlessItNeverDid(t *testing.T) {
	for _, c := range []struct {
		msg      string
		timedOut bool
		may      bool
	}{
		{"the session was ended while the command was running; output captured up to then is in the record", false, true},
		{"shell process exited (the command may have called 'exit', or 'set -e' tripped); session shell was reset — cwd and environment are lost", false, true},
		{"shell process exited and could not be restarted; spawn a new session", false, true},
		{"the session shell exited or was replaced while the command was running; the shell was reset — cwd and environment are lost", false, true},
		{"hard timeout: command exceeded 30s; its processes were stopped, but the session shell did not return to its prompt, so the shell was replaced to end the line", true, true},
		{"", false, true},
		{"hard timeout: the command waited 30s behind another command on this session and never started; nothing was interrupted", true, false},
		{"hard timeout: the session shell had not started the command when its 30s deadline passed; it was withdrawn and never ran, nothing was interrupted", true, false},
		{"the session shell did not run this command: its exec wrapper was missing or the command line was lost to an interrupt. The wrapper has been loaded again; the command did not run and can be sent again", false, false},
		{"the session shell exited while this command was waiting behind another one; the command did not run. The shell was reset — cwd and environment are lost", false, false},
	} {
		d := startScriptedDaemon(t, func(req *protocol.Request, conn *scriptedConn) bool {
			if req.Op != protocol.OpExec {
				return false
			}
			rc := -1
			conn.send(&protocol.Response{Op: protocol.OpAck, Seq: 3})
			conn.send(&protocol.Response{Op: protocol.OpDone, Seq: 3, RC: &rc, TimedOut: c.timedOut, Error: c.msg})
			return true
		})
		m := &ensureMachine{Path: "node01", host: &rHost{label: "node01", t: eachTarget{Sock: d.Sock, Info: protocol.SessionInfo{SID: d.SID}}}}
		if r := (realEnsureIO{}).run(m, "apply", "x", nil, time.Second); r.ok() || r.RC != nil || r.MayRun != c.may {
			t.Errorf("%q: %+v", c.msg, r)
		}
	}
}

// A write whose answer was lost may have happened, now or later.
func TestAWriteWithoutAnAnswerIsUnknown(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	b := fe.boxes["hv1/app-1"]
	b.hang["write"] = true
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "1/2 unknown at write /etc/a.conf")
	b.hang["write"] = false
	fe.settle("hv1/app-1")
	mustCLI(t, "undo", "{{c1}}", "--yes")
	if ok, diff := sameBytes(before["hv1/app-1"], b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// Which ends of a command are known: only a command that was never sent, or
// is known to have ended, is not one that may still run.
func TestWhichStepsMayStillRun(t *testing.T) {
	rc := 0
	for name, c := range map[string]struct {
		r   eachResult
		may bool
	}{
		"ended":               {eachResult{RC: &rc}, false},
		"stopped on a host":   {eachResult{RC: &rc, TimedOut: true}, false},
		"a line that went on": {eachResult{RC: &rc, TimedOut: true, Error: "the shell " + protocol.DeadlineWentOn}, true},
		"a guest's deadline":  {eachResult{TimedOut: true, ErrorCode: protocol.ErrGuestDeadline, Error: "x"}, true},
		"verdict lost":        {eachResult{ErrorCode: "transport_lost", Error: "x"}, true},
		"never sent":          {eachResult{ErrorCode: "session_unreachable", Error: "x", notRunning: true}, false},
	} {
		if s := stepOf(c.r, time.Now()); s.MayRun != c.may || c.may && s.ok() {
			t.Errorf("%s: %+v", name, s)
		}
	}
	for name, c := range map[string]struct {
		err error
		may bool
	}{
		"lost after it was sent":  {errors.New("read unix: i/o timeout"), true},
		"the guest's deadline":    {&codedError{Code: protocol.ErrGuestDeadline, Msg: "x"}, true},
		"the agent went away":     {&codedError{Code: protocol.ErrGuestAgentUnavailable, Msg: "x"}, true},
		"an older daemon says so": {errors.New("guest-push: command did not finish within 5s; it may still be running in the guest"), true},
		"refused":                 {&codedError{Code: "x", Msg: "guest-push: No space left on device"}, false},
	} {
		sent := name == "lost after it was sent"
		if got := errors.As(sentErr(c.err, sent), new(*mayRunError)); got != c.may {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Over the wire: a daemon that takes the command and answers nothing.
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op == protocol.OpExec || req.Op == protocol.OpPush {
			c.Close()
			return true
		}
		return false
	})
	m := &ensureMachine{Path: "node01", host: &rHost{label: "node01", t: eachTarget{Sock: d.Sock, Info: protocol.SessionInfo{SID: d.SID}}}}
	if r := (realEnsureIO{}).run(m, "apply", "x", nil, time.Second); r.ok() || !r.MayRun {
		t.Errorf("an exec with no answer: %+v", r)
	}
	if err := (realEnsureIO{}).write(m, "/etc/x", []byte("x"), 0o644, nil, time.Second); !errors.As(err, new(*mayRunError)) {
		t.Errorf("a push with no answer: %v", err)
	}
	d.stop()
	if r := (realEnsureIO{}).run(m, "apply", "x", nil, time.Second); r.ok() || r.MayRun {
		t.Errorf("an exec that was never sent: %+v", r)
	}
	if err := (realEnsureIO{}).write(m, "/etc/x", []byte("x"), 0o644, nil, time.Second); err == nil || errors.As(err, new(*mayRunError)) {
		t.Errorf("a push that was never sent: %v", err)
	}
	if !strings.Contains(outcomeText(machineProof{Outcome: "unknown", FailedAt: "apply"}), "unknown at apply") {
		t.Error("the outcome's text")
	}
}
