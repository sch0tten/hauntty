package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A deadline on a shell builtin is cleared by interrupting the shell, which
// ends the wrapper function wherever it is. The shell must come back on its
// terminal: the record of the interrupted command holds what that command
// wrote and nothing after, and the terminal shows the commands that follow.
func TestInterruptedCommandLeavesTheShellOnItsTerminal(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	res := runCmd(t, c, sess, 1, "echo only-line; read answer", false, 2*time.Second)
	done := waitDone(t, res, 15*time.Second)
	if !done.TimedOut {
		t.Fatalf("the read should run into its deadline: %+v", done)
	}
	if done.StdoutLines != 1 || done.StderrLines != 0 {
		t.Errorf("the result counts lines the command did not write: stdout_lines=%d stderr_lines=%d", done.StdoutLines, done.StderrLines)
	}

	for seq, word := range map[int]string{2: "next-two", 3: "next-three"} {
		r := runCmd(t, c, sess, seq, "echo "+word, false, 10*time.Second)
		if d := waitDone(t, r, 10*time.Second); d.RC == nil || *d.RC != 0 {
			t.Fatalf("seq %d after the interrupt: %+v", seq, d)
		}
		if got := readRecord(t, sess, seq, "stdout"); got != word+"\n" {
			t.Errorf("cmd.%d/stdout = %q", seq, got)
		}
	}

	if got := readRecord(t, sess, 1, "stdout"); got != "only-line\n" {
		t.Errorf("later commands were written into the interrupted command's record: cmd.1/stdout = %q", got)
	}
	if got := readRecord(t, sess, 1, "stderr"); got != "" {
		t.Errorf("the shell's prompt or echo reached the interrupted command's record: cmd.1/stderr = %q", got)
	}
	eventually(t, 10*time.Second, "the terminal shows the commands after the interrupt", func() bool {
		screen := strings.Join(sess.Peek(100), "\n")
		return strings.Contains(screen, "next-two") && strings.Contains(screen, "next-three")
	})
}

// The stdin payload belongs to one command. After that command was cut
// short, no descriptor of the shell may still hold it for a later command
// (or any process that command starts) to read.
func TestStdinPayloadDoesNotOutliveItsCommand(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	const payload = "payload-for-one-command-only"

	res := runCmdWith(t, c, sess, 1, "read answer </dev/tty", ExecOptions{Stdin: []byte(payload + "\n")}, RedactOptions{}, false, 2*time.Second)
	if done := waitDone(t, res, 15*time.Second); !done.TimedOut {
		t.Fatalf("the read should run into its deadline: %+v", done)
	}
	if _, err := os.Stat(filepath.Join(sess.Dir, "cmd.1.stdin")); !os.IsNotExist(err) {
		t.Errorf("the payload file is still on disk: %v", err)
	}

	// Every descriptor the next command inherits, read to its end.
	// (terminals are skipped: reading one would wait for a key).
	probe := `for fd in /dev/fd/*; do n=${fd##*/}; if [ "$n" -gt 2 ] 2>/dev/null && ! [ -t "$n" ]; then cat <&"$n" 2>/dev/null; fi; done; echo probed`
	r := runCmd(t, c, sess, 2, probe, false, 10*time.Second)
	waitDone(t, r, 10*time.Second)
	out := readRecord(t, sess, 2, "stdout")
	if strings.Contains(out, payload) {
		t.Errorf("a later command read the earlier command's stdin payload: %q", out)
	}
	if !strings.Contains(out, "probed") {
		t.Fatalf("the probe did not run: %q (stderr %q)", out, readRecord(t, sess, 2, "stderr"))
	}
}

// `return` in an inline command ends the command with that status. It must
// not end the wrapper, which would leave the command without an exit code
// until its deadline.
func TestReturnInACommandIsItsExitCode(t *testing.T) {
	c, sess := newTestController(t)
	res := runCmd(t, c, sess, 1, "echo before; return 7; echo after", false, 30*time.Second)
	done := waitDone(t, res, 5*time.Second)
	if done.RC == nil || *done.RC != 7 || done.TimedOut {
		t.Fatalf("want rc 7 from the return, got %+v", done)
	}
	if got := readRecord(t, sess, 1, "stdout"); got != "before\n" {
		t.Errorf("cmd.1/stdout = %q", got)
	}
}

// An inline command's variables are the session's. The wrapper's own names
// must not capture an assignment to a common name and drop it on return.
func TestWrapperDoesNotCaptureTheCommandsVariables(t *testing.T) {
	c, sess := newTestController(t)
	set := "rc=41; cmd=mine; seq=9; mode=m; quiet=no; pending=p; cmd_dir=/nowhere; stdin_file=s; has_stdin=h; withdrawn=w"
	if d := waitDone(t, runCmd(t, c, sess, 1, set, false, 10*time.Second), 5*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("assignments: %+v", d)
	}
	show := `echo "$rc $cmd $seq $mode $quiet $pending $cmd_dir $stdin_file $has_stdin $withdrawn"`
	if d := waitDone(t, runCmd(t, c, sess, 2, show, false, 10*time.Second), 5*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("echo: %+v", d)
	}
	if got, want := readRecord(t, sess, 2, "stdout"), "41 mine 9 m no p /nowhere s h w\n"; got != want {
		t.Errorf("variables set by one command, read by the next:\n got %q\nwant %q", got, want)
	}
}

