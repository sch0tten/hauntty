package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
)

// A forward whose remote end is missing resets on the first read; list must
// call that a dead forward and name the remote socket it expected, not echo
// "connection reset by peer", which does not say what to do about it.
func TestDescribeSockErrorDeadForward(t *testing.T) {
	err := fmt.Errorf("read response: %w", syscall.ECONNRESET)
	got := describeSockError("22bb33cc", err)
	for _, want := range []string{"[stale: forward dead]", "~/.hauntty/22bb33cc/hauntty.sock", "hauntty clean"} {
		if !strings.Contains(got, want) {
			t.Errorf("describeSockError() = %q, missing %q", got, want)
		}
	}
}

// listLine returns the line of out that mentions sid, or "".
func listLine(out, sid string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, sid) {
			return l
		}
	}
	return ""
}

// One daemon that answers nonsense, one whose forward is dead and one stale
// socket file do not hide the sessions of the daemon that works, do not fail
// the command, and are each called what they are, after the live rows.
func TestListReportsBrokenDaemonsBesideLiveOnes(t *testing.T) {
	useStateDir(t)
	good := startScriptedDaemon(t, nil)
	good.Sessions = []protocol.SessionInfo{
		{SID: good.SID, Name: "main", Host: "node01", User: "ops", Primary: true, Alive: true, CWD: "/home/ops", LastSeq: 12, RunningSeq: 12, RunningFor: 75},
		{SID: "0badc0de", Name: "build", Host: "node01", User: "ops", Alive: true, CWD: "/srv/build", LastSeq: 3},
	}
	garbage := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		c.raw("\x1b]0;not a frame\x07\n")
		return true
	})
	oversize := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		c.raw(strings.Repeat("x", protocol.MaxFrameBytes+16) + "\n")
		return true
	})
	dead := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		c.Close() // accepts the dial, answers nothing: a forward whose far end is gone
		return true
	})
	staleSID := testSID(t)
	stale := protocol.SocketPath(staleSID)
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(stale) })

	stdout, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatalf("list failed because one daemon misbehaved: %v", err)
	}
	primary, spawned := listLine(stdout, good.SID), listLine(stdout, "0badc0de")
	if !strings.HasPrefix(primary, "* "+good.SID) || !strings.Contains(primary, "main") || !strings.Contains(primary, "ops@node01") ||
		!strings.Contains(primary, "seq=12") || !strings.Contains(primary, "cwd=/home/ops") || !strings.Contains(primary, "running=seq 12 (1m)") {
		t.Errorf("primary row: %q", primary)
	}
	if !strings.HasPrefix(spawned, "  0badc0de") || !strings.Contains(spawned, "build") || strings.Contains(spawned, "running=") {
		t.Errorf("spawned row: %q", spawned)
	}
	for sid, want := range map[string]string{
		garbage.SID:  "(error: ",
		oversize.SID: "(error: ",
		dead.SID:     "[stale: forward dead]",
		staleSID:     "(stale, removed)",
	} {
		line := listLine(stdout, sid)
		if !strings.Contains(line, want) {
			t.Errorf("socket %s: line %q, want it to say %q", sid, line, want)
		}
		if strings.Index(stdout, line) < strings.Index(stdout, primary) {
			t.Errorf("the problem row of %s comes before the live sessions:\n%s", sid, stdout)
		}
	}
	if !strings.Contains(listLine(stdout, dead.SID), sshx.RemoteSocketHint(dead.SID)) {
		t.Errorf("a dead forward must name the remote socket it expected: %q", listLine(stdout, dead.SID))
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale socket file is still there: %v", err)
	}
	// Reporting a daemon as broken is not a reason to remove its socket:
	// only what cannot be dialled at all is removed.
	for _, d := range []*scriptedDaemon{garbage, oversize, dead} {
		if _, err := os.Lstat(d.Sock); err != nil {
			t.Errorf("list removed the socket of a daemon that accepted the dial: %v", err)
		}
	}
}

