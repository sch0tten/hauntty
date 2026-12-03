//go:build e2e

package e2e

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// shellPID is the pid of a session's shell: the same before and after means
// the shell was not restarted.
func (c *C) shellPID(session string) string {
	out := c.sh(session, "echo $$")
	if len(out) != 1 {
		c.Fatalf("echo $$ printed %q", out)
	}
	return out[0]
}

// exec/json-streams-rc: stdout and stderr are separate, rc is the command's,
// and the planted crashed service on every node reports the key's values.
func caseExecStreamsRC(c *C) {
	e := c.done(c.execJSON("-s", c.S(), "echo out-1; echo err-1 >&2; echo out-2; (exit 3)"), 3)
	c.eq("stdout", e.Stdout, []string{"out-1", "out-2"})
	c.eq("stderr", e.Stderr, []string{"err-1"})
	c.eq("stdout_lines", e.StdoutLines, 2)
	c.eq("stderr_lines", e.StderrLines, 1)
	c.eq("cwd", e.CWD, "/home/"+c.est.User)
	c.eq("session_name", e.SessionName, c.S())
	c.truef(e.Seq > 0, "seq %d", e.Seq)
	c.truef(e.has("duration_ms") && e.has("elapsed_s"), "duration_ms/elapsed_s missing: %s", e.proc.Out)
	// A command that fails is still a result, not a client error.
	c.eq("client exit code for a failed command", e.proc.Code, 0)
	c.eq("client stderr", strings.TrimSpace(e.proc.Err), "")

	// No output at all: counts are zero and no content keys are present.
	quiet := c.done(c.execJSON("-s", c.S(), "true"), 0)
	c.truef(quiet.StdoutLines == 0 && quiet.StderrLines == 0 && !quiet.has("stdout") && !quiet.has("stderr") && !quiet.has("stdout_ref"),
		"`true` reported output: %s", quiet.proc.Out)

	for _, n := range c.est.Nodes {
		f := n.Crashed()
		e := c.done(c.execJSON("-s", c.session[n.Name], f.Start), f.ExitRC)
		c.eq(n.Name+" crashed service stdout", e.Stdout, []string{f.Stdout})
		c.eq(n.Name+" crashed service stderr", e.Stderr, []string{f.Stderr})
		// The fatal line the service left in its own log at provisioning.
		c.eq(n.Name+" crashed service log", c.sh(c.session[n.Name], "cat "+f.LogFile), []string{f.Stderr})
	}
}

// EachResult is the `exec --each --json` object.
type EachResult struct {
	Results []struct {
		Target      string   `json:"target"`
		Via         string   `json:"via"`
		SessionName string   `json:"session_name"`
		RC          *int     `json:"rc"`
		Stdout      []string `json:"stdout"`
		ErrorCode   string   `json:"error_code"`
	} `json:"results"`
	Summary struct {
		Targets int `json:"targets"`
		OK      int `json:"ok"`
		Failed  int `json:"failed"`
	} `json:"summary"`
}

// exec/each-fanout: one call across every node answers a fleet question —
// "which nodes logged an ERROR" — and the answer is the key's.
func caseExecEach(c *C) {
	each := strings.Join(c.sessionNames(), ",")

	r := c.ok(c.h("exec", "--each", each, "--json", "cat "+c.est.Nodes[0].Files[0].Path))
	var ids EachResult
	c.oneJSON(r.Out, &ids)
	c.eq("summary", ids.Summary, struct {
		Targets int `json:"targets"`
		OK      int `json:"ok"`
		Failed  int `json:"failed"`
	}{len(c.est.Nodes), len(c.est.Nodes), 0})
	if c.eq("rows", len(ids.Results), len(c.est.Nodes)) {
		for i, n := range c.est.Nodes {
			row := ids.Results[i]
			c.eq(n.Name+" row session (rows are in the order given)", row.SessionName, c.session[n.Name])
			c.eq(n.Name+" row target", row.Target, n.Name)
			c.eq(n.Name+" node.id", row.Stdout, []string{strings.TrimRight(n.Files[0].Content, "\n")})
		}
	}

	// grep -c exits 1 where nothing matches, so the rows with rc 0 are the
	// nodes with the planted line — and a failed row makes the call exit 1.
	r = c.h("exec", "--each", each, "--json", "grep -c level=ERROR "+c.est.Nodes[0].Log.Path)
	var hits EachResult
	c.oneJSON(r.Out, &hits)
	var withError []string
	for i, row := range hits.Results {
		if row.RC != nil && *row.RC == 0 {
			withError = append(withError, c.est.Nodes[i].Name)
			c.eq(c.est.Nodes[i].Name+" error count", row.Stdout, []string{"1"})
		}
	}
	sort.Strings(withError)
	want := append([]string{}, c.est.Answers.LogErrorNodes...)
	sort.Strings(want)
	c.eq("nodes with an ERROR line", withError, want)
	clean := len(c.est.Nodes) - len(want)
	c.eq("summary.failed", hits.Summary.Failed, clean)
	wantExit := 0
	if clean > 0 {
		wantExit = 1
	}
	c.eq("exit code (1 when any row failed)", r.Code, wantExit)

	// A host ref would land in whoever's primary session: refused.
	host := c.h("exec", "--each", c.first(), "--json", "hostname")
	c.eq("host ref: exit code", host.Code, 1)
	c.contains("host ref refusal", host.Out, "host_ref_rejected")
}

