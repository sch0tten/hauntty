package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A command sent over the socket is acknowledged with its sequence number,
// reported done with its exit code, and its record is then readable by that
// number: stdout, stderr and the command text, each as its own stream.
func TestRouteExecThenReadPollAndPeek(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)

	ack, done := c.run("", "echo route-out; echo route-err >&2; (exit 7)")
	if ack.Seq != 1 {
		t.Errorf("the first command of a session is seq 1, got %d", ack.Seq)
	}
	if done.Seq != ack.Seq || done.RC == nil || *done.RC != 7 {
		t.Fatalf("done = %+v, want seq %d rc 7", done, ack.Seq)
	}
	// The subshell is a job of its own: on a loaded macOS host bash can add
	// its job-control notice to the stderr record (jobnotice_test.go).
	_, notices := ownLines(c.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq, Stream: "stderr"}).DataLines)
	if done.StdoutLines != 1 || done.StderrLines-notices != 1 {
		t.Errorf("line counts = %d/%d (%d of them bash's notices), want 1/1", done.StdoutLines, done.StderrLines, notices)
	}

	for stream, want := range map[string]string{
		"":        "route-out", // the default stream is stdout
		"stdout":  "route-out",
		"stderr":  "route-err",
		"cmdline": "echo route-out; echo route-err >&2; (exit 7)",
	} {
		r := c.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq, Stream: stream})
		if stream == "stderr" {
			r.DataLines, _ = ownLines(r.DataLines)
		}
		routeMustOp(t, r, protocol.OpData, "read "+stream)
		if len(r.DataLines) != 1 || r.DataLines[0] != want {
			t.Errorf("read %q = %q, want [%q]", stream, r.DataLines, want)
		}
		wantStream := stream
		if wantStream == "" {
			wantStream = "stdout"
		}
		if r.Stream != wantStream {
			t.Errorf("read %q answered for stream %q", stream, r.Stream)
		}
		if r.Seq != ack.Seq {
			t.Errorf("read answered for seq %d, want %d", r.Seq, ack.Seq)
		}
	}

	// A stream name is matched against a fixed set, never joined into a path.
	for _, stream := range []string{"../rc", "rc", "cwd", "/etc/passwd", "stdout/../../session.log"} {
		r := c.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq, Stream: stream})
		if r.Op != protocol.OpError || len(r.DataLines) != 0 {
			t.Errorf("read of stream %q was served: %+v", stream, r)
		}
	}
	for _, req := range []*protocol.Request{
		{Op: protocol.OpRead, Seq: 0},
		{Op: protocol.OpRead, Seq: -1},
		{Op: protocol.OpRead, Seq: ack.Seq, Offset: -3},
	} {
		if r := c.do(req); r.Op != protocol.OpError {
			t.Errorf("read %+v was served: %+v", req, r)
		}
	}

	poll := c.do(&protocol.Request{Op: protocol.OpPoll, Seq: ack.Seq})
	routeMustOp(t, poll, protocol.OpStatus, "poll")
	if poll.State != protocol.StateDone || poll.RC == nil || *poll.RC != 7 || poll.Seq != ack.Seq {
		t.Errorf("poll of a finished command = %+v, want done rc 7", poll)
	}

	// peek shows the terminal: the command's output is there, the wrapper's
	// own bookkeeping lines are not.
	peek := c.do(&protocol.Request{Op: protocol.OpPeek, Lines: 50})
	routeMustOp(t, peek, protocol.OpScreen, "peek")
	screen := strings.Join(peek.DataLines, "\n")
	if !strings.Contains(screen, "route-out") {
		t.Errorf("peek does not show the command's output:\n%s", screen)
	}
	if strings.Contains(screen, "__hauntty_exec") || strings.Contains(screen, "### CMD") {
		t.Errorf("peek shows wrapper bookkeeping:\n%s", screen)
	}
	if one := c.do(&protocol.Request{Op: protocol.OpPeek, Lines: 1}); len(one.DataLines) != 1 {
		t.Errorf("peek --lines 1 returned %d lines", len(one.DataLines))
	}
}

