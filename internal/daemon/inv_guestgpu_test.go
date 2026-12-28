package daemon

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guest_has_gpu / guest_gpu_type facts: what a domain's
// definition says the host hands it, against what the host's PCI bus lists.

// guestGPUHostCards is the host of these tests: cardA held by the NVIDIA
// driver with one vGPU carved from it, cardB bound to vfio-pci on its way
// into a guest, both the same model ("10de:2bb5").
func guestGPUHostCards(t *testing.T) []pciGPU {
	t.Helper()
	host := nvidiaCard(cardA, "nvidia")
	host.mdevs = map[string]string{mdev1: "nvidia-558"}
	cards := listPCIGPUs(sysFixture(t, host, nvidiaCard(cardB, "vfio-pci")))
	if len(cards) != 2 {
		t.Fatalf("fixture lists %d display-class devices, want 2", len(cards))
	}
	return cards
}

// nicAddr is a PCI address of this host that no card has: a NIC, which is a
// host device and not a GPU.
const nicAddr = "0000:05:00.0"

func TestGuestGPUFacts(t *testing.T) {
	cards := guestGPUHostCards(t)
	named := map[string]string{"10de:2bb5": "Example GPU 96G"}

	tests := []struct {
		name      string
		names     map[string]string
		read      domainRead
		wantHas   string
		wantTypes []string
		wantWhy   string // checked exactly, when it must be this
		whySub    string // checked as contained, when the text is not spelled out
	}{
		{
			name:      "whole card, named by the driver",
			names:     named,
			read:      domainRead{name: "app01", pci: []string{cardB}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"Example GPU 96G"},
		},
		{
			name:      "whole card, nothing named it",
			read:      domainRead{name: "app01", pci: []string{cardB}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"10de:2bb5"},
		},
		{
			name:    "a host device that is no card is a NIC",
			names:   named,
			read:    domainRead{name: "db01", pci: []string{nicAddr}},
			wantHas: protocol.GuestGPUNo,
		},
		{
			name:      "a mediated device of a card",
			names:     named,
			read:      domainRead{name: "app01", mdev: []string{mdev1}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"nvidia-558"},
		},
		{
			name:      "the same mediated device written upper case",
			names:     named,
			read:      domainRead{name: "app01", mdev: []string{strings.ToUpper(mdev1)}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"nvidia-558"},
		},
		{
			name:    "a mediated device this host does not list stays unknown",
			names:   named,
			read:    domainRead{name: "db01", mdev: []string{mdev2}},
			wantWhy: "its definition names a mediated device (" + mdev2 + ") this host does not list",
		},
		{
			name:      "a card it has decides over an unknown mediated device",
			names:     named,
			read:      domainRead{name: "app01", pci: []string{cardB}, mdev: []string{mdev2}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"Example GPU 96G"},
		},
		{
			name:    "read, and it names no host device",
			names:   named,
			read:    domainRead{name: "gw01"},
			wantHas: protocol.GuestGPUNo,
		},
		{
			name:    "unread is never no",
			names:   named,
			read:    domainRead{name: "db01", unread: "libvirt would not give its definition: timeout"},
			wantWhy: "libvirt would not give its definition: timeout",
		},
		{
			name:      "two devices, two entries, and a comma is no separator",
			names:     map[string]string{"10de:2bb5": "Example,GPU"},
			read:      domainRead{name: "app01", pci: []string{cardB, cardB}},
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"Example GPU", "Example GPU"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			has, types, why := guestGPUFacts(cards, tc.names, tc.read)
			if has != tc.wantHas {
				t.Errorf("has = %q, want %q", has, tc.wantHas)
			}
			if !reflect.DeepEqual(types, tc.wantTypes) {
				t.Errorf("types = %q, want %q", types, tc.wantTypes)
			}
			switch {
			case tc.wantWhy != "" && why != tc.wantWhy:
				t.Errorf("why = %q, want %q", why, tc.wantWhy)
			case tc.whySub != "" && !strings.Contains(why, tc.whySub):
				t.Errorf("why = %q, want it to name %q", why, tc.whySub)
			case tc.wantWhy == "" && tc.whySub == "" && why != "":
				t.Errorf("why = %q, want it empty", why)
			}
		})
	}
}

