package daemon

import (
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The resident inventory's poller, against the stand-in
// hypervisor and on a fake clock (testing/synctest): the interval, the
// deadline of a call and of a pass, what a hung libvirt costs, and what the
// memory may serve to a census.

const gpuHostdevXML = `<domain type='kvm'><name>x</name><devices>
  <hostdev mode='subsystem' type='pci' managed='yes'>
    <source><address domain='0x0000' bus='0x41' slot='0x00' function='0x0'/></source>
  </hostdev>
</devices></domain>`

// slowLibvirt is a hypervisor whose answers can be held back, refused or
// made slow, per call.
type slowLibvirt struct {
	*fakeHypervisor
	mu       sync.Mutex
	hangXML  map[string]chan struct{} // domain name → released when closed
	failXML  map[string]error
	xmlDelay time.Duration
	xmlCalls map[string]int
	lists    int
}

func newSlowLibvirt(h *fakeHypervisor) *slowLibvirt {
	return &slowLibvirt{fakeHypervisor: h, hangXML: map[string]chan struct{}{}, failXML: map[string]error{}, xmlCalls: map[string]int{}}
}

func (s *slowLibvirt) ConnectListAllDomains(n int32, f libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.fakeHypervisor.ConnectListAllDomains(n, f)
}

func (s *slowLibvirt) DomainGetXMLDesc(dom libvirt.Domain, f libvirt.DomainXMLFlags) (string, error) {
	s.mu.Lock()
	s.xmlCalls[dom.Name]++
	hang, fail, delay := s.hangXML[dom.Name], s.failXML[dom.Name], s.xmlDelay
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if fail != nil {
		return "", fail
	}
	return s.fakeHypervisor.DomainGetXMLDesc(dom, f)
}

func (s *slowLibvirt) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *slowLibvirt) listCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

func (s *slowLibvirt) xmlReads(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.xmlCalls[name]
}

// dialTo is a dialer that always hands out conn, and counts.
func dialTo(conn residentLibvirt, readOnly bool, dials *int) residentDialer {
	var mu sync.Mutex
	return func(bool) (residentLibvirt, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if dials != nil {
			*dials++
		}
		return conn, readOnly, nil
	}
}

// stopResident ends a poller and waits for its goroutine, inside a bubble.
func stopResident(ri *residentInventory) {
	ri.close()
	<-ri.done
}

func entryOf(t *testing.T, ri *residentInventory, g *fakeGuest) residentEntry {
	t.Helper()
	e, ok := ri.store.get(uuidString(g.dom.UUID))
	if !ok {
		t.Fatalf("the inventory holds nothing of %s", g.dom.Name)
	}
	return e
}

func TestResidentPollerPassesOnItsInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		app, db := h.addGuest("app01"), h.addGuest("db01")
		app.xml = gpuHostdevXML
		lv := newSlowLibvirt(h)
		dials := 0
		ri := newResidentInventory(time.Minute, dialTo(lv, true, &dials))
		start := time.Now()
		ri.start()
		synctest.Wait()

		// The first pass runs at once.
		if e := entryOf(t, ri, app); len(e.read.pci) != 1 || e.read.pci[0] != cardB || !e.readAt.Equal(start) || e.read.state != "running" {
			t.Errorf("app01 after the first pass: %+v", e)
		}
		if e := entryOf(t, ri, db); len(e.read.pci) != 0 || e.read.unread != "" {
			t.Errorf("db01 after the first pass: %+v", e)
		}
		if p, n := ri.lastPass(); n != 1 || p.listed != 2 || p.read != 2 || p.failed != 0 || p.problem != "" {
			t.Errorf("first pass: %+v (%d passes)", p, n)
		}

		// Nothing happens between two passes, and an unchanged domain's
		// definition is not read again on the next one.
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if _, n := ri.lastPass(); n != 1 {
			t.Errorf("%d passes within one interval", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if _, n := ri.lastPass(); n != 2 {
			t.Fatalf("%d passes after one interval, want 2", n)
		}
		if lv.xmlReads("app01") != 1 || lv.xmlReads("db01") != 1 {
			t.Errorf("unchanged definitions were read again: app01 %d, db01 %d", lv.xmlReads("app01"), lv.xmlReads("db01"))
		}

		// A domain whose state changed is read again; one that is gone is
		// forgotten; a new one is picked up.
		h.mu.Lock()
		db.state = libvirt.DomainShutoff
		db.xml = gpuHostdevXML
		h.guests = h.guests[1:] // app01 is undefined
		h.mu.Unlock()
		gw := h.addGuest("gw01")
		time.Sleep(time.Minute)
		synctest.Wait()
		if _, ok := ri.store.get(uuidString(app.dom.UUID)); ok {
			t.Error("a domain libvirt no longer lists is still held")
		}
		if e := entryOf(t, ri, db); e.read.state != "shut off" || len(e.read.pci) != 1 || !e.readAt.Equal(start.Add(2*time.Minute)) {
			t.Errorf("db01 after its state changed: %+v", e)
		}
		entryOf(t, ri, gw)

		// After the refresh age an unchanged definition is read once more: a
		// device attached to a running domain changes neither id nor state.
		before := lv.xmlReads("gw01")
		time.Sleep(residentRefreshAge)
		synctest.Wait()
		if got := lv.xmlReads("gw01"); got != before+1 {
			t.Errorf("gw01 read %d time(s) over one refresh age, want 1", got-before)
		}
		if dials != 1 {
			t.Errorf("%d connections opened; the poller keeps one", dials)
		}

		stopResident(ri)
		synctest.Wait()
		h.mu.Lock()
		closed := h.closed
		h.mu.Unlock()
		if closed != 1 {
			t.Errorf("the connection was closed %d time(s) when the poller stopped, want 1", closed)
		}
	})
}

// A libvirt call that does not answer ends the pass. The memory keeps what
// it had, with its age, and while that call is still out no later pass
// starts another: a hung libvirtd costs one goroutine, not one a minute.
func TestResidentPollerHungCallEndsThePassAndKeepsTheOldValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		app, db := h.addGuest("app01"), h.addGuest("db01")
		app.xml = gpuHostdevXML
		lv := newSlowLibvirt(h)
		dials := 0
		ri := newResidentInventory(time.Minute, dialTo(lv, true, &dials))
		start := time.Now()
		ri.start()
		synctest.Wait()

		// app01 changes state, so the next pass reads its definition — and
		// libvirt never answers that read.
		hang := make(chan struct{})
		h.mu.Lock()
		app.state = libvirt.DomainPaused
		h.mu.Unlock()
		lv.set(func() { lv.hangXML["app01"] = hang })

		time.Sleep(time.Minute + residentCallTimeout)
		synctest.Wait()
		p, n := ri.lastPass()
		if n != 2 || !strings.Contains(p.problem, "did not answer") || !strings.Contains(p.problem, "app01") {
			t.Fatalf("pass with a hung call: %+v (%d passes)", p, n)
		}
		if took := p.at.Sub(start); took != time.Minute {
			t.Errorf("second pass began %s after the first", took)
		}
		// What was known is still known, as old as it is, and a census is not
		// served it: the domain's state is no longer the one it was read at.
		e := entryOf(t, ri, app)
		if !e.readAt.Equal(start) || e.read.state != "running" || len(e.read.pci) != 1 {
			t.Errorf("the hung read changed the entry: %+v", e)
		}
		r := domainRead{uuid: e.read.uuid, id: e.read.id, state: "paused"}
		if _, ok := ri.serve(&r, time.Now(), residentMaxAge); ok {
			t.Error("an entry read at another state was served")
		}
		entryOf(t, ri, db)

		// Later passes, with the call still out: nothing new is started.
		lists := lv.listCalls()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		p, n = ri.lastPass()
		if n < 4 || !strings.Contains(p.problem, errResidentBusy.Error()) {
			t.Errorf("pass while a call is out: %+v (%d passes)", p, n)
		}
		if lv.listCalls() != lists || lv.xmlReads("app01") != 2 {
			t.Errorf("calls were started behind a hung one: %d list(s), %d read(s) of app01", lv.listCalls()-lists, lv.xmlReads("app01"))
		}

		// libvirt answers again: the next pass is a whole one.
		lv.set(func() { delete(lv.hangXML, "app01") })
		close(hang)
		time.Sleep(time.Minute)
		synctest.Wait()
		p, _ = ri.lastPass()
		if p.problem != "" {
			t.Errorf("pass after libvirt came back: %+v", p)
		}
		if e := entryOf(t, ri, app); e.read.state != "paused" {
			t.Errorf("app01 after libvirt came back: %+v", e)
		}
		if dials != 2 {
			t.Errorf("%d connections opened, want 2: the one of the hung call is given up", dials)
		}
		stopResident(ri)
	})
}

