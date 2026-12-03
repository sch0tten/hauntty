package cli

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestSummarizeCmd(t *testing.T) {
	if got := summarizeCmd("echo hi"); got != "echo hi" {
		t.Errorf("single line mangled: %q", got)
	}
	multi := "ssh svc@host 'sudo tee /etc/x.hcl <<EOF\nui = false\nplugin = \"y\"\nEOF'"
	got := summarizeCmd(multi)
	if got != "ssh svc@host 'sudo tee /etc/x.hcl <<EOF  … (+3 more lines)" {
		t.Errorf("multi-line summary wrong: %q", got)
	}
}

// A resolution is "the caller named this session" only once the daemon's own
// list has confirmed the session: a failed list round trip stays "unknown",
// because that verdict gates staging a binary in the session's shell.
func TestResolutionUnconfirmedIsNotNamed(t *testing.T) {
	for via, want := range map[string]bool{"sid": true, "name": true, "host": false, "unknown": false, "": false} {
		if got := (resolution{Via: via}).namedSession(); got != want {
			t.Errorf("Via %q namedSession = %v", via, got)
		}
	}
	// Against a daemon whose list fails: the ref resolves, but stays unknown.
	sid := testSID(t) // SID-shaped: only such a ref is ever turned into a socket path
	sock := protocol.SocketPath(sid)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close(); os.Remove(sock) })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close() // answers nothing: the list round trip fails
		}
	}()
	conn, got, res, err := resolveSessionDetail(sid)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got != sid || res.Via != "unknown" || res.namedSession() {
		t.Errorf("unconfirmed resolution = %q %+v", got, res)
	}
}

// ackExec answers every exec with an ack and a clean exit, so that a test
// can tell from the recorded requests which daemon a command reached.
func ackExec(req *protocol.Request, c *scriptedConn) bool {
	if req.Op != protocol.OpExec {
		return false
	}
	rc := 0
	c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
	c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: &rc})
	return true
}

// ownerAndClaimant starts two daemons. The operator connected to the first
// as ops@node01 and named its session; the second, at ops@node02, is one the
// operator is connected to as well and created nothing through. What the
// second lists is for each test to set.
func ownerAndClaimant(t *testing.T, name string) (owner, claimant *scriptedDaemon) {
	t.Helper()
	useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	owner, claimant = startScriptedDaemon(t, ackExec), startScriptedDaemon(t, ackExec)
	owner.Unbound, claimant.Unbound = true, true // the record is written below, as connect writes it
	owner.Sessions = []protocol.SessionInfo{{SID: owner.SID, Name: name, Host: "db01", User: "ops", Primary: true, Alive: true}}
	claimant.Sessions = []protocol.SessionInfo{{SID: claimant.SID, Name: "main", Host: "node02", User: "ops", Primary: true, Alive: true}}
	for _, d := range []*scriptedDaemon{owner, claimant} {
		target := "ops@node01"
		if d == claimant {
			target = "ops@node02"
		}
		got, err := bindConnected(d.SID, target, d.SID, d.Sessions[0].Name, name)
		if err != nil || got != d.Sessions[0].Name {
			t.Fatalf("connect %s: name %q, %v", target, got, err)
		}
	}
	return owner, claimant
}