// exec/cwd-env-persist: a session is one shell — cd and export carry over.
func caseExecPersist(c *C) {
	e := c.done(c.execJSON("-s", c.S(), "cd /var/log/estate && export E2E_MARK=persist-7421"), 0)
	c.eq("cwd after cd", e.CWD, "/var/log/estate")
	e = c.done(c.execJSON("-s", c.S(), `pwd; echo "mark=$E2E_MARK"`), 0)
	c.eq("next command", e.Stdout, []string{"/var/log/estate", "mark=persist-7421"})
	if row := c.list().byName(c.S()); row == nil || row.CWD != "/var/log/estate" {
		c.Errorf("list does not show the session's cwd: %+v", row)
	}
	// Another node's session is another shell.
	if len(c.est.Nodes) > 1 {
		other := c.sh(c.session[c.last()], `echo "mark=[${E2E_MARK:-}]"`)
		c.eq("env on another node", other, []string{"mark=[]"})
	}
	c.eq("cd back", c.done(c.execJSON("-s", c.S(), "cd"), 0).CWD, "/home/"+c.est.User)
}

// exec/cwd-flag: --cwd runs one command elsewhere without moving the session.
func caseExecCwdFlag(c *C) {
	n := c.est.Nodes[0]
	e := c.done(c.execJSON("-s", c.S(), "--cwd", "/srv/estate", "pwd; cat node.id"), 0)
	c.eq("stdout", e.Stdout, []string{"/srv/estate", strings.TrimRight(n.Files[0].Content, "\n")})
	c.eq("session cwd reported by that call", e.CWD, "/home/"+c.est.User)
	c.eq("session cwd afterwards", c.sh(c.S(), "pwd"), []string{"/home/" + c.est.User})

	bad := c.execJSON("-s", c.S(), "--cwd", "/no/such/dir", "pwd")
	c.truef(bad.State == "done" && bad.rc() != 0, "--cwd to a missing directory: state %q rc %d", bad.State, bad.rc())
	c.eq("session survives a bad --cwd", c.sh(c.S(), "pwd"), []string{"/home/" + c.est.User})
}

// exec/raw-exit-code: --raw is the command's stdout and exit status, nothing else.
func caseExecRaw(c *C) {
	r := c.h("exec", "-s", c.S(), "--raw", "echo rawout; echo rawerr >&2; (exit 5)")
	c.eq("exit code", r.Code, 5)
	c.eq("stdout", r.Out, "rawout\n")
	c.eq("stderr", r.Err, "rawerr\n")
	r = c.h("exec", "-s", c.S(), "--raw", "printf 'a\\nb\\n'")
	c.eq("exit code", r.Code, 0)
	c.eq("stdout", r.Out, "a\nb\n")
}