// A pass has a deadline of its own. Past it the pass ends, the domains it
// did not reach keep what was known of them, and the next pass goes on.
func TestResidentPollerPassDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		var names []string
		for i := 1; i <= 10; i++ {
			names = append(names, "qa-"+strconv.Itoa(100+i))
			h.addGuest(names[len(names)-1])
		}
		lv := newSlowLibvirt(h)
		lv.xmlDelay = 4 * time.Second // each under the call deadline; ten of them over the pass deadline
		ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
		ri.start()
		time.Sleep(residentPassTimeout + residentCallTimeout)
		synctest.Wait()

		p, n := ri.lastPass()
		if n != 1 || !strings.Contains(p.problem, "longer than") {
			t.Fatalf("slow pass: %+v (%d passes)", p, n)
		}
		held, _ := ri.store.stats()
		if held == 0 || held >= len(names) {
			t.Errorf("%d of %d domains held after a pass that ran out of time", held, len(names))
		}
		// The next pass reads the ones the first did not reach, and only them.
		lv.set(func() { lv.xmlDelay = 0 })
		time.Sleep(time.Minute)
		synctest.Wait()
		if held, _ := ri.store.stats(); held != len(names) {
			t.Errorf("%d of %d domains held after the next pass", held, len(names))
		}
		for _, n := range names {
			if lv.xmlReads(n) != 1 {
				t.Errorf("%s was read %d time(s) over the two passes, want 1", n, lv.xmlReads(n))
			}
		}
		stopResident(ri)
	})
}

// A read that failed never overwrites a value and never yields "no": the
// entry keeps the devices and the time of the last read that answered.
func TestResidentPollerFailedReadKeepsTheValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		app := h.addGuest("app01")
		app.xml = gpuHostdevXML
		lv := newSlowLibvirt(h)
		ri := newResidentInventory(time.Minute, dialTo(lv, false, nil))
		start := time.Now()
		ri.start()
		synctest.Wait()

		lv.set(func() { lv.failXML["app01"] = errTest("internal error: cannot format domain") })
		for i := 0; i < 12; i++ { // across a refresh age: the definition is asked for again, and refused
			time.Sleep(time.Minute)
			synctest.Wait()
		}
		if lv.xmlReads("app01") < 2 {
			t.Fatalf("the definition was never asked for again (%d read(s))", lv.xmlReads("app01"))
		}
		e := entryOf(t, ri, app)
		if !e.readAt.Equal(start) || len(e.read.pci) != 1 || e.read.unread != "" {
			t.Errorf("a failed read changed the entry: %+v", e)
		}
		if p, _ := ri.lastPass(); p.problem != "" {
			t.Errorf("one refused definition is not a failed pass: %+v", p)
		}
		// It is still served while it is young enough and the domain is as it
		// was read; past the maximum age it is not.
		r := newDomainRead(app.dom, uint8(libvirt.DomainRunning), nil)
		if age, ok := ri.serve(&r, time.Now(), residentMaxAge); !ok || age != 12*time.Minute || len(r.pci) != 1 {
			t.Errorf("serve = %s, %v, %+v", age, ok, r)
		}
		r = newDomainRead(app.dom, uint8(libvirt.DomainRunning), nil)
		if _, ok := ri.serve(&r, start.Add(residentMaxAge), residentMaxAge); ok {
			t.Error("an entry as old as the maximum age was served")
		}
		stopResident(ri)
	})
}

