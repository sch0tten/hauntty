package daemon

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Three promises of the resident inventory, held over whole
// fixtures rather than one behaviour each:
//
//   - what the memory serves a census IS what that census would read live,
//     for every kind of definition a domain can have — including the ones
//     that answer "no" and the ones that must answer nothing;
//   - the cap of 500 domains is a bound and not a loss: the domain past it is
//     read live and answered exactly like the 500 in memory;
//   - a domain's name is data. However long, however it looks, it cannot
//     break a pass, the memory or a census, because nothing is keyed on it.

// The definitions a fixture hands a domain, each naming what the host must
// then make of it.
const (
	// propNICXML passes a whole PCI device that this host has and that is no
	// display card: a NIC.
	propNICXML = `<domain type='kvm'><name>x</name><devices>
  <hostdev mode='subsystem' type='pci' managed='yes'>
    <source><address domain='0x0000' bus='0x05' slot='0x00' function='0x0'/></source>
  </hostdev>
</devices></domain>`
	// propNoHostdevXML is a definition that was read and names no device.
	propNoHostdevXML = `<domain type='kvm'><name>x</name><devices></devices></domain>`
	// propBadXML is not a definition at all.
	propBadXML = `not xml`
)

// propMdevXML hands a domain one mediated device.
func propMdevXML(uuid string) string {
	return `<domain type='kvm'><name>x</name><devices>
  <hostdev mode='subsystem' type='mdev' model='vfio-pci'>
    <source><address uuid='` + uuid + `'/></source>
  </hostdev>
</devices></domain>`
}

// propNIC is the 0000:05:00.0 of propNICXML as this host lists it.
var propNIC = pciDev{addr: "0000:05:00.0", class: "0x020000", vendor: "8086", device: "1572", driver: "igb"}

// propVGPUHost is the host of the mediated-device fixtures: one card the
// nvidia driver holds with one vGPU carved from it (and no mdev2 anywhere).
func propVGPUHost() pciDev {
	c := nvidiaCard(cardA, "nvidia")
	c.mdevs = map[string]string{mdev1: "nvidia-558"}
	return c
}

// The seven ways a domain's definition can speak of its host devices.
const (
	propWholeCard   = iota // a display card passed whole
	propShutOff            // the same definition, domain shut off
	propNICDevice          // a passed-through address that is no display card
	propVGPU               // one mediated device a card of this host lists
	propNoDevice           // no hostdev at all
	propNotXML             // a definition libvirt gave as something that is not XML
	propUnknownMdev        // a mediated device no card of this host lists
)

// propGuest is one domain of a fixture: what libvirt says of it and what a
// census must then say of it.
type propGuest struct {
	name   string
	xml    string
	state  libvirt.DomainState
	unread bool // the definition cannot be read: the memory never holds it
	want   string
	types  []string
}

// propFixture is a host and the domains defined on it.
type propFixture struct {
	what   string
	cards  []pciDev
	guests []propGuest
}

// propCases are the seven cases, as a fleet of seven identical guests.
func propCases() []propGuest {
	return []propGuest{
		{name: "qa-001", xml: gpuHostdevXML, state: libvirt.DomainRunning,
			want: protocol.GuestGPUYes, types: []string{"10de:2bb5"}},
		{name: "qa-002", xml: gpuHostdevXML, state: libvirt.DomainShutoff,
			want: protocol.GuestGPUYes, types: []string{"10de:2bb5"}},
		{name: "qa-003", xml: propNICXML, state: libvirt.DomainRunning,
			want: protocol.GuestGPUNo},
		{name: "qa-004", xml: propMdevXML(mdev1), state: libvirt.DomainRunning,
			want: protocol.GuestGPUYes, types: []string{"nvidia-558"}},
		{name: "qa-010", xml: propNoHostdevXML, state: libvirt.DomainRunning,
			want: protocol.GuestGPUNo},
		{name: "qa-006", xml: propBadXML, state: libvirt.DomainRunning,
			unread: true, want: ""},
		{name: "qa-021", xml: propMdevXML(mdev2), state: libvirt.DomainRunning,
			want: ""}, // read, and still not known: no card lists that mdev
	}
}