// exec/script-subshell: a script's exit cannot kill the session, and what it
// changes does not leak into it.
func caseExecScriptSubshell(c *C) {
	before := c.shellPID(c.S())
	script := c.writeLocal("subshell.sh", []byte("echo in-script\ncd /tmp\nexport LEAK=1\nexit 3\necho not-reached\n"), 0o644)
	e := c.done(c.execJSON("-s", c.S(), "--script", script), 3)
	c.eq("stdout", e.Stdout, []string{"in-script"})
	after := c.sh(c.S(), `echo "$$ $PWD [${LEAK:-}]"`)
	c.eq("same shell, same cwd, no leaked env", after, []string{before + " /home/" + c.est.User + " []"})

	// set -e in a script is contained the same way.
	script = c.writeLocal("sete.sh", []byte("set -e\necho one\nfalse\necho two\n"), 0o644)
	e = c.done(c.execJSON("-s", c.S(), "--script", script), 1)
	c.eq("set -e script stdout", e.Stdout, []string{"one"})
	c.eq("shell after set -e script", c.shellPID(c.S()), before)

	// Arguments after -- arrive as $1, $2, each one argument.
	script = c.writeLocal("args.sh", []byte(`printf '%s|%s|%s\n' "$#" "$1" "$2"`+"\n"), 0o644)
	e = c.done(c.execJSON("-s", c.S(), "--script", script, "--", "31", "b c"), 0)
	c.eq("script arguments", e.Stdout, []string{"2|31|b c"})

	// --script - reads the script from stdin.
	e = c.done(c.execJSONWith([]byte("echo from-stdin\nexit 4\n"), "-s", c.S(), "--script", "-"), 4)
	c.eq("stdin script stdout", e.Stdout, []string{"from-stdin"})
}

// exec/script-inline: --inline runs in the session shell, so cd/export stay.
func caseExecScriptInline(c *C) {
	before := c.shellPID(c.S())
	script := c.writeLocal("inline.sh", []byte("cd /opt/estate\nexport INLINE_MARK=kept\necho inline-ran\n"), 0o644)
	e := c.done(c.execJSON("-s", c.S(), "--script", script, "--inline"), 0)
	c.eq("stdout", e.Stdout, []string{"inline-ran"})
	c.eq("cwd reported", e.CWD, "/opt/estate")
	c.eq("state after", c.sh(c.S(), `echo "$$ $PWD [$INLINE_MARK]"`), []string{before + " /opt/estate [kept]"})
	c.done(c.execJSON("-s", c.S(), "cd; unset INLINE_MARK"), 0)
}

// exec/self-heal-after-exit: `exit 7` in the session shell ends that shell;
// the session comes back under the same SID with a fresh one.
func caseExecSelfHeal(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	before := c.shellPID(c.S())
	c.done(c.execJSON("-s", c.S(), "cd /srv && export DOOMED=1"), 0)
	prev := c.done(c.execJSON("-s", c.S(), "true"), 0)

	e := c.execJSON("-s", c.S(), "echo before-exit; exit 7")
	c.eq("state", e.State, "done")
	// The contract: rc -1 = the command ended without an exit code.
	c.eq("rc", e.rc(), -1)
	c.eq("stdout captured before the exit", e.Stdout, []string{"before-exit"})
	c.contains("error", e.Error, "shell process exited")
	c.eq("sid", e.SID, c.sid[n])
	c.eq("seq continues", e.Seq, prev.Seq+1)
	c.eq("timed_out", e.TimedOut, false)

	after := c.done(c.execJSON("-s", c.S(), `echo "$PWD [${DOOMED:-}]"; echo $$`), 0)
	c.eq("sid after", after.SID, c.sid[n])
	c.eq("seq after", after.Seq, e.Seq+1)
	if len(after.Stdout) == 2 {
		c.eq("fresh shell: cwd and env reset", after.Stdout[0], "/home/"+c.est.User+" []")
		c.truef(after.Stdout[1] != before, "shell pid is still %s: the shell was not replaced", before)
	} else {
		c.Errorf("unexpected stdout %q", after.Stdout)
	}
	c.eq("daemon untouched", c.daemonPIDs(n), daemon)
	if row := c.list().byName(c.S()); row == nil || !row.Alive || row.SID != c.sid[n] {
		c.Errorf("list after self-heal: %+v", row)
	}
	// The output of the command that died is still readable by seq.
	r := c.ok(c.h("read", "-s", c.S(), "--seq", fmt.Sprint(e.Seq), "--stream", "stdout"))
	c.contains("read of the dead command", r.Out, "before-exit")
}