// What a census may be served: an entry younger than the maximum age, of a
// domain whose libvirt id and state are the ones it was read at.
func TestResidentServe(t *testing.T) {
	ri := newResidentInventory(0, dialTo(nil, true, nil))
	if ri.interval != DefaultResidentInterval {
		t.Errorf("interval %s, want the default", ri.interval)
	}
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	held := domainRead{uuid: "u1", name: "app01", id: 7, state: "running", pci: []string{cardB}}
	ri.store.update([]string{"u1"}, []domainRead{held}, t0)
	for _, tc := range []struct {
		name string
		r    domainRead
		at   time.Time
		ok   bool
	}{
		{"as read", domainRead{uuid: "u1", id: 7, state: "running"}, t0.Add(time.Minute), true},
		{"renamed only", domainRead{uuid: "u1", name: "other", id: 7, state: "running"}, t0.Add(time.Minute), true},
		{"restarted: another id", domainRead{uuid: "u1", id: 8, state: "running"}, t0.Add(time.Minute), false},
		{"another state", domainRead{uuid: "u1", id: 7, state: "paused"}, t0.Add(time.Minute), false},
		{"state not known", domainRead{uuid: "u1", id: 7, state: "unknown"}, t0.Add(time.Minute), false},
		{"another domain", domainRead{uuid: "u2", id: 7, state: "running"}, t0.Add(time.Minute), false},
		{"too old", domainRead{uuid: "u1", id: 7, state: "running"}, t0.Add(residentMaxAge), false},
		{"a clock that went back", domainRead{uuid: "u1", id: 7, state: "running"}, t0.Add(-time.Second), false},
	} {
		r := tc.r
		age, ok := ri.serve(&r, tc.at, residentMaxAge)
		if ok != tc.ok {
			t.Errorf("%s: served=%v, want %v", tc.name, ok, tc.ok)
		}
		if ok && (age != tc.at.Sub(t0) || len(r.pci) != 1 || r.pci[0] != cardB) {
			t.Errorf("%s: age %s, read %+v", tc.name, age, r)
		}
		if !ok && (r.pci != nil || r.mdev != nil) {
			t.Errorf("%s: not served, and the read was filled: %+v", tc.name, r)
		}
	}
	var none *residentInventory
	r := domainRead{uuid: "u1", id: 7, state: "running"}
	if _, ok := none.serve(&r, t0, residentMaxAge); ok {
		t.Error("a daemon with no resident inventory served an entry")
	}
	none.close() // a daemon with none closes nothing
}

// A read-only connection that lists the domains and gives no definition:
// the next pass asks on a read-write socket.
func TestResidentPollerLeavesAReadOnlySocketThatGivesNoDefinition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		app := h.addGuest("app01")
		app.xml = gpuHostdevXML
		ro := newSlowLibvirt(h)
		ro.failXML["app01"] = errTest("operation forbidden: read only access prevents virDomainGetXMLDesc")
		rw := newSlowLibvirt(h)
		var asked []bool
		ri := newResidentInventory(time.Minute, func(readWrite bool) (residentLibvirt, bool, error) {
			asked = append(asked, readWrite)
			if readWrite {
				return rw, false, nil
			}
			return ro, true, nil
		})
		ri.start()
		synctest.Wait()
		if _, ok := ri.store.get(uuidString(app.dom.UUID)); ok {
			t.Fatal("a refused definition made an entry")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if e := entryOf(t, ri, app); len(e.read.pci) != 1 {
			t.Errorf("after the read-write pass: %+v", e)
		}
		if len(asked) != 2 || asked[0] || !asked[1] {
			t.Errorf("dials (read-write asked?): %v, want [false true]", asked)
		}
		stopResident(ri)
	})
}

// libvirt cannot be reached at all: every pass says so, nothing is held,
// and the poller goes on trying at its interval.
func TestResidentPollerWithoutLibvirt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := 0
		ri := newResidentInventory(time.Minute, func(bool) (residentLibvirt, bool, error) {
			dials++
			return nil, false, errors.New("dial unix /run/libvirt/libvirt-sock-ro: connect: permission denied")
		})
		ri.start()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		p, n := ri.lastPass()
		if n != 3 || dials != 3 || !strings.Contains(p.problem, "permission denied") {
			t.Errorf("%d passes, %d dials, last %+v", n, dials, p)
		}
		if held, _ := ri.store.stats(); held != 0 {
			t.Errorf("%d domains held with no libvirt", held)
		}
		stopResident(ri)
	})
}

