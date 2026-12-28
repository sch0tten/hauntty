package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// blockUntil is a shell loop that returns once the file at path exists:
// the test releases a command by creating it.
func blockUntil(path string) string {
	return "while [ ! -e " + shellQuote(path) + " ]; do sleep 0.05; done"
}

// release creates the file a blockUntil loop waits for.
func release(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitPeek returns peek's lines once cond holds for them, and fails the
// test if it does not within 10 s.
func waitPeek(t *testing.T, sess *Session, n int, what string, cond func([]string) bool) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		lines := sess.Peek(n)
		if cond(lines) {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("peek never showed %s; last:\n%s", what, strings.Join(lines, "\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func hasLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

// While a command runs, its output is in its record and not yet on the
// terminal. Peek shows it, attributed: stdout, stderr, and a prompt the
// command printed without a newline. The terminal part does not show it
// as well. After the command ends, peek is the terminal, which then holds
// the output, as before.
func TestPeekShowsTheRunningCommandsRecord(t *testing.T) {
	c, sess := newTestController(t)
	rel := filepath.Join(t.TempDir(), "release")
	cmd := "echo out-LIVE; echo err-LIVE >&2; printf 'Continue? [y/N] '; " + blockUntil(rel) + "; echo after-release"
	res := runCmd(t, c, sess, 1, cmd, false, 60*time.Second)

	head := "--- seq 1 is running: its output so far, from its record (the terminal shows it when the command ends) ---"
	want := []string{head, "[stdout] out-LIVE", "[stdout] Continue? [y/N] ", "[stderr] err-LIVE"}
	lines := waitPeek(t, sess, 20, "the running command's output", func(l []string) bool {
		for _, w := range want {
			if !hasLine(l, w) {
				return false
			}
		}
		return true
	})
	// In this order, and after the terminal's lines.
	at := -1
	for _, w := range want {
		i := indexOf(lines, w)
		if i <= at {
			t.Fatalf("%q out of order in:\n%s", w, strings.Join(lines, "\n"))
		}
		at = i
	}
	for _, l := range lines[:indexOf(lines, head)] {
		if strings.Contains(l, "out-LIVE") || strings.Contains(l, "err-LIVE") {
			t.Errorf("the terminal part shows the record too: %q", l)
		}
	}
	var frame bytes.Buffer
	(&Daemon{}).handlePeek(protocol.NewEncoder(&frame), sess, &protocol.Request{Op: protocol.OpPeek, Lines: 20})
	var resp protocol.Response
	if err := protocol.NewDecoder(&frame).Decode(&resp); err != nil || resp.Op != protocol.OpScreen || resp.Seq != 1 || !hasLine(resp.DataLines, "[stderr] err-LIVE") {
		t.Fatalf("the peek op while seq 1 runs: %+v, %v", resp, err)
	}

	release(t, rel)
	if d := waitDone(t, res, 15*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("command failed: %+v", d)
	}
	lines = waitPeek(t, sess, 20, "the ended command's output on the terminal", func(l []string) bool {
		return hasLine(l, "Continue? [y/N] after-release") // the prompt's line, ended by the next echo
	})
	for _, l := range lines {
		if strings.HasPrefix(l, "[stdout] ") || strings.HasPrefix(l, "[stderr] ") || strings.HasPrefix(l, "--- seq ") {
			t.Errorf("peek after the command ended still shows its record: %q", l)
		}
	}
	for _, w := range []string{"out-LIVE", "err-LIVE"} {
		if !hasLine(lines, w) {
			t.Errorf("the terminal lacks %q after the command ended:\n%s", w, strings.Join(lines, "\n"))
		}
	}
	if lines[len(lines)-1] == "$ " {
		t.Errorf("an idle session's peek shows the shell's prompt line, which it did not before")
	}
	frame.Reset()
	(&Daemon{}).handlePeek(protocol.NewEncoder(&frame), sess, &protocol.Request{Op: protocol.OpPeek, Lines: 20})
	if !strings.HasPrefix(frame.String(), `{"op":"screen","lines":[`) {
		t.Errorf("an idle session's peek frame changed: %s", frame.String())
	}
}

// A program that asks on the terminal itself (sudo, ssh, passwd) ends no
// line before it is answered. While a command runs, peek shows the line the
// terminal has not ended, and says the record holds nothing yet.
func TestPeekShowsTheTerminalsUnendedLineWhileACommandRuns(t *testing.T) {
	c, sess := newTestController(t)
	rel := filepath.Join(t.TempDir(), "release")
	res := runCmd(t, c, sess, 1, "printf 'Password for ops: ' > /dev/tty; "+blockUntil(rel), false, 60*time.Second)
	lines := waitPeek(t, sess, 20, "the terminal's unended line", func(l []string) bool {
		return indexOf(l, "Password for ops: ") >= 0
	})
	tail := lines[indexOf(lines, "Password for ops: "):]
	if len(tail) != 2 || tail[1] != "--- seq 1 is running: no output yet (the terminal shows its output when the command ends) ---" {
		t.Errorf("after the terminal's line:\n%s", strings.Join(tail, "\n"))
	}
	release(t, rel)
	waitDone(t, res, 15*time.Second)
}

func indexOf(lines []string, want string) int {
	for i, l := range lines {
		if l == want {
			return i
		}
	}
	return -1
}

// A command whose output is masked when it ends shows none of it while it
// runs, although its record already holds the secret; peek says so. After
// it ends the record is masked and the terminal never received it.
func TestPeekWithholdsAMaskedRunningCommand(t *testing.T) {
	c, sess := newTestController(t)
	const secret = "peek-must-not-show-THIS-secret"
	rel := filepath.Join(t.TempDir(), "release")
	cmd := "cat; echo; echo masked-err >&2; " + blockUntil(rel)
	res := runCmdWith(t, c, sess, 1, cmd, ExecOptions{Stdin: []byte(secret + "\n"), Quiet: true},
		RedactOptions{Secrets: stdinSecrets([]byte(secret + "\n"))}, false, 60*time.Second)

	// The record holds the secret now: the test reads the file itself.
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(sess.Dir, "cmd.1", "stdout"))
		e, _ := os.ReadFile(filepath.Join(sess.Dir, "cmd.1", "stderr"))
		if bytes.Contains(b, []byte(secret)) && bytes.Contains(e, []byte("masked-err")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the command never wrote its record: %q %q", b, e)
		}
		time.Sleep(20 * time.Millisecond)
	}
	lines := sess.Peek(200)
	if !hasLine(lines, "--- seq 1 is running: its output is masked when it ends and is withheld until then ---") {
		t.Errorf("peek does not say the output is withheld:\n%s", strings.Join(lines, "\n"))
	}
	for _, l := range lines {
		if strings.Contains(l, secret) || strings.Contains(l, "masked-err") || strings.HasPrefix(l, "[std") {
			t.Errorf("peek shows the masked command's output while it runs: %q", l)
		}
	}

	release(t, rel)
	if d := waitDone(t, res, 15*time.Second); d.RC == nil || *d.RC != 0 || d.Redactions == 0 {
		t.Fatalf("command: %+v", d)
	}
	for _, l := range sess.Peek(200) {
		if strings.Contains(l, secret) || strings.Contains(l, "withheld") {
			t.Errorf("peek after the masked command ended: %q", l)
		}
	}
}

// What peek reads of a running record is bounded: n lines of each stream,
// at most peekTailBytes from the end of the file, each line at most
// peekLineMax bytes plus its note, and a line that is cut says so.
func TestPeekOfARunningRecordIsBounded(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	dir := t.TempDir()

	relMany := filepath.Join(dir, "release-many")
	res := runCmd(t, c, sess, 1, "seq 1 5000; "+blockUntil(relMany), false, 60*time.Second)
	want := []string{}
	for i := 4981; i <= 5000; i++ {
		want = append(want, fmt.Sprintf("[stdout] %d", i))
	}
	waitPeek(t, sess, 20, "the last 20 of 5000 lines", func(l []string) bool {
		got := []string{}
		for _, x := range l {
			if strings.HasPrefix(x, "[stdout] ") {
				got = append(got, x)
			}
		}
		return strings.Join(got, "\n") == strings.Join(want, "\n")
	})
	release(t, relMany)
	waitDone(t, res, 15*time.Second)

	relLong := filepath.Join(dir, "release-long")
	res = runCmd(t, c, sess, 2, "head -c 300000 /dev/zero | tr '\\0' a; "+blockUntil(relLong), false, 60*time.Second)
	// The whole line is in the record before peek is asked: a peek while
	// tr is still writing sees a shorter line, which is not cut.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if fi, err := os.Stat(filepath.Join(sess.Dir, "cmd.2", "stdout")); err == nil && fi.Size() == 300000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never wrote its 300000-byte line")
		}
		time.Sleep(20 * time.Millisecond)
	}
	lines := waitPeek(t, sess, 20, "the end of a 300000-byte line", func(l []string) bool {
		for _, x := range l {
			if strings.HasPrefix(x, "[stdout] ") && strings.HasSuffix(x, strings.Repeat("a", 100)) {
				return true
			}
		}
		return false
	})
	for _, x := range lines {
		if !strings.HasPrefix(x, "[stdout] ") {
			continue
		}
		if len(x) > peekLineMax+120 {
			t.Errorf("a record line of %d bytes, over %d and its note", len(x), peekLineMax)
		}
		if !strings.Contains(x, "of this line") || !strings.Contains(x, "not shown]") {
			t.Errorf("a cut line does not say so: %.120q", x)
		}
	}
	release(t, relLong)
	waitDone(t, res, 15*time.Second)
}

