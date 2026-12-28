package daemon

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// cmdResult collects the responses a single command emits.
type cmdResult struct {
	mu    sync.Mutex
	resps []protocol.Response
	done  chan protocol.Response
}

func (r *cmdResult) all() []protocol.Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]protocol.Response, len(r.resps))
	copy(out, r.resps)
	return out
}

// runCmd injects a command and monitors it with the hard deadline given,
// returning at once a result that collects every response the monitor sends;
// waitDone waits for the terminal one. Each command uses its own in-memory
// connection encoder, mirroring a distinct client connection.
func runCmd(t *testing.T, c *Controller, sess *Session, seq int, cmd string, nonInteractive bool, deadline time.Duration) *cmdResult {
	t.Helper()
	return runCmdWith(t, c, sess, seq, cmd, ExecOptions{}, RedactOptions{}, nonInteractive, deadline)
}

// runCmdWith is runCmd with the options of ExecWith and the masks of the
// monitor: a stdin payload, subshell mode, masking.
func runCmdWith(t *testing.T, c *Controller, sess *Session, seq int, cmd string, opts ExecOptions, red RedactOptions, nonInteractive bool, deadline time.Duration) *cmdResult {
	t.Helper()
	srv, cli := net.Pipe()
	enc := protocol.NewEncoder(srv)
	dec := protocol.NewDecoder(cli)

	res := &cmdResult{done: make(chan protocol.Response, 1)}
	go func() {
		for {
			var resp protocol.Response
			if err := dec.Decode(&resp); err != nil {
				return
			}
			res.mu.Lock()
			res.resps = append(res.resps, resp)
			res.mu.Unlock()
			if resp.Op == protocol.OpDone {
				select {
				case res.done <- resp:
				default:
				}
			}
		}
	}()

	if err := sess.ExecWith(seq, cmd, opts); err != nil {
		srv.Close()
		cli.Close()
		t.Fatalf("exec seq %d: %v", seq, err)
	}
	c.ExecCommandRedacted(sess, seq, cmd, enc, nonInteractive, deadline, red)

	t.Cleanup(func() { srv.Close(); cli.Close() })
	return res
}

func waitDone(t *testing.T, res *cmdResult, within time.Duration) protocol.Response {
	t.Helper()
	select {
	case d := <-res.done:
		return d
	case <-time.After(within):
		t.Fatalf("timed out waiting for done; saw: %+v", res.all())
		return protocol.Response{}
	}
}

func newTestController(t *testing.T) (*Controller, *Session) {
	t.Helper()
	base := t.TempDir()
	c := NewController(base)
	sess, err := NewSession(base)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	c.AddSession(sess)
	c.PrimarySID = sess.SID
	t.Cleanup(func() { sess.Kill() })
	return c, sess
}

func TestExecBasicAndRC(t *testing.T) {
	c, sess := newTestController(t)

	res := runCmd(t, c, sess, 1, "echo hello-world", false, 10*time.Second)
	done := waitDone(t, res, 5*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("expected rc 0, got %v", done.RC)
	}

	lines, _ := readOutput(sess, 1, "stdout", 0, 0)
	if len(lines) != 1 || lines[0] != "hello-world" {
		t.Fatalf("stdout mismatch: %v", lines)
	}

	// Non-zero exit code is captured.
	res2 := runCmd(t, c, sess, 2, "bash -c 'exit 7'", false, 10*time.Second)
	done2 := waitDone(t, res2, 5*time.Second)
	if done2.RC == nil || *done2.RC != 7 {
		t.Fatalf("expected rc 7, got %v", done2.RC)
	}
}

func TestCWDTrackingNoPTYPollution(t *testing.T) {
	c, sess := newTestController(t)

	res := runCmd(t, c, sess, 1, "cd /tmp && pwd", false, 10*time.Second)
	done := waitDone(t, res, 5*time.Second)
	if done.CWD != "/tmp" {
		t.Fatalf("expected cwd /tmp, got %q", done.CWD)
	}

	// CWD persists to the next command and is captured deterministically.
	res2 := runCmd(t, c, sess, 2, "pwd", false, 10*time.Second)
	done2 := waitDone(t, res2, 5*time.Second)
	if done2.CWD != "/tmp" {
		t.Fatalf("expected cwd to persist as /tmp, got %q", done2.CWD)
	}
	out, _ := readOutput(sess, 2, "stdout", 0, 0)
	if len(out) != 1 || out[0] != "/tmp" {
		t.Fatalf("pwd output mismatch: %v", out)
	}

	// The wrapper must not leak `pwd > .cwd` bookkeeping into peek output.
	for _, line := range sess.Peek(50) {
		if strings.Contains(line, ".cwd") || strings.Contains(line, ".wrapper_ready") {
			t.Errorf("peek leaked wrapper bookkeeping: %q", line)
		}
	}
}