// The poller reaches no guest: its interface has no agent method, the
// stand-in's agents see no call over many passes, and its source names
// neither an agent RPC nor a call that changes a domain.
func TestResidentPollerCannotCallAnAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		guests := []*fakeGuest{h.addGuest("app01"), h.addGuest("db01"), h.addGuest("gw01")}
		guests[0].xml = gpuHostdevXML
		ri := newResidentInventory(time.Minute, dialTo(h, false, nil)) // the read-write socket: full rights, and still none used
		ri.start()
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		stopResident(ri)
		for _, g := range guests {
			if calls := g.agent.names(); len(calls) != 0 {
				t.Errorf("%s's agent was called by the poller: %v", g.dom.Name, calls)
			}
		}
	})

	banned := regexp.MustCompile(`QEMUDomainAgentCommand|agentCall|agentSh|agentProbe|agentIPs|guest-(exec|ping|info|file|network)|DomainInterfaceAddresses|\.lookup\(|Domain(Create|Destroy|Shutdown|Reboot|Reset|Suspend|Resume|Define|Undefine|Attach|Detach|Set|Update|Migrate|Save|Restore)`)
	for _, f := range []string{"resident.go", "resident_store.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if m := banned.FindString(code); m != "" {
				t.Errorf("%s:%d names %s: the resident inventory reads the domain list, a domain's state and its definition, and nothing else", f, i+1, m)
			}
		}
		if !strings.Contains(string(src), "package daemon") {
			t.Errorf("%s: not read", f)
		}
	}
	// The interface is the whole surface: four methods, none of them an
	// agent's or a write.
	var _ residentLibvirt = (*slowLibvirt)(nil)
	src, _ := os.ReadFile("resident.go")
	decl := regexp.MustCompile(`(?s)type residentLibvirt interface \{(.*?)\n\}`).FindStringSubmatch(string(src))
	if decl == nil {
		t.Fatal("residentLibvirt is not declared in resident.go: this test checks nothing")
	}
	var methods []string
	for _, line := range strings.Split(decl[1], "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), "("); ok && name != "" {
			methods = append(methods, name)
		}
	}
	if got := strings.Join(methods, " "); got != "ConnectListAllDomains DomainGetInfo DomainGetXMLDesc Disconnect" {
		t.Errorf("residentLibvirt has the methods %q: a new one is a design decision, not an edit", got)
	}
}

// close does not wait for a libvirt that hangs: the daemon's shutdown calls
// it, and must not be held by it.
func TestResidentCloseDoesNotWaitForLibvirt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHypervisor(t)
		h.addGuest("app01")
		lv := newSlowLibvirt(h)
		hang := make(chan struct{})
		lv.hangXML["app01"] = hang
		ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
		ri.start()
		synctest.Wait() // the first pass is out on the definition of app01
		ri.close()
		ri.close() // twice is once
		<-ri.done
		if p, _ := ri.lastPass(); !strings.Contains(p.problem, "did not answer") {
			t.Errorf("pass cut short by close: %+v", p)
		}
		close(hang)
	})
}