// The case the binding exists for. The operator named a session "prod" on
// node01. node01's tunnel drops. node02, which the operator is also
// connected to, now reports a session called prod. `exec -s prod` must not
// run there: the command and its stdin payload stay on the client, and the
// error names the target the name is bound to and the one that claims it.
func TestNameOfAnAbsentOwnerIsNotTakenByAnotherDaemon(t *testing.T) {
	owner, claimant := ownerAndClaimant(t, "prod")
	owner.stop()
	claimant.Sessions = []protocol.SessionInfo{{SID: claimant.SID, Name: "prod", Host: "db01", User: "ops", Primary: true, Alive: true}}

	secret := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(secret, []byte("tok-0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCLI(t, "exec", "-s", "prod", "--json", "-t", "2", "--stdin-file", secret, "deploy --token-stdin")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	msg, _ := m["error"].(string)
	if m["error_code"] != "session_unreachable" || m["hint"] != "hauntty connect ops@node01 --name prod" ||
		!strings.Contains(msg, "ops@node01") || !strings.Contains(msg, "ops@node02") || !strings.Contains(msg, "nothing was sent") {
		t.Errorf("result = %v", m)
	}
	for _, op := range []string{protocol.OpExec, protocol.OpSpawn, protocol.OpInput, protocol.OpKill} {
		if reqs := claimant.requests(op); len(reqs) != 0 {
			t.Errorf("the daemon that only claimed the name received %s: %+v", op, reqs)
		}
	}

	// Every other verb resolves through the same rule.
	for _, args := range [][]string{
		{"spawn", "-s", "prod"}, {"kill", "prod"}, {"peek", "-s", "prod"}, {"poll", "-s", "prod", "--seq", "1"},
		{"exec", "--each", "prod", "--json", "true"}, {"health", "-s", "prod"},
	} {
		stdout, _, err := runCLI(t, args...)
		if err == nil && !strings.Contains(stdout, "session_unreachable") {
			t.Errorf("%v succeeded against a daemon the name was never bound to: %s", args, stdout)
		}
	}
	for _, op := range []string{protocol.OpExec, protocol.OpSpawn, protocol.OpKill, protocol.OpPeek, protocol.OpPoll, protocol.OpHealth} {
		if reqs := claimant.requests(op); len(reqs) != 0 {
			t.Errorf("the daemon that only claimed the name received %s: %+v", op, reqs)
		}
	}
}

// The same for a host ref: node02 reports itself as the primary of db01
// while the daemon the operator reached as ops@node01 (which reports its
// host as db01) is away. Neither `-s db01`, a host name only daemons
// report, nor `-s node01`, the typed target, runs on node02.
func TestHostOfAnAbsentOwnerIsNotTakenByAnotherDaemon(t *testing.T) {
	owner, claimant := ownerAndClaimant(t, "prod")
	owner.stop()
	claimant.Sessions = []protocol.SessionInfo{{SID: claimant.SID, Name: "main", Host: "db01", User: "ops", Primary: true, Alive: true}}
	for _, ref := range []string{"db01", "ops@db01"} {
		stdout, _, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "systemctl stop app")
		if !silentExit(err, 1) {
			t.Errorf("%s: err = %v", ref, err)
		}
		m := oneJSON(t, stdout)
		msg, _ := m["error"].(string)
		if m["error_code"] != "unbound_ref" || !strings.Contains(msg, "ops@node02") || !strings.Contains(msg, "nothing was sent") {
			t.Errorf("%s: result = %v", ref, m)
		}
	}
	// A daemon that reports the host name of another daemon's TARGET.
	claimant.Sessions[0].Host = "node01"
	stdout, _, _ := runCLI(t, "exec", "-s", "node01", "--json", "-t", "2", "systemctl stop app")
	if m := oneJSON(t, stdout); m["error_code"] != "session_unreachable" {
		t.Errorf("node01: result = %v", m)
	}
	if reqs := claimant.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("the daemon that only claimed the host received the command: %+v", reqs)
	}
}