// Which side is behind decides what list recommends. Towards a NEWER daemon
// it must never print the --upgrade command: run from this client, that
// would replace the daemon with an older build.
func TestListSkewNeverRecommendsADowngrade(t *testing.T) {
	useStateDir(t)
	savedV, savedC, savedD := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = savedV, savedC, savedD })
	Version, Commit, BuildDate = "v0.12.0", "abc1234", "2026-12-01T12:00:00Z"

	d := startScriptedDaemon(t, nil)
	block := func(out string) string { // the lines list printed for this daemon: its row, then its note
		lines := strings.Split(out, "\n")
		for i, l := range lines {
			if strings.HasPrefix(l, "* "+d.SID) && i+1 < len(lines) && strings.Contains(lines[i+1], "daemon") {
				return l + "\n" + lines[i+1]
			}
		}
		return listLine(out, d.SID)
	}

	d.Version = "hauntty v0.11.4 (0000000, 2026-11-15T00:00:00Z)"
	stdout, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if got := block(stdout); !strings.Contains(got, "! daemon runs v0.11.4 (client v0.12.0, the daemon is older)") || !strings.Contains(got, "hauntty connect ops@node01 --upgrade") {
		t.Errorf("older daemon:\n%s", got)
	}

	d.Version = "hauntty v0.13.0 (fffffff, 2027-01-01T00:00:00Z)"
	stdout, _, err = runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if got := block(stdout); !strings.Contains(got, "! daemon runs v0.13.0, newer than this client v0.12.0") || strings.Contains(got, "connect ops@node01 --upgrade") {
		t.Errorf("newer daemon:\n%s", got)
	}

	// The same commit built at another time is not a skew worth a line,
	// unless asked for with -v.
	d.Version = "hauntty v0.12.0 (abc1234, 2026-12-02T08:00:00Z)"
	stdout, _, err = runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if got := block(stdout); strings.Contains(got, "daemon runs") || strings.Contains(got, "--upgrade") {
		t.Errorf("a rebuild of the same commit was reported as skew:\n%s", got)
	}
	stdout, _, err = runCLI(t, "list", "-v")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "is the same commit as this client, built at another time") || !strings.Contains(stdout, "daemon "+d.SID+"  v0.12.0  leases=0  orphan-grace=off") {
		t.Errorf("-v:\n%s", stdout)
	}
}

// list ends sessions the daemon itself reports as dead, and only those: a
// spawned session whose shell is gone. Never a live one, never the primary
// (ending it would stop the daemon), and only on the daemon that said so.
func TestListPrunesOnlyDeadSpawnedSessions(t *testing.T) {
	useStateDir(t)
	other := startScriptedDaemon(t, nil)
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op == protocol.OpKill {
			c.send(&protocol.Response{Op: protocol.OpOK})
			return true
		}
		return false
	})
	d.Sessions = []protocol.SessionInfo{
		{SID: d.SID, Name: "main", Host: "node01", User: "ops", Primary: true, Alive: false},
		{SID: "0000aaaa", Name: "alive", Host: "node01", User: "ops", Alive: true},
		{SID: "0000bbbb", Name: "gone", Host: "node01", User: "ops", Alive: false},
	}
	stdout, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	kills := d.requests(protocol.OpKill)
	if len(kills) != 1 || kills[0].SID != "0000bbbb" {
		t.Fatalf("kill requests = %+v, want exactly the dead spawned session 0000bbbb", kills)
	}
	if !strings.Contains(stdout, "pruned dead session: 0000bbbb") || !strings.Contains(listLine(stdout, "0000bbbb"), "[dead]") {
		t.Errorf("stdout:\n%s", stdout)
	}
	if n := len(other.requests(protocol.OpKill)); n != 0 {
		t.Errorf("a kill reached another daemon (%d)", n)
	}
}