// A census on a daemon with a resident inventory lists the domains and
// reads each one's state itself, as ever; it takes from memory the
// definitions the memory can serve, reads the others, and says how old the
// oldest value it was served is.
func TestCensusTakesDefinitionsFromTheResidentInventory(t *testing.T) {
	h := newFakeHypervisor(t)
	app, db, gw := h.addGuest("app01"), h.addGuest("db01"), h.addGuest("gw01")
	app.xml = gpuHostdevXML
	_ = gw
	lv := newSlowLibvirt(h)
	ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
	ri.pass()
	passAt, _ := ri.lastPass()
	c := &virtConn{l: lv, sock: "fake-libvirt-sock"}
	sys := sysFixture(t, nvidiaCard(cardB, "vfio-pci"))
	census := func(hd hostDomains) *protocol.InventoryInfo {
		inv := &protocol.InventoryInfo{VMs: []protocol.VMInfo{{Name: "app01", State: "running"}, {Name: "db01", State: "running"}, {Name: "gw01", State: "running"}}}
		censusGPUs(inv, sys, hd)
		return inv
	}
	source := func(inv *protocol.InventoryInfo) protocol.SourceInfo {
		for _, s := range inv.Sources {
			if s.Area == protocol.GuestGPUArea {
				return s
			}
		}
		t.Fatalf("no %s source in %+v", protocol.GuestGPUArea, inv.Sources)
		return protocol.SourceInfo{}
	}

	// Everything from memory: no definition is asked for.
	hd := c.hostDomains(ri, passAt.at.Add(30*time.Second))
	if hd.fromMemory != 3 || hd.ageS != 30 || len(hd.reads) != 3 || lv.xmlReads("app01") != 1 {
		t.Fatalf("from memory: %+v (app01 read %d time(s))", hd, lv.xmlReads("app01"))
	}
	inv := census(hd)
	if inv.VMs[0].GuestHasGPU != protocol.GuestGPUYes || len(inv.VMs[0].GuestGPUType) != 1 || inv.VMs[1].GuestHasGPU != protocol.GuestGPUNo || inv.VMs[2].GuestHasGPU != protocol.GuestGPUNo {
		t.Errorf("facts from memory: %+v", inv.VMs)
	}
	if s := source(inv); s.Status != "ok" || s.AgeS == nil || *s.AgeS != 30 || s.Source != "libvirt" || !strings.Contains(s.Note, "3 of 3") {
		t.Errorf("source of a census served from memory: %+v", s)
	}
	if inv.GPUs[0].Placement != placementVM+"app01" {
		t.Errorf("placement from memory: %+v", inv.GPUs[0])
	}

	// db01 was stopped and given the card since the pass: its entry is not
	// served, its definition is read for this census, and the answer is the
	// definition's.
	h.mu.Lock()
	db.state, db.xml, db.dom.ID = libvirt.DomainShutoff, gpuHostdevXML, -1
	h.mu.Unlock()
	hd = c.hostDomains(ri, passAt.at.Add(45*time.Second))
	if hd.fromMemory != 2 || hd.ageS != 45 || lv.xmlReads("db01") != 2 || lv.xmlReads("app01") != 1 {
		t.Fatalf("one changed domain: %+v (db01 read %d time(s))", hd, lv.xmlReads("db01"))
	}
	inv = census(hd)
	if inv.VMs[1].GuestHasGPU != protocol.GuestGPUYes || len(inv.GPUs[0].ReservedFor) != 1 || inv.GPUs[0].ReservedFor[0] != "db01" {
		t.Errorf("a domain changed since the pass: vm %+v, card %+v", inv.VMs[1], inv.GPUs[0])
	}

	// Past the maximum age nothing is served, and the answer carries no age.
	hd = c.hostDomains(ri, passAt.at.Add(residentMaxAge))
	if hd.fromMemory != 0 || lv.xmlReads("app01") != 2 {
		t.Errorf("past the maximum age: %+v", hd)
	}
	if s := source(census(hd)); s.AgeS != nil || s.Note != "" || s.Status != "ok" {
		t.Errorf("source of a census read live: %+v", s)
	}

	// A daemon with no resident inventory reads every definition, and so
	// does a census whose domain could not be read: unread, never "no".
	lv.set(func() { lv.failXML["gw01"] = errTest("internal error") })
	hd = c.hostDomains(nil, time.Now())
	inv = census(hd)
	if hd.fromMemory != 0 || inv.VMs[2].GuestHasGPU != "" || inv.VMs[0].GuestHasGPU != protocol.GuestGPUYes {
		t.Errorf("no resident inventory, one refused definition: %+v", inv.VMs)
	}
	if s := source(inv); s.Status != "error" || !strings.Contains(s.Note, "gw01") {
		t.Errorf("source with an unread definition: %+v", s)
	}
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete {
		t.Error("a census with an unread definition is complete")
	}
}