// An unknown mediated device is a blind spot over these two fields, and says
// which device it is.
func TestGuestGPUFactsUnknownMdevNamesIt(t *testing.T) {
	cards := guestGPUHostCards(t)
	has, types, why := guestGPUFacts(cards, map[string]string{"10de:2bb5": "Example GPU 96G"},
		domainRead{name: "db01", mdev: []string{mdev2}})
	if has != "" || types != nil {
		t.Errorf("has, types = %q, %q, want empty: the device is not known", has, types)
	}
	if !strings.Contains(why, mdev2) {
		t.Errorf("why = %q, want it to name %s", why, mdev2)
	}
}

// The facts come out of libvirt's own domain XML through domainRead.setXML,
// and the definition is what counts — a shut-off domain included.
func TestGuestGPUFactsFromDomainXML(t *testing.T) {
	cards := guestGPUHostCards(t)
	names := map[string]string{"10de:2bb5": "Example GPU 96G"}
	hostdev := func(inner string) string {
		return "<domain type='kvm'><name>app01</name><devices>" + inner + "</devices></domain>"
	}
	// pciHostdev is a <hostdev> of a whole PCI device, its address in the
	// hex form libvirt's own XML writes.
	pciHostdev := func(bus, slot string) string {
		return hostdev("<hostdev mode='subsystem' type='pci' managed='yes'><source><address domain='0x0000' bus='" +
			bus + "' slot='" + slot + "' function='0x0'/></source></hostdev>")
	}

	tests := []struct {
		name      string
		state     string
		xml       string
		wantHas   string
		wantTypes []string
		wantWhy   bool // the definition was not read
	}{
		{
			name:      "a definition naming a whole card",
			xml:       pciHostdev("0x41", "0x00"), // cardB
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"Example GPU 96G"},
		},
		{
			name:    "a definition naming a device that is no card",
			xml:     pciHostdev("0x05", "0x00"), // nicAddr, which no card has
			wantHas: protocol.GuestGPUNo,
		},
		{
			name:      "a definition naming a mediated device",
			xml:       hostdev("<hostdev mode='subsystem' type='mdev' model='vfio-pci'><source><address uuid='" + mdev1 + "'/></source></hostdev>"),
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"nvidia-558"},
		},
		{
			name:    "a definition with no devices at all",
			xml:     "<domain type='kvm'><name>gw01</name><devices/></domain>",
			wantHas: protocol.GuestGPUNo,
		},
		{
			name:    "text that is no XML",
			xml:     "not xml",
			wantWhy: true,
		},
		{
			name:      "the definition of a shut-off domain counts too",
			state:     "shut off",
			xml:       pciHostdev("0x41", "0x00"), // cardB
			wantHas:   protocol.GuestGPUYes,
			wantTypes: []string{"Example GPU 96G"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := domainRead{uuid: "4a1f2b90-6c7d-4e21-9f38-b5d0c1a27e64", name: "app01", state: tc.state}
			r.setXML(tc.xml, nil)
			has, types, why := guestGPUFacts(cards, names, r)
			if has != tc.wantHas {
				t.Errorf("has = %q, want %q (why %q)", has, tc.wantHas, why)
			}
			if !reflect.DeepEqual(types, tc.wantTypes) {
				t.Errorf("types = %q, want %q", types, tc.wantTypes)
			}
			if tc.wantWhy && why == "" {
				t.Errorf("why = %q, want a reason: the definition was not read", why)
			}
			if !tc.wantWhy && why != "" {
				t.Errorf("why = %q, want it empty", why)
			}
		})
	}
}