// While a command runs, poll says running, and a second command sent with
// if_busy=fail is refused without consuming a sequence number; the same
// connection then carries the first command's verdict.
func TestRoutePollAndBusyWhileACommandRuns(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	gate := filepath.Join(t.TempDir(), "gate")

	c.send(&protocol.Request{Op: protocol.OpExec, Cmd: "until [ -e " + gate + " ]; do sleep 0.05; done; echo released", TimeoutS: 30})
	ack := c.recv(10 * time.Second)
	routeMustOp(t, ack, protocol.OpAck, "exec")

	other := h.dial(t)
	if r := other.do(&protocol.Request{Op: protocol.OpPoll, Seq: ack.Seq}); r.Op != protocol.OpStatus || r.State != protocol.StateRunning || r.RC != nil {
		t.Errorf("poll of a running command = %+v, want running with no rc", r)
	}
	busy := other.do(&protocol.Request{Op: protocol.OpExec, Cmd: "echo never", IfBusy: "fail"})
	if busy.Op != protocol.OpError || busy.ErrorCode != "session_busy" || busy.QueuedBehind != ack.Seq {
		t.Fatalf("exec on a busy session = %+v, want session_busy behind seq %d", busy, ack.Seq)
	}
	if list := h.routeSessions(t)[h.primary]; list.LastSeq != ack.Seq || list.RunningSeq != ack.Seq {
		t.Errorf("list = last_seq %d running_seq %d, want both %d (a refusal must not take a seq)", list.LastSeq, list.RunningSeq, ack.Seq)
	}

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		r := c.recv(20 * time.Second)
		if r.Op == protocol.OpDone {
			if r.RC == nil || *r.RC != 0 || r.StdoutLines != 1 {
				t.Errorf("done = %+v, want rc 0 and one line", r)
			}
			break
		}
	}
	if r := other.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq + 1}); r.Op != protocol.OpData || len(r.DataLines) != 0 {
		t.Errorf("the refused command left a record: %+v", r)
	}
}

// A request that names a session the daemon does not have is answered with
// an error, for every session-targeted op, and the connection stays usable:
// the next request on it is served.
func TestRouteUnknownSessionIsAnErrorNotADroppedConnection(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	marker := filepath.Join(t.TempDir(), "ran")

	reqs := []*protocol.Request{
		{Op: protocol.OpExec, Cmd: "touch " + marker},
		{Op: protocol.OpPoll, Seq: 1},
		{Op: protocol.OpRead, Seq: 1},
		{Op: protocol.OpPeek},
		{Op: protocol.OpWatch},
		{Op: protocol.OpPush, Path: marker, Data: []byte("x")},
		{Op: protocol.OpPull, Path: "/etc/hosts"},
		{Op: protocol.OpInput, Input: "touch " + marker + "\n"},
		{Op: protocol.OpWait, Seq: 1},
		{Op: protocol.OpKill},
	}
	// None of these is the primary: not another SID, not a name, not its
	// own SID with something before, after or missing.
	other := "0badc0de"
	if other == h.primary {
		other = "0badc0df"
	}
	for _, ref := range []string{other, "no-such-name", "../" + h.primary, h.primary + " ", h.primary + "0", h.primary[:7], "*"} {
		for _, req := range reqs {
			r := *req
			r.SID = ref
			resp := c.do(&r)
			if resp.Op != protocol.OpError || !strings.Contains(resp.Error, "session not found") {
				t.Errorf("%s for session %q = %+v, want a session-not-found error", req.Op, ref, resp)
			}
			if resp.Data != nil || len(resp.DataLines) != 0 || resp.File != nil {
				t.Errorf("%s for session %q carried a payload: %+v", req.Op, ref, resp)
			}
			if after := c.do(&protocol.Request{Op: protocol.OpList}); after.Op != protocol.OpSessions || len(after.Sessions) != 1 {
				t.Fatalf("the connection did not survive %s for session %q: %+v", req.Op, ref, after)
			}
		}
	}
	if routeExists(marker) {
		t.Error("a request for a session that does not exist had an effect")
	}
	if s := h.routeSessions(t)[h.primary]; s.LastSeq != 0 {
		t.Errorf("a request for another session consumed a seq of the primary: last_seq %d", s.LastSeq)
	}
}

// An op the daemon does not know is answered by name, and nothing is run.
func TestRouteUnknownOp(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	for _, op := range []string{"shutdown", "EXEC", "exec ", "", "guest-shell", "ack", "done", "sessions"} {
		r := c.do(&protocol.Request{Op: op, Cmd: "echo never", SID: h.primary})
		if r.Op != protocol.OpError || !strings.Contains(r.Error, "unknown op") {
			t.Errorf("op %q = %+v, want an unknown-op error", op, r)
		}
	}
	if s := h.routeSessions(t)[h.primary]; s.LastSeq != 0 {
		t.Errorf("an unknown op ran a command: last_seq %d", s.LastSeq)
	}
}