// exec/deadline-kills-runaway: -t kills the command's process group and the
// real exit status (143 = SIGTERM) is recorded.
func caseExecDeadline(c *C) {
	n := c.first()
	before := c.shellPID(c.S())
	start := time.Now()
	e := c.execJSON("-s", c.S(), "-t", "2", "echo started; sleep 61")
	took := time.Since(start)
	c.eq("state", e.State, "done")
	c.eq("rc", e.rc(), 143)
	c.eq("timed_out", e.TimedOut, true)
	c.eq("stdout up to the kill", e.Stdout, []string{"started"})
	c.contains("error", e.Error, "hard timeout")
	c.truef(took >= 2*time.Second && took < 20*time.Second, "deadline of 2s took %s", took)

	gone := c.ssh(n, "pgrep -x sleep -a | grep -c 'sleep 61$' || true")
	c.eq("runaway process left on the node", strings.TrimSpace(gone.Out), "0")
	// A group kill, not a shell reset: same shell, usable at once.
	c.eq("shell after the deadline", c.shellPID(c.S()), before)

	// Bare seconds and a duration are the same flag; a command inside its
	// deadline is untouched.
	ok := c.done(c.execJSON("-s", c.S(), "-t", "30s", "sleep 1; echo fine"), 0)
	c.eq("within deadline", ok.Stdout, []string{"fine"})
	c.eq("timed_out within deadline", ok.TimedOut, false)
}

// startSlow launches a command in the session and returns once `list` shows
// it running, with its seq and a channel carrying its result.
func (c *C) startSlow(session, command string) (int, chan ExecResult) {
	return c.startExec(session, command)
}

// startExec is startSlow with the rest of the `exec --json -s <session>`
// command line given whole: flags first, the command last.
func (c *C) startExec(session string, args ...string) (int, chan ExecResult) {
	ch := make(chan ExecResult, 1)
	go func() {
		defer func() { recover() }() // a Fatalf here must not take the test binary down
		defer close(ch)
		ch <- c.execJSON(append([]string{"-s", session}, args...)...)
	}()
	seq := 0
	if !waitFor(15*time.Second, func() bool {
		r := c.runCmd(defaultTimeout, nil, nil, c.bin, "list")
		if row := parseList(r.Out).byName(session); row != nil {
			seq = row.Running
		}
		return seq > 0
	}) {
		c.Fatalf("list never showed %s running a command", session)
	}
	return seq, ch
}

// exec/busy-refused: a session runs one command at a time; a second exec is
// refused at once, with the seq it would have waited behind.
func caseExecBusy(c *C) {
	seq, slow := c.startSlow(c.S(), "sleep 4; echo slow-done")

	start := time.Now()
	e := c.execJSON("-s", c.S(), "echo should-not-run > /tmp/e2e-busy-ran")
	c.eq("exit code", e.proc.Code, 1)
	c.eq("state", e.State, "error")
	c.eq("error_code", e.ErrorCode, "session_busy")
	c.eq("seq (the running command's)", e.Seq, seq)
	c.truef(e.Hint != "", "no hint in the refusal")
	c.truef(time.Since(start) < 3*time.Second, "refusal took %s: it waited instead of refusing", time.Since(start))

	first := <-slow
	c.eq("running command's seq", first.Seq, seq)
	c.eq("running command finished normally", first.Stdout, []string{"slow-done"})
	c.eq("running command rc", first.rc(), 0)

	// The refused command consumed no seq and never ran.
	next := c.done(c.execJSON("-s", c.S(), "ls /tmp/e2e-busy-ran 2>/dev/null | wc -l"), 0)
	c.eq("seq after a refusal", next.Seq, seq+1)
	c.eq("refused command's side effect", next.Stdout, []string{"0"})
}