// fullTerminal is a session whose terminal holds as much as it can: 1000
// lines of maxPTYLine bytes, each byte one the frame writes as a six-byte
// escape, each line opened by its number.
func fullTerminal() *Session {
	sess := &Session{ptyBuf: newRingBuffer(1000)}
	for i := 0; i < 1000; i++ {
		head := fmt.Sprintf("line-%04d ", i)
		sess.ptyBuf.feed([]byte(head + strings.Repeat("<", maxPTYLine-len(head)) + "\n"))
	}
	return sess
}

// The most a peek can be asked for, 1000 terminal lines of 64 KiB that each
// weigh six times that in the frame, is answered in one frame the peer's
// decoder accepts: the newest lines, behind a line that says how many
// older ones are left out.
func TestPeekReplyAtItsLargestFitsInOneFrame(t *testing.T) {
	t.Parallel()
	sess := fullTerminal()
	var frame bytes.Buffer
	(&Daemon{}).handlePeek(protocol.NewEncoder(&frame), sess, &protocol.Request{Op: protocol.OpPeek, Lines: 1000})
	if frame.Len() > protocol.MaxFrameBytes {
		t.Fatalf("a peek frame of %d bytes, over the cap of %d", frame.Len(), protocol.MaxFrameBytes)
	}
	var resp protocol.Response
	if err := protocol.NewDecoder(&frame).Decode(&resp); err != nil {
		t.Fatalf("the peer cannot decode the reply: %v", err)
	}
	lines := resp.DataLines
	if len(lines) < 2 {
		t.Fatalf("%d lines", len(lines))
	}
	kept := len(lines) - 1
	if want := fmt.Sprintf("… [%d earlier lines of the terminal not shown: they are more than one peek reply carries]", 1000-kept); lines[0] != want {
		t.Errorf("first line %.120q, want %q", lines[0], want)
	}
	for i, l := range lines[1:] {
		if want := fmt.Sprintf("line-%04d ", 1000-kept+i); !strings.HasPrefix(l, want) || len(l) != maxPTYLine {
			t.Fatalf("kept line %d is %.20q (%d bytes), want the whole line %q", i, l, len(l), want)
		}
	}
	if used := linesWireLen(lines); used > peekReplyBytes {
		t.Errorf("the lines weigh %d, over the reply's %d", used, peekReplyBytes)
	}
	// The budget is used, not wasted: one more line would not have fitted.
	if used := linesWireLen(lines[1:]) + protocol.LineWireLen(lines[1]) + 1; used <= peekReplyBytes-clipNoteRoom {
		t.Errorf("only %d lines kept: another would have fitted (%d)", kept, used)
	}
}