func TestBackgroundProcessSurfaced(t *testing.T) {
	c, sess := newTestController(t)

	// The foreground command returns immediately; the bg sleep keeps running.
	res := runCmd(t, c, sess, 1, "sleep 8 & echo started", false, 10*time.Second)
	done := waitDone(t, res, 5*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("expected rc 0, got %v", done.RC)
	}
	if len(done.BackgroundPIDs) == 0 {
		t.Fatalf("expected a background pid to be surfaced for `sleep 8 &`, got none")
	}
}

func TestExitRestartsSession(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	res := runCmd(t, c, sess, 1, "exit 3", false, 10*time.Second)
	done := waitDone(t, res, 6*time.Second)
	if done.Error == "" {
		t.Fatalf("expected an error explaining the shell exited, got none")
	}

	// After auto-restart the session must be usable again under the same SID.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sess.IsAlive() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !sess.IsAlive() {
		t.Fatalf("session should be alive after restart")
	}

	res2 := runCmd(t, c, sess, 2, "echo back-alive", false, 10*time.Second)
	done2 := waitDone(t, res2, 6*time.Second)
	if done2.RC == nil || *done2.RC != 0 {
		t.Fatalf("expected rc 0 after restart, got %v (err=%q)", done2.RC, done2.Error)
	}
	out, _ := readOutput(sess, 2, "stdout", 0, 0)
	if len(out) != 1 || out[0] != "back-alive" {
		t.Fatalf("post-restart output mismatch: %v", out)
	}
}

func TestPromptDetectionAndAutoYes(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("darwin exposes no wait channel, so waiting_input is not detected there (documented platform limit, guide § macOS)")
	}
	c, sess := newTestController(t)

	// Without --yes: a stdin-reading command should be reported as a prompt.
	res := runCmd(t, c, sess, 1, `read -p "Continue? " x`, false, 8*time.Second)
	sawPrompt := false
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range res.all() {
			if r.Op == protocol.OpPrompt {
				sawPrompt = true
			}
		}
		if sawPrompt {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	// Unblock the read so the shell returns to a clean state.
	sess.writePTY([]byte("\n"))
	if !sawPrompt {
		t.Fatalf("expected a prompt for `read -p`, got: %+v", res.all())
	}

	// With --yes: the daemon auto-answers and the command completes.
	res2 := runCmd(t, c, sess, 2, `read -p "OK? " a && echo got=$a`, true, 10*time.Second)
	done2 := waitDone(t, res2, 9*time.Second)
	if done2.RC == nil || *done2.RC != 0 {
		t.Fatalf("expected --yes to complete the read, got rc=%v", done2.RC)
	}
	out, _ := readOutput(sess, 2, "stdout", 0, 0)
	if len(out) == 0 || !strings.HasPrefix(out[0], "got=yes") {
		t.Fatalf("expected auto-yes answer, got %v", out)
	}
}

func TestSessionUsableAfterReadTimeout(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	// A `read` builtin blocks bash itself (no separate process group). A hard
	// timeout must still leave the session usable.
	res := runCmd(t, c, sess, 1, `read -p "x" v`, false, 2*time.Second)
	done := waitDone(t, res, 8*time.Second)
	if done.Error == "" {
		t.Fatalf("expected a timeout error, got rc=%v", done.RC)
	}

	res2 := runCmd(t, c, sess, 2, "echo after-read-timeout", false, 10*time.Second)
	done2 := waitDone(t, res2, 6*time.Second)
	if done2.RC == nil || *done2.RC != 0 {
		t.Fatalf("session wedged after read timeout: rc=%v err=%q", done2.RC, done2.Error)
	}
	out, _ := readOutput(sess, 2, "stdout", 0, 0)
	if len(out) != 1 || out[0] != "after-read-timeout" {
		t.Fatalf("post-timeout output mismatch: %v", out)
	}
}

