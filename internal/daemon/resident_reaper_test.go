package daemon

import (
	"testing"
	"time"
)

// The resident inventory is not a client: a pass of the poller
// neither takes a lease nor resets the reaper's clock, so a daemon that
// nobody holds still goes away after its orphan grace while its inventory
// keeps reading libvirt, and the poller ends with it. Driven by the real
// reaper loop against the stand-in hypervisor.
//
// Whole passes are made to fall between the reaper's decision and its
// re-check, however the machine schedules the two loops. The reaper calls a
// reap off when any activity was recorded in that window, so a pass that
// counted as activity would call off every one of them.
func TestUnleasedDaemonWithAResidentInventoryStillReapsItself(t *testing.T) {
	t.Parallel()
	hv := newFakeHypervisor(t)
	app, db := hv.addGuest("app01"), hv.addGuest("db01")
	polled := newSlowLibvirt(hv) // counts the passes; nothing is held back

	stopped := make(chan struct{})
	var answered func()
	h := routeStartWith(t, 400*time.Millisecond, func(d *Daemon) {
		d.exitFn = func() { d.Shutdown(); close(stopped) }
		d.reaperTick = 50 * time.Millisecond
		d.ResidentInventory = true
		d.ResidentInterval = 20 * time.Millisecond
		d.residentDial = dialTo(polled, true, nil)
		wait, release := reapGate(t)
		answered = release
		d.reapDecided = func() {
			wait()
			// A pass lists the domains once, at its beginning: when the
			// fourth from here begins, three have run to their end.
			for want := polled.listCalls() + 4; polled.listCalls() < want && t.Context().Err() == nil; {
				time.Sleep(5 * time.Millisecond)
			}
		}
	})
	answered()

	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("a daemon whose resident inventory polled every 20 ms was still serving 15 s after its 400 ms grace: a pass of the poller must not count as client activity")
	}

	// Everything of the inventory below is read only now that the daemon has
	// stopped: d.resident belongs to Start's goroutine.
	if n := h.d.controller.SessionCount(); n != 0 {
		t.Errorf("the daemon stopped with %d sessions left", n)
	}
	ri := h.d.resident
	if ri == nil {
		t.Fatal("the daemon stopped without ever starting the resident inventory it was asked for")
	}
	select {
	case <-ri.done:
	case <-time.After(5 * time.Second):
		t.Error("the resident poller was still running 5 s after the daemon stopped")
	}
	if _, passes := ri.lastPass(); passes < 3 {
		t.Errorf("the poller ran %d pass(es) before the daemon was reaped, want at least the 3 the reaper waited for", passes)
	}
	for _, g := range []*fakeGuest{app, db} {
		if _, ok := ri.store.get(uuidString(g.dom.UUID)); !ok {
			t.Errorf("the inventory holds nothing of %s, so it never read it", g.dom.Name)
		}
		if n := len(g.agent.names()); n != 0 {
			t.Errorf("the resident inventory called %s's agent %d time(s): it reads libvirt and never a guest", g.dom.Name, n)
		}
	}
}