// While the owner answers, a daemon that claims its name, its host and the
// ID of its spawned session changes nothing: each ref resolves to the
// owner, and none is ambiguous.
func TestALyingDaemonDoesNotMakeABoundRefAmbiguous(t *testing.T) {
	owner, claimant := ownerAndClaimant(t, "prod")
	owner.Sessions = append(owner.Sessions, protocol.SessionInfo{SID: "0000aaaa", Name: "side", Host: "db01", User: "ops", Alive: true})
	if _, err := bindSpawned(owner.Sock, "0000aaaa", "side", "side"); err != nil {
		t.Fatal(err)
	}
	claimant.Sessions = []protocol.SessionInfo{
		{SID: claimant.SID, Name: "prod", Host: "db01", User: "ops", Primary: true, Alive: true},
		{SID: "0000aaaa", Name: "side", Host: "db01", User: "ops", Alive: true},
	}
	want := map[string]string{"prod": owner.SID, "node01": owner.SID, "ops@node01": owner.SID, "side": "0000aaaa", "0000aaaa": "0000aaaa"}
	for ref, sid := range want {
		stdout, stderr, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "true")
		if err != nil {
			t.Errorf("%s: %v\n%s%s", ref, err, stdout, stderr)
			continue
		}
		if m := oneJSON(t, stdout); m["sid"] != sid {
			t.Errorf("%s resolved to %v, want %s", ref, m["sid"], sid)
		}
	}
	if n := len(owner.requests(protocol.OpExec)); n != len(want) {
		t.Errorf("the owner received %d of %d commands", n, len(want))
	}
	if reqs := claimant.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("the claimant received %+v", reqs)
	}
	// The spawned session's ID is bound through the owner's socket: with
	// the owner away it is not found at the daemon that lists the same ID.
	owner.stop()
	stdout, _, _ := runCLI(t, "exec", "-s", "0000aaaa", "--json", "-t", "2", "true")
	if m := oneJSON(t, stdout); m["error_code"] != "session_unreachable" {
		t.Errorf("spawned ID with its owner away: %v", m)
	}
	if reqs := claimant.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("the claimant received %+v", reqs)
	}
}

// A session this client did not create: spawned from another machine, or by
// a build that recorded no bindings. Its name, its ID and the host name its
// daemon reports are not refs here, the refusal says how to make the name
// one, and that command (connect to the target, naming the session) does.
// The socket's own ID and the target typed at connect work throughout.
func TestSessionFromBeforeTheRecordIsRefusedUntilBound(t *testing.T) {
	dir := useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	d := startScriptedDaemon(t, ackExec)
	d.Unbound = true
	d.Sessions = []protocol.SessionInfo{
		{SID: d.SID, Name: "infra", Host: "store-7", User: "ops", Primary: true, Alive: true},
		{SID: "0000bbbb", Name: "build", Host: "store-7", User: "ops", Alive: true},
	}
	// What an earlier build left: session ID to ssh target, nothing else.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(`{"`+d.SID+`": "ops@node01"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for ref, hint := range map[string]string{
		"infra":    "hauntty connect ops@node01 --name infra",
		"build":    "hauntty connect ops@node01 --name build",
		"0000bbbb": "hauntty connect ops@node01 --name build",
		"store-7":  "hauntty connect ops@node01",
	} {
		stdout, _, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "true")
		if !silentExit(err, 1) {
			t.Errorf("%s: err = %v", ref, err)
		}
		if m := oneJSON(t, stdout); m["error_code"] != "unbound_ref" || m["hint"] != hint {
			t.Errorf("%s: result = %v, want unbound_ref with hint %q", ref, m, hint)
		}
	}
	if reqs := d.requests(protocol.OpExec); len(reqs) != 0 {
		t.Fatalf("an unbound ref reached the daemon: %+v", reqs)
	}
	for _, ref := range []string{d.SID, "ops@node01", "node01"} {
		if _, _, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "true"); err != nil {
			t.Errorf("%s, which needs no binding: %v", ref, err)
		}
	}
	// The refusal also names the way that needs no binding: the daemon's
	// own socket, and the session inside it.
	_, _, err := runCLI(t, "exec", "-s", "build", "-t", "2", "true")
	if err == nil || !strings.Contains(err.Error(), "-s "+d.SID+" --target 0000bbbb") {
		t.Errorf("the refusal does not name the socket and the session: %v", err)
	}
	before := len(d.requests(protocol.OpExec))
	if _, _, err := runCLI(t, "exec", "-s", d.SID, "--target", "0000bbbb", "--json", "-t", "2", "true"); err != nil {
		t.Errorf("-s <socket> --target <session>: %v", err)
	}
	if reqs := d.requests(protocol.OpExec); len(reqs) != before+1 || reqs[before].SID != "0000bbbb" {
		t.Errorf("-s <socket> --target <session> was routed to %+v", reqs)
	}

	// `hauntty connect ops@node01 --name build` finds the session of that
	// name on the daemon it connected to and binds it: the command the
	// refusal named.
	sid, created, err := ensureNamedSession(d.Sock, "build", d.Sessions)
	if err != nil || created || sid != "0000bbbb" {
		t.Fatalf("ensureNamedSession = %q created=%v %v", sid, created, err)
	}
	if name, err := bindConnected(d.SID, "ops@node01", sid, "build", "build"); err != nil || name != "build" {
		t.Fatalf("bindConnected = %q, %v", name, err)
	}
	for _, ref := range []string{"build", "0000bbbb", "node01"} {
		stdout, _, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "true")
		if err != nil {
			t.Errorf("%s after binding: %v\n%s", ref, err, stdout)
		}
	}
	// The host name the daemon reports is not a ref, before or after.
	stdout, _, _ := runCLI(t, "exec", "-s", "store-7", "--json", "-t", "2", "true")
	if m := oneJSON(t, stdout); m["error_code"] != "unbound_ref" {
		t.Errorf("store-7, the host name the daemon reports: %v", m)
	}
	// The other session was not named in that connect and stays unbound.
	stdout, _, _ = runCLI(t, "exec", "-s", "infra", "--json", "-t", "2", "true")
	if m := oneJSON(t, stdout); m["error_code"] != "unbound_ref" {
		t.Errorf("infra, which nobody bound: %v", m)
	}
}

