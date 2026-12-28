package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// A deadline ends the command line, not only the process that held the
// foreground when it passed: nothing after the stopped statement runs, the
// record says the command was stopped (143 when SIGTERM ended what ran, 137
// when something had to be killed, 130 when nothing but the shell itself was
// running), and the session goes on in the same shell. Each command marks
// with a file whatever would run after the deadline; the file must never
// appear.

// lineCase is one form of command line with the exit code its stop records.
type lineCase struct {
	name string
	// cmd is the command; {M} is replaced by the quoted path of the marker
	// file that only a statement after the deadline would create.
	cmd string
	sub bool // run it as `--script` does: in a subshell
	rc  int
}

var lineCases = []lineCase{
	{name: "list", cmd: `sleep 30; touch {M}`, rc: 143},
	{name: "and", cmd: `sleep 30 && touch {M}`, rc: 143},
	{name: "or", cmd: `false || sleep 30 || touch {M}`, rc: 143},
	{name: "pipeline", cmd: `sleep 30 | cat; touch {M}`, rc: 143},
	{name: "pipeline into a loop", cmd: `(sleep 30; echo a) | while read -r l; do touch {M}.$l; done; touch {M}`, rc: 143},
	{name: "for loop", cmd: `for i in 1 2 3; do sleep 30; done; touch {M}`, rc: 143},
	{name: "while loop", cmd: `while :; do sleep 30; touch {M}; done`, rc: 143},
	{name: "function", cmd: `f() { sleep 30; touch {M}; }; f; touch {M}.2`, rc: 143},
	{name: "subshell", cmd: `( sleep 30; touch {M} ); touch {M}.2`, rc: 143},
	{name: "subshell that traps SIGTERM", cmd: `( trap 'echo caught' TERM; sleep 30; touch {M} ); touch {M}.2`, rc: 143},
	{name: "command substitution", cmd: `x=$(sleep 30); touch {M}`, rc: 143},
	{name: "here-document", cmd: "cat <<'EOF'\nline one\nEOF\nsleep 30\ntouch {M}", rc: 143},
	{name: "loop over a here-document", cmd: "while read -r w; do sleep 30; touch {M}.$w; done <<'EOF'\na\nb\nEOF\ntouch {M}", rc: 143},
	{name: "shell ignores SIGTERM", cmd: `trap '' TERM; sleep 30; touch {M}`, rc: 137},
	{name: "program ignores SIGTERM", cmd: `sh -c 'trap "" TERM; sleep 30'; touch {M}`, rc: 137},
	{name: "builtin waiting on the terminal", cmd: `read -r answer; touch {M}`, rc: 130},
	{name: "builtin loop", cmd: `while :; do :; done; touch {M}`, rc: 130},
	{name: "script in a subshell", cmd: "sleep 30\ntouch {M}", sub: true, rc: 143},
	{name: "script in a subshell that traps SIGTERM", cmd: "trap 'echo caught' TERM\nsleep 30\ntouch {M}", sub: true, rc: 143},
	{name: "script in a subshell, builtin loop", cmd: "while :; do :; done\ntouch {M}", sub: true, rc: 137},
	{name: "inline script", cmd: "cd /\nsleep 30\ntouch {M}", rc: 143},
}

// markerAt is the marker path a case's command names, quoted for the shell.
func markerAt(t *testing.T) (path string, expand func(string) string) {
	t.Helper()
	path = filepath.Join(testenv.ShortDir(t), "after")
	return path, func(cmd string) string { return strings.ReplaceAll(cmd, "{M}", shellQuote(path)) }
}

// noneAfter fails when anything the command line marks as "ran after the
// deadline" exists. It looks again a moment later: a statement released by
// the stop would run within milliseconds.
func noneAfter(t *testing.T, marker string) {
	t.Helper()
	time.Sleep(700 * time.Millisecond)
	found, _ := filepath.Glob(marker + "*")
	if len(found) > 0 {
		t.Errorf("statements after the deadline ran: %v", found)
	}
}

