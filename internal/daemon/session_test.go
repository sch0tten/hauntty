package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The command table holds commands in flight, not the session's history.
func TestCommandTableDoesNotGrowWithHistory(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	const n = 25
	for seq := 1; seq <= n; seq++ {
		res := runCmd(t, c, sess, seq, fmt.Sprintf("echo %d", seq), false, 10*time.Second)
		if d := waitDone(t, res, 10*time.Second); d.RC == nil || *d.RC != 0 {
			t.Fatalf("seq %d: %+v", seq, d)
		}
	}
	if got := sess.tableSize(); got != 0 {
		t.Errorf("%d commands ended, the table still holds %d entries", n, got)
	}
	if line, at := sess.lastCommand(); line != fmt.Sprintf("echo %d", n) || at.IsZero() {
		t.Errorf("lastCommand after pruning = %q, %v", line, at)
	}
	if seq, _ := sess.RunningBefore(); seq != 0 {
		t.Errorf("an idle session reports seq %d running", seq)
	}
}

// A command that could not be sent to the shell must leave no trace: an
// entry that never ends would make the session refuse every later exec as
// busy, and a stdin payload left on disk may be a secret.
func TestFailedStartLeavesTheSessionUsable(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)

	// The pending file cannot be written: its name is taken by a directory.
	blocker := filepath.Join(sess.Dir, "cmd.1.pending")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	err := sess.ExecWith(1, "echo never", ExecOptions{Stdin: []byte("a-secret-payload")})
	if err == nil {
		t.Fatal("ExecWith reported success although the command file could not be written")
	}
	if got := sess.tableSize(); got != 0 {
		t.Errorf("the failed command is still in the table (%d entries)", got)
	}
	if seq, _ := sess.RunningBefore(); seq != 0 {
		t.Errorf("the session reports seq %d running after a failed start", seq)
	}
	if _, serr := os.Stat(filepath.Join(sess.Dir, "cmd.1.stdin")); !os.IsNotExist(serr) {
		t.Errorf("the stdin payload of the failed command is still on disk: %v", serr)
	}
	if line, _ := sess.lastCommand(); line != "" {
		t.Errorf("a command that never started is listed as the last command: %q", line)
	}

	// It runs until it has been sampled: a command counted as queued behind
	// the failed one would never get a status.
	cmd, release := held(t)
	res := runCmd(t, c, sess, 2, cmd+"; echo usable", false, 30*time.Second)
	eventually(t, 10*time.Second, "a status for the command after a failed start (none means it counted as queued)", func() bool {
		for _, r := range res.all() {
			if r.Op == protocol.OpStatus {
				return true
			}
		}
		return false
	})
	release()
	done := waitDone(t, res, 10*time.Second)
	if done.RC == nil || *done.RC != 0 {
		t.Fatalf("the session is not usable after a failed start: %+v", done)
	}
}

// A session ID is claimed by creating its directory. An ID whose directory
// exists, from a running session or an earlier one, is not reused.
func TestClaimSessionDirSkipsATakenID(t *testing.T) {
	base := t.TempDir()
	taken := filepath.Join(base, "aaaaaaaa")
	if err := os.Mkdir(taken, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(taken, "session.log")
	if err := os.WriteFile(marker, []byte("an earlier session's history"), 0o600); err != nil {
		t.Fatal(err)
	}

	ids := []string{"aaaaaaaa", "aaaaaaaa", "bbbbbbbb"}
	next := func() string { id := ids[0]; ids = ids[1:]; return id }
	sid, dir, err := claimSessionDir(base, next)
	if err != nil || sid != "bbbbbbbb" || dir != filepath.Join(base, "bbbbbbbb") {
		t.Fatalf("claimSessionDir = %q, %q, %v; want the first free ID", sid, dir, err)
	}
	if b, _ := os.ReadFile(marker); string(b) != "an earlier session's history" {
		t.Errorf("the taken ID's directory was touched: %q", b)
	}

	if _, _, err := claimSessionDir(base, func() string { return "aaaaaaaa" }); err == nil {
		t.Error("a generator that only returns a taken ID must end in an error, not in that ID")
	}
}

// Every validator of a session ID expects eight lowercase hex digits.
func TestGenerateSIDShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		sid := generateSID()
		if !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(sid) {
			t.Fatalf("generateSID() = %q", sid)
		}
		seen[sid] = true
	}
	if len(seen) < 60 {
		t.Errorf("64 IDs, only %d distinct", len(seen))
	}
}
