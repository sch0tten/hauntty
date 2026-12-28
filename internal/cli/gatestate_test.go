package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The gate's own state: which harness sessions have already been handed the
// brief, and what the gate answered. A record is named after a digest of the
// session id, so that neither the record's name nor the log repeats a token
// of someone else's session, and both are readable by this account alone.

// One session is handed the brief once, whoever asks. Two calls of the same
// session leave one record, and one of another session is its own claim.
func TestTheBriefRecordIsClaimedOncePerSession(t *testing.T) {
	dir := useStateDir(t)
	if first, err := claimBrief("s1"); err != nil || !first {
		t.Fatalf("the first claim of \"s1\" = %v, %v, want it claimed here", first, err)
	}
	if first, err := claimBrief("s1"); err != nil || first {
		t.Errorf("the second claim of \"s1\" = %v, %v, want it told the brief went already", first, err)
	}
	if first, err := claimBrief("s2"); err != nil || !first {
		t.Errorf("the first claim of \"s2\" = %v, %v, want a session of its own", first, err)
	}
	sum := sha256.Sum256([]byte("s1"))
	want := filepath.Join(dir, gateDirName, hex.EncodeToString(sum[:])[:16]+gateRecordSuffix)
	got, err := gateRecordPath("s1")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("the record of \"s1\" is %s, want %s (the digest's first 16 hex)", got, want)
	}
	fi, err := os.Lstat(want)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Errorf("the record is %s, want an empty regular file", fi.Mode())
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("the record's mode is %04o, want 0600", perm)
	}
	di, err := os.Stat(filepath.Join(dir, gateDirName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("the records' directory is %04o, want 0700", perm)
	}
}

// A session that ends and starts again under the same id is a new session:
// with the record gone, its first call claims the brief again. Forgetting a
// session that had no record is not a failure — there is nothing left to do.
func TestAForgottenBriefIsClaimedAgain(t *testing.T) {
	dir := useStateDir(t)
	if _, err := claimBrief("s1"); err != nil {
		t.Fatal(err)
	}
	rec, err := gateRecordPath("s1")
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := forgetBrief("s1"); err != nil || !removed {
		t.Fatalf("forgetBrief(\"s1\") = %v, %v, want the record removed", removed, err)
	}
	if _, err := os.Lstat(rec); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", rec, err)
	}
	if first, err := claimBrief("s1"); err != nil || !first {
		t.Errorf("after it was forgotten, the claim = %v, %v, want the brief delivered again", first, err)
	}
	if removed, err := forgetBrief("never"); err != nil || removed {
		t.Errorf("forgetBrief(\"never\") = %v, %v, want (false, nil): there was no record", removed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, gateDirName)); err != nil {
		t.Errorf("the records' directory is gone with one record: %v", err)
	}
}

// A record of no session at all would be claimed by the first caller that
// forgot an id, and then answer "the brief went already" to everyone: an
// empty id has no record, and saying so is an error, not a silent no.
func TestAnEmptySessionIDHasNoRecord(t *testing.T) {
	dir := useStateDir(t)
	if p, err := gateRecordPath(""); err == nil {
		t.Errorf("gateRecordPath(\"\") = %q, want an error", p)
	}
	if first, err := claimBrief(""); err == nil || first {
		t.Errorf("claimBrief(\"\") = %v, %v, want an error", first, err)
	}
	if removed, err := forgetBrief(""); err == nil || removed {
		t.Errorf("forgetBrief(\"\") = %v, %v, want an error", removed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, gateDirName)); !os.IsNotExist(err) {
		t.Errorf("a call with no id left %s behind: %v", gateDirName, err)
	}
}

// Nothing was written means an error, and it never means "the brief went
// already": a gate that believed the latter would leave the session without
// its rules and say nothing.
func TestAnUnwritableStateDirectoryIsAnError(t *testing.T) {
	dir := useStateDir(t)
	if os.Geteuid() == 0 {
		t.Skip("running as root: no directory is closed to root")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if first, err := claimBrief("s1"); err == nil || first {
		t.Errorf("claimBrief with nowhere to write = %v, %v, want the failure reported", first, err)
	}
}

// The log is read by eye and grepped: one JSON object per line, with the keys
// always in the same order, so that an operator can see what the gate did
// without a JSON parser. A rule that applied and a detail are left out when
// they said nothing; a session with no name is written with no name, not left
// out, because WHICH session answered is never optional.
func TestGateRowsAreOneLineEachWithKeysInOrder(t *testing.T) {
	dir := useStateDir(t)
	now := time.Date(2026, 12, 8, 17, 4, 5, 123456789, time.UTC)
	if err := logGate(gateRow{Caller: "s1", Harness: hookHarnessClaude, Event: "PreToolUse", Action: "refused", Rule: "filter"}, now); err != nil {
		t.Fatal(err)
	}
	if err := logGate(gateRow{Caller: "s2", Harness: hookHarnessClaude, Event: "PostToolUse", Action: "allowed", Detail: "stdin"}, now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, gateLogName)
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("the gate log is %04o, want 0600", perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), "\n") {
		t.Errorf("the last line has no newline of its own:\n%s", data)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the log has %d line(s), want two:\n%s", len(lines), data)
	}
	const refused = `{"ts":"2026-12-08T17:04:05.123456789Z","caller":"s1","harness":"` + hookHarnessClaude + `","event":"PreToolUse","action":"refused","rule":"filter"}`
	if lines[0] != refused {
		t.Errorf("the first line is\n%s\nwant\n%s", lines[0], refused)
	}
	if !strings.Contains(lines[1], `"detail":"stdin"`) || strings.Contains(lines[1], `"rule"`) {
		t.Errorf("a row with a detail and no rule is %s", lines[1])
	}

	if err := logGate(gateRow{Harness: hookHarnessClaude, Event: "PreToolUse", Action: "allowed"}, now); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("appending gave %d line(s), want three:\n%s", len(lines), data)
	}
	if !strings.Contains(lines[2], `"caller":""`) {
		t.Errorf("a row of no caller is %s, want it to say \"caller\":\"\"", lines[2])
	}
}

// A session that ended leaves its record behind, and nothing else removes it:
// a week of silence means that session is gone, and `hauntty clean` says so.
// What is not a record is not ours to remove, however old it is.
func TestOldGateRecordsArePruned(t *testing.T) {
	dir := useStateDir(t)
	if _, err := claimBrief("s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := claimBrief("s2"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	gone, err := gateRecordPath("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(gone, old, old); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, gateDirName, "other.txt")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, old, old); err != nil {
		t.Fatal(err)
	}
	pruneGateRecords(time.Now())
	if _, err := os.Lstat(gone); !os.IsNotExist(err) {
		t.Errorf("a record of 8 days is still there: %v", err)
	}
	for _, kept := range []string{mustRecordPath(t, "s2"), other} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
}

// mustRecordPath is a test's gateRecordPath.
func mustRecordPath(t *testing.T, sessionID string) string {
	t.Helper()
	p, err := gateRecordPath(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