func TestDeadlineEndsTheCommandLine(t *testing.T) {
	for _, tc := range lineCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, sess := newTestController(t)
			sess.killGrace = 500 * time.Millisecond
			shell := sess.PID()
			marker, expand := markerAt(t)

			res := runCmdWith(t, c, sess, 1, expand(tc.cmd), ExecOptions{Subshell: tc.sub}, RedactOptions{}, false, 2*time.Second)
			done := waitDone(t, res, 30*time.Second)
			if !done.TimedOut || done.RC == nil || *done.RC != tc.rc {
				t.Fatalf("want timed_out with rc %d: rc=%s timed_out=%v error=%q", tc.rc, rcText(done.RC), done.TimedOut, done.Error)
			}
			if !strings.Contains(done.Error, "hard timeout") || !strings.Contains(done.Error, "the rest of the command line was not run") {
				t.Errorf("the result does not say the line was stopped: %q", done.Error)
			}
			noneAfter(t, marker)
			wantRecorded(t, c, sess, 1, tc.rc, endedTimedOut)

			// The same shell answers the next command.
			next := waitDone(t, runCmd(t, c, sess, 2, `echo "$$"`, false, 10*time.Second), 15*time.Second)
			if next.RC == nil || *next.RC != 0 {
				t.Fatalf("the session does not run a command after the stop: %+v", next)
			}
			if out := strings.TrimSpace(readRecord(t, sess, 2, "stdout")); out != strconv.Itoa(shell) {
				t.Errorf("the next command ran in shell %q, want the same shell %d", out, shell)
			}
			noneAfter(t, marker)
		})
	}
}