// spawn creates a second session that is addressed by SID or by name and
// keeps its own sequence numbers and working directory. A name that is not
// usable, or taken, is refused and leaves no session and no directory.
func TestRouteSpawnNamesAndIsolation(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	c := h.dial(t)

	sp := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "build"})
	routeMustOp(t, sp, protocol.OpOK, "spawn")
	if !isHexSID(sp.SID) || sp.SID == h.primary || sp.Name != "build" {
		t.Fatalf("spawn = %+v, want a new SID named build", sp)
	}
	auto := c.do(&protocol.Request{Op: protocol.OpSpawn})
	routeMustOp(t, auto, protocol.OpOK, "spawn without a name")
	if auto.Name == "" || ValidateName(auto.Name) != nil {
		t.Errorf("an unnamed spawn got the name %q, want a generated valid one", auto.Name)
	}

	dirsBefore, _ := filepath.Glob(filepath.Join(h.d.BaseDir, "*", "session.log"))
	for _, name := range []string{"build", "Build", "9lives", "has space", "x;reboot", "deadbeef", strings.Repeat("a", 33), "../up"} {
		r := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: name})
		if r.Op != protocol.OpError || r.SID != "" {
			t.Errorf("spawn with the name %q = %+v, want a refusal", name, r)
		}
	}
	if got := h.routeSessions(t); len(got) != 3 {
		t.Fatalf("after refused spawns the daemon has %d sessions, want 3", len(got))
	}
	if dirsAfter, _ := filepath.Glob(filepath.Join(h.d.BaseDir, "*", "session.log")); len(dirsAfter) != len(dirsBefore) {
		t.Errorf("a refused spawn left a session directory behind: %d before, %d after", len(dirsBefore), len(dirsAfter))
	}

	// By name and by SID it is the same session; its seq and cwd are its own.
	work := t.TempDir()
	if _, done := c.run("build", "cd "+work); done.RC == nil || *done.RC != 0 {
		t.Fatalf("cd in the spawned session: %+v", done)
	}
	ack, done := c.run(sp.SID, "pwd")
	if ack.Seq != 2 {
		t.Errorf("second command of the spawned session is seq %d, want 2", ack.Seq)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpRead, SID: "build", Seq: 2}); len(r.DataLines) != 1 || !strings.HasSuffix(r.DataLines[0], filepath.Base(work)) {
		t.Errorf("pwd in the spawned session = %q, want %s", r.DataLines, work)
	}
	if !strings.HasSuffix(done.CWD, filepath.Base(work)) {
		t.Errorf("done.cwd = %q, want %s", done.CWD, work)
	}
	ackP, doneP := c.run("", "pwd")
	if ackP.Seq != 1 {
		t.Errorf("the primary's first command is seq %d, want 1: sessions share a counter", ackP.Seq)
	}
	if strings.HasSuffix(doneP.CWD, filepath.Base(work)) {
		t.Errorf("the primary followed the spawned session's cd: %q", doneP.CWD)
	}

	list := h.routeSessions(t)
	if !list[h.primary].Primary || list[sp.SID].Primary || list[sp.SID].Name != "build" || list[sp.SID].LastSeq != 2 {
		t.Errorf("list = %+v", list)
	}
}