// A command whose deadline interrupted the shell itself (a builtin) must
// still be closed, or every later command on the session counts as queued
// behind it and is never sampled: no status, no prompt detection, and no
// foreground group for its own deadline.
func TestSamplingResumesAfterRecoveredTimeout(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	res := runCmd(t, c, sess, 1, `read -p "x" v`, false, 2*time.Second)
	waitDone(t, res, 8*time.Second)

	res2 := runCmd(t, c, sess, 2, "sleep 30", false, 3*time.Second)
	done2 := waitDone(t, res2, 10*time.Second)
	if done2.RC == nil || *done2.RC != 143 {
		t.Fatalf("second runaway not killed by its foreground group (want rc 143 from SIGTERM): rc=%v err=%q", done2.RC, done2.Error)
	}
	sawStatus := false
	for _, r := range res2.all() {
		if r.Op == protocol.OpStatus {
			sawStatus = true
		}
	}
	if !sawStatus {
		t.Fatalf("no status frames for the command after a recovered timeout")
	}
}

func TestSessionUsableAfterCommandTimeout(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	// An external command in its own foreground group is killed by group.
	res := runCmd(t, c, sess, 1, "sleep 30", false, 2*time.Second)
	waitDone(t, res, 8*time.Second)

	res2 := runCmd(t, c, sess, 2, "echo after-sleep-timeout", false, 10*time.Second)
	done2 := waitDone(t, res2, 6*time.Second)
	if done2.RC == nil || *done2.RC != 0 {
		t.Fatalf("session wedged after command timeout: rc=%v err=%q", done2.RC, done2.Error)
	}
}

func TestConcurrentSessionsNoCrosstalk(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	c := NewController(base)

	const n = 4
	sessions := make([]*Session, n)
	for i := 0; i < n; i++ {
		s, err := NewSession(base)
		if err != nil {
			t.Fatalf("NewSession %d: %v", i, err)
		}
		c.AddSession(s)
		sessions[i] = s
		defer s.Kill()
	}

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			marker := "sess-" + sessions[i].SID
			res := runCmd(t, c, sessions[i], 1, "cd /tmp && sleep 1 && echo "+marker, false, 15*time.Second)
			d := waitDone(t, res, 12*time.Second)
			if d.RC == nil || *d.RC != 0 {
				errs[i] = errChk("rc", sessions[i].SID)
				return
			}
			out, _ := readOutput(sessions[i], 1, "stdout", 0, 0)
			if len(out) != 1 || out[0] != marker {
				errs[i] = errChk("output "+strings.Join(out, "|"), sessions[i].SID)
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("session %d (%s): %v", i, sessions[i].SID, e)
		}
	}
}

func errChk(what, sid string) error { return &chkErr{what, sid} }

type chkErr struct{ what, sid string }

func (e *chkErr) Error() string { return "check failed: " + e.what + " for " + e.sid }

