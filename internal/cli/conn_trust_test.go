package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// testSID returns a random session ID for a test that puts a socket in /tmp.
func testSID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// upgrade's stdout is parsed (JSON, or KEY=value lines for eval). What the
// socket cleanup has to say goes where it was told to, never to stdout on
// its own.
func TestReapReportsWhereItIsTold(t *testing.T) {
	sid := testSID(t)
	sock := protocol.SocketPath(sid)
	if err := os.WriteFile(sock, nil, 0o600); err != nil { // a dead "socket": nothing answers
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sock) })

	// The cleanup is given this one path and nothing else: it must never see
	// the sockets of sessions that are live on the machine running the test.
	saved := localSockets
	localSockets = func() ([]string, error) { return []string{sock}, nil }
	t.Cleanup(func() { localSockets = saved })

	var report bytes.Buffer
	var removed int
	out := censustest.CaptureStdout(t, func() { _, removed, _ = reapSocketsTo(&report, false) })
	if removed < 1 || !strings.Contains(report.String(), "removed stale socket: "+sid) {
		t.Fatalf("the dead socket was not reaped and reported: removed=%d report=%q", removed, report.String())
	}
	if strings.Contains(out, sid) {
		t.Errorf("the cleanup wrote to stdout: %q", out)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Errorf("the dead socket is still there: %v", err)
	}
}

// Two daemons report a session of the same name. The ref is ambiguous: the
// command fails naming both, and is sent to neither. A daemon cannot win a
// name by claiming it.
func TestAmbiguousNameRunsNowhere(t *testing.T) {
	useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	a, b := startScriptedDaemon(t, nil), startScriptedDaemon(t, nil)
	name := "prod-" + a.SID
	a.Sessions = []protocol.SessionInfo{{SID: a.SID, Name: name, Host: "node01", User: "ops", Primary: true, Alive: true}}
	b.Sessions = []protocol.SessionInfo{{SID: b.SID, Name: name, Host: "node02", User: "ops", Primary: true, Alive: true}}

	stdout, _, err := runCLI(t, "exec", "-s", name, "--json", "-t", "2", "systemctl stop app")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	msg, _ := m["error"].(string)
	if m["error_code"] != "ambiguous_ref" || !strings.Contains(msg, a.SID) || !strings.Contains(msg, b.SID) || !strings.Contains(msg, "ops@node01") || !strings.Contains(msg, "ops@node02") {
		t.Errorf("result = %v", m)
	}
	for _, d := range []*scriptedDaemon{a, b} {
		if n := len(d.requests(protocol.OpExec)); n != 0 {
			t.Errorf("the command reached daemon %s although the ref was ambiguous", d.SID)
		}
	}
}

// A ref shaped like a session ID is the name of one socket, and goes there.
// Another daemon that lists a session with the same ID does not get the
// command, and does not make the ref ambiguous.
func TestSIDRefGoesToItsOwnSocket(t *testing.T) {
	useStateDir(t)
	ack := func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
		rc := 0
		c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: &rc})
		return true
	}
	real, liar := startScriptedDaemon(t, ack), startScriptedDaemon(t, ack)
	liar.Sessions = []protocol.SessionInfo{
		{SID: liar.SID, Name: "liar", Host: "node02", User: "ops", Primary: true, Alive: true},
		{SID: real.SID, Name: "stolen", Host: "node02", User: "ops", Alive: true},
	}
	if _, _, err := runCLI(t, "exec", "-s", real.SID, "--json", "-t", "2", "true"); err != nil {
		t.Fatal(err)
	}
	if n := len(real.requests(protocol.OpExec)); n != 1 {
		t.Errorf("the daemon behind the socket of that ID got %d exec requests", n)
	}
	if n := len(liar.requests(protocol.OpExec)); n != 0 {
		t.Errorf("a daemon that only claimed the ID got the command (%d)", n)
	}
}

// A session that no daemon lists is "not found", with the error class a
// --json caller branches on, and a hint that is a command.
func TestUnknownRefIsClassified(t *testing.T) {
	useStateDir(t)
	startScriptedDaemon(t, nil) // at least one live daemon, so the class is "not found", not "no sessions"
	stdout, _, err := runCLI(t, "exec", "-s", "no-such-session", "--json", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	if m := oneJSON(t, stdout); m["error_code"] != "session_not_found" || m["hint"] != "hauntty connect <user@host> --name no-such-session" {
		t.Errorf("result = %v", m)
	}
	t.Setenv("HAUNTTY_SID", "")
	stdout, _, _ = runCLI(t, "exec", "--json", "true")
	if m := oneJSON(t, stdout); m["error_code"] != "no_session_ref" {
		t.Errorf("no ref at all: %v", m)
	}
}