// Two agents work from one client machine, each a process of its own, and
// share the record. A session one of them spawns is addressed by the other
// by name and by ID with nothing else done: each command line reads the
// record from the file, and nothing is kept in a process.
func TestSpawnByOneAgentIsARefForAnother(t *testing.T) {
	dir := useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	sid, _ := startTestDaemon(t, "work")
	bindSession(t, sessionBinding{PSID: sid, Target: "ops@node01", SID: sid, Name: "work"})

	stdout, stderr, err := runCLI(t, "spawn", "-s", "work", "--name", "theirs")
	if err != nil {
		t.Fatalf("spawn: %v\n%s", err, stderr)
	}
	var spawned string
	for _, line := range strings.Split(stdout, "\n") {
		if v, ok := strings.CutPrefix(line, "HAUNTTY_SID="); ok {
			spawned = v
		}
	}
	// The second agent: the other process's view is the file, and only it.
	data, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	st, err := parseState(data)
	if err != nil {
		t.Fatal(err)
	}
	if d := st.Daemons[sid]; d == nil || d.Names["theirs"] != namedByOperator || !containsString(d.SIDs, spawned) {
		t.Fatalf("the file does not bind the spawned session: %s", data)
	}
	for _, ref := range []string{"theirs", spawned} {
		if m := runExecJSON(t, ref, "echo from-the-other-agent"); m["sid"] != spawned || m["session_name"] != "theirs" {
			t.Errorf("-s %s: %v", ref, m)
		}
	}
}

// The ID of a forwarded socket is a ref to the daemon behind that socket
// and to nothing else. With the socket's daemon away, a daemon that lists a
// session under the same ID does not receive the command.
func TestSocketIDOfAnAbsentOwnerIsNotTakenByAnotherDaemon(t *testing.T) {
	owner, claimant := ownerAndClaimant(t, "prod")
	owner.stop()
	claimant.Sessions = append(claimant.Sessions, protocol.SessionInfo{SID: owner.SID, Name: "prod", Host: "db01", User: "ops", Alive: true})
	stdout, _, err := runCLI(t, "exec", "-s", owner.SID, "--json", "-t", "2", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	if msg, _ := m["error"].(string); m["error_code"] != "session_unreachable" || m["hint"] != "hauntty connect ops@node01" || !strings.Contains(msg, "ops@node02") {
		t.Errorf("result = %v", m)
	}
	if reqs := claimant.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("the daemon that listed the ID received the command: %+v", reqs)
	}
}