// exec/queue: --queue waits in line behind the running command instead.
func caseExecQueue(c *C) {
	seq, slow := c.startSlow(c.S(), "sleep 3; echo first > /tmp/e2e-queue-order")
	start := time.Now()
	e := c.done(c.execJSON("-s", c.S(), "--queue", "cat /tmp/e2e-queue-order; echo second"), 0)
	c.eq("queued_behind", e.QueuedBehind, seq)
	c.eq("seq", e.Seq, seq+1)
	// It ran after the first: it could read what the first wrote.
	c.eq("stdout", e.Stdout, []string{"first", "second"})
	c.truef(time.Since(start) >= time.Second, "queued command returned in %s, before the first could finish", time.Since(start))
	first := <-slow
	c.eq("first command rc", first.rc(), 0)
	c.done(c.execJSON("-s", c.S(), "rm -f /tmp/e2e-queue-order"), 0)
}

// scratchSession spawns a session for a case that leaves its shell in a state
// the later cases must not inherit, and kills it when the case ends. It
// returns the session's SID.
func (c *C) scratchSession(name string) string {
	sid := kv(c.ok(c.h("spawn", "-s", c.S(), "--name", name)).Out)["HAUNTTY_SID"]
	c.cleanups = append(c.cleanups, func() { c.runCmd(defaultTimeout, nil, nil, c.bin, "kill", name) })
	if !sidRe.MatchString(sid) {
		c.Fatalf("spawn %s printed no SID", name)
	}
	return sid
}

// exec/deadline-on-builtin: `read` is a builtin: bash itself waits on the
// terminal, there is no child process and no process group to signal. At its
// -t deadline the shell is interrupted (docs/architecture.md, "Deadlines and
// recovery"): the result is rc 130 with timed_out, what the command printed
// is reported, the rest of the command line never runs, and the session
// answers the next command as the same shell, in the same directory, with
// its environment.
func caseExecDeadlineBuiltin(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	const s = "dl-builtin"
	sid := c.scratchSession(s)
	c.done(c.execJSON("-s", s, "cd /srv/estate && export BUILTIN_MARK=kept-9164"), 0)
	before := c.shellPID(s)
	prev := c.done(c.execJSON("-s", s, "true"), 0)

	start := time.Now()
	e := c.execJSON("-s", s, "-t", "2", "echo before-read; read answer; echo after-read")
	took := time.Since(start)
	c.eq("state", e.State, "done")
	// The contract: with timed_out, rc 130 = only the shell itself was
	// running, and it was interrupted.
	c.eq("rc", e.rc(), 130)
	c.eq("timed_out", e.TimedOut, true)
	c.contains("error", e.Error, "hard timeout")
	c.eq("sid", e.SID, sid)
	c.eq("seq", e.Seq, prev.Seq+1)
	c.eq("stdout up to the deadline (the echo after the read never ran)", e.Stdout, []string{"before-read"})
	c.eq("stdout_lines", e.StdoutLines, 1)
	c.eq("cwd reported", e.CWD, "/srv/estate")
	c.eq("client exit code (a timed-out command is still a result)", e.proc.Code, 0)
	c.truef(took >= 2*time.Second && took < 20*time.Second, "a 2s deadline on a builtin took %s", took)

	// Reset and usable: the very next command runs, with the next seq, in the
	// shell that was interrupted.
	after := c.done(c.execJSON("-s", s, `echo "$$ $PWD [${BUILTIN_MARK:-}]"`), 0)
	c.eq("seq after", after.Seq, e.Seq+1)
	c.eq("same shell, same cwd, same env (interrupted, not replaced)", after.Stdout, []string{before + " /srv/estate [kept-9164]"})
	c.eq("daemon untouched", c.daemonPIDs(n), daemon)
	if row := c.list().byName(s); row == nil || !row.Alive || row.SID != sid || row.Running != 0 {
		c.Errorf("list after the reset: %+v", row)
	}
	// An external command after it is sampled and killed by its group again.
	run := c.execJSON("-s", s, "-t", "2", "sleep 63")
	c.eq("a runaway after the reset: rc (143 = its group got SIGTERM)", run.rc(), 143)
	c.eq("a runaway after the reset: timed_out", run.TimedOut, true)
}

