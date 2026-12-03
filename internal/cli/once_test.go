package cli

import (
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

// --once: connect, answer, leave nothing behind.

// onceDaemon is a daemon that ends sessions when asked to: `list` reports
// the ones still alive.
func onceDaemon(t *testing.T, sessions ...protocol.SessionInfo) *scriptedDaemon {
	t.Helper()
	var d *scriptedDaemon
	d = startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpKill {
			return false
		}
		d.mu.Lock()
		var left []protocol.SessionInfo
		for _, s := range d.Sessions {
			if s.SID != req.SID {
				left = append(left, s)
			}
		}
		d.Sessions = left
		if left == nil {
			d.Sessions = []protocol.SessionInfo{}
		}
		d.mu.Unlock()
		c.send(&protocol.Response{Op: protocol.OpOK})
		return true
	})
	d.Sessions = sessions
	return d
}

func (d *scriptedDaemon) alive() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var names []string
	for _, s := range d.Sessions {
		names = append(names, s.Name)
	}
	return names
}

func withOnce(t *testing.T, outcomes map[string]*connectOutcome) {
	t.Helper()
	savedFn, savedReap := connectOneFn, onceReap
	t.Cleanup(func() { connectOneFn, onceReap = savedFn, savedReap })
	onceReap = func([]string) {}
	var mu sync.Mutex
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		mu.Lock()
		defer mu.Unlock()
		o := *outcomes[target]
		o.Target = target
		if o.Name == "" {
			o.Name = name
		}
		return &o, nil
	}
}