// The session limit holds under concurrent spawns: with room for two more,
// six spawns at once create exactly two sessions and four refusals.
func TestRouteSpawnLimitIsNotRaced(t *testing.T) {
	h := routeStart(t, 0)
	for i := 0; i < MaxSessions-3; i++ {
		// Sessions with no shell: they only take up places.
		h.d.controller.AddSession(&Session{SID: fmt.Sprintf("f%07x", i), Created: time.Now()})
	}

	const tries = 6
	var wg sync.WaitGroup
	resps := make([]protocol.Response, tries)
	clients := make([]*routeClient, tries)
	for i := range clients {
		clients[i] = h.dial(t)
	}
	for i := range clients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := clients[i]
			c.conn.SetDeadline(time.Now().Add(60 * time.Second))
			if err := c.enc.Encode(&protocol.Request{Op: protocol.OpSpawn}); err != nil {
				resps[i] = protocol.Response{Op: "send-failed", Error: err.Error()}
				return
			}
			if err := c.dec.Decode(&resps[i]); err != nil {
				resps[i] = protocol.Response{Op: "recv-failed", Error: err.Error()}
			}
		}(i)
	}
	wg.Wait()

	ok, refused := 0, 0
	for _, r := range resps {
		switch {
		case r.Op == protocol.OpOK && isHexSID(r.SID):
			ok++
		case r.Op == protocol.OpError && strings.Contains(r.Error, "session limit reached"):
			refused++
		default:
			t.Errorf("unexpected answer to spawn: %+v", r)
		}
	}
	if ok != 2 || refused != tries-2 {
		t.Errorf("%d spawns succeeded and %d were refused, want 2 and %d", ok, refused, tries-2)
	}
	if n := h.d.controller.SessionCount(); n != MaxSessions {
		t.Errorf("the daemon holds %d sessions, the limit is %d", n, MaxSessions)
	}
	// A refused spawn's shell is ended and its directory removed.
	dirs, _ := filepath.Glob(filepath.Join(h.d.BaseDir, "*", "session.log"))
	if len(dirs) != 3 {
		t.Errorf("%d session directories exist, want 3 (the primary and the two spawned)", len(dirs))
	}
}

// kill ends the session it names, by SID or by name, and only that one. It
// needs a ref: an empty one is refused and never taken for the primary.
func TestRouteKillEndsOnlyTheNamedSession(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	a := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "alpha"})
	b := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "beta"})
	routeMustOp(t, a, protocol.OpOK, "spawn alpha")
	routeMustOp(t, b, protocol.OpOK, "spawn beta")
	pidA := h.routeSessions(t)[a.SID].PID

	if r := c.do(&protocol.Request{Op: protocol.OpKill}); r.Op != protocol.OpError || !strings.Contains(r.Error, "requires a session ID") {
		t.Fatalf("kill with no ref = %+v, want a refusal", r)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpKill, SID: "gamma"}); r.Op != protocol.OpError || !strings.Contains(r.Error, "session not found") {
		t.Errorf("kill of an unknown session = %+v", r)
	}
	if got := h.routeSessions(t); len(got) != 3 {
		t.Fatalf("a refused kill ended a session: %d left", len(got))
	}

	// A command running in the killed session does not keep it.
	run := h.dial(t)
	run.send(&protocol.Request{Op: protocol.OpExec, SID: "alpha", Cmd: "sleep 60", TimeoutS: 120})
	routeMustOp(t, run.recv(10*time.Second), protocol.OpAck, "exec in alpha")

	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: "alpha"}), protocol.OpOK, "kill alpha by name")
	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: b.SID}), protocol.OpOK, "kill beta by SID")

	left := h.routeSessions(t)
	if len(left) != 1 || !left[h.primary].Alive {
		t.Fatalf("after killing both spawned sessions: %+v", left)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpKill, SID: "alpha"}); r.Op != protocol.OpError {
		t.Errorf("killing a session twice = %+v, want session not found", r)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpExec, SID: "alpha", Cmd: "echo never"}); r.Op != protocol.OpError {
		t.Errorf("exec in a killed session = %+v", r)
	}
	// Its shell is gone.
	deadline := time.Now().Add(5 * time.Second)
	for pidAlive(pidA) {
		if time.Now().After(deadline) {
			t.Fatalf("the killed session's shell (pid %d) is still running", pidA)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The primary is untouched and still runs commands.
	if _, done := c.run("", "echo still-here"); done.RC == nil || *done.RC != 0 {
		t.Errorf("the primary does not run commands after its siblings were killed: %+v", done)
	}
}

// pidAlive reports whether a process exists and is not a zombie.
func pidAlive(pid int) bool {
	st, err := readProcessState(pid)
	return err == nil && st.State != 'Z'
}

// input is typed into the session's terminal: a command waiting on its
// standard input receives it. Empty input is refused.
func TestRouteInputReachesTheWaitingCommand(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)

	if r := c.do(&protocol.Request{Op: protocol.OpInput}); r.Op != protocol.OpError || !strings.Contains(r.Error, "empty input") {
		t.Fatalf("input with no text = %+v, want a refusal", r)
	}

	c.send(&protocol.Request{Op: protocol.OpExec, Cmd: `read -r answer; echo "got=$answer"`, TimeoutS: 30})
	ack := c.recv(10 * time.Second)
	routeMustOp(t, ack, protocol.OpAck, "exec")

	other := h.dial(t)
	routeMustOp(t, other.do(&protocol.Request{Op: protocol.OpInput, Input: "forty-two\n"}), protocol.OpOK, "input")

	for {
		r := c.recv(20 * time.Second)
		if r.Op == protocol.OpDone {
			if r.RC == nil || *r.RC != 0 {
				t.Fatalf("done = %+v", r)
			}
			break
		}
	}
	out := c.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq})
	if len(out.DataLines) != 1 || out.DataLines[0] != "got=forty-two" {
		t.Errorf("the command read %q, want got=forty-two", out.DataLines)
	}
}

