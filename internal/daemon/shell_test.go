package daemon

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// Shell death is the shell process exiting — nothing else. A live shell reads
// as running; one killed from outside reads as dead promptly.
func TestShellRunningTracksTheProcessNotProc(t *testing.T) {
	_, sess := newTestController(t)
	if !sess.shellRunning() {
		t.Fatal("fresh shell should be running")
	}
	osguard.Signal(sess.PID(), syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for sess.shellRunning() {
		if time.Now().After(deadline) {
			t.Fatal("killed shell still reads as running")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A deadline's foreground group can hold a process whose parent is gone:
// here a subshell that ignores SIGTERM and outlives the sh that started it,
// as a process does when the SIGTERM reaches it between its fork and its
// exec. The SIGTERM ends the sh, the orphan stays in the group, and the
// SIGKILL after the grace ends it; the record says it had to be killed
// (137). The orphan is in the session shell's
// session, which is how a test binary's guard knows it as the run's: no
// refusal is recorded on the way, and nothing is left running.
func TestDeadlineEndsAnOrphanThatIgnoredSIGTERM(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	sess.killGrace = 300 * time.Millisecond
	before := len(osguard.Violations())

	res := runCmd(t, c, sess, 1, `sh -c '(trap "" TERM; exec sleep 30) & echo $!; wait'`, false, 3*time.Second)
	done := waitDone(t, res, 20*time.Second)
	if !done.TimedOut || done.RC == nil || *done.RC != 137 {
		t.Fatalf("want 137 (a process had to be killed) with timed_out: %+v", done)
	}
	orphan, err := strconv.Atoi(strings.TrimSpace(readRecord(t, sess, 1, "stdout")))
	if err != nil {
		t.Fatalf("the command did not print the subshell's pid: %v", err)
	}
	eventually(t, 5*time.Second, "the orphan that ignored SIGTERM is ended by the SIGKILL", func() bool { return !pidAlive(orphan) })
	if v := osguard.Violations(); len(v) != before {
		t.Errorf("the deadline's signals were refused: %v", v[before:])
	}
}