// TestScriptSubshellIsolatesExit holds the contract of subshell mode: a
// script that calls exit (or trips set -e) ends its subshell and not the
// session shell, so its exit code and its output are reported like any
// other command's.
func TestScriptSubshellIsolatesExit(t *testing.T) {
	c, sess := newTestController(t)

	// Inline mode: `exit 0` kills the shell (documented, still supported).
	if err := sess.ExecWith(1, "echo before-exit\nexit 0\n", ExecOptions{}); err != nil {
		t.Fatalf("exec: %v", err)
	}
	c.ExecCommandRedacted(sess, 1, "inline-exit", protocol.NewEncoder(io.Discard), false, 10*time.Second, RedactOptions{})
	deadline := time.Now().Add(8 * time.Second)
	died := false
	for time.Now().Before(deadline) {
		if !sess.shellRunning() || sess.isDead() {
			died = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !died {
		// The session may have already auto-restarted; either way the point is
		// covered by the subshell case below, so don't fail on timing here.
		t.Log("inline exit did not observably kill the shell (may have restarted already)")
	}

	// Subshell mode: the same script leaves the session alive and reports rc.
	c2, sess2 := newTestController(t)
	script := "echo line-one\necho line-two\nexit 0\n"
	if err := sess2.ExecWith(1, script, ExecOptions{Subshell: true}); err != nil {
		t.Fatalf("exec subshell: %v", err)
	}
	res := &cmdResult{done: make(chan protocol.Response, 1)}
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	dec := protocol.NewDecoder(cli)
	go func() {
		for {
			var resp protocol.Response
			if err := dec.Decode(&resp); err != nil {
				return
			}
			if resp.Op == protocol.OpDone {
				select {
				case res.done <- resp:
				default:
				}
			}
		}
	}()
	c2.ExecCommandRedacted(sess2, 1, script, protocol.NewEncoder(srv), false, 10*time.Second, RedactOptions{})

	done := waitDone(t, res, 8*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("subshell script: expected rc 0, got %v (err=%q)", done.RC, done.Error)
	}
	if done.StdoutLines != 2 {
		t.Errorf("subshell script: expected 2 stdout lines, got %d", done.StdoutLines)
	}
	if !sess2.IsAlive() {
		t.Error("subshell script killed the session shell")
	}
	lines, _ := readOutput(sess2, 1, "stdout", 0, 0)
	if len(lines) != 2 || lines[0] != "line-one" {
		t.Errorf("captured stdout wrong: %v", lines)
	}
}

// TestExecStdinIsFedButNeverRecorded proves the secret-safe stdin contract:
// the payload reaches the process, and appears in NO artifact hauntty keeps —
// not cmdline, not the PTY buffer (peek), not the pending file.
func TestExecStdinIsFedButNeverRecorded(t *testing.T) {
	c, sess := newTestController(t)
	const secret = "hunter2-SUPER-SECRET-TOKEN"

	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	res := &cmdResult{done: make(chan protocol.Response, 1)}
	dec := protocol.NewDecoder(cli)
	go func() {
		for {
			var resp protocol.Response
			if err := dec.Decode(&resp); err != nil {
				return
			}
			if resp.Op == protocol.OpDone {
				select {
				case res.done <- resp:
				default:
				}
			}
		}
	}()

	// The command consumes stdin and writes a derived value, never echoing it
	// back through the command text.
	cmd := "wc -c"
	if err := sess.ExecWith(1, cmd, ExecOptions{Stdin: []byte(secret)}); err != nil {
		t.Fatalf("exec with stdin: %v", err)
	}
	c.ExecCommandRedacted(sess, 1, cmd, protocol.NewEncoder(srv), false, 10*time.Second, RedactOptions{})

	done := waitDone(t, res, 8*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("expected rc 0, got %v (err=%q)", done.RC, done.Error)
	}
	out, _ := readOutput(sess, 1, "stdout", 0, 0)
	if len(out) != 1 || strings.TrimSpace(out[0]) != fmt.Sprint(len(secret)) {
		t.Fatalf("command did not receive stdin: got %v, want byte count %d", out, len(secret))
	}

	// The payload must not survive anywhere on disk or in the PTY transcript.
	cmdDir := filepath.Join(sess.Dir, "cmd.1")
	for _, p := range []string{
		filepath.Join(cmdDir, "cmdline"),
		filepath.Join(sess.Dir, "cmd.1.stdin"),
		filepath.Join(sess.Dir, "cmd.1.pending"),
		filepath.Join(sess.Dir, "session.log"),
	} {
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), secret) {
			t.Errorf("stdin payload leaked into %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(sess.Dir, "cmd.1.stdin")); !os.IsNotExist(err) {
		t.Errorf("stdin file was not unlinked: %v", err)
	}
	for _, line := range sess.Peek(200) {
		if strings.Contains(line, secret) {
			t.Errorf("stdin payload leaked into the PTY buffer: %q", line)
		}
	}
}

// readRecord returns one stream of a command's record, whole.
func readRecord(t *testing.T, sess *Session, seq int, stream string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sess.Dir, fmt.Sprintf("cmd.%d", seq), stream))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read cmd.%d/%s: %v", seq, stream, err)
	}
	return string(b)
}

// held returns a shell command that runs until release is called (which the
// test's cleanup also does). It stands in for "sleep N" wherever a command
// has to still be running when the test looks: a sleep is a guess at how
// long the looking takes, and on a loaded machine it can end first.
func held(t *testing.T) (cmd string, release func()) {
	t.Helper()
	gate := filepath.Join(testenv.ShortDir(t), "release") // short: the command stays one unclipped line
	release = func() { os.WriteFile(gate, nil, 0o600) }
	t.Cleanup(release)
	return "until [ -e " + shellQuote(gate) + " ]; do sleep 0.05; done", release
}

// started waits until the wrapper has begun running seq: it makes the
// record directory before anything else.
func started(t *testing.T, sess *Session, seq int) {
	t.Helper()
	eventually(t, 10*time.Second, fmt.Sprintf("seq %d has started", seq), func() bool {
		_, err := os.Stat(filepath.Join(sess.Dir, fmt.Sprintf("cmd.%d", seq)))
		return err == nil
	})
}

// eventually polls cond until it holds or the time is up.
func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
