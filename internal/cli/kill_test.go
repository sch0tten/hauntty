package cli

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// threeSessionDaemon is a scripted daemon with a primary and two spawned sessions
// that accepts every kill it is sent. Like a daemon whose primary was killed,
// it ends the connection after acknowledging that one.
func threeSessionDaemon(t *testing.T) *scriptedDaemon {
	t.Helper()
	var d *scriptedDaemon
	d = startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpKill {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpOK})
		if req.SID == d.SID {
			c.Close()
		}
		return true
	})
	d.Sessions = []protocol.SessionInfo{
		{SID: d.SID, Name: "main", Host: "node01", User: "ops", Primary: true, Alive: true},
		{SID: "0000aaaa", Name: "build", Host: "node01", User: "ops", Alive: true},
		{SID: "0000bbbb", Name: "theirs", Host: "node01", User: "ops", Alive: true},
	}
	return d
}

// The primary session is the daemon. Killing it ends every session on the
// host, other agents' included, so it is refused while others live, the
// refusal names them, and nothing is sent to the daemon.
func TestKillPrimaryIsRefusedWhileOtherSessionsLive(t *testing.T) {
	useStateDir(t)
	d := threeSessionDaemon(t)
	for _, ref := range []string{d.SID, "main"} {
		stdout, _, err := runCLI(t, "kill", ref)
		if err == nil || !strings.Contains(err.Error(), "is the primary session on ops@node01") ||
			!strings.Contains(err.Error(), "ends 2 other session(s)") ||
			!strings.Contains(err.Error(), "build (0000aaaa") || !strings.Contains(err.Error(), "theirs (0000bbbb") ||
			!strings.Contains(err.Error(), "hauntty kill "+ref+" --daemon") {
			t.Errorf("kill %s: %v", ref, err)
		}
		if stdout != "" {
			t.Errorf("kill %s printed %q for a kill that did not happen", ref, stdout)
		}
	}
	if kills := d.requests(protocol.OpKill); len(kills) != 0 {
		t.Fatalf("a refused kill reached the daemon: %+v", kills)
	}

	stdout, _, err := runCLI(t, "kill", "main", "--daemon")
	if err != nil {
		t.Fatal(err)
	}
	// --daemon travels: the daemon holds the same rule and would refuse a
	// kill of its primary that did not say so.
	if kills := d.requests(protocol.OpKill); len(kills) != 1 || kills[0].SID != d.SID || !kills[0].StopDaemon {
		t.Errorf("kill requests = %+v, want the primary's SID with stop_daemon", kills)
	}
	if !strings.Contains(stdout, "it was the primary: the daemon on ops@node01 shut down and ended 2 other session(s)") {
		t.Errorf("stdout = %q", stdout)
	}
}

// A spawned session ends alone: the request names that session by the ID the
// daemon listed for it, and the local cleanup that follows leaves the socket
// of the daemon, which still answers, where it is.
func TestKillSpawnedSessionEndsOnlyThatSession(t *testing.T) {
	useStateDir(t)
	d := threeSessionDaemon(t)
	stdout, _, err := runCLI(t, "kill", "-s", "build")
	if err != nil {
		t.Fatal(err)
	}
	if kills := d.requests(protocol.OpKill); len(kills) != 1 || kills[0].SID != "0000aaaa" || kills[0].StopDaemon {
		t.Fatalf("kill requests = %+v, want exactly 0000aaaa and no stop_daemon", kills)
	}
	if !strings.Contains(stdout, "session 0000aaaa (build) killed") || !strings.Contains(stdout, "a spawned session; the daemon on ops@node01 and its 2 other session(s) are untouched") {
		t.Errorf("stdout = %q", stdout)
	}
	if _, err := os.Lstat(d.Sock); err != nil {
		t.Errorf("the cleanup after kill removed the socket of a live daemon: %v", err)
	}
}

// kill is the one verb that never takes its session from the environment,
// and never guesses between two different refs.
func TestKillNeedsOneExplicitRef(t *testing.T) {
	useStateDir(t)
	d := threeSessionDaemon(t)
	t.Setenv("HAUNTTY_SID", d.SID)
	if _, _, err := runCLI(t, "kill"); err == nil || !strings.Contains(err.Error(), "never defaults to $HAUNTTY_SID") {
		t.Errorf("kill with no ref: %v", err)
	}
	if _, _, err := runCLI(t, "kill", "build", "-s", "theirs"); err == nil || !strings.Contains(err.Error(), "give the session once") {
		t.Errorf("kill with two refs: %v", err)
	}
	if _, _, err := runCLI(t, "kill", "build", "--target", "ffffffff"); err == nil || !strings.Contains(err.Error(), "session ffffffff not found on that daemon") {
		t.Errorf("kill of a session the daemon does not list: %v", err)
	}
	if kills := d.requests(protocol.OpKill); len(kills) != 0 {
		t.Errorf("a kill reached the daemon: %+v", kills)
	}
}

