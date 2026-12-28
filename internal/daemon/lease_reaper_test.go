package daemon

import (
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// reapListUntil polls list until ok accepts the answer, and returns it.
func reapListUntil(t *testing.T, h *routeHost, what string, ok func(protocol.Response) bool) protocol.Response {
	t.Helper()
	c := h.dial(t)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r := c.do(&protocol.Request{Op: protocol.OpList})
		routeMustOp(t, r, protocol.OpSessions, "list")
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("list never showed %s; last answer: leases=%d orphaned_since=%q", what, r.Leases, r.OrphanedSince)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// reapGate holds back a reap that the reaper has decided on, for a test that
// has to look at a daemon with a short grace before it goes: how soon the
// test's own goroutines run is the machine's business and not the daemon's.
// wait goes into Daemon.reapDecided and blocks there until release is called
// or the test ends. The decision itself is the daemon's, on its own clock, and
// so is the re-check after it: a held reap is still called off by activity.
func reapGate(t *testing.T) (wait, release func()) {
	open := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(open) }) }
	t.Cleanup(release)
	return func() { <-open }, release
}

// The grace is the time a client has to arrive, so it starts when the
// daemon's socket is there to be reached and not when the daemon was made:
// what the start itself took (a shell on a loaded host takes seconds) is not
// taken from the client.
func TestTheGraceStartsWhenTheDaemonCanBeReached(t *testing.T) {
	made := time.Now().Add(-2 * time.Hour)
	h := routeStartWith(t, time.Hour, func(d *Daemon) {
		d.leasesInit(made) // as if the start had taken two hours
	})
	_, idle := h.d.leaseState()
	if sock, err := os.Lstat(h.link); err != nil {
		t.Fatal(err)
	} else if idle.Before(sock.ModTime()) {
		t.Errorf("the orphan clock started at %s, before the socket was published at %s", idle, sock.ModTime())
	}
	if h.d.reapTick(time.Now()) {
		t.Error("a daemon that had only just become reachable was reaped: its start was counted against the grace")
	}
}

// A lease is a connection: it is acknowledged once with the number of leases
// held, counted by list for as long as it stays open, and dropped when its
// holder goes away. The daemon is orphaned again only when the LAST one
// drops, and from that moment, not from when it was first started.
func TestLeaseOverTheSocketIsHeldByTheConnection(t *testing.T) {
	t.Parallel()
	h := routeStart(t, time.Hour)

	first := h.dial(t)
	ack := first.do(&protocol.Request{Op: protocol.OpLease, Client: "ops@node01 via 192.0.2.10"})
	if ack.Op != protocol.OpOK || ack.Leases != 1 || ack.OrphanGraceS != 3600 {
		t.Fatalf("lease = %+v, want ok with 1 lease and the grace", ack)
	}
	second := h.dial(t)
	if r := second.do(&protocol.Request{Op: protocol.OpLease}); r.Op != protocol.OpOK || r.Leases != 2 {
		t.Fatalf("second lease = %+v, want 2 leases", r)
	}
	if r := reapListUntil(t, h, "two leases", func(r protocol.Response) bool { return r.Leases == 2 }); r.OrphanedSince != "" {
		t.Errorf("a leased daemon reports orphaned_since %q", r.OrphanedSince)
	}

	// The lease connection carries nothing after its acknowledgement: bytes
	// sent on it are not requests.
	first.send(&protocol.Request{Op: protocol.OpKill, SID: "not-a-session"})
	first.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var extra protocol.Response
	if err := first.dec.Decode(&extra); err == nil {
		t.Errorf("a lease connection answered a later frame: %+v", extra)
	}

	first.conn.Close()
	one := reapListUntil(t, h, "one lease after the first holder left", func(r protocol.Response) bool { return r.Leases == 1 })
	if one.OrphanedSince != "" {
		t.Errorf("one lease is still held, yet orphaned_since = %q", one.OrphanedSince)
	}
	if h.d.reapTick(time.Now().Add(48 * time.Hour)) {
		t.Fatal("the reaper ended a daemon that holds a lease")
	}

	dropAfter := time.Now().Add(-time.Second)
	second.conn.Close()
	none := reapListUntil(t, h, "no lease after the last holder left", func(r protocol.Response) bool { return r.Leases == 0 })
	since, err := time.Parse(time.RFC3339, none.OrphanedSince)
	if err != nil {
		t.Fatalf("orphaned_since = %q: %v", none.OrphanedSince, err)
	}
	if since.Before(dropAfter.Truncate(time.Second)) {
		t.Errorf("orphaned_since = %s is before the last lease dropped (%s): the grace must start at the drop", since, dropAfter)
	}
	if len(none.Sessions) != 1 || !none.Sessions[0].Alive {
		t.Errorf("dropping a lease ended the session: %+v", none.Sessions)
	}
}