// propCase is the i-th case as a guest of a name of the fixture's own.
func propCase(i int, name string) propGuest {
	g := propCases()[i]
	g.name = name
	return g
}

// propFixtures are the fixtures of TestResidentPropertyMemoryEqualsLive: each
// case alone, and all of them together on one host.
func propFixtures() []propFixture {
	vgpuHost := func() []pciDev { return []pciDev{propVGPUHost()} }
	cardHost := func() []pciDev { return []pciDev{nvidiaCard(cardB, "vfio-pci")} }
	return []propFixture{
		{what: "a display card passed whole", cards: cardHost(),
			guests: []propGuest{propCase(propWholeCard, "app01")}},
		{what: "the same definition on a shut-off domain", cards: cardHost(),
			guests: []propGuest{propCase(propShutOff, "app01")}},
		{what: "a passed-through address that is a NIC", cards: append(cardHost(), propNIC),
			guests: []propGuest{propCase(propNICDevice, "app01")}},
		{what: "a mediated device a card lists", cards: vgpuHost(),
			guests: []propGuest{propCase(propVGPU, "app01")}},
		{what: "no hostdev at all", cards: cardHost(),
			guests: []propGuest{propCase(propNoDevice, "app01")}},
		{what: "a definition that is not XML", cards: cardHost(),
			guests: []propGuest{propCase(propNotXML, "app01")}},
		{what: "a mediated device no card lists", cards: vgpuHost(),
			guests: []propGuest{propCase(propUnknownMdev, "app01")}},
		{what: "all of them together", cards: []pciDev{propVGPUHost(), nvidiaCard(cardB, "vfio-pci"), propNIC},
			guests: propCases()},
	}
}

// propQuietTelemetry keeps a census from asking this machine's NVIDIA driver
// about a card a fixture only pretends is there.
func propQuietTelemetry(t *testing.T) {
	t.Helper()
	saved := gpuTelemetry
	gpuTelemetry = func() ([]protocol.GPUInfo, string) { return nil, "" }
	t.Cleanup(func() { gpuTelemetry = saved })
}

// propCensus is one census of a fixture: one vm line per guest, named and
// stated as libvirt gives it, over the host devices hd holds.
func propCensus(c *virtConn, sys string, hd hostDomains, guests []propGuest) *protocol.InventoryInfo {
	inv := &protocol.InventoryInfo{VMs: make([]protocol.VMInfo, 0, len(guests))}
	for _, g := range guests {
		inv.VMs = append(inv.VMs, protocol.VMInfo{Name: g.name, State: domainStateString(uint8(g.state))})
	}
	censusGPUs(inv, sys, hd)
	return inv
}

// propCheckNames finds a census's vm line of a guest by name: the one way a
// fact can reach the right guest.
func propCheckNames(t *testing.T, inv *protocol.InventoryInfo, guests []propGuest) {
	t.Helper()
	for i, g := range guests {
		if inv.VMs[i].Name != g.name {
			t.Fatalf("the census's vm %d is %q, want %q: this test would check the wrong guest", i, inv.VMs[i].Name, g.name)
		}
	}
}

