package daemon

import (
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The reaper decides on a snapshot of the lease state. A client that comes
// back between that decision and the removal must keep its session: its
// request counted as activity, so the grace starts over. The window is made
// deterministic with the reaper's test hook, which runs a real request
// through the socket at exactly that point; without the re-check under the
// admission lock the session would be removed after the request was served.
func TestARequestBetweenTheReapDecisionAndTheRemovalKeepsItsSession(t *testing.T) {
	var c *routeClient
	var answered protocol.Response
	comeBack := false
	h := routeStartWith(t, time.Minute, func(d *Daemon) {
		d.reapDecided = func() {
			if comeBack {
				answered = c.do(&protocol.Request{Op: protocol.OpPeek})
			}
		}
	})
	c = h.dial(t)
	late := time.Now().Add(time.Hour) // far past the grace of an unleased, idle daemon

	comeBack = true
	if h.d.reapTick(late) {
		t.Fatal("the reaper stopped the daemon although a client came back")
	}
	if answered.Op == "" || answered.Op == protocol.OpError {
		t.Fatalf("the request in the window was not served: %+v", answered)
	}
	if _, ok := h.d.controller.GetSession(h.primary); !ok {
		t.Fatal("the session of the client that came back was reaped")
	}
	r := c.do(&protocol.Request{Op: protocol.OpList})
	routeMustOp(t, r, protocol.OpSessions, "list after the called-off reap")
	if len(r.Sessions) != 1 || !r.Sessions[0].Alive {
		t.Errorf("sessions after the called-off reap: %+v", r.Sessions)
	}

	// The control: with nobody coming back, the same decision is carried out.
	comeBack = false
	if !h.d.reapTick(late) {
		t.Fatal("an idle, unleased daemon was not reaped: the test above would prove nothing")
	}
	if n := h.d.controller.SessionCount(); n != 0 {
		t.Errorf("%d sessions left after the reap", n)
	}
}

// A spawn that is admitted after the last session was reaped does not hand
// out a session of a daemon that is stopping.
func TestNoSpawnAfterTheLastSessionWasReaped(t *testing.T) {
	stopped := make(chan struct{})
	var once sync.Once
	h := routeStartWith(t, time.Minute, func(d *Daemon) {
		// The daemon is left serving, as in the moment before it stops. Its
		// own reaper loop goes on ticking after this test, and may call this
		// again once the grace has passed.
		d.exitFn = func() { once.Do(func() { close(stopped) }) }
	})
	t.Cleanup(h.d.Shutdown)
	if !h.d.reapTick(time.Now().Add(time.Hour)) {
		t.Fatal("an idle, unleased daemon was not reaped")
	}
	<-stopped
	r := h.dial(t).do(&protocol.Request{Op: protocol.OpSpawn})
	if r.Op != protocol.OpError || h.d.controller.SessionCount() != 0 {
		t.Errorf("spawn on a daemon whose last session was reaped: %+v, %d sessions", r, h.d.controller.SessionCount())
	}
}