// exec/deadline-on-builtin-record: the record of a command that was ended at
// its deadline by interrupting the shell holds what that command wrote and
// nothing else — not the shell's prompt, not what later commands print — and
// the terminal still shows what later commands print. It is on record with
// the exit code of the interrupt: a later `wait` on it answers at once, and
// the node's corpus has its line and says how it ended.
func caseExecDeadlineBuiltinRecord(c *C) {
	const s = "dl-record"
	c.scratchSession(s)
	e := c.execJSON("-s", s, "-t", "2", "echo only-line; read answer")
	if e.State != "done" || !e.TimedOut {
		c.Fatalf("the builtin was not ended at its deadline: state %q timed_out %t (%s)", e.State, e.TimedOut, e.Error)
	}
	c.eq("stderr_lines in the result (the command wrote none)", e.StderrLines, 0)
	c.eq("stderr lines inlined in the result", len(e.Stderr), 0)

	first, second := "e2e-after-builtin-"+randHex(6), "e2e-later-still-"+randHex(6)
	c.eq("the next command", c.sh(s, "echo "+first), []string{first})
	c.eq("the one after", c.sh(s, "echo "+second), []string{second})
	seq := fmt.Sprint(e.Seq)
	c.eq("recorded stdout, read after two more commands ran", readBody(c.ok(c.h("read", "-s", s, "--seq", seq, "--stream", "stdout"))), []string{"only-line"})
	errBody := readBody(c.ok(c.h("read", "-s", s, "--seq", seq, "--stream", "stderr")))
	c.truef(len(errBody) == 0, "recorded stderr of a command that wrote none: %q", errBody)
	c.contains("peek (the terminal still receives output)", c.ok(c.h("peek", "-s", s, "-n", "40")).Out, second)

	start := time.Now()
	w := c.ok(c.h("wait", "-s", s, "--seq", seq, "-t", "20"))
	c.truef(time.Since(start) < 5*time.Second, "wait on a command that had already ended took %s", time.Since(start))
	c.contains("wait --seq on the ended command", w.Out, "rc: 130")
	n := c.first()
	line := strings.TrimSpace(c.ok(c.ssh(n, fmt.Sprintf(`grep -F '"sid":"%s"' ~/.hauntty/corpus.jsonl | grep -F '"seq":%d,'`, e.SID, e.Seq))).Out)
	c.truef(strings.Count(line, "\n") == 0 && line != "", "the corpus should have exactly one line for the command: %q", line)
	c.contains("corpus line: the exit code", line, `"rc":130`)
	c.contains("corpus line: how it ended", line, `"ended":"timed_out"`)
	c.contains("corpus line: what was captured", line, `"stdout_lines":1`)
}