// For every fixture: the census the memory served and the census that read
// everything live are the same census, and both say what the definition says
// — so that "both wrong the same way" cannot pass either.
func TestResidentPropertyMemoryEqualsLive(t *testing.T) {
	propQuietTelemetry(t)
	for _, f := range propFixtures() {
		t.Run(f.what, func(t *testing.T) {
			// Only the definitions that could be read are ever held: an unread
			// one is never kept, so every census reads it for itself.
			held := 0
			for _, g := range f.guests {
				if !g.unread {
					held++
				}
			}

			h := newFakeHypervisor(t)
			for _, g := range f.guests {
				dom := h.addGuest(g.name)
				dom.xml, dom.state = g.xml, g.state
			}
			lv := newSlowLibvirt(h)
			ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
			c := &virtConn{l: lv, sock: "fake-libvirt-sock"}
			sys := sysFixture(t, f.cards...)

			// Everything live: no memory at all.
			liveHD := c.hostDomains(nil, time.Now())
			live := propCensus(c, sys, liveHD, f.guests)

			ri.pass()
			p, n := ri.lastPass()
			if n != 1 || p.listed != len(f.guests) || p.problem != "" {
				t.Fatalf("pass over these guests: %+v (%d pass(es))", p, n)
			}
			if p.read != len(f.guests) || p.failed != len(f.guests)-held {
				t.Fatalf("the pass read %d definition(s) and refused %d, want %d and %d",
					p.read, p.failed, len(f.guests), len(f.guests)-held)
			}

			// Everything the memory can serve, 10 s after it was read.
			memHD := c.hostDomains(ri, p.at.Add(10*time.Second))
			mem := propCensus(c, sys, memHD, f.guests)

			// Nothing of a census with no memory comes from memory, and of the
			// other every read but the unread one does.
			if liveHD.fromMemory != 0 {
				t.Errorf("a census with no memory served %d read(s) from memory", liveHD.fromMemory)
			}
			if len(memHD.reads) != len(f.guests) || memHD.fromMemory != held {
				t.Errorf("10 s after the pass: %d of %d read(s) from memory, want %d of %d",
					memHD.fromMemory, len(memHD.reads), held, len(f.guests))
			}

			propCheckNames(t, live, f.guests)
			propCheckNames(t, mem, f.guests)
			if !reflect.DeepEqual(mem.VMs, live.VMs) {
				t.Errorf("the memory and a live read disagree about the vms:\n memory %+v\n live     %+v", mem.VMs, live.VMs)
			}
			if !reflect.DeepEqual(mem.GPUs, live.GPUs) {
				t.Errorf("the memory and a live read disagree about the cards:\n memory %+v\n live     %+v", mem.GPUs, live.GPUs)
			}
			for _, one := range []struct {
				at  string
				inv *protocol.InventoryInfo
			}{{"live", live}, {"from memory", mem}} {
				for i, g := range f.guests {
					vm := one.inv.VMs[i]
					if vm.GuestHasGPU != g.want || !reflect.DeepEqual(vm.GuestGPUType, g.types) {
						t.Errorf("%s: %s: guest_has_gpu=%q guest_gpu_type=%q, want %q %q",
							one.at, g.name, vm.GuestHasGPU, vm.GuestGPUType, g.want, g.types)
					}
				}
			}
		})
	}
}

// The bound of the memory, at the bound and one past it: the 500 domains held
// are served, the 501st is not held, is read for the census and is answered
// like the others — never left empty, which would read as "not read".
func TestResidentBoundAt500And501(t *testing.T) {
	t.Parallel()
	if residentMaxDomains != 500 {
		t.Fatalf("the cap is %d domains; this test is about the bound of 500", residentMaxDomains)
	}
	h := newFakeHypervisor(t)
	n := residentMaxDomains
	for i := 1; i <= n; i++ {
		h.addGuest(fmt.Sprintf("qa-%03d", i))
	}
	lv := newSlowLibvirt(h)
	ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
	c := &virtConn{l: lv, sock: "fake-libvirt-sock"}

	ri.pass()
	p, passes := ri.lastPass()
	if passes != 1 || p.listed != n || p.problem != "" {
		t.Fatalf("pass over %d domains: %+v (%d pass(es))", n, p, passes)
	}
	if held, notIndexed := ri.store.stats(); held != n || notIndexed != 0 {
		t.Fatalf("the memory holds %d domains and %d not indexed, want %d and none", held, notIndexed, n)
	}
	hd := c.hostDomains(ri, p.at.Add(time.Second))
	if len(hd.reads) != n || hd.fromMemory != n {
		t.Fatalf("a census of the capped memory: %d read(s), %d from memory, want %d and %d",
			len(hd.reads), hd.fromMemory, n, n)
	}

	// One domain more than the cap, and nothing else changes.
	h.addGuest(fmt.Sprintf("qa-%03d", n+1))
	ri.pass()
	p, passes = ri.lastPass()
	if passes != 2 || p.listed != n+1 || p.problem != "" {
		t.Fatalf("pass over %d domains: %+v (%d pass(es))", n+1, p, passes)
	}
	held, notIndexed := ri.store.stats()
	if held != n || notIndexed != 1 {
		t.Fatalf("past the cap the memory holds %d domains and %d not indexed, want %d and 1", held, notIndexed, n)
	}
	hd = c.hostDomains(ri, p.at.Add(time.Second))
	if len(hd.reads) != n+1 || hd.fromMemory != n {
		t.Fatalf("a census past the cap: %d read(s), %d from memory, want %d and %d",
			len(hd.reads), hd.fromMemory, n+1, n)
	}
	for _, r := range hd.reads {
		if r.unread != "" {
			t.Fatalf("%q came back unread past the cap: %s", clipName(r.name), r.unread)
		}
	}

	// And the census answers all 501 of them, the one past the cap included.
	inv := &protocol.InventoryInfo{VMs: make([]protocol.VMInfo, 0, n+1)}
	for i := 1; i <= n+1; i++ {
		name := fmt.Sprintf("qa-%03d", i)
		inv.VMs = append(inv.VMs, protocol.VMInfo{Name: name, State: "running"})
	}
	censusGPUs(inv, sysFixture(t, nvidiaCard(cardB, "vfio-pci")), hd)
	if len(inv.VMs) != n+1 {
		t.Fatalf("%d vm lines, want %d", len(inv.VMs), n+1)
	}
	for i, vm := range inv.VMs {
		if vm.GuestHasGPU != protocol.GuestGPUNo {
			t.Fatalf("%s (domain %d of the census): guest_has_gpu=%q, want %q", vm.Name, i+1, vm.GuestHasGPU, protocol.GuestGPUNo)
		}
	}
}