// Asking a daemon about itself is not using it. A monitor that polls list or
// health, a census, a guest sweep and a lease attempt leave the idle clock
// where it was, so an orphaned daemon that is only being looked at is still
// reaped. A request that drives a session moves the clock.
func TestObservationIsNotSessionActivity(t *testing.T) {
	routeNoLibvirt(t, false)
	h := routeStart(t, time.Hour)
	c := h.dial(t)

	_, idle0 := h.d.leaseState()
	if idle0.IsZero() {
		t.Fatal("a daemon with no lease has no idle start")
	}
	time.Sleep(15 * time.Millisecond)

	observers := []*protocol.Request{
		{Op: protocol.OpList},
		{Op: protocol.OpHealth},
		{Op: protocol.OpCaps},
		{Op: protocol.OpInventory, GuestParallel: 4096}, // refused: no census is taken here
		{Op: protocol.OpGuestList},
		{Op: protocol.OpGuestPull, VM: "vm01", Path: "/etc/x"},
	}
	for _, req := range observers {
		c.do(req)
		if _, idle := h.d.leaseState(); !idle.Equal(idle0) {
			t.Errorf("%s moved the idle clock from %s to %s", req.Op, idle0, idle)
		}
	}
	// With the grace already elapsed on that clock, the reaper acts although
	// the daemon was queried the whole time.
	_, idleNow := h.d.leaseState()
	if !h.d.reapTick(idleNow.Add(time.Hour + time.Second)) {
		t.Error("a daemon that was only observed was not reaped at the end of its grace")
	}
}

// The other half: every request that drives a session counts as activity.
func TestSessionRequestsAreActivity(t *testing.T) {
	h := routeStart(t, time.Hour)
	c := h.dial(t)
	for _, req := range []*protocol.Request{
		{Op: protocol.OpPeek},
		{Op: protocol.OpPoll, Seq: 1},
		{Op: protocol.OpRead, Seq: 1},
		{Op: protocol.OpInput, Input: "\n"},
		{Op: protocol.OpPull, Path: "/nonexistent"},
		{Op: protocol.OpWait, Seq: 99},
	} {
		_, before := h.d.leaseState()
		time.Sleep(5 * time.Millisecond)
		c.do(req)
		if _, after := h.d.leaseState(); !after.After(before) {
			t.Errorf("%s did not count as client activity", req.Op)
		}
	}
	_, last := h.d.leaseState()
	if h.d.reapTick(last.Add(59 * time.Minute)) {
		t.Error("reaped within the grace after client activity")
	}
}