// A daemon nobody holds a lease on is counting down to ending its sessions.
// list says when, and how to stop it, naming the ssh target this client
// connected with when it knows one, not only what the daemon calls itself.
func TestListWarnsAboutADaemonWithNoLease(t *testing.T) {
	useStateDir(t)
	orphaned := time.Now().Add(-time.Minute).UTC()
	leases := 0
	d := startScriptedDaemon(t, nil)
	d.handle = func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpList {
			return false
		}
		resp := d.listResponse()
		resp.Leases, resp.OrphanGraceS, resp.OrphanedSince = leases, 300, orphaned.Format(time.RFC3339)
		c.send(resp)
		return true
	}
	stdout, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	at := orphaned.Add(300 * time.Second).Local().Format("15:04:05")
	if !strings.Contains(stdout, "! no client lease held") || !strings.Contains(stdout, "exits at "+at) || !strings.Contains(stdout, "hauntty connect ops@node01\n") {
		t.Errorf("no warning with the reap time %s and the reconnect command:\n%s", at, stdout)
	}

	rememberTarget(d.SID, "ops@node01.invalid")
	stdout, _, err = runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "hauntty connect ops@node01.invalid\n") {
		t.Errorf("the reconnect command does not use the cached ssh target:\n%s", stdout)
	}

	leases = 1
	stdout, _, err = runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "no client lease held") {
		t.Errorf("a leased daemon was reported as orphaned:\n%s", stdout)
	}
}

func TestListWithNoSockets(t *testing.T) {
	matches, err := localSockets()
	if err != nil || len(matches) != 0 {
		t.Skipf("the socket directory of this run is not empty (%d sockets, %v)", len(matches), err)
	}
	stdout, _, err := runCLI(t, "list")
	if err != nil || stdout != "no active sessions\n" {
		t.Errorf("list with nothing to list: %q, %v", stdout, err)
	}
}

// list shows every session a daemon reports, and a ref resolves only where
// this client bound it. So list says which of the names it shows are not
// refs here and how one becomes one; it drops from the record what a socket
// bound once the socket is stale, and what a daemon no longer lists.
func TestListSaysWhichNamesAreNotRefsAndKeepsTheRecordCurrent(t *testing.T) {
	useStateDir(t)
	d := startScriptedDaemon(t, nil)
	d.Unbound = true
	d.Sessions = []protocol.SessionInfo{
		{SID: d.SID, Name: "main", Host: "node01", User: "ops", Primary: true, Alive: true},
		{SID: "0badc0de", Name: "build", Host: "node01", User: "ops", Alive: true},
		{SID: "0000aaaa", Name: "from-elsewhere", Host: "node01", User: "ops", Alive: true},
	}
	bindSession(t, sessionBinding{PSID: d.SID, Target: "ops@node01", SID: d.SID, Name: "main"})
	bindSession(t, sessionBinding{PSID: d.SID, SID: "0badc0de", Name: "build"})
	bindSession(t, sessionBinding{PSID: d.SID, SID: "0000bbbb", Name: "ended"}) // the daemon no longer lists it

	staleSID := testSID(t)
	stale := protocol.SocketPath(staleSID)
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(stale) })
	bindSession(t, sessionBinding{PSID: staleSID, Target: "ops@node02", SID: staleSID, Name: "gone"})

	stdout, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	want := "  ! not bound on this client, so not a ref here: from-elsewhere — use the session ID, or bind a name: hauntty connect ops@node01 --name <name>\n"
	if !strings.Contains(stdout, want) {
		t.Errorf("list does not say %q:\n%s", want, stdout)
	}
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	if e := st.Daemons[d.SID]; e == nil || e.Names["main"] == "" || e.Names["build"] == "" || e.Names["ended"] != "" || containsString(e.SIDs, "0000bbbb") {
		t.Errorf("entry of the live daemon after list: %+v", e)
	}
	if st.Daemons[staleSID] != nil {
		t.Errorf("the stale socket was removed and its entry kept: %+v", st.Daemons[staleSID])
	}

	// A record that is not accepted binds nothing, and list says why.
	if err := os.Chmod(filepath.Join(stateDirOf(t), stateFileName), 0o666); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, _ := runCLI(t, "list")
	if !strings.Contains(stdout, "not a ref here: main, build, from-elsewhere") || !strings.Contains(stderr, "writable by group or others") {
		t.Errorf("list with a refused record:\n%s\nstderr: %s", stdout, stderr)
	}
	if err := os.Chmod(filepath.Join(stateDirOf(t), stateFileName), 0o600); err != nil {
		t.Fatal(err)
	}

	// With everything bound there is nothing to say.
	bindSession(t, sessionBinding{PSID: d.SID, SID: "0000aaaa", Name: "from-elsewhere"})
	if stdout, _, _ = runCLI(t, "list"); strings.Contains(stdout, "not bound on this client") {
		t.Errorf("every name is bound, and list says otherwise:\n%s", stdout)
	}
}

