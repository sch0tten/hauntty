package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// acceptReportedSID fails closed: what it does not know is never read as
// permission to replace a live socket. Each branch of its rule, with the
// evidence it has (the record) and the evidence it looks for (a live local
// socket of the reported ID).

// mustRefuse asserts a session_not_bound refusal whose message carries want.
func mustRefuse(t *testing.T, what string, err error, want ...string) {
	t.Helper()
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "session_not_bound" {
		t.Fatalf("%s: err = %v, want session_not_bound", what, err)
	}
	for _, w := range want {
		if !strings.Contains(ce.Msg+" "+ce.Hint, w) {
			t.Errorf("%s: the refusal lacks %q: %s / %s", what, w, ce.Msg, ce.Hint)
		}
	}
}

// stillAnswers asserts that the live socket a refusal protected was left as
// it was: it is there and its daemon answers through it.
func stillAnswers(t *testing.T, d *scriptedDaemon) {
	t.Helper()
	if !localSocketAnswers(d.SID) {
		t.Errorf("the live socket of %s no longer answers", d.SID)
	}
}

// First use: no record, no socket of the ID. Nothing can be taken over.
func TestAcceptReportedSIDOnFirstUse(t *testing.T) {
	dir := useStateDir(t)
	if _, err := os.Stat(filepath.Join(dir, stateFileName)); !os.IsNotExist(err) {
		t.Fatalf("the test needs no record yet: %v", err)
	}
	if err := acceptReportedSID("ops@node01")(testSID(t)); err != nil {
		t.Errorf("first connect refused: %v", err)
	}
}

// No record at all, but a live socket of the reported ID: another host's
// forward, as far as this client can tell. Refused, and the socket stays.
func TestAcceptReportedSIDRefusesALiveSocketWithNoRecord(t *testing.T) {
	useStateDir(t)
	a := startScriptedDaemon(t, nil)
	mustRefuse(t, "no record", acceptReportedSID("ops@node02")(a.SID),
		a.SID, "live local socket", "no target for that ID", "hauntty connect ops@node02 --sid "+a.SID)
	stillAnswers(t, a)
}

// A record that cannot be used is no evidence either way: with a live socket
// of the ID it is refused, with none it is accepted (that connect is the one
// that writes a new record).
func TestAcceptReportedSIDWithAnUnusableRecord(t *testing.T) {
	dir := useStateDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(); err == nil {
		t.Fatal("the planted record is accepted: the test would prove nothing")
	}
	a := startScriptedDaemon(t, nil)
	mustRefuse(t, "unusable record, live socket", acceptReportedSID("ops@node02")(a.SID),
		"cannot be used", "live local socket")
	stillAnswers(t, a)

	if err := acceptReportedSID("ops@node02")(testSID(t)); err != nil {
		t.Errorf("unusable record, no socket of the ID: refused: %v", err)
	}
}

// The record has the ID but no target for it (a binding written before the
// target was known): no better than no record.
func TestAcceptReportedSIDWithAnEntryThatHasNoTarget(t *testing.T) {
	useStateDir(t)
	a := startScriptedDaemon(t, nil)
	if err := updateState(func(st *clientState) bool {
		st.daemon(a.SID).Names = map[string]string{"prod": namedByOperator}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := loadState()
	if d := st.Daemons[a.SID]; d == nil || d.Target != "" {
		t.Fatalf("entry = %+v, want one with no target", d)
	}
	mustRefuse(t, "entry without a target", acceptReportedSID("ops@node02")(a.SID), "no target for that ID")
	stillAnswers(t, a)
}

// A reconnect to the recorded target replaces its own socket: accepted
// while that socket is live, under the recorded spelling and another one of
// the same host.
func TestAcceptReportedSIDOnAReconnectToTheRecordedTarget(t *testing.T) {
	useStateDir(t)
	a := startScriptedDaemon(t, nil)
	bindSession(t, sessionBinding{PSID: a.SID, Target: "ops@node01", SID: a.SID, Name: "prod"})
	for _, target := range []string{"ops@node01", "node01"} {
		if err := acceptReportedSID(target)(a.SID); err != nil {
			t.Errorf("reconnect as %s refused: %v", target, err)
		}
	}
	// The record still decides against another target, live socket or not.
	mustRefuse(t, "another target", acceptReportedSID("ops@node02")(a.SID), "recorded that ID for ops@node01")
}

// A name left behind by a forward that is gone (nothing listens) is not a
// socket anyone can lose: accepted, as the forward removes it anyway.
func TestAcceptReportedSIDOverAStaleName(t *testing.T) {
	useStateDir(t)
	sid := testSID(t)
	sock := protocol.SocketPath(sid)
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sock) })
	if err := acceptReportedSID("ops@node02")(sid); err != nil {
		t.Errorf("a stale name was taken for a live socket: %v", err)
	}
}