// What the stopped line changed in the session shell before the deadline
// stays (it ran in the session shell, as any inline command does), and the
// result reports the directory the shell is in, not the one it was in before.
func TestDeadlineKeepsTheSessionState(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	dir := testenv.ShortDir(t)
	marker, expand := markerAt(t)

	res := runCmd(t, c, sess, 1, expand(`cd `+shellQuote(dir)+` && export KEPT=kept-9164; sleep 30; export KEPT=after; touch {M}`), false, 2*time.Second)
	done := waitDone(t, res, 30*time.Second)
	if !done.TimedOut || done.RC == nil || *done.RC != 143 {
		t.Fatalf("want rc 143 with timed_out: %+v", done)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if done.CWD != dir && done.CWD != real {
		t.Errorf("result cwd %q, want the directory the shell is in, %q", done.CWD, dir)
	}
	noneAfter(t, marker)

	next := waitDone(t, runCmd(t, c, sess, 2, `echo "$PWD [${KEPT-}]"`, false, 10*time.Second), 15*time.Second)
	if next.RC == nil || *next.RC != 0 {
		t.Fatalf("next command: %+v", next)
	}
	got := strings.TrimSpace(readRecord(t, sess, 2, "stdout"))
	if got != dir+" [kept-9164]" && got != real+" [kept-9164]" {
		t.Errorf("session state after the stop: %q, want %q", got, dir+" [kept-9164]")
	}
}

// A job the line put in the background before the deadline is not stopped:
// it has a process group of its own, out of the command's foreground, and
// the result names it so the caller can wait on it or end it.
func TestDeadlineLeavesBackgroundJobsAndNamesThem(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	marker, expand := markerAt(t)

	res := runCmd(t, c, sess, 1, expand(`sleep 60 & echo $!; sleep 30; touch {M}`), false, 2*time.Second)
	done := waitDone(t, res, 30*time.Second)
	if !done.TimedOut || done.RC == nil || *done.RC != 143 {
		t.Fatalf("want rc 143 with timed_out: %+v", done)
	}
	bg, err := strconv.Atoi(strings.TrimSpace(readRecord(t, sess, 1, "stdout")))
	if err != nil {
		t.Fatalf("the command did not print its job's pid: %v", err)
	}
	t.Cleanup(func() { osguard.Signal(bg, syscall.SIGKILL) })
	if !pidAlive(bg) {
		t.Errorf("the background job %d was stopped with the line", bg)
	}
	named := false
	for _, p := range done.BackgroundPIDs {
		named = named || p == bg
	}
	if !named {
		t.Errorf("background_pids %v does not name the job %d", done.BackgroundPIDs, bg)
	}
	noneAfter(t, marker)
}

// A line that set its own trap on SIGINT in the session shell takes over
// what an interrupt does there: bash runs the trap and goes on. The result
// must then not say the line was stopped. It says the statements after it
// ran after the deadline.
func TestDeadlineOnALineThatTrapsSIGINTSaysItWentOn(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	marker, expand := markerAt(t)

	res := runCmd(t, c, sess, 1, expand(`trap 'echo got-int' INT; sleep 30; touch {M}`), false, 2*time.Second)
	done := waitDone(t, res, 30*time.Second)
	if !done.TimedOut {
		t.Fatalf("want timed_out: %+v", done)
	}
	if strings.Contains(done.Error, "was not run") || !strings.Contains(done.Error, "went on with the rest of the command line") {
		t.Errorf("the result must say the line went on: %q", done.Error)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the statement after the stopped one did not run, yet the result says it did: %v", err)
	}
	next := waitDone(t, runCmd(t, c, sess, 2, `trap - INT; echo ok`, false, 10*time.Second), 15*time.Second)
	if next.RC == nil || *next.RC != 0 {
		t.Fatalf("the session is not usable afterwards: %+v", next)
	}
}

// When such a line goes on with something long, the daemon cannot end it
// in that shell: it replaces the shell, and says so.
func TestDeadlineReplacesAShellThatWillNotStop(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	marker, expand := markerAt(t)
	shell := sess.PID()

	res := runCmd(t, c, sess, 1, expand(`trap ':' INT; sleep 30; sleep 30; touch {M}`), false, 2*time.Second)
	done := waitDone(t, res, 40*time.Second)
	if !done.TimedOut || done.RC == nil || *done.RC != -1 {
		t.Fatalf("want rc -1 with timed_out: %+v", done)
	}
	if !strings.Contains(done.Error, "replaced") {
		t.Errorf("the result does not say the shell was replaced: %q", done.Error)
	}
	noneAfter(t, marker)
	next := waitDone(t, runCmd(t, c, sess, 2, `echo "$$"`, false, 10*time.Second), 15*time.Second)
	if next.RC == nil || *next.RC != 0 {
		t.Fatalf("the session is not usable after the replacement: %+v", next)
	}
	if out := strings.TrimSpace(readRecord(t, sess, 2, "stdout")); out == strconv.Itoa(shell) {
		t.Errorf("the shell that would not stop is still the session's shell")
	}
}

// A script run in a subshell is the whole line: when the subshell is ended,
// nothing of it goes on, even where the session shell itself traps SIGINT
// (set by an earlier inline command).
func TestDeadlineOnAScriptIgnoresTheSessionShellsTrap(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	marker, expand := markerAt(t)
	if d := waitDone(t, runCmd(t, c, sess, 1, `trap 'echo got-int' INT`, false, 10*time.Second), 15*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("setting the trap: %+v", d)
	}
	res := runCmdWith(t, c, sess, 2, expand("sleep 30\ntouch {M}"), ExecOptions{Subshell: true}, RedactOptions{}, false, 2*time.Second)
	done := waitDone(t, res, 30*time.Second)
	if !done.TimedOut || done.RC == nil || *done.RC != 143 {
		t.Fatalf("want rc 143 with timed_out: %+v", done)
	}
	if !strings.Contains(done.Error, "the rest of the command line was not run") {
		t.Errorf("the result does not say the line was stopped: %q", done.Error)
	}
	noneAfter(t, marker)
}

// A command queued behind the stopped one still runs, in its turn: the stop
// interrupts the session shell without flushing what waits in its terminal.
func TestDeadlineKeepsTheCommandQueuedBehind(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	marker, expand := markerAt(t)
	first := runCmd(t, c, sess, 1, expand(`sleep 30; touch {M}`), false, 2*time.Second)
	started(t, sess, 1)
	queued := runCmd(t, c, sess, 2, `echo queued-ran`, false, 30*time.Second)

	if d := waitDone(t, first, 30*time.Second); !d.TimedOut || d.RC == nil || *d.RC != 143 {
		t.Fatalf("first: %+v", d)
	}
	q := waitDone(t, queued, 30*time.Second)
	if q.RC == nil || *q.RC != 0 || q.TimedOut {
		t.Fatalf("the queued command did not run in its turn: %+v", q)
	}
	if out := strings.TrimSpace(readRecord(t, sess, 2, "stdout")); out != "queued-ran" {
		t.Errorf("queued command output %q", out)
	}
	noneAfter(t, marker)
}

// The wire result of a stop carries the stop's exit code and says how the
// line ended, in the same words as the corpus line's `ended`.
func TestDeadlineResultOnTheWire(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	res := runCmd(t, c, sess, 1, `sleep 30; echo after-deadline`, false, 2*time.Second)
	done := waitDone(t, res, 30*time.Second)
	if done.Op != protocol.OpDone || !done.TimedOut || done.RC == nil || *done.RC != 143 || done.StdoutLines != 0 {
		t.Fatalf("done = %+v", done)
	}
	if out := readRecord(t, sess, 1, "stdout"); out != "" {
		t.Errorf("recorded stdout %q: a statement after the deadline wrote to the record", out)
	}
	if e := corpusOf(t, c, sess.SID, 1); len(e) != 1 || e[0].Ended != string(endedTimedOut) || e[0].RC != 143 {
		t.Errorf("corpus: %+v", e)
	}
}

// rcText is an exit code of a result as a test message shows it.
func rcText(rc *int) string {
	if rc == nil {
		return "none"
	}
	return strconv.Itoa(*rc)
}