func TestGuestGPUModelNames(t *testing.T) {
	names := gpuModelNames([]protocol.GPUCard{
		{Vendor: "10de", Device: "2bb5", Name: "Example GPU 96G"},
		{Vendor: "10de", Device: "2bb5"}, // the same model, unnamed: keeps the name
		{Vendor: "10de", Device: "1eb8"}, // a model nothing named: no entry
	})
	want := map[string]string{"10de:2bb5": "Example GPU 96G"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if got := gpuModelNames(nil); len(got) != 0 {
		t.Errorf("names of no cards = %v, want none", got)
	}
}

func TestApplyGuestGPUFacts(t *testing.T) {
	cards := guestGPUHostCards(t)
	names := map[string]string{"10de:2bb5": "Example GPU 96G"}
	invVMs := func() []protocol.VMInfo {
		return []protocol.VMInfo{
			{Name: "app01", State: "running"},
			{Name: "db01", State: "running"},
			{Name: "gw01", State: "shut off"},
		}
	}
	reads := func() []domainRead {
		return []domainRead{
			{name: "app01", state: "running", pci: []string{cardB}},
			{name: "db01", state: "running"},
			{name: "other", state: "running", pci: []string{cardB}}, // no vm of this census
		}
	}

	t.Run("one source, ok, and a vm with no read untouched", func(t *testing.T) {
		inv := &protocol.InventoryInfo{VMs: invVMs()}
		applyGuestGPUFacts(inv, cards, names, hostDomains{hypervisor: true, reads: reads(), source: "libvirt"})

		want := []protocol.VMInfo{
			{Name: "app01", State: "running", GuestHasGPU: protocol.GuestGPUYes, GuestGPUType: []string{"Example GPU 96G"}},
			{Name: "db01", State: "running", GuestHasGPU: protocol.GuestGPUNo},
			{Name: "gw01", State: "shut off"}, // never read here: stays "", which is not "no"
		}
		if !reflect.DeepEqual(inv.VMs, want) {
			t.Errorf("VMs = %+v, want %+v", inv.VMs, want)
		}
		wantSrc := []protocol.SourceInfo{{Area: protocol.GuestGPUArea, Source: "libvirt", Status: "ok"}}
		if !reflect.DeepEqual(inv.Sources, wantSrc) {
			t.Errorf("Sources = %+v, want %+v", inv.Sources, wantSrc)
		}
	})

	t.Run("reads from the resident inventory carry their age", func(t *testing.T) {
		inv := &protocol.InventoryInfo{VMs: invVMs()}
		applyGuestGPUFacts(inv, cards, names, hostDomains{hypervisor: true, reads: reads(),
			source: "libvirt", fromMemory: 2, ageS: 42})

		if len(inv.Sources) != 1 {
			t.Fatalf("%d sources, want 1", len(inv.Sources))
		}
		s := inv.Sources[0]
		if s.Status != "ok" {
			t.Errorf("status = %q, want ok", s.Status)
		}
		if s.AgeS == nil || *s.AgeS != 42 {
			t.Errorf("age_s = %v, want 42", s.AgeS)
		}
		wantNote := "2 of 3 domain definitions served from the resident inventory"
		if s.Note != wantNote {
			t.Errorf("note = %q, want %q", s.Note, wantNote)
		}
	})

	t.Run("an unread definition is a blind spot, not a no", func(t *testing.T) {
		rs := reads()
		rs[1].unread = "x"
		inv := &protocol.InventoryInfo{VMs: invVMs()}
		applyGuestGPUFacts(inv, cards, names, hostDomains{hypervisor: true, reads: rs, source: "libvirt"})

		if inv.VMs[1].GuestHasGPU != "" {
			t.Errorf("db01 guest_has_gpu = %q, want empty", inv.VMs[1].GuestHasGPU)
		}
		if len(inv.Sources) != 1 {
			t.Fatalf("%d sources, want 1", len(inv.Sources))
		}
		s := inv.Sources[0]
		if s.Status != "error" {
			t.Errorf("status = %q, want error", s.Status)
		}
		wantNote := "1 of 2 domains: host devices not read (db01: x)"
		if s.Note != wantNote {
			t.Errorf("note = %q, want %q", s.Note, wantNote)
		}
		if s.AgeS != nil {
			t.Errorf("age_s = %v, want none: nothing came from memory", *s.AgeS)
		}
	})

	t.Run("no reads says nothing", func(t *testing.T) {
		inv := &protocol.InventoryInfo{VMs: invVMs()}
		applyGuestGPUFacts(inv, cards, names, hostDomains{hypervisor: true, source: "libvirt"})
		if len(inv.Sources) != 0 {
			t.Errorf("Sources = %+v, want none", inv.Sources)
		}
		for _, vm := range inv.VMs {
			if vm.GuestHasGPU != "" || vm.GuestGPUType != nil {
				t.Errorf("%s = %q %q, want untouched", vm.Name, vm.GuestHasGPU, vm.GuestGPUType)
			}
		}
	})
}