// push writes a file and pull reads it back over the socket, byte for byte
// through the frame encoding; a relative path is the session's working
// directory after a real cd, not the daemon's.
func TestRoutePushAndPull(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)
	work := t.TempDir()
	if _, done := c.run("", "cd "+work); done.RC == nil || *done.RC != 0 {
		t.Fatalf("cd: %+v", done)
	}

	// Every byte value, so nothing depends on the content being text.
	body := make([]byte, 0, 4096)
	for i := 0; i < 4096; i++ {
		body = append(body, byte(i*7))
	}
	push := c.do(&protocol.Request{Op: protocol.OpPush, Path: "conf/app.bin", Data: body, Mode: 0o640})
	if push.Op != protocol.OpError || !strings.Contains(push.Error, "create temp") {
		t.Fatalf("push into a directory that does not exist = %+v, want an error that names the step", push)
	}
	push = c.do(&protocol.Request{Op: protocol.OpPush, Path: "app.bin", Data: body, Mode: 0o640})
	routeMustOp(t, push, protocol.OpOK, "push")
	want := filepath.Join(work, "app.bin")
	if push.File == nil || filepath.Base(push.File.Path) != "app.bin" || push.File.Size != int64(len(body)) || push.File.SHA256 != hashBytes(body) || push.File.Mode != 0o640 {
		t.Fatalf("push result = %+v", push.File)
	}
	if got, err := os.ReadFile(want); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("the pushed file is not what was sent: %v", err)
	}

	pull := c.do(&protocol.Request{Op: protocol.OpPull, Path: "app.bin"})
	routeMustOp(t, pull, protocol.OpOK, "pull")
	if !bytes.Equal(pull.Data, body) || pull.File == nil || pull.File.SHA256 != hashBytes(body) || pull.File.Mode != 0o640 {
		t.Errorf("pull returned %d bytes, file %+v", len(pull.Data), pull.File)
	}

	for _, req := range []*protocol.Request{
		{Op: protocol.OpPull, Path: "missing.conf"},
		{Op: protocol.OpPull, Path: "."},
		{Op: protocol.OpPull},
		{Op: protocol.OpPush, Data: []byte("x")},
	} {
		r := c.do(req)
		if r.Op != protocol.OpError || r.Data != nil || r.File != nil {
			t.Errorf("%s %q = %+v, want an error with no payload", req.Op, req.Path, r)
		}
	}
	if r := c.do(&protocol.Request{Op: protocol.OpList}); r.Op != protocol.OpSessions {
		t.Errorf("the connection did not survive refused transfers: %+v", r)
	}
}

