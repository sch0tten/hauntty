package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func execVia(t *testing.T, d *Daemon, sess *Session, req *protocol.Request) protocol.Response {
	t.Helper()
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	dec := protocol.NewDecoder(cli)
	out := make(chan protocol.Response, 4)
	go func() {
		for {
			var r protocol.Response
			if err := dec.Decode(&r); err != nil {
				return
			}
			out <- r
		}
	}()
	go d.handleExec(protocol.NewEncoder(srv), sess, req)
	select {
	case r := <-out:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no ack/error from handleExec")
		return protocol.Response{}
	}
}

func TestExecOnBusySessionFailsFastOrQueuesVisibly(t *testing.T) {
	c, sess := newTestController(t)
	d := &Daemon{controller: c}

	cmd, release := held(t)
	first := execVia(t, d, sess, &protocol.Request{Op: protocol.OpExec, Cmd: cmd, TimeoutS: 20})
	if first.Op != protocol.OpAck {
		t.Fatalf("first exec: %+v", first)
	}

	busy := execVia(t, d, sess, &protocol.Request{Op: protocol.OpExec, Cmd: "echo second", IfBusy: "fail"})
	if busy.Op != protocol.OpError || busy.ErrorCode != "session_busy" || busy.QueuedBehind != first.Seq {
		t.Fatalf("expected session_busy behind seq %d, got %+v", first.Seq, busy)
	}
	// The refusal must not consume a seq.
	if sess.Seq() != first.Seq {
		t.Fatalf("refused exec consumed a seq: now %d", sess.Seq())
	}

	queued := execVia(t, d, sess, &protocol.Request{Op: protocol.OpExec, Cmd: "echo third"})
	if queued.Op != protocol.OpAck || queued.QueuedBehind != first.Seq {
		t.Fatalf("legacy queueing must still ack and say what it waits behind: %+v", queued)
	}
	release()
	w := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, Seq: queued.Seq, TimeoutS: 15}, 15*time.Second)
	if w.RC == nil || *w.RC != 0 || w.StdoutLines != 1 {
		t.Fatalf("queued command should complete with counts: %+v", w)
	}
}

// stoppableDaemon starts a daemon whose stop can be observed: stopped is
// closed after it shut itself down through exitFn.
func stoppableDaemon(t *testing.T) (h *routeHost, stopped <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{})
	h = routeStartWith(t, 0, func(d *Daemon) {
		d.exitFn = func() { d.Shutdown(); close(ch) }
	})
	return h, ch
}

// The primary session is the daemon: ending it ends every other session on
// the host. The daemon itself refuses that while other sessions are alive,
// whoever sends the frame, unless the request says stop_daemon; a refused
// kill ends nothing and the daemon goes on serving.
func TestKillOfThePrimaryIsRefusedWhileOtherSessionsLive(t *testing.T) {
	h, stopped := stoppableDaemon(t)
	c := h.dial(t)
	side := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "side"})
	routeMustOp(t, side, protocol.OpOK, "spawn")

	for _, ref := range []string{h.primary, h.name} {
		r := c.do(&protocol.Request{Op: protocol.OpKill, SID: ref})
		if r.Op != protocol.OpError || r.ErrorCode != "primary_has_sessions" {
			t.Fatalf("kill %s with a spawned session alive = %+v, want error primary_has_sessions", ref, r)
		}
		for _, want := range []string{"side", side.SID, "stop_daemon", "--daemon"} {
			if !strings.Contains(r.Error, want) {
				t.Errorf("the refusal does not name %q: %s", want, r.Error)
			}
		}
	}
	select {
	case <-stopped:
		t.Fatal("a refused kill stopped the daemon")
	default:
	}
	if left := h.routeSessions(t); len(left) != 2 || !left[h.primary].Alive || !left[side.SID].Alive {
		t.Fatalf("after the refused kills: %+v, want both sessions alive", left)
	}
	if _, done := c.run("side", "echo still-here"); done.RC == nil || *done.RC != 0 {
		t.Errorf("the spawned session does not run commands after the refused kill: %+v", done)
	}

	// With the other session gone the same frame is a plain stop.
	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: "side"}), protocol.OpOK, "kill side")
	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: h.primary}), protocol.OpOK, "kill of a primary that is alone")
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop after its primary, alone, was killed")
	}
}

// stop_daemon is the explicit form: the primary and every other session
// end, the kill is acknowledged first, the daemon then ends the connection
// and removes its published name.
func TestKillWithStopDaemonStopsTheDaemon(t *testing.T) {
	t.Parallel()
	h, stopped := stoppableDaemon(t)
	c := h.dial(t)
	side := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "side"})
	routeMustOp(t, side, protocol.OpOK, "spawn")
	sessions := h.routeSessions(t)

	// On a spawned session the field permits nothing more than the kill.
	extra := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "extra"})
	routeMustOp(t, extra, protocol.OpOK, "spawn")
	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: "extra", StopDaemon: true}), protocol.OpOK, "kill extra with stop_daemon")
	select {
	case <-stopped:
		t.Fatal("stop_daemon on a spawned session stopped the daemon")
	case <-time.After(200 * time.Millisecond):
	}

	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: h.primary, StopDaemon: true}), protocol.OpOK, "kill of the primary with stop_daemon")
	if frames := c.closed(10 * time.Second); len(frames) != 0 {
		t.Errorf("frames after the acknowledgement: %+v", frames)
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop")
	}
	if routeExists(h.link) || routeExists(h.sock) {
		t.Error("a stopped daemon left its socket or its published name")
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, s := range sessions {
		for pidAlive(s.PID) {
			if time.Now().After(deadline) {
				t.Fatalf("the shell of session %s (pid %d) outlived the daemon", s.Name, s.PID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// Once a kill has decided to stop the daemon, no session is added: it would
// be handed to its caller and ended in the same moment.
func TestSpawnIsRefusedWhileTheDaemonStops(t *testing.T) {
	c, _ := newTestController(t)
	d := &Daemon{controller: c}
	d.stopping = true
	sess := &Session{SID: "0a0a0a0a"}
	if err := d.register(sess); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Fatalf("register on a stopping daemon = %v, want a refusal", err)
	}
	if _, ok := c.GetSession(sess.SID); ok {
		t.Error("the refused session was registered")
	}
}

// Nothing in this package ends the process. A daemon stops by Shutdown,
// which returns Start to its caller; code that called os.Exit instead would
// end a test binary with status 0 and skip whatever the caller still had to
// do.
func TestPackageNeverExitsTheProcess(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 20 {
		t.Fatalf("package sources: %d files, %v", len(files), err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if strings.Contains(code, "os.Exit(") || strings.Contains(code, "log.Fatal") || strings.Contains(code, "syscall.Exit(") {
				t.Errorf("%s:%d ends the process: %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
}