func TestOnceLeavesNothingBehind(t *testing.T) {
	ses := func(sid, name string, primary bool) protocol.SessionInfo {
		return protocol.SessionInfo{SID: sid, Name: name, Host: "h", User: "ops", Primary: primary, Alive: true}
	}
	// hv1: this call starts the daemon. hv2: a daemon is there with someone's
	// session; this call spawns its own. hv3: the caller's session exists.
	// hv4: this call starts the daemon, and somebody spawns onto it meanwhile.
	started := onceDaemon(t)
	started.Sessions = []protocol.SessionInfo{ses(started.SID, "x-hv1", true)}
	spawnedSID, otherSID := testSID(t), testSID(t)
	shared := onceDaemon(t)
	shared.Sessions = []protocol.SessionInfo{ses(shared.SID, "theirs", true), ses(spawnedSID, "x-hv2", false)}
	reused := onceDaemon(t)
	reused.Sessions = []protocol.SessionInfo{ses(reused.SID, "x-hv3", true)}
	joined := onceDaemon(t)
	joined.Sessions = []protocol.SessionInfo{ses(joined.SID, "x-hv4", true), ses(otherSID, "somebody", false)}
	withOnce(t, map[string]*connectOutcome{
		"hv1": {SID: started.SID, Sock: started.Sock, Status: "started"},
		"hv2": {SID: spawnedSID, Sock: shared.Sock, Status: "spawned"},
		"hv3": {SID: reused.SID, Sock: reused.Sock, Status: "reused"},
		"hv4": {SID: joined.SID, Sock: joined.Sock, Status: "started"},
	})
	cf := &connectFlags{hosts: "hv1,hv2,hv3,hv4", name: "x", once: true}
	hosts, each, err := cf.plannedSessions("", "")
	if err != nil || each != "x-hv1,x-hv2,x-hv3,x-hv4" {
		t.Fatalf("planned %q: %v", each, err)
	}
	var said string
	connectLines := censustest.CaptureStdout(t, func() {
		if err := cf.connectFirst(hosts); err != nil {
			t.Fatal(err)
		}
	})
	if connectLines != "" {
		t.Errorf("a one-shot advertised sessions that will be gone:\n%s", connectLines)
	}
	nextHint = "next: something"
	said = censustest.CaptureStdout(t, cf.leaveNothing)
	if got := started.alive(); len(got) != 0 {
		t.Errorf("the daemon this call started still has %v", got)
	}
	if got := strings.Join(shared.alive(), " "); got != "theirs" {
		t.Errorf("on a daemon that was there: %q left, want only the session that was not ours", got)
	}
	if got := strings.Join(reused.alive(), " "); got != "x-hv3" || len(reused.requests(protocol.OpKill)) != 0 {
		t.Errorf("a session that already existed was touched: %q, %d kill(s)", got, len(reused.requests(protocol.OpKill)))
	}
	if got := strings.Join(joined.alive(), " "); got != "x-hv4 somebody" || len(joined.requests(protocol.OpKill)) != 0 {
		t.Errorf("a daemon with another live session was stopped: %q", got)
	}
	if want := "# once: 2 session(s) closed; left open: x-hv4 (1 other session(s) use the daemon this call started on hv4: somebody) — close with: hauntty kill <name>\n"; said != want {
		t.Errorf("cf.leaveNothing said\n%q, want\n%q", said, want)
	}
	if nextHint != "" {
		t.Errorf("a one-shot ends with %q", nextHint)
	}
	// Run twice, it does nothing the second time.
	if again := censustest.CaptureStdout(t, cf.leaveNothing); again != "" {
		t.Errorf("a second cf.leaveNothing said %q", again)
	}

	// Nothing but what it opened: the clean case says so in one line.
	only := onceDaemon(t)
	only.Sessions = []protocol.SessionInfo{ses(only.SID, "once-hv9", true)}
	withOnce(t, map[string]*connectOutcome{"hv9": {SID: only.SID, Sock: only.Sock, Status: "started"}})
	cf = &connectFlags{hosts: "hv9", once: true}
	hosts, each, err = cf.plannedSessions("", "")
	if err != nil || !strings.HasPrefix(each, "once") || !strings.HasSuffix(each, "-hv9") || cf.name == "" {
		t.Fatalf("--once without --name planned %q (%v): it names its own sessions", each, err)
	}
	first := cf.name
	cf.name = ""
	if _, _, _ = cf.plannedSessions("", ""); cf.name == first {
		t.Error("two one-shots chose the same session prefix")
	}
	censustest.CaptureStdout(t, func() { _ = cf.connectFirst(hosts) })
	if said := censustest.CaptureStdout(t, cf.leaveNothing); said != "# once: 1 session(s) opened and closed by this call, nothing left behind\n" || len(only.alive()) != 0 {
		t.Errorf("said %q, left %v", said, only.alive())
	}

	// --once is about what --connect opened.
	cf.hosts, cf.name = "", ""
	if _, _, err := cf.plannedSessions("x-a", ""); err == nil || !strings.Contains(err.Error(), "--once closes what --connect opened") {
		t.Errorf("--once without --connect: %v", err)
	}
	// Without --once nothing is closed.
	cf.once, cf.opened = false, []*connectOutcome{{SID: reused.SID, Sock: reused.Sock, Status: "started"}}
	cf.leaveNothing()
	if len(reused.requests(protocol.OpKill)) != 0 {
		t.Error("a call without --once closed a session")
	}
	// The exit status is the command's: --once runs after it, whatever it returned.
	ran := false
	probe := &cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error { ran = true; return &ExitError{Code: 3, Silent: true} }}
	pf := &connectFlags{}
	pf.bind(probe)
	pf.once, pf.opened = true, []*connectOutcome{{SID: only.SID, Sock: only.Sock, Status: "reused"}}
	var ee *ExitError
	if err := probe.RunE(probe, nil); !ran || !errors.As(err, &ee) || ee.Code != 3 || pf.opened != nil {
		t.Errorf("a failing command under --once returned %v (ran=%v, undone=%v)", err, ran, pf.opened == nil)
	}
	for _, c := range []string{"inventory", "exec", "kernel", "wait"} {
		cmd, _, _ := rootCmd.Find([]string{c})
		if cmd.Flags().Lookup("once") == nil {
			t.Errorf("%s has no --once", c)
		}
	}
}

// --once cleans up after what it closed and nothing else: another agent's
// socket that is slow to answer is left alone.
func TestOnceReapsOnlyWhatItClosed(t *testing.T) {
	savedKill := killTunnel
	t.Cleanup(func() { killTunnel = savedKill })
	var killed []string
	killTunnel = func(sid string) { killed = append(killed, sid) }
	// Another agent's daemon: alive, slow to answer.
	other := testSID(t)
	otherSock := protocol.SocketPath(other)
	ln, err := net.Listen("unix", otherSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { time.Sleep(3 * time.Second); c.Close() }(c)
		}
	}()
	// What --once closed: a socket nothing answers on any more.
	mine := testSID(t)
	mineSock := protocol.SocketPath(mine)
	if err := os.WriteFile(mineSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reapSIDs([]string{mine})
	if _, err := os.Stat(otherSock); err != nil {
		t.Errorf("another agent's socket was removed: %v", err)
	}
	if _, err := os.Stat(mineSock); err == nil {
		t.Error("the closed session's socket is still there")
	}
	if strings.Join(killed, " ") != mine {
		t.Errorf("forwarders ended: %v, want only %s", killed, mine)
	}
}