// The daemon's own refusal is the command's error, and nothing is printed
// that says a session was killed.
func TestKillDaemonRefusalIsAnError(t *testing.T) {
	useStateDir(t)
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpKill {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpError, Error: "session not found: " + req.SID})
		return true
	})
	stdout, _, err := runCLI(t, "kill", d.SID)
	if err == nil || !strings.Contains(err.Error(), "session not found") || strings.Contains(stdout, "killed") {
		t.Errorf("stdout=%q err=%v", stdout, err)
	}
}

// The daemon is the authority on its primary: a session spawned between
// this client's look and its kill makes the daemon refuse, and that refusal,
// with its code, is the command's error. Nothing says a session was killed.
func TestKillReportsTheDaemonsRefusalOfItsPrimary(t *testing.T) {
	useStateDir(t)
	const refusal = "session main is the primary: ending it stops the daemon and ends 1 other session(s): late (0000cccc). Name a spawned session to end only that one; to stop the daemon, send the kill with stop_daemon (hauntty kill main --daemon)"
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpKill {
			return false
		}
		if req.StopDaemon {
			c.send(&protocol.Response{Op: protocol.OpOK})
			c.Close()
			return true
		}
		c.send(&protocol.Response{Op: protocol.OpError, ErrorCode: "primary_has_sessions", Error: refusal})
		return true
	})
	// What this client sees when it looks: the primary alone.
	stdout, _, err := runCLI(t, "kill", d.SID)
	var coded *codedError
	if !errors.As(err, &coded) || coded.Code != "primary_has_sessions" || coded.Msg != refusal || coded.SID != d.SID {
		t.Fatalf("kill of a primary the daemon protects: err = %#v", err)
	}
	if strings.Contains(stdout, "killed") {
		t.Errorf("stdout says a session was killed: %q", stdout)
	}
	if kills := d.requests(protocol.OpKill); len(kills) != 1 || kills[0].StopDaemon {
		t.Errorf("kill requests = %+v, want one without stop_daemon", kills)
	}

	stdout, _, err = runCLI(t, "kill", d.SID, "--daemon")
	if err != nil || !strings.Contains(stdout, "it was the primary") {
		t.Errorf("kill --daemon: stdout=%q err=%v", stdout, err)
	}
}

// kill removes nothing it did not end: a socket of another session that does
// not answer right now (slow, or held by another agent's lease) is left, for
// the spawned session killed and for a primary.
func TestKillReapsOnlyWhatItEnded(t *testing.T) {
	stale := protocol.SocketPath(testSID(t))
	ln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // the file stays; nothing answers on it
	t.Cleanup(func() { os.Remove(stale) })
	savedKT := killTunnel
	t.Cleanup(func() { killTunnel = savedKT })
	killTunnel = func(string) {}
	d := onceDaemon(t)
	spawned := testSID(t)
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "x-hv1", Host: "hv1", User: "ops", Primary: true, Alive: true},
		{SID: spawned, Name: "auto-x-hv1", Host: "hv1", User: "ops", Alive: true}}
	if _, _, err := runCLI(t, "kill", "auto-x-hv1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("kill of a spawned session removed another socket: %v", err)
	}
}

// kill removes nothing it did not end, also when what it ended is a
// primary: another session's socket that does not answer stays.
func TestKillOfAPrimaryLeavesOtherSockets(t *testing.T) {
	useStateDir(t)
	stale := protocol.SocketPath(testSID(t))
	ln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	t.Cleanup(func() { os.Remove(stale) })
	savedKT := killTunnel
	t.Cleanup(func() { killTunnel = savedKT })
	killTunnel = func(string) {}
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpKill {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpOK})
		c.Close()
		return true
	})
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "x-hv1", Host: "hv1", User: "ops", Primary: true, Alive: true}}
	if _, _, err := runCLI(t, "kill", "x-hv1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("kill of a primary removed another socket: %v", err)
	}
}