// A background job keeps the record's descriptor after its command ended.
// What it writes later must land at the end of the record, also when the
// record was rewritten in between (masking makes it shorter or longer).
func TestBackgroundJobAppendsToARewrittenRecord(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	const secret = "s3cr3t-value-0123456789"
	cmd := "echo " + secret + "; ( sleep 2; echo late-line ) &"
	res := runCmdWith(t, c, sess, 1, cmd, ExecOptions{Quiet: true}, RedactOptions{Secrets: []string{secret}}, false, 10*time.Second)
	done := waitDone(t, res, 8*time.Second)
	if done.Redactions != 1 {
		t.Fatalf("the secret should have been masked once: %+v", done)
	}
	if got := readRecord(t, sess, 1, "stdout"); got != redactedMark+"\n" {
		t.Fatalf("record after masking: %q", got)
	}
	eventually(t, 8*time.Second, "the background job's line arrives in the record", func() bool {
		return strings.Contains(readRecord(t, sess, 1, "stdout"), "late-line")
	})
	if got, want := readRecord(t, sess, 1, "stdout"), redactedMark+"\nlate-line\n"; got != want {
		t.Errorf("record after the background job wrote:\n got %q\nwant %q", got, want)
	}
}

// descriptorScript opens, writes and closes each descriptor on a file of its
// own under dir, between two lines on stdout and before one on stderr.
func descriptorScript(dir string, fds []int) string {
	script := "echo first\n"
	for _, fd := range fds {
		script += fmt.Sprintf("exec %d>%s/fd%d.txt\necho via-fd%d >&%d\nexec %d>&-\n", fd, dir, fd, fd, fd, fd)
	}
	return script + "echo second\necho to-stderr >&2\n"
}

// TestScriptDescriptorsDoNotCorruptCapture: scripts open descriptors of
// their own, fd 3 most often. The wrapper keeps nothing on a descriptor
// below 10 while a command runs, so a script that uses 3 to 9 neither
// redirects the capture nor leaks the wrapper's bookkeeping into it.
func TestScriptDescriptorsDoNotCorruptCapture(t *testing.T) {
	c, sess := newTestController(t)
	tmp := t.TempDir()
	fds := []int{3, 4, 5, 6, 7, 8, 9}
	script := descriptorScript(tmp, fds)

	for seq, mode := range map[int]ExecOptions{1: {}, 2: {Subshell: true}} {
		res := runCmdWith(t, c, sess, seq, script, mode, RedactOptions{}, false, 10*time.Second)
		done := waitDone(t, res, 8*time.Second)
		if done.RC == nil || *done.RC != 0 {
			t.Fatalf("seq %d: expected rc 0, got %v (err=%q)", seq, done.RC, done.Error)
		}
		if got := readRecord(t, sess, seq, "stdout"); got != "first\nsecond\n" {
			t.Errorf("seq %d: the script's descriptors corrupted the capture: stdout = %q", seq, got)
		}
		// Mode 2 runs in a subshell, a job of its own: on a loaded macOS
		// host bash can add its job-control notice (jobnotice_test.go).
		if got, _ := ownLines(strings.Split(strings.TrimSuffix(readRecord(t, sess, seq, "stderr"), "\n"), "\n")); len(got) != 1 || got[0] != "to-stderr" {
			t.Errorf("seq %d: stderr = %q", seq, readRecord(t, sess, seq, "stderr"))
		}
	}
	for _, fd := range fds {
		b, _ := os.ReadFile(filepath.Join(tmp, fmt.Sprintf("fd%d.txt", fd)))
		if string(b) != fmt.Sprintf("via-fd%d\n", fd) {
			t.Errorf("fd %d did not reach the script's own file: %q", fd, b)
		}
	}
}

// Descriptors from 10 up are where bash parks the ones it redirects for a
// command (its manual warns scripts off them). A script that opens and
// closes them inline can therefore take away what bash needs to restore the
// shell's own stdout and stderr. The session must survive that: the output
// of the script is captured, the shell is on its terminal again for the next
// command, and the terminal copy does not feed the record into itself.
func TestScriptClosingTheShellsSavedDescriptorsLeavesTheSessionUsable(t *testing.T) {
	c, sess := newTestController(t)
	script := descriptorScript(t.TempDir(), []int{10, 11, 12, 13})

	done := waitDone(t, runCmd(t, c, sess, 1, script, false, 20*time.Second), 10*time.Second)
	if done.RC == nil || done.TimedOut {
		t.Fatalf("the script did not end by itself: %+v", done)
	}
	if got := readRecord(t, sess, 1, "stdout"); got != "first\nsecond\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := readRecord(t, sess, 1, "stderr"); !strings.HasPrefix(got, "to-stderr\n") {
		t.Errorf("stderr = %q", got)
	}

	after := waitDone(t, runCmd(t, c, sess, 2, "echo still-captured", false, 10*time.Second), 8*time.Second)
	if after.RC == nil || *after.RC != 0 || readRecord(t, sess, 2, "stdout") != "still-captured\n" {
		t.Errorf("the command after the script is not captured: %+v", after)
	}
	if got := readRecord(t, sess, 1, "stdout"); got != "first\nsecond\n" {
		t.Errorf("the script's record grew after the script ended: %q", got)
	}
	eventually(t, 10*time.Second, "the terminal shows the command after the script", func() bool {
		return strings.Contains(strings.Join(sess.Peek(100), "\n"), "still-captured")
	})
}