// exec/queued-withdrawn-at-deadline: a queued command's -t counts its time in
// the queue. When it passes while the command is still waiting, that command
// is withdrawn — reported at its own deadline as timed out and never started
// — and the command running ahead of it finishes with its own exit status
// and all of its output.
func caseExecQueueWithdrawn(c *C) {
	n := c.first()
	const marker = "/tmp/e2e-withdrawn-ran"
	c.done(c.execJSON("-s", c.S(), "rm -f "+marker), 0)
	before := c.shellPID(c.S())

	seq, slow := c.startSlow(c.S(), "echo a-start; sleep 6; echo a-end; (exit 4)")
	start := time.Now()
	b := c.execJSON("-s", c.S(), "--queue", "-t", "2", "echo ran > "+marker+"; echo b-ran")
	took := time.Since(start)
	c.eq("queued: state", b.State, "done")
	c.eq("queued: rc", b.rc(), -1)
	c.eq("queued: timed_out", b.TimedOut, true)
	c.contains("queued: error", b.Error, "never started")
	c.eq("queued: seq", b.Seq, seq+1)
	c.eq("queued: queued_behind", b.QueuedBehind, seq)
	c.truef(b.StdoutLines == 0 && !b.has("stdout"), "the withdrawn command reported output: %s", b.proc.Out)
	// Reported at ITS deadline, not when the command ahead finished (6 s).
	c.truef(took >= 2*time.Second && took < 5*time.Second, "the verdict on the queued command took %s (its deadline is 2s, the command ahead runs 6s)", took)
	if row := c.list().byName(c.S()); row == nil || row.Running != seq {
		c.Errorf("the command ahead is not running any more when the queued one is reported: %+v", row)
	}

	a := <-slow
	c.eq("ahead: seq", a.Seq, seq)
	c.eq("ahead: state", a.State, "done")
	c.eq("ahead: rc (its own)", a.rc(), 4)
	c.eq("ahead: timed_out", a.TimedOut, false)
	c.eq("ahead: stdout (all of it)", a.Stdout, []string{"a-start", "a-end"})
	c.truef(a.DurationMS >= 5500, "ahead: duration_ms %d: a 6s command was cut short", a.DurationMS)

	// The shell reads the withdrawn command's line only now. Once it has
	// (the withdrawal marker is gone), look at the node: the command never ran.
	rec := fmt.Sprintf("~/.hauntty/%s/cmd.%d", c.sid[n], b.Seq)
	if !waitFor(10*time.Second, func() bool {
		return strings.TrimSpace(c.ssh(n, "test -f "+rec+"/rc && ! test -e "+rec+".withdrawn && echo yes").Out) == "yes"
	}) {
		c.Fatalf("the shell never consumed the withdrawn command's line: %s.withdrawn is still there, or no %s/rc", rec, rec)
	}
	state := c.ok(c.ssh(n, "ls "+marker+" 2>/dev/null | wc -l; cat "+rec+"/rc; wc -c < "+rec+"/stdout; ls ~/.hauntty/"+c.sid[n]+" | grep -c '^cmd\\."+fmt.Sprint(b.Seq)+"\\.' || true"))
	c.eq("on the node: side effect, recorded rc, bytes of stdout, leftover queue files", state.lines(), []string{"0", "-1", "0", "0"})
	c.eq("recorded cmdline (what was withdrawn stays on record)", strings.TrimSpace(c.ssh(n, "cat "+rec+"/cmdline").Out), "echo ran > "+marker+"; echo b-ran")

	// The session carries on in the same shell with the next seq.
	next := c.done(c.execJSON("-s", c.S(), "echo $$; ls "+marker+" 2>/dev/null | wc -l"), 0)
	c.eq("seq after", next.Seq, b.Seq+1)
	c.eq("same shell; the withdrawn command still has not run", next.Stdout, []string{before, "0"})
}

// exec/large-output-ref: output over the inline cap is counted, not inlined;
// stdout_ref is the exact command that reads it, and offsets address lines.
func caseExecLargeOutput(c *C) {
	for _, n := range c.est.Nodes {
		s := c.session[n.Name]
		e := c.done(c.execJSON("-s", s, "cat "+n.Log.Path), 0)
		c.eq(n.Name+" stdout_lines", e.StdoutLines, n.Log.Lines)
		c.truef(!e.has("stdout"), "%s: %d lines were inlined past the default cap of 100", n.Name, len(e.Stdout))
		wantRef := fmt.Sprintf("hauntty read -s %s --seq %d --stream stdout", s, e.Seq)
		if !c.eq(n.Name+" stdout_ref", e.StdoutRef, wantRef) {
			continue
		}

		// Run the ref as printed.
		r := c.ok(c.h(strings.Fields(e.StdoutRef)[1:]...))
		lines := r.lines()
		sep := -1
		for i, l := range lines {
			if l == "---" {
				sep = i
				break
			}
		}
		if sep < 0 {
			c.Errorf("%s: read output has no --- separator", n.Name)
			continue
		}
		body := lines[sep+1:]
		c.eq(n.Name+" lines read back", len(body), n.Log.Lines)
		if len(body) == n.Log.Lines {
			for i := range body {
				if body[i] != n.LogLine(i+1) {
					c.Errorf("%s: log line %d read back as %q, want %q", n.Name, i+1, body[i], n.LogLine(i+1))
					break
				}
			}
		}

		// The planted error line (or line 2 where there is none) by offset.
		target := n.Log.ErrorLine
		if target == 0 {
			target = 2
		}
		one := c.ok(c.h("read", "-s", s, "--seq", fmt.Sprint(e.Seq), "--stream", "stdout", "--offset", fmt.Sprint(target-1), "--limit", "1"))
		got := one.lines()
		c.eq(fmt.Sprintf("%s line %d by --offset/--limit", n.Name, target), got[len(got)-1:], []string{n.LogLine(target)})
	}

	// The inline controls, on the first node.
	n := c.est.Nodes[0]
	tail := c.done(c.execJSON("-s", c.S(), "--tail", "5", "cat "+n.Log.Path), 0)
	c.eq("--tail count", len(tail.Stdout), 5)
	c.eq("--tail stdout_offset", tail.StdoutOffset, n.Log.Lines-5)
	if len(tail.Stdout) == 5 {
		c.eq("--tail last line", tail.Stdout[4], n.LogLine(n.Log.Lines))
	}
	all := c.done(c.execJSON("-s", c.S(), "--max-lines", "500", "cat "+n.Log.Path), 0)
	c.eq("--max-lines 500 inlines everything", len(all.Stdout), n.Log.Lines)
	meta := c.done(c.execJSON("-s", c.S(), "--meta-only", "echo small"), 0)
	c.truef(!meta.has("stdout") && meta.StdoutLines == 1, "--meta-only: %s", meta.proc.Out)
}

