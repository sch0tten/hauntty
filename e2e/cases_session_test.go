//go:build e2e

package e2e

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// spawn/named-parallel: spawned sessions are separate shells on the same
// daemon, and commands in different sessions run at the same time.
func caseSpawnParallel(c *C) {
	n := c.first()
	names := []string{"par-a", "par-b"}
	sids := map[string]string{}
	for _, name := range names {
		r := c.ok(c.h("spawn", "-s", c.S(), "--name", name))
		m := kv(r.Out)
		c.eq("HAUNTTY_NAME", m["HAUNTTY_NAME"], name)
		c.truef(sidRe.MatchString(m["HAUNTTY_SID"]) && m["HAUNTTY_SID"] != c.sid[n], "spawn %s: SID %q", name, m["HAUNTTY_SID"])
		sids[name] = m["HAUNTTY_SID"]
	}
	c.truef(sids["par-a"] != sids["par-b"], "two spawns returned the same SID")

	l := c.list()
	for _, name := range names {
		row := l.byName(name)
		if row == nil {
			c.Fatalf("spawned session %s is not in list:\n%s", name, l.Raw)
		}
		c.eq(name+" is not a primary", row.Primary, false)
		c.eq(name+" sid", row.SID, sids[name])
		c.eq(name+" host", row.Ident, c.est.User+"@"+n)
	}
	c.eq("daemons on "+n+" (spawn starts no daemon)", len(c.daemonPIDs(n)), 1)

	// A taken name and a malformed one are refused.
	dup := c.h("spawn", "-s", c.S(), "--name", "par-a")
	c.truef(dup.Code != 0, "spawning a second session named par-a exited 0")
	bad := c.h("spawn", "-s", c.S(), "--name", "Bad_Name")
	c.truef(bad.Code != 0, "spawning a session named Bad_Name exited 0")
	c.eq("sessions after the refused spawns", len(c.list().Rows), len(c.est.Nodes)+2)

	// Three sessions, three seconds each, at once: well under nine seconds.
	targets := []string{c.S(), "par-a", "par-b"}
	out := make([]ExecResult, len(targets))
	var wg sync.WaitGroup
	start := time.Now()
	for i, s := range targets {
		wg.Add(1)
		go func(i int, s string) {
			defer wg.Done()
			defer func() { recover() }()
			out[i] = c.execJSON("-s", s, "sleep 3; echo $$")
		}(i, s)
	}
	wg.Wait()
	took := time.Since(start)
	c.truef(took < 7*time.Second, "three 3s commands in three sessions took %s: they did not run in parallel", took)
	pids := map[string]bool{}
	for i, e := range out {
		if c.eq(targets[i]+" rc", e.rc(), 0) && len(e.Stdout) == 1 {
			pids[e.Stdout[0]] = true
		}
	}
	c.eq("distinct shells", len(pids), 3)

	// Each session has its own cwd and environment.
	c.done(c.execJSON("-s", "par-a", "cd /tmp && export ONLY_A=1"), 0)
	c.eq("par-b sees none of par-a's state", c.sh("par-b", `echo "$PWD [${ONLY_A:-}]"`), []string{"/home/" + c.est.User + " []"})
	c.eq("par-a kept its own", c.sh("par-a", `echo "$PWD [${ONLY_A:-}]"`), []string{"/tmp [1]"})
}

// kill/primary-refused: the primary is the daemon; with other sessions alive
// killing it is refused and they are named.
func caseKillPrimaryRefused(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	r := c.h("kill", c.S())
	c.eq("exit code", r.Code, 1)
	for _, want := range []string{"is the primary session", "par-a", "par-b", "--daemon"} {
		c.contains("refusal", r.Err, want)
	}
	l := c.list()
	for _, name := range []string{c.S(), "par-a", "par-b"} {
		if row := l.byName(name); row == nil || !row.Alive {
			c.Errorf("%s is gone after a REFUSED kill", name)
		}
	}
	c.eq("daemon untouched", c.daemonPIDs(n), daemon)

	// kill never falls back to $HAUNTTY_SID.
	bare := c.runCmd(defaultTimeout, []string{"HAUNTTY_SID=" + c.sid[n]}, nil, c.bin, "kill")
	c.truef(bare.Code != 0, "`kill` with no ref exited 0")
	c.eq("daemon after a bare kill", c.daemonPIDs(n), daemon)
}