// What fits is returned as it is; what does not loses its oldest lines,
// and a running command's record is never what is cut.
func TestCapTerminalLines(t *testing.T) {
	t.Parallel()
	lines := []string{}
	for i := 0; i < 10; i++ {
		lines = append(lines, fmt.Sprintf("%02d", i)+strings.Repeat("x", 98))
	}
	per := protocol.LineWireLen(lines[0]) + 1
	if got := capTerminalLines(lines, 10*per); strings.Join(got, "\n") != strings.Join(lines, "\n") {
		t.Errorf("lines within the budget changed: %q", got)
	}
	got := capTerminalLines(lines, clipNoteRoom+3*per)
	if len(got) != 4 || !strings.HasPrefix(got[0], "… [7 earlier lines") || got[1] != lines[7] || got[3] != lines[9] {
		t.Errorf("cut to 3: %q", got)
	}
	if got := capTerminalLines(lines, 0); len(got) != 1 || !strings.HasPrefix(got[0], "… [10 earlier lines") {
		t.Errorf("no room: %q", got)
	}

	sess := fullTerminal()
	sess.Dir = t.TempDir()
	sess.running = map[int]*commandState{3: {Seq: 3}}
	if err := os.MkdirAll(filepath.Join(sess.Dir, "cmd.3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.Dir, "cmd.3", "stdout"), []byte("working\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := sess.peek(1000)
	if v.seq != 3 || linesWireLen(v.lines) > peekReplyBytes {
		t.Fatalf("seq %d, %d bytes", v.seq, linesWireLen(v.lines))
	}
	if n := len(v.lines); v.lines[n-1] != "[stdout] working" || !strings.HasPrefix(v.lines[n-2], "--- seq 3 is running") || !strings.HasPrefix(v.lines[0], "… [") {
		t.Errorf("the record's part is not whole after a cut terminal: first %.60q, last %q", v.lines[0], v.lines[n-2:])
	}
}

// The tail reader on its own: the window, a line that began before it, a
// last line with no newline, carriage returns, a cut between characters,
// and a file that is not there.
func TestTailLines(t *testing.T) {
	dir := t.TempDir()
	write := func(content string) string {
		path := filepath.Join(dir, "stdout")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name, content  string
		n, window, max int
		want           []string
	}{
		{"whole", "a\nb\nc\n", 10, 100, 100, []string{"a", "b", "c"}},
		{"last n", "a\nb\nc\n", 2, 100, 100, []string{"b", "c"}},
		{"no newline at the end", "a\nprompt? ", 10, 100, 100, []string{"a", "prompt? "}},
		{"empty", "", 10, 100, 100, []string{}},
		{"window starts a line", "aaaa\nbb\ncc\n", 10, 6, 100, []string{"bb", "cc"}},
		{"window inside a line", "aaaa\nbb\ncc\n", 10, 8, 100, []string{"… [the start of this line is not shown] a", "bb", "cc"}},
		{"window on the newline that ends a line", "aaaa\nbb\ncc\n", 10, 7, 100, []string{"bb", "cc"}},
		{"carriage returns", "10%\r50%\r100%\r\n", 10, 100, 100, []string{"100%"}},
		{"long line", strings.Repeat("x", 50) + "END\n", 10, 100, 10, []string{"… [43 earlier bytes of this line not shown] xxxxxxxEND"}},
		{"cut between characters", "ééééé\n", 10, 100, 5, []string{"… [6 earlier bytes of this line not shown] éé"}},
		{"ANSI stripped", "\x1b[31mred\x1b[0m\n", 10, 100, 100, []string{"red"}},
		{"zero lines", "a\n", 0, 100, 100, []string{}},
	} {
		got, err := tailLines(write(tc.content), tc.n, tc.window, tc.max)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || got == nil {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got, err := tailLines(filepath.Join(dir, "absent"), 5, 100, 100); err != nil || len(got) != 0 {
		t.Errorf("a missing file: %q, %v", got, err)
	}
}
