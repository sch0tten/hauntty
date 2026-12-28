package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// onlySockets hands the cleanup exactly these paths for the length of the
// test, in place of everything in the socket directory.
func onlySockets(t *testing.T, socks ...string) {
	t.Helper()
	saved := localSockets
	localSockets = func() ([]string, error) { return socks, nil }
	t.Cleanup(func() { localSockets = saved })
}

// The cleanup decides by asking each socket a question and waiting for the
// answer. A daemon that answers keeps its socket; a forward that accepts the
// connection and says nothing (its far end is gone) is removed, with the
// cached ssh target of that session and only that one.
func TestCleanRemovesWhatDoesNotAnswerAndNothingElse(t *testing.T) {
	useStateDir(t)
	live := startScriptedDaemon(t, nil)
	deadForward := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		c.Close()
		return true
	})
	fileSID := testSID(t)
	file := protocol.SocketPath(fileSID)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(file) })
	rememberTarget(live.SID, "ops@node01.invalid")
	rememberTarget(deadForward.SID, "ops@node02.invalid")
	onlySockets(t, live.Sock, deadForward.Sock, file)

	var report bytes.Buffer
	alive, removed, err := reapSocketsTo(&report, true)
	if err != nil || alive != 1 || removed != 2 {
		t.Fatalf("alive=%d removed=%d err=%v, want 1 alive and 2 removed\n%s", alive, removed, err, report.String())
	}
	if _, err := os.Lstat(live.Sock); err != nil {
		t.Errorf("the socket of a daemon that answers was removed: %v", err)
	}
	for _, gone := range []string{deadForward.Sock, file} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	if strings.Contains(report.String(), live.SID) {
		t.Errorf("the live daemon is mentioned in the report of what was removed:\n%s", report.String())
	}
	if want := "removed stale socket: " + deadForward.SID + " (" + deadForward.Sock + ") (was ops@node02.invalid)\n"; !strings.Contains(report.String(), want) {
		t.Errorf("report does not say %q:\n%s", want, report.String())
	}
	if targetFor(live.SID) != "ops@node01.invalid" || targetFor(deadForward.SID) != "" {
		t.Errorf("target cache after the cleanup: live=%q dead=%q, want the live one kept and the dead one forgotten",
			targetFor(live.SID), targetFor(deadForward.SID))
	}
	if n := len(live.requests(protocol.OpList)); n != 1 {
		t.Errorf("the live daemon was asked %d times, want one list round trip", n)
	}
}

// The socket directory is shared with every account on the machine. A name
// that belongs to another account is not probed, not removed and not
// reported as cleaned up. The cleanup is handed "/" the way a listing of
// /tmp would hand it another user's socket: it is root's on every system,
// and nothing can remove it, so the test stays harmless on the day the
// cleanup is broken. (Skipped as root, when "/" is the caller's own.)
func TestCleanLeavesOtherAccountsEntriesAlone(t *testing.T) {
	const foreign = "/"
	li, err := os.Lstat(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := li.Sys().(*syscall.Stat_t); !ok || st.Uid == uint32(os.Geteuid()) {
		t.Skip("the root directory belongs to the account running the test")
	}
	useStateDir(t)
	onlySockets(t, foreign)
	var report bytes.Buffer
	alive, removed, err := reapSocketsTo(&report, true)
	if err != nil || alive != 0 || removed != 0 || report.Len() != 0 {
		t.Errorf("another account's entry: alive=%d removed=%d err=%v report=%q, want it skipped in silence", alive, removed, err, report.String())
	}
}

// A name of ours that leads to something that is not ours (a link to
// another account's file) is our own stale name: the name is removed, and
// what it pointed at is left exactly as it was.
func TestCleanRemovesOwnLinkWithoutFollowingIt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: every path is root's own")
	}
	const target = "/etc/hosts"
	before, err := os.ReadFile(target)
	if err != nil {
		t.Skip(err)
	}
	useStateDir(t)
	sid := testSID(t)
	link := protocol.SocketPath(sid)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(link) })
	onlySockets(t, link)
	var report bytes.Buffer
	if _, removed, err := reapSocketsTo(&report, false); err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("our own dangling name is still there: %v", err)
	}
	if after, err := os.ReadFile(target); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the file the link pointed at changed: %v", err)
	}
}

// What `clean` prints is the count of what it did.
func TestCleanCommandReport(t *testing.T) {
	useStateDir(t)
	onlySockets(t)
	if stdout, _, err := runCLI(t, "clean"); err != nil || stdout != "no sessions found\n" {
		t.Errorf("nothing to look at: %q, %v", stdout, err)
	}

	live := startScriptedDaemon(t, nil)
	onlySockets(t, live.Sock)
	if stdout, _, err := runCLI(t, "clean"); err != nil || stdout != "1 active session(s), nothing to clean\n" {
		t.Errorf("one live daemon: %q, %v", stdout, err)
	}

	sid := testSID(t)
	file := protocol.SocketPath(sid)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(file) })
	onlySockets(t, live.Sock, file)
	stdout, _, err := runCLI(t, "clean")
	if err != nil || !strings.HasSuffix(stdout, "removed 1 stale socket(s), 1 active session(s) remaining\n") || !strings.Contains(stdout, "removed stale socket: "+sid) {
		t.Errorf("one live, one stale: %q, %v", stdout, err)
	}
}

// The harness gate's records are files with a week's grace and no one to
// remove them: a session that ended leaves its record behind, so `clean` is
// where it goes. A fresh one stays, and the cleanup says nothing about either:
// a record is not a session the operator can reap.
func TestCleanRemovesGateRecordsOlderThanAWeek(t *testing.T) {
	dir := useStateDir(t)
	onlySockets(t)
	if _, err := claimBrief("old"); err != nil {
		t.Fatal(err)
	}
	if _, err := claimBrief("fresh"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	gone := mustRecordPath(t, "old")
	if err := os.Chtimes(gone, old, old); err != nil {
		t.Fatal(err)
	}

	if stdout, _, err := runCLI(t, "clean"); err != nil || stdout != "no sessions found\n" {
		t.Fatalf("nothing to reap: %q, %v", stdout, err)
	}
	if _, err := os.Lstat(gone); !os.IsNotExist(err) {
		t.Errorf("a gate record of 8 days survived `clean`: %v", err)
	}
	if _, err := os.Lstat(mustRecordPath(t, "fresh")); err != nil {
		t.Errorf("`clean` removed a gate record of today: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, gateDirName)); err != nil {
		t.Errorf("the records' directory went with one record: %v", err)
	}
}

// Without the test's own list, the cleanup looks in the socket directory of
// this process and nowhere else. In a test run that is the run's private
// directory; this is what keeps `clean` and `uninstall` here from ever
// reaching a developer's live sessions.
func TestCleanLooksOnlyInTheSocketDirectory(t *testing.T) {
	sid := testSID(t)
	file := protocol.SocketPath(sid)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(file) })
	socks, err := localSockets()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range socks {
		if !strings.HasPrefix(s, protocol.SocketDir+string(os.PathSeparator)) {
			t.Errorf("the cleanup would look at %s, outside %s", s, protocol.SocketDir)
		}
		found = found || s == file
	}
	if !found {
		t.Errorf("a socket name in the socket directory was not listed: %v", socks)
	}
}