// kill/spawned-only: a spawned session ends alone.
func caseKillSpawned(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	r := c.ok(c.h("kill", "par-b"))
	c.contains("stdout", r.Out, "a spawned session")

	l := c.list()
	c.truef(l.byName("par-b") == nil, "par-b is still listed")
	for _, name := range []string{c.S(), "par-a"} {
		if row := l.byName(name); row == nil || !row.Alive {
			c.Errorf("%s did not survive the kill of par-b", name)
		}
	}
	c.eq("daemon untouched", c.daemonPIDs(n), daemon)
	gone := c.execJSON("-s", "par-b", "true")
	c.eq("exec on the killed session", gone.ErrorCode, "session_not_found")
	c.eq("par-a still has its state", c.sh("par-a", `echo "$PWD [${ONLY_A:-}]"`), []string{"/tmp [1]"})

	c.ok(c.h("kill", "-s", "par-a")) // the -s spelling
	c.eq("sessions left", len(c.list().Rows), len(c.est.Nodes))
}

// wait/pid: a background job is reported in background_pids and `wait --pid`
// blocks until it exits.
func caseWaitPID(c *C) {
	n := c.first()
	start := time.Now()
	e := c.done(c.execJSON("-s", c.S(), "sleep 4 & echo launched"), 0)
	c.eq("stdout", e.Stdout, []string{"launched"})
	c.truef(e.DurationMS < 2000, "exec waited for the background job (%d ms)", e.DurationMS)
	if len(e.BackgroundPIDs) != 1 {
		c.Fatalf("background_pids: got %v, want exactly one pid", e.BackgroundPIDs)
	}
	pid := fmt.Sprint(e.BackgroundPIDs[0])
	c.eq("the pid is the sleep", strings.TrimSpace(c.ssh(n, "cat /proc/"+pid+"/comm").Out), "sleep")

	r := c.ok(c.h("wait", "-s", c.S(), "--pid", pid, "-t", "30"))
	took := time.Since(start)
	c.contains("stdout", r.Out, "state: exited")
	c.truef(took >= 3500*time.Millisecond && took < 20*time.Second, "wait returned %s after a 4s job started", took)
	c.eq("pid after wait", strings.TrimSpace(c.ssh(n, "test -d /proc/"+pid+" && echo alive || echo gone").Out), "gone")

	// A wait that outlives its -t says so and exits 1; the job is untouched.
	e = c.done(c.execJSON("-s", c.S(), "sleep 62 & echo launched"), 0)
	if len(e.BackgroundPIDs) != 1 {
		c.Fatalf("background_pids: got %v", e.BackgroundPIDs)
	}
	pid = fmt.Sprint(e.BackgroundPIDs[0])
	r = c.h("wait", "-s", c.S(), "--pid", pid, "-t", "2")
	c.eq("timeout exit code", r.Code, 1)
	c.contains("timeout stdout", r.Out, "state: timeout")
	c.eq("job after a timed-out wait", strings.TrimSpace(c.ssh(n, "test -d /proc/"+pid+" && echo alive || echo gone").Out), "alive")
	c.done(c.execJSON("-s", c.S(), "kill "+pid+"; wait "+pid+" 2>/dev/null; true"), 0)
}

// wait/seq: a command started with -w=false is collected by its seq.
func caseWaitSeq(c *C) {
	start := time.Now()
	e := c.execJSON("-s", c.S(), "-w=false", "sleep 3; echo late; echo late-err >&2; (exit 9)")
	c.eq("state", e.State, "started")
	c.truef(e.Seq > 0 && e.RC == nil, "started result: %s", e.proc.Out)
	c.truef(time.Since(start) < 2*time.Second, "-w=false waited %s", time.Since(start))

	seq := fmt.Sprint(e.Seq)
	r := c.ok(c.h("wait", "-s", c.S(), "--seq", seq, "-t", "30"))
	c.truef(time.Since(start) >= 2500*time.Millisecond, "wait --seq returned after %s, before the command could finish", time.Since(start))
	for _, want := range []string{"state: done", "rc: 9", "stdout_lines: 1", "stderr_lines: 1"} {
		c.contains("wait --seq", r.Out, want)
	}
	out := c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--stream", "stdout")).lines()
	c.eq("its stdout", out[len(out)-1], "late")

	// Waiting on a seq that already finished returns at once.
	start = time.Now()
	r = c.ok(c.h("wait", "-s", c.S(), "--seq", seq, "-t", "30"))
	c.contains("second wait", r.Out, "rc: 9")
	c.truef(time.Since(start) < 3*time.Second, "waiting on a finished seq took %s", time.Since(start))
}