// Each daemon's version warning sits under that daemon, after its own
// sessions and before the next daemon's, and its command names that host:
// the target this client typed, or — for a daemon this client never
// connected to — the host the daemon reports, with --sid, which is the
// call that upgrades a daemon this client has no record of.
func TestListPutsEachSkewWarningUnderItsOwnDaemon(t *testing.T) {
	useStateDir(t)
	current := startScriptedDaemon(t, nil)
	current.Version = VersionString()
	current.Sessions = []protocol.SessionInfo{{SID: current.SID, Name: "keep", Host: "node01", User: "ops", Primary: true, Alive: true}}
	old := startScriptedDaemon(t, nil)
	old.Version = "hauntty v0.0.1 (aaaaaaa, 2020-01-01T00:00:00Z)"
	old.Unbound = true
	old.Sessions = []protocol.SessionInfo{{SID: old.SID, Name: "main", Host: "node02", User: "ops", Primary: true, Alive: true}}
	for _, args := range [][]string{{"list"}, {"list", "-v"}} {
		out, _, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		// The blocks of the output, one per daemon, from its first line.
		start := func(sid string) int {
			for i, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(l, "* "+sid) || strings.HasPrefix(l, "  daemon "+sid) {
					return i
				}
			}
			t.Fatalf("%v: no line for daemon %s:\n%s", args, sid, out)
			return -1
		}
		lines := strings.Split(out, "\n")
		block := func(sid, other string) string {
			from, to := start(sid), len(lines)
			if o := start(other); o > from {
				to = o
			}
			return strings.Join(lines[from:to], "\n")
		}
		want := "restart to adopt the client's build: hauntty connect ops@node02 --sid " + old.SID + " --upgrade"
		if !strings.Contains(block(old.SID, current.SID), want) {
			t.Errorf("%v: the old daemon's block lacks %q:\n%s", args, want, out)
		}
		if b := block(current.SID, old.SID); strings.Contains(b, "daemon runs") {
			t.Errorf("%v: a warning under the current daemon:\n%s", args, out)
		}
	}
}

// list -v ends a daemon's line with resident-inventory when the daemon was
// started with that flag: it is what an upgrade through the remote CLI reads
// to start the next daemon the same way (sshx.parseRemoteProbe).
func TestListVerboseSaysTheDaemonKeepsAResidentInventory(t *testing.T) {
	useStateDir(t)
	var d *scriptedDaemon
	d = startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpList {
			return false
		}
		r := d.listResponse()
		r.ResidentInventory = true
		c.send(r)
		return true
	})
	plain := startScriptedDaemon(t, nil)
	stdout, _, err := runCLI(t, "list", "-v")
	if err != nil {
		t.Fatal(err)
	}
	var with, without string
	for _, l := range strings.Split(stdout, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "daemon" {
			switch f[1] {
			case d.SID:
				with = l
			case plain.SID:
				without = l
			}
		}
	}
	if !strings.HasSuffix(with, "  resident-inventory") {
		t.Errorf("the daemon started with the flag: %q\n%s", with, stdout)
	}
	if without == "" || strings.Contains(without, "resident-inventory") {
		t.Errorf("the daemon started without it: %q\n%s", without, stdout)
	}
}