// A request the daemon refuses before it acts is not a client at work: an
// op it does not know (a newer client probing, or a local process sending
// garbage), a session it does not have, and a request whose own fields are
// out of range. Each is answered with an error and leaves the idle clock
// where it was, so it cannot keep an orphaned daemon alive.
func TestARefusedRequestIsNotActivity(t *testing.T) {
	h := routeStart(t, time.Hour)
	c := h.dial(t)
	_, idle0 := h.d.leaseState()
	time.Sleep(15 * time.Millisecond)
	for _, req := range []*protocol.Request{
		{Op: "no-such-op"},
		{Op: "exec2", Cmd: "true"},
		{Op: protocol.OpExec, Cmd: "true", SID: "no-such-session"},
		{Op: protocol.OpPeek, SID: "no-such-session"},
		{Op: protocol.OpExec, Cmd: "true", TimeoutS: -1},
		{Op: protocol.OpWait, Seq: 1, TimeoutS: protocol.MaxTimeoutS + 1},
		{Op: protocol.OpInventory, NestDeploy: true, GuestParallel: 4096},
	} {
		r := c.do(req)
		if r.Op != protocol.OpError {
			t.Errorf("%s %+v was not refused: %+v", req.Op, req, r)
		}
		if _, idle := h.d.leaseState(); !idle.Equal(idle0) {
			t.Errorf("%s (%s) moved the idle clock from %s to %s", req.Op, r.Error, idle0, idle)
		}
	}
	_, idleNow := h.d.leaseState()
	if !h.d.reapTick(idleNow.Add(time.Hour + time.Second)) {
		t.Error("a daemon that was only sent refused requests was not reaped at the end of its grace")
	}
}

// Two holders, in the registry itself: the daemon stays leased until both
// are gone, and a lease taken by an orphaned daemon clears the orphan clock.
func TestSecondLeaseKeepsTheDaemonLeased(t *testing.T) {
	d, exits := newTestDaemon(t, time.Minute)
	t0 := time.Now().Add(-time.Hour)
	d.leasesInit(t0)
	addFake(d, "aaaaaaaa", true)

	a1, a2 := net.Pipe()
	b1, b2 := net.Pipe()
	defer a2.Close()
	defer b2.Close()
	if n := d.addLease(a1, "a"); n != 1 {
		t.Fatalf("first lease counted %d", n)
	}
	if n := d.addLease(b1, "b"); n != 2 {
		t.Fatalf("second lease counted %d", n)
	}
	d.dropLease(a1)
	if held, idle := d.leaseState(); held != 1 || !idle.IsZero() {
		t.Fatalf("after one of two leases dropped: held=%d idle=%v, want 1 and no idle start", held, idle)
	}
	if d.reapTick(time.Now().Add(24*time.Hour)) || *exits != 0 || d.controller.SessionCount() != 1 {
		t.Fatal("reaped while one lease was still held")
	}
	// Dropping a connection that holds no lease changes nothing.
	d.dropLease(a1)
	if held, _ := d.leaseState(); held != 1 {
		t.Fatalf("dropping an unknown holder changed the count to %d", held)
	}
	d.dropLease(b1)
	held, idle := d.leaseState()
	if held != 0 || idle.IsZero() || time.Since(idle) > 5*time.Second {
		t.Fatalf("after the last lease dropped: held=%d idle=%v, want 0 and an idle start of now", held, idle)
	}
}

// A daemon that is started and never leased goes away by itself: this is
// what keeps a bootstrap that failed after the start from leaving a daemon
// and its shell behind. Driven by the real reaper loop, so it takes one tick.
func TestUnleasedDaemonReapsItselfAndStops(t *testing.T) {
	stopped := make(chan struct{})
	var looked func()
	h := routeStartWith(t, 50*time.Millisecond, func(d *Daemon) {
		d.exitFn = func() { d.Shutdown(); close(stopped) }
		d.reaperTick = 100 * time.Millisecond
		d.reapDecided, looked = reapGate(t)
	})
	pid := h.routeSessions(t)[h.primary].PID
	looked()

	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("an unleased daemon with a 50 ms grace and a 100 ms reaper tick was still serving 15 s later")
	}
	if n := h.d.controller.SessionCount(); n != 0 {
		t.Errorf("the daemon stopped with %d sessions left", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("the reaped session's shell (pid %d) is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if routeExists(h.link) || routeExists(h.sock) {
		t.Errorf("the stopped daemon left its socket or its published name behind")
	}
}