// wait/file-match: a detached job is gated on its log instead of its pid.
func caseWaitFile(c *C) {
	c.done(c.execJSON("-s", c.S(), "cd /tmp && rm -f e2e-job.log e2e-never.log"), 0)
	start := time.Now()
	e := c.done(c.execJSON("-s", c.S(),
		`nohup sh -c 'sleep 2; echo "step 1 of 2" >> /tmp/e2e-job.log; sleep 1; echo "job DONE rc=0" >> /tmp/e2e-job.log' >/dev/null 2>&1 & echo launched`), 0)
	c.eq("launch", e.Stdout, []string{"launched"})

	// Relative path: resolved against the session's cwd (/tmp).
	r := c.ok(c.h("wait", "-s", c.S(), "--file", "e2e-job.log", "--match", "DONE|FAILED", "-t", "30"))
	took := time.Since(start)
	c.contains("stdout", r.Out, "state: matched")
	c.contains("stdout", r.Out, "line: job DONE rc=0")
	c.truef(took >= 2500*time.Millisecond && took < 20*time.Second, "matched after %s; the line is written 3s in", took)

	r = c.ok(c.h("wait", "-s", c.S(), "--file", "/tmp/e2e-job.log", "-t", "5"))
	c.contains("existing file", r.Out, "state: exists")

	r = c.h("wait", "-s", c.S(), "--file", "/tmp/e2e-never.log", "-t", "2")
	c.eq("missing file: exit code", r.Code, 1)
	c.contains("missing file", r.Out, "state: timeout")
	r = c.h("wait", "-s", c.S(), "--file", "/tmp/e2e-job.log", "--match", "NEVER-PRINTED", "-t", "2")
	c.eq("no matching line: exit code", r.Code, 1)

	c.done(c.execJSON("-s", c.S(), "rm -f /tmp/e2e-job.log; cd"), 0)
}

// readBody returns what `read` printed after its header.
func readBody(r cmdRes) []string {
	lines := r.lines()
	for i, l := range lines {
		if l == "---" {
			return lines[i+1:]
		}
	}
	return lines
}