// list reports each session and the daemon's own state: its version, and
// with no lease held, since when it has been orphaned and its grace.
func TestRouteListHealthAndCapabilities(t *testing.T) {
	saved := Version
	t.Cleanup(func() { SetVersion(saved) })
	SetVersion("hauntty v9.9.9 (route test)")

	h := routeStart(t, time.Hour)
	c := h.dial(t)
	before := time.Now().Add(-2 * time.Second)

	list := c.do(&protocol.Request{Op: protocol.OpList})
	routeMustOp(t, list, protocol.OpSessions, "list")
	if list.DaemonVersion != "hauntty v9.9.9 (route test)" {
		t.Errorf("daemon_version = %q", list.DaemonVersion)
	}
	if list.Leases != 0 || list.OrphanGraceS != 3600 {
		t.Errorf("leases = %d, orphan_grace_s = %d; want 0 and 3600", list.Leases, list.OrphanGraceS)
	}
	since, err := time.Parse(time.RFC3339, list.OrphanedSince)
	if err != nil || since.Before(before.Add(-time.Minute)) || since.After(time.Now().Add(2*time.Second)) {
		t.Errorf("orphaned_since = %q (%v): a daemon nobody leased is orphaned from its start", list.OrphanedSince, err)
	}
	if len(list.Sessions) != 1 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}
	s := list.Sessions[0]
	if s.SID != h.primary || !s.Primary || !s.Alive || s.PID <= 0 || s.Name == "" || s.LastSeq != 0 || s.RunningSeq != 0 {
		t.Errorf("session = %+v", s)
	}
	if _, err := time.Parse(time.RFC3339, s.Created); err != nil {
		t.Errorf("created = %q: %v", s.Created, err)
	}
	if _, err := time.Parse(time.RFC3339, s.LastActive); err != nil {
		t.Errorf("last_active = %q: %v", s.LastActive, err)
	}

	health := c.do(&protocol.Request{Op: protocol.OpHealth})
	routeMustOp(t, health, protocol.OpHealth, "health")
	if health.Health == nil || health.Health.NumCPU < 1 || health.Health.Hostname == "" {
		t.Fatalf("health = %+v", health.Health)
	}
	// A host without a GPU says so; it never answers with silence.
	if len(health.Health.GPUs) == 0 && health.Health.GPUNote == "" {
		t.Errorf("health lists no GPU and gives no reason: %+v", health.Health)
	}

	caps := c.do(&protocol.Request{Op: protocol.OpCaps})
	routeMustOp(t, caps, protocol.OpCaps, "capabilities")
	if caps.Caps == nil || !caps.Caps.HostTelemetry || !caps.Caps.Inventory {
		t.Fatalf("capabilities = %+v", caps.Caps)
	}
	if !caps.Caps.GPUTelemetry && caps.Caps.Note == "" {
		t.Errorf("capabilities reports no GPU telemetry and gives no reason: %+v", caps.Caps)
	}
	if caps.Caps.GPUTelemetry != (caps.Caps.GPUSource != "") {
		t.Errorf("gpu_telemetry=%v with gpu_source=%q", caps.Caps.GPUTelemetry, caps.Caps.GPUSource)
	}
}

// A sequence number names a record, so a peer may choose one only where no
// record can be: above every number the session has assigned. One that was
// used, or lies below one that was, is refused before anything runs, and the
// record that has the number is left as it was.
func TestRouteExecRefusesASeqThatCouldNameAnExistingRecord(t *testing.T) {
	h := routeStart(t, 0)
	c := h.dial(t)

	c.send(&protocol.Request{Op: protocol.OpExec, Seq: 7, Cmd: "echo seven", TimeoutS: 30})
	ack := c.recv(10 * time.Second)
	if ack.Op != protocol.OpAck || ack.Seq != 7 {
		t.Fatalf("exec with seq 7 on a new session = %+v, want ack 7", ack)
	}
	for done := ack; done.Op != protocol.OpDone; {
		done = c.recv(20 * time.Second)
	}
	next, _ := c.run("", "echo eight")
	if next.Seq != 8 {
		t.Errorf("the next assigned seq after a chosen 7 is %d, want 8", next.Seq)
	}

	marker := filepath.Join(t.TempDir(), "ran")
	for _, seq := range []int{7, 8, 3, -1} {
		r := c.do(&protocol.Request{Op: protocol.OpExec, Seq: seq, Cmd: "echo overwritten; touch " + marker, TimeoutS: 30})
		if r.Op != protocol.OpError || r.ErrorCode != "seq_used" {
			t.Fatalf("exec with seq %d after 8 commands' worth of numbers = %+v, want error seq_used", seq, r)
		}
	}
	if routeExists(marker) {
		t.Fatal("a command with a refused seq was run")
	}
	for seq, want := range map[int]string{7: "seven", 8: "eight"} {
		if r := c.do(&protocol.Request{Op: protocol.OpRead, Seq: seq}); len(r.DataLines) != 1 || r.DataLines[0] != want {
			t.Errorf("record %d holds %q after the refused execs, want %q", seq, r.DataLines, want)
		}
	}
	sess, _ := h.d.controller.GetSession(h.primary)
	for _, name := range []string{"cmd.3", "cmd.-1"} {
		if routeExists(filepath.Join(sess.Dir, name)) {
			t.Errorf("a refused seq left a record directory %s", name)
		}
	}
	// A refusal assigns nothing: the counter is where it was.
	if after, _ := c.run("", "echo nine"); after.Seq != 9 {
		t.Errorf("after the refused execs the next seq is %d, want 9", after.Seq)
	}
	if s := h.routeSessions(t)[h.primary]; s.LastSeq != 9 {
		t.Errorf("last_seq = %d, want 9", s.LastSeq)
	}
}