// exec/reattach-after-reconnect: a command whose connection is cut is not
// lost. A `connect` to the same host replaces the forward (the newest wins),
// which drops the running exec's connection; the client re-attaches by seq
// and returns the command's real result.
func caseExecReattach(c *C) {
	n := c.first()
	seq, slow := c.startSlow(c.S(), "sleep 5; echo finished-after-the-drop")
	conn := c.ok(c.h("connect", n, "--name", c.session[n]))
	c.eq("reconnect keeps the session", kv(conn.Out)["HAUNTTY_SID"], c.sid[n])
	e := <-slow
	c.eq("seq", e.Seq, seq)
	c.eq("state", e.State, "done")
	c.eq("rc", e.rc(), 0)
	c.eq("stdout", e.Stdout, []string{"finished-after-the-drop"})
	c.truef(e.has("reattached"), "the forward was replaced mid-command but the result does not say reattached: %s", e.proc.Out)
	c.contains("client stderr", e.proc.Err, "re-attaching")
	c.truef(e.DurationMS >= 4000, "duration_ms %d: the result is not the 5s command's", e.DurationMS)
}

// exec/deadline-ends-the-command-line: a deadline ends the command, not only
// the process that was in the foreground when it passed. The statements
// after it on the same command line must not run, and the record says the
// command was stopped (rc 143), not what a later statement returned. The
// session goes on in the same shell. A `run` row on a host is stopped the
// same way.
func caseExecDeadlineEndsTheLine(c *C) {
	n := c.first()
	marker := "/tmp/e2e-after-deadline"
	c.ssh(n, "rm -f "+marker+" "+marker+"-run")
	c.cleanups = append(c.cleanups, func() { c.ssh(n, "rm -f "+marker+" "+marker+"-run") })
	before := c.shellPID(c.S())
	e := c.execJSON("-s", c.S(), "-t", "2", "sleep 61; touch "+marker+"; echo after-deadline")
	c.eq("timed_out", e.TimedOut, true)
	c.eq("rc", e.rc(), 143)
	c.eq("stdout lines", len(e.Stdout), 0)
	c.contains("error", e.Error, "the rest of the command line was not run")
	time.Sleep(time.Second) // a statement released by the stop runs within milliseconds
	left := c.ssh(n, "test -e "+marker+" && echo ran || echo not-run")
	c.eq("a statement after the deadline", strings.TrimSpace(left.Out), "not-run")
	c.eq("shell after the deadline", c.shellPID(c.S()), before)
	c.eq("the next command", c.sh(c.S(), "echo next"), []string{"next"})

	// A loop: the iteration after the stopped one does not start either.
	l := c.execJSON("-s", c.S(), "-t", "2", "for i in 1 2 3; do sleep 61; touch "+marker+"; done")
	c.eq("loop timed_out", l.TimedOut, true)
	c.eq("loop rc", l.rc(), 143)

	// A run row on a host.
	c.frontCase()
	r := c.front(defaultTimeout, "run", "--read-only", "-t", "2s", n, "sleep 61; touch "+marker+"-run; echo ready")
	c.truef(regexp.MustCompile(`(?m)^rc=143 .*\btimeout=1\b`).MatchString(r.Out), "the run row does not say rc=143 with timeout=1:\n%s", r.Out)
	time.Sleep(time.Second)
	left = c.ssh(n, "ls "+marker+"* 2>/dev/null | wc -l")
	c.eq("statements after the deadline (exec loop, run row)", strings.TrimSpace(left.Out), "0")
}