// read/streams: a finished command's stdout and stderr are read by seq.
func caseReadStreams(c *C) {
	cmd := `printf 'o1\no2\no3\n'; printf 'e1\ne2\n' >&2`
	e := c.done(c.execJSON("-s", c.S(), cmd), 0)
	seq := fmt.Sprint(e.Seq)

	r := c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--stream", "stdout"))
	c.eq("stdout", readBody(r), []string{"o1", "o2", "o3"})
	c.contains("header", r.Out, "seq: "+seq+"\n")
	c.contains("header", r.Out, "cmd: "+cmd+"\n")
	c.contains("header", r.Out, "stream: stdout\n")

	c.eq("stderr", readBody(c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--stream", "stderr"))), []string{"e1", "e2"})
	c.eq("default stream is stdout", readBody(c.ok(c.h("read", "-s", c.S(), "--seq", seq))), []string{"o1", "o2", "o3"})
	c.eq("--offset 1 --limit 1", readBody(c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--offset", "1", "--limit", "1"))), []string{"o2"})
	c.eq("--offset past the end: lines", len(readBody(c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--offset", "50")))), 0)

	last := c.ok(c.h("read", "-s", c.S(), "--last", "--stream", "stderr"))
	c.contains("--last header", last.Out, "seq: "+seq+"\n")
	c.eq("--last", readBody(last), []string{"e1", "e2"})

	both := c.h("read", "-s", c.S(), "--seq", seq, "--last")
	c.truef(both.Code != 0, "--seq with --last exited 0")
}

// read/invalid-args-refused: arguments that used to crash the daemon (a
// negative offset) or escape the record (a stream that is a path) are
// refused with an error, and the daemon stays up.
func caseReadInvalid(c *C) {
	n := c.first()
	daemon := c.daemonPIDs(n)
	e := c.done(c.execJSON("-s", c.S(), "echo record-line"), 0)
	seq := fmt.Sprint(e.Seq)

	for _, tc := range []struct {
		what string
		args []string
		want string
	}{
		{"unknown stream name", []string{"--seq", seq, "--stream", "bogus"}, "unknown stream"},
		{"stream that climbs out of the record", []string{"--seq", seq, "--stream", "../session.log"}, "unknown stream"},
		{"stream that is an absolute path", []string{"--seq", seq, "--stream", "/etc/passwd"}, "unknown stream"},
		{"another file of the record", []string{"--seq", seq, "--stream", "rc"}, "unknown stream"},
		{"negative offset", []string{"--seq", seq, "--stream", "stdout", "--offset", "-1"}, "invalid offset"},
		{"negative seq", []string{"--seq", "-1", "--stream", "stdout"}, ""},
	} {
		r := c.h(append([]string{"read", "-s", c.S()}, tc.args...)...)
		c.truef(r.Code != 0, "%s: exit 0", tc.what)
		if tc.want != "" {
			c.contains(tc.what, r.Err, tc.want)
		}
		body := strings.Join(readBody(r), "\n")
		c.truef(!strings.Contains(body, "root:") && !strings.Contains(body, "record-line") && !strings.Contains(body, "seq:"),
			"%s: the refusal still printed content: %q", tc.what, clip(body, 200))
	}

	// Still the same daemon, still serving, and it logged no panic.
	c.eq("daemon pid", c.daemonPIDs(n), daemon)
	c.eq("session works", c.sh(c.S(), "echo still-here"), []string{"still-here"})
	c.eq("valid read still works", readBody(c.ok(c.h("read", "-s", c.S(), "--seq", seq, "--stream", "stdout"))), []string{"record-line"})
	panics := c.ssh(n, "grep -c -i -E 'panic|goroutine [0-9]+ \\[' ~/.hauntty/hauntty.log ~/.hauntty/boot.out | paste -sd' '")
	for _, f := range strings.Fields(panics.Out) {
		c.truef(strings.HasSuffix(f, ":0"), "panic trace in the daemon's logs: %s", f)
	}
}

// grepTree counts the files under the given paths on a node that contain the
// needle. The needle travels on stdin so it is not on any command line.
func (c *C) grepTree(node, needle, paths string) string {
	r := c.sshIn(node, "grep -rlF -f /dev/stdin "+paths+" 2>/dev/null | wc -l", []byte(needle+"\n"))
	return strings.TrimSpace(r.Out)
}

// secret/stdin-file: a --stdin-file payload reaches the process and is
// recorded nowhere — not in the command's record, the session log, the PTY
// buffer, the daemon log or the corpus.
func caseSecretStdin(c *C) {
	n := c.first()
	secret := "e2e-secret-" + randHex(16)
	sum := sha256.Sum256([]byte(secret))
	file := c.writeLocal("secret.txt", []byte(secret+"\n"), 0o600)

	// The process receives it: it reports a digest and a length, not the value.
	got := c.done(c.execJSON("-s", c.S(), "--stdin-file", file,
		`read -r tok; printf '%s' "$tok" | sha256sum | cut -d' ' -f1; echo "len=${#tok}"`), 0)
	c.eq("digest of what the process read", got.Stdout, []string{hex.EncodeToString(sum[:]), fmt.Sprintf("len=%d", len(secret))})
	c.eq("stdin_bytes", got.StdinBytes, len(secret)+1)

	// A command that echoes it: the record is masked.
	echo := c.done(c.execJSON("-s", c.S(), "--stdin-file", file, "cat"), 0)
	c.eq("echoed payload in the result", echo.Stdout, []string{"[REDACTED]"})
	c.truef(echo.Redactions >= 1, "redactions: %d", echo.Redactions)
	c.notContains("exec --json output", echo.proc.Out+echo.proc.Err+got.proc.Out+got.proc.Err, secret)

	// A control value that IS in a command line, to prove the search below
	// can find things in these files.
	control := "e2e-control-" + randHex(8)
	ctl := c.done(c.execJSON("-s", c.S(), "echo "+control), 0)

	dir := "~/.hauntty/" + c.sid[n]
	rec := fmt.Sprintf("%s/cmd.%d", dir, echo.Seq)
	c.eq("recorded stdout of the echoing command", strings.TrimSpace(c.ssh(n, "cat "+rec+"/stdout").Out), "[REDACTED]")
	c.eq("recorded cmdline", strings.TrimSpace(c.ssh(n, "cat "+rec+"/cmdline").Out), "cat")
	c.eq("session.log exists", strings.TrimSpace(c.ssh(n, "test -s "+dir+"/session.log && echo yes").Out), "yes")

	c.truef(c.grepTree(n, control, "~/.hauntty") != "0", "control value not found under ~/.hauntty: the search proves nothing")
	c.truef(c.grepTree(n, control, dir+"/session.log") == "1", "control value not found in session.log")
	c.eq("files under ~/.hauntty and /tmp on the node containing the secret", c.grepTree(n, secret, "~/.hauntty /tmp"), "0")
	c.eq("session.log containing the secret", c.grepTree(n, secret, dir+"/session.log"), "0")

	peek := c.ok(c.h("peek", "-s", c.S(), "-n", "500"))
	c.notContains("peek", peek.Out, secret)
	c.contains("peek (control: the PTY buffer does hold other output)", peek.Out, control)
	for _, seq := range []int{got.Seq, echo.Seq} {
		for _, stream := range []string{"stdout", "stderr"} {
			r := c.ok(c.h("read", "-s", c.S(), "--seq", fmt.Sprint(seq), "--stream", stream))
			c.notContains(fmt.Sprintf("read --seq %d --stream %s", seq, stream), r.Out, secret)
		}
	}
	l := c.ok(c.h("list", "--last-cmd"))
	c.notContains("list --last-cmd", l.Out, secret)

	// On the client: only the file the test wrote holds it.
	local := c.runCmd(defaultTimeout, nil, []byte(secret+"\n"), "sh", "-c", "grep -rlF -f /dev/stdin /home/ops/.hauntty /tmp 2>/dev/null | wc -l")
	c.eq("client files containing the secret", strings.TrimSpace(local.Out), "0")
	_ = ctl
}

// secret/redact-flag: --redact masks credential-shaped text in the record of
// a command whose output carries credentials of its own.
func caseSecretRedact(c *C) {
	n := c.first()
	pw, param, key := "pw"+randHex(8), "tok"+randHex(8), "key"+randHex(8)
	line := fmt.Sprintf("url=https://admin:%s@db.example.test/x password=%s --api-key %s", pw, param, key)
	creds := c.writeLocal("creds.txt", []byte(line+"\n"), 0o600)
	c.ok(c.h("push", creds, c.S()+":/tmp/e2e-creds.txt", "-q"))

	e := c.done(c.execJSON("-s", c.S(), "--redact", "cat /tmp/e2e-creds.txt"), 0)
	c.eq("masked line", e.Stdout, []string{"url=https://admin:[REDACTED]@db.example.test/x password=[REDACTED] --api-key [REDACTED]"})
	c.eq("redactions", e.Redactions, 3)
	rec := fmt.Sprintf("~/.hauntty/%s/cmd.%d/stdout", c.sid[n], e.Seq)
	for _, v := range []string{pw, param, key} {
		c.notContains("exec --json output", e.proc.Out, v)
		c.eq("record containing "+v[:3]+"…", c.grepTree(n, v, rec), "0")
		c.eq("~/.hauntty containing "+v[:3]+"…", c.grepTree(n, v, "~/.hauntty"), "0")
	}
	c.notContains("peek", c.ok(c.h("peek", "-s", c.S(), "-n", "500")).Out, pw)

	// Without the flag the same output is recorded as it is: masking is opt-in.
	plain := c.done(c.execJSON("-s", c.S(), "cat /tmp/e2e-creds.txt"), 0)
	c.eq("unmasked without --redact", plain.Stdout, []string{line})
	c.eq("redactions without --redact", plain.Redactions, 0)
	c.done(c.execJSON("-s", c.S(), "rm -f /tmp/e2e-creds.txt"), 0)
}

// secret/read-refused-while-running: a masked command's record holds the
// secret until the command completes, because the masks are written then.
// While it runs `read` of its output is refused; once it is done `read`
// serves the record, masked, and the secret is nowhere on the node.
func caseSecretReadWhileRunning(c *C) {
	n := c.first()
	secret := "e2e-running-" + randHex(16)
	file := c.writeLocal("secret-running.txt", []byte(secret+"\n"), 0o600)
	const printed, release = "/tmp/e2e-masked-printed", "/tmp/e2e-masked-release"
	c.ok(c.ssh(n, "rm -f "+printed+" "+release))

	// It prints the payload, says so with a file, and runs on until released
	// with another: both gates are files on the node, not sleeps.
	seq, running := c.startExec(c.S(), "--stdin-file", file, "-t", "60",
		"cat; touch "+printed+"; until [ -e "+release+" ]; do sleep 0.2; done; echo tail-line")
	rec := fmt.Sprintf("~/.hauntty/%s/cmd.%d", c.sid[n], seq)
	released := false
	defer func() {
		if !released {
			c.ssh(n, "touch "+release) // never leave the session busy for the cases after this one
			<-running
		}
		c.ssh(n, "rm -f "+printed+" "+release)
	}()
	if !waitFor(15*time.Second, func() bool {
		return strings.TrimSpace(c.ssh(n, "test -e "+printed+" && echo yes").Out) == "yes"
	}) {
		c.Fatalf("the command never printed its payload")
	}
	// The precondition that makes the refusal matter: right now the record on
	// the node does hold the secret, unmasked.
	c.eq("record holding the secret while the command runs", c.grepTree(n, secret, rec+"/stdout"), "1")

	for _, stream := range []string{"stdout", "stderr"} {
		r := c.h("read", "-s", c.S(), "--seq", fmt.Sprint(seq), "--stream", stream)
		c.truef(r.Code != 0, "read --stream %s of a masked command that is still running exited 0", stream)
		c.contains("refusal ("+stream+")", r.Err, "masked when the command completes and is not readable before that")
		c.notContains("refused read ("+stream+")", r.Out+r.Err, secret)
		c.truef(len(readBody(r)) == 0, "the refused read of %s still printed content: %q", stream, readBody(r))
	}
	c.notContains("peek while it runs", c.ok(c.h("peek", "-s", c.S(), "-n", "500")).Out, secret)
	c.notContains("list --last-cmd while it runs", c.ok(c.h("list", "--last-cmd")).Out, secret)
	if row := c.list().byName(c.S()); row == nil || row.Running != seq {
		c.Errorf("the command is not running any more: the reads above were not made mid-command: %+v", row)
	}

	c.ok(c.ssh(n, "touch "+release))
	released = true
	e := <-running
	c.eq("state", e.State, "done")
	c.eq("rc", e.rc(), 0)
	c.eq("result", e.Stdout, []string{"[REDACTED]", "tail-line"})
	c.truef(e.Redactions >= 1, "redactions: %d", e.Redactions)
	c.notContains("exec --json output", e.proc.Out+e.proc.Err, secret)

	// Completed: the same read is served, with the mask in place.
	r := c.ok(c.h("read", "-s", c.S(), "--seq", fmt.Sprint(seq), "--stream", "stdout"))
	c.eq("read after completion", readBody(r), []string{"[REDACTED]", "tail-line"})
	c.eq("record on the node", c.ok(c.ssh(n, "cat "+rec+"/stdout")).lines(), []string{"[REDACTED]", "tail-line"})
	c.eq("files under ~/.hauntty and /tmp on the node containing the secret", c.grepTree(n, secret, "~/.hauntty /tmp"), "0")
	c.notContains("peek after completion", c.ok(c.h("peek", "-s", c.S(), "-n", "500")).Out, secret)
}