// A domain's name is data, whatever it is: the pass holds every one of these
// domains under its UUID, keeps no name longer than the bound it bounds names
// to, and still answers the one guest of the host that has a GPU.
func TestResidentHostileDomainNames(t *testing.T) {
	long := strings.Repeat("n", 10000)
	names := []string{"../../etc/passwd", "a/b", "x\ny", `"quoted" name`, " ", long}

	h := newFakeHypervisor(t)
	hostile := make([]*fakeGuest, 0, len(names))
	for _, n := range names {
		hostile = append(hostile, h.addGuest(n))
	}
	app := h.addGuest("app01")
	app.xml = gpuHostdevXML

	lv := newSlowLibvirt(h)
	ri := newResidentInventory(time.Minute, dialTo(lv, true, nil))
	ri.pass()
	p, passes := ri.lastPass()
	if passes != 1 || p.problem != "" || p.listed != len(hostile)+1 {
		t.Fatalf("pass over hostile names: %+v (%d pass(es))", p, passes)
	}

	for _, g := range hostile {
		e, ok := ri.store.get(uuidString(g.dom.UUID))
		if !ok {
			t.Errorf("the memory holds nothing of the domain %q", clipName(g.dom.Name))
			continue
		}
		if len(e.read.name) > maxDomainNameLen {
			t.Errorf("a name of %d bytes kept in memory, at most %d may be", len(e.read.name), maxDomainNameLen)
		}
	}

	// A census of all of them, over the names libvirt gives, still says what
	// app01's definition says of it.
	c := &virtConn{l: lv, sock: "fake-libvirt-sock"}
	hd := c.hostDomains(ri, p.at.Add(10*time.Second))
	inv := &protocol.InventoryInfo{}
	for _, g := range append(hostile, app) {
		inv.VMs = append(inv.VMs, protocol.VMInfo{Name: g.dom.Name, State: "running"})
	}
	censusGPUs(inv, sysFixture(t, nvidiaCard(cardB, "vfio-pci")), hd)
	vm := inv.VMs[len(inv.VMs)-1]
	if vm.Name != "app01" {
		t.Fatalf("the census's last vm is %q, want app01", clipName(vm.Name))
	}
	if vm.GuestHasGPU != protocol.GuestGPUYes || len(vm.GuestGPUType) != 1 {
		t.Errorf("app01 among names libvirt gives them: %+v", vm)
	}

	if got := len(clipName(long)); got > 70 {
		t.Errorf("clipName of a %d-byte name is %d bytes; a note must stay one line", len(long), got)
	}
}
