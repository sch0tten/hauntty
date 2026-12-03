package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --health: the host-first GPU census (ADR-0008).

// sysPCI builds a sysfs tree with display and non-display PCI devices.
type pciDev struct {
	addr, class, vendor, device, driver, iommu string
	mdevs                                      map[string]string // uuid → mdev type
}

func sysFixture(t *testing.T, devs ...pciDev) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range devs {
		dir := filepath.Join(root, "bus", "pci", "devices", d.addr)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write := func(name, v string) { os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644) }
		write("class", d.class)
		write("vendor", "0x"+d.vendor)
		write("device", "0x"+d.device)
		if d.driver != "" {
			os.Symlink("../../../bus/pci/drivers/"+d.driver, filepath.Join(dir, "driver"))
		}
		if d.iommu != "" {
			os.Symlink("../../../kernel/iommu_groups/"+d.iommu, filepath.Join(dir, "iommu_group"))
		}
		for uuid, typ := range d.mdevs {
			os.MkdirAll(filepath.Join(dir, uuid), 0o755)
			os.Symlink("../mdev_supported_types/"+typ, filepath.Join(dir, uuid, "mdev_type"))
		}
	}
	return root
}

const (
	cardA = "0000:01:00.0"
	cardB = "0000:41:00.0"
	cardC = "0000:81:00.0"
	mdev1 = "aa618089-8b16-4d01-a136-25a0f3c73123"
	mdev2 = "bb618089-8b16-4d01-a136-25a0f3c73124"
)

func nvidiaCard(addr, driver string) pciDev {
	return pciDev{addr: addr, class: "0x030200", vendor: "10de", device: "2bb5", driver: driver, iommu: "17"}
}

// idleInfo is a card as node03's idle cards report: P8, link gen 1 of 5, the
// reason mask 0x400 — none of which is a fault.
func idleInfo(addr string) protocol.GPUInfo {
	return protocol.GPUInfo{PCIBusID: "0000" + strings.ToUpper(addr), Name: "Example GPU 96G",
		UtilGPU: protocol.Ptr(0), MemUsedMiB: protocol.Ptr(1), MemTotalMiB: protocol.Ptr(97887), TempC: 35, TempSlowdownC: 95,
		PowerW: 32.4, PowerLimitW: 600, PowerDefaultLimitW: 600, PerfState: "P8",
		PCIeGen: 1, PCIeMaxGen: 5, PCIeWidth: 16, PCIeMaxWidth: 16, ClockSMMHz: 420, ClockMaxSMMHz: 2400,
		ThrottleMask: 0x400, ThrottleMaskRead: true}
}

// Step 1: the cards are listed from sysfs PCI, whatever holds them.
func TestListPCIGPUs(t *testing.T) {
	sys := sysFixture(t,
		nvidiaCard(cardA, "nvidia"),
		nvidiaCard(cardB, "vfio-pci"),
		pciDev{addr: cardC, class: "0x030000", vendor: "10de", device: "1eb8"},                                   // no driver at all
		pciDev{addr: "0000:00:02.0", class: "0x030000", vendor: "8086", device: "a780", driver: "i915"},          // another vendor's
		pciDev{addr: "0000:02:00.0", class: "0x010802", vendor: "144d", device: "a80a", driver: "nvme"},          // not a GPU
		pciDev{addr: "0000:01:00.1", class: "0x040300", vendor: "10de", device: "22e8", driver: "snd_hda_intel"}, // the card's audio function
		pciDev{addr: "0000:c1:00.0", class: "0x030200", vendor: "10de", device: "2bb5", driver: "nvidia", mdevs: map[string]string{mdev1: "nvidia-558"}},
	)
	got := listPCIGPUs(sys)
	var summary []string
	for _, g := range got {
		summary = append(summary, g.addr+" "+g.vendor+":"+g.device+" "+g.driver+" iommu="+g.iommu)
	}
	want := []string{
		"0000:00:02.0 8086:a780 i915 iommu=",
		"0000:01:00.0 10de:2bb5 nvidia iommu=17",
		"0000:41:00.0 10de:2bb5 vfio-pci iommu=17",
		"0000:81:00.0 10de:1eb8 none iommu=",
		"0000:c1:00.0 10de:2bb5 nvidia iommu=",
	}
	if !reflect.DeepEqual(summary, want) {
		t.Errorf("cards:\n got %q\nwant %q", summary, want)
	}
	if m := got[4].mdevs; len(m) != 1 || m[0].UUID != mdev1 || m[0].Type != "nvidia-558" {
		t.Errorf("mdevs = %+v", m)
	}
	if len(listPCIGPUs(t.TempDir())) != 0 {
		t.Error("a machine with no PCI bus in sysfs lists no card")
	}
}

func TestParseDomainHostdevs(t *testing.T) {
	xmlText := `<domain type='kvm' id='7'><name>app01</name><devices>
  <hostdev mode='subsystem' type='pci' managed='yes'>
    <driver name='vfio'/>
    <source><address domain='0x0000' bus='0x41' slot='0x00' function='0x0'/></source>
    <address type='pci' domain='0x0000' bus='0x07' slot='0x00' function='0x0'/>
  </hostdev>
  <hostdev mode='subsystem' type='mdev' managed='no' model='vfio-pci' display='off'>
    <source><address uuid='AA618089-8b16-4d01-a136-25a0f3c73123'/></source>
  </hostdev>
  <hostdev mode='subsystem' type='usb'><source><vendor id='0x1234'/></source></hostdev>
  <interface type='bridge'><source bridge='br0'/></interface>
</devices></domain>`
	pci, mdev := parseDomainHostdevs(xmlText)
	// The SOURCE address is the host's; the other <address> is the guest's.
	if !reflect.DeepEqual(pci, []string{cardB}) || !reflect.DeepEqual(mdev, []string{mdev1}) {
		t.Errorf("pci=%v mdev=%v", pci, mdev)
	}
	if pci, mdev := parseDomainHostdevs("<domain><devices/></domain>"); pci != nil || mdev != nil {
		t.Errorf("no hostdev: %v %v", pci, mdev)
	}
	if pci, _ := parseDomainHostdevs("not xml"); pci != nil {
		t.Errorf("malformed XML: %v", pci)
	}
}

// Step 2: every placement, from fixture trees.
func TestGPUPlacement(t *testing.T) {
	place := func(domains []domainDevices, telemetry []protocol.GPUInfo, devs ...pciDev) []protocol.GPUCard {
		return placeGPUs(listPCIGPUs(sysFixture(t, devs...)), hostDomains{hypervisor: true, devices: domains}, telemetry, "nvml")
	}

	// host: the NVIDIA driver holds it and answers.
	g := place(nil, []protocol.GPUInfo{idleInfo(cardA)}, nvidiaCard(cardA, "nvidia"))[0]
	if g.Placement != PlacementHost || g.Driver != "nvidia" || g.Telemetry != "" || g.Info == nil || g.Source != "nvml" ||
		g.Name != "Example GPU 96G" || g.IOMMUGroup != "17" || len(g.Flags) != 0 {
		t.Errorf("host card = %+v", g)
	}

	// host+mig: MIG mode on, with its instances.
	mig := idleInfo(cardA)
	mig.MIGEnabled = true
	mig.MIG = []protocol.GPUInstance{{Index: 0, Profile: "1g.24gb", MemTotalMiB: protocol.Ptr(24576)}, {Index: 1, Profile: "1g.24gb", MemUsedMiB: protocol.Ptr(512), MemTotalMiB: protocol.Ptr(24576)}}
	g = place(nil, []protocol.GPUInfo{mig}, nvidiaCard(cardA, "nvidia"))[0]
	if g.Placement != PlacementHostMIG || len(g.MIG) != 2 || protocol.Deref(g.MIG[1].MemUsedMiB) != 512 || g.Info == nil {
		t.Errorf("mig card = %+v", g)
	}

	// vgpu: mediated devices carved from it, each mapped to the domain that holds it.
	vg := nvidiaCard(cardA, "nvidia")
	vg.mdevs = map[string]string{mdev1: "nvidia-558", mdev2: "nvidia-558"}
	g = place([]domainDevices{{name: "vdi-01", running: true, mdev: []string{strings.ToUpper(mdev1)}}}, []protocol.GPUInfo{idleInfo(cardA)}, vg)[0]
	if g.Placement != PlacementVGPU || len(g.VGPUs) != 2 || g.Info == nil {
		t.Fatalf("vgpu card = %+v", g)
	}
	holders := map[string]string{}
	for _, m := range g.VGPUs {
		holders[m.UUID] = m.Domain
	}
	if holders[mdev1] != "vdi-01" || holders[mdev2] != "" {
		t.Errorf("mdev holders = %v", holders)
	}

	// vm:<domain>: a RUNNING domain's hostdev names the card — the host does
	// not read it. Shut-off domains with the card are "reserved for".
	domains := []domainDevices{
		{name: "cvm-b", running: false, pci: []string{cardB}},
		{name: "app01", running: true, pci: []string{cardB}},
		{name: "cvm-a", running: false, pci: []string{cardB, cardA}},
	}
	cards := place(domains, []protocol.GPUInfo{idleInfo(cardA)}, nvidiaCard(cardA, "nvidia"), nvidiaCard(cardB, "vfio-pci"))
	if g := cards[1]; g.Placement != "vm:app01" || g.Driver != "vfio-pci" || g.Telemetry != protocol.TelemetryInGuest || g.Info != nil ||
		!reflect.DeepEqual(g.ReservedFor, []string{"cvm-a", "cvm-b"}) {
		t.Errorf("passed-through card = %+v", g)
	}
	// The host cannot read that card, but it knows what it is: the same PCI
	// vendor:device id as the card its driver does hold.
	if cards[1].Name != "Example GPU 96G" {
		t.Errorf("a card of a model the driver named = %q", cards[1].Name)
	}
	// A different device id is a different model: no name is lent to it.
	other := place(nil, []protocol.GPUInfo{idleInfo(cardA)}, nvidiaCard(cardA, "nvidia"),
		pciDev{addr: cardC, class: "0x030200", vendor: "10de", device: "1eb8", driver: "vfio-pci"})
	if other[1].Name != "" || other[1].Device != "1eb8" {
		t.Errorf("a card of another model = %+v", other[1])
	}
	// The host's own card is also in a shut-off domain's configuration.
	if g := cards[0]; g.Placement != PlacementHost || !reflect.DeepEqual(g.ReservedFor, []string{"cvm-a"}) {
		t.Errorf("host card reserved for a shut-off domain = %+v", g)
	}

	// reserved only: vfio-pci holds it, every domain that names it is shut off.
	g = place([]domainDevices{{name: "cvm-a", pci: []string{cardB}}, {name: "cvm-b", pci: []string{cardB}}}, nil, nvidiaCard(cardB, "vfio-pci"))[0]
	if g.Placement != PlacementUnbound || g.Driver != "vfio-pci" || g.Telemetry != protocol.TelemetryUnavailable || !reflect.DeepEqual(g.ReservedFor, []string{"cvm-a", "cvm-b"}) {
		t.Errorf("reserved card = %+v", g)
	}

	// unbound: no driver, no domain.
	g = place(nil, nil, pciDev{addr: cardC, class: "0x030000", vendor: "10de", device: "1eb8"})[0]
	if g.Placement != PlacementUnbound || g.Driver != "none" || g.Telemetry != protocol.TelemetryUnavailable || g.Name != "" || g.Vendor != "10de" || g.Device != "1eb8" {
		t.Errorf("unbound card = %+v", g)
	}

	// Another vendor's card is listed, with no telemetry to expect.
	g = place(nil, nil, pciDev{addr: "0000:00:02.0", class: "0x030000", vendor: "8086", device: "a780", driver: "i915"})[0]
	if g.Placement != PlacementHost || g.Telemetry != protocol.TelemetryUnsupported || g.Vendor != "8086" {
		t.Errorf("non-NVIDIA card = %+v", g)
	}

	// The NVIDIA driver holds a card it did not answer for: unavailable.
	g = place(nil, nil, nvidiaCard(cardA, "nvidia"))[0]
	if g.Placement != PlacementHost || g.Telemetry != protocol.TelemetryUnavailable || g.Info != nil {
		t.Errorf("driver without telemetry = %+v", g)
	}

	// A machine that is no hypervisor (a guest) places nothing: a card with
	// no driver there is "driver=none", not "unbound".
	gc := placeGPUs(listPCIGPUs(sysFixture(t, pciDev{addr: "0000:07:00.0", class: "0x030200", vendor: "10de", device: "2bb5"})), hostDomains{}, nil, "")[0]
	if gc.Placement != "" || gc.Driver != "none" || gc.Telemetry != protocol.TelemetryUnavailable {
		t.Errorf("a guest's card with no driver = %+v", gc)
	}
	// ...and with a driver it is the guest's own: host.
	gc = placeGPUs(listPCIGPUs(sysFixture(t, nvidiaCard("0000:07:00.0", "nvidia"))), hostDomains{}, []protocol.GPUInfo{idleInfo("0000:07:00.0")}, "nvidia-smi")[0]
	if gc.Placement != PlacementHost || gc.Info == nil {
		t.Errorf("a guest's card with its driver = %+v", gc)
	}

	// Only the domains that hold a card are GPU holders.
	h := gpuHolders(append(cards, protocol.GPUCard{Placement: PlacementVGPU, VGPUs: []protocol.GPUMdev{{UUID: mdev1, Domain: "vdi-01"}, {UUID: mdev2}}}))
	if !reflect.DeepEqual(h, map[string]bool{"app01": true, "vdi-01": true}) {
		t.Errorf("holders = %v", h)
	}
}

// The raw mask: named bits are the header's, an unknown bit stays raw.
func TestDecodeThrottleMask(t *testing.T) {
	for mask, want := range map[uint64][]string{
		0x0:                nil,
		0x1:                {"gpu-idle"},
		0x400:              {"0x400"}, // node03's idle cards: no header names it — never guessed
		0x401:              {"gpu-idle", "0x400"},
		0x44:               {"sw-power-cap", "hw-thermal"},
		0x1ff:              {"gpu-idle", "app-clocks", "sw-power-cap", "hw-slowdown", "sync-boost", "sw-thermal", "hw-thermal", "hw-power-brake", "display-clocks"},
		0x8000000000000200: {"0x200", "0x8000000000000000"},
	} {
		if got := decodeThrottleMask(mask); !reflect.DeepEqual(got, want) {
			t.Errorf("decodeThrottleMask(%#x) = %v, want %v", mask, got, want)
		}
	}
	if pressureReasons(0x401) != nil || !reflect.DeepEqual(pressureReasons(0x44), []string{"sw_power_cap", "hw_thermal_slowdown"}) {
		t.Error("the health verb's pressure names changed")
	}
}

// Every GPU flag rule, incl. the utilization gate.
func TestGPUFlagRules(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(g *protocol.GPUInfo)
		want   []string
	}{
		"idle card: P8, link gen 1 of 5, mask 0x400 — no fault": {func(g *protocol.GPUInfo) {}, nil},
		"idle-only reason": {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x1 }, nil},
		"informational reasons (app clocks, sync boost, display)": {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x112 }, nil},
		"an unknown bit alone is never a flag":                    {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x200 | 0x400 }, nil},
		"software power cap":                                      {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x4 }, []string{"gpu-throttled"}},
		"hardware slowdown":                                       {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x8 }, []string{"gpu-throttled"}},
		"thermal, with idle and an unknown bit beside it":         {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x441 }, []string{"gpu-throttled"}},
		"power brake":                                             {func(g *protocol.GPUInfo) { g.ThrottleMask = 0x80 }, []string{"gpu-throttled"}},
		"a mask that was not read":                                {func(g *protocol.GPUInfo) { g.ThrottleMask, g.ThrottleMaskRead = 0x4, false }, nil},
		"within 10 C of slowdown":                                 {func(g *protocol.GPUInfo) { g.TempC = 85 }, []string{"gpu-hot"}},
		"11 C below slowdown":                                     {func(g *protocol.GPUInfo) { g.TempC = 84 }, nil},
		"no slowdown threshold known":                             {func(g *protocol.GPUInfo) { g.TempC, g.TempSlowdownC = 99, 0 }, nil},
		"power limit below the default":                           {func(g *protocol.GPUInfo) { g.PowerLimitW = 300 }, []string{"gpu-capped"}},
		"draw above 95% of the limit":                             {func(g *protocol.GPUInfo) { g.PowerW = 571 }, []string{"gpu-power-max"}},
		"draw AT 95%":                                             {func(g *protocol.GPUInfo) { g.PowerW = 570 }, nil},
		"capped and at the cap":                                   {func(g *protocol.GPUInfo) { g.PowerLimitW, g.PowerW = 300, 299 }, []string{"gpu-capped", "gpu-power-max"}},
		"busy at a low clock":                                     {func(g *protocol.GPUInfo) { g.UtilGPU, g.PCIeGen, g.ClockSMMHz = protocol.Ptr(90), 5, 1900 }, []string{"gpu-clock-low"}},
		"utilization not reported: clock and link not judged":     {func(g *protocol.GPUInfo) { g.UtilGPU, g.PCIeGen, g.ClockSMMHz = nil, 3, 1900 }, nil},
		"busy at 80% of max clock":                                {func(g *protocol.GPUInfo) { g.UtilGPU, g.PCIeGen, g.ClockSMMHz = protocol.Ptr(90), 5, 1920 }, nil},
		"busy on a downshifted link":                              {func(g *protocol.GPUInfo) { g.UtilGPU, g.ClockSMMHz, g.PCIeGen = protocol.Ptr(90), 2400, 3 }, []string{"gpu-link-degraded"}},
		"busy on a narrow link": {func(g *protocol.GPUInfo) {
			g.UtilGPU, g.ClockSMMHz, g.PCIeGen, g.PCIeWidth = protocol.Ptr(90), 2400, 5, 8
		}, []string{"gpu-link-degraded"}},
		"AT 50% utilization the gate is still closed": {func(g *protocol.GPUInfo) { g.UtilGPU = protocol.Ptr(50) }, nil},
		"51%: low clock and link now count":           {func(g *protocol.GPUInfo) { g.UtilGPU = protocol.Ptr(51) }, []string{"gpu-clock-low", "gpu-link-degraded"}},
		"uncorrected ECC, volatile": {func(g *protocol.GPUInfo) {
			g.ECC = &protocol.ECCInfo{Enabled: true, VolatileUncorrected: protocol.Ptr[uint64](1)}
		}, []string{"gpu-ecc"}},
		"uncorrected ECC, aggregate": {func(g *protocol.GPUInfo) { g.ECC = &protocol.ECCInfo{AggregateUncorrected: protocol.Ptr[uint64](3)} }, []string{"gpu-ecc"}},
		"corrected ECC only": {func(g *protocol.GPUInfo) {
			g.ECC = &protocol.ECCInfo{VolatileCorrected: protocol.Ptr[uint64](40), AggregateCorrected: protocol.Ptr[uint64](900)}
		}, nil},
		"a pending row remap":    {func(g *protocol.GPUInfo) { g.RemappedRows = &protocol.RemappedRows{Pending: true} }, []string{"gpu-ecc"}},
		"a failed row remap":     {func(g *protocol.GPUInfo) { g.RemappedRows = &protocol.RemappedRows{Failed: true} }, []string{"gpu-ecc"}},
		"rows remapped and done": {func(g *protocol.GPUInfo) { g.RemappedRows = &protocol.RemappedRows{Correctable: 2} }, nil},
	} {
		g := idleInfo(cardA)
		tt.change(&g)
		got := gpuFlags(&g)
		if len(got) == 0 && len(tt.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: flags = %v, want %v", name, got, tt.want)
		}
	}
	if f := gpuFlags(nil); f == nil || len(f) != 0 {
		t.Errorf("no telemetry: flags = %#v (empty, never null)", f)
	}
}

// A fake driver: the census of a host with a readable card, the raw mask
// decoded on the card, and — from nvidia-smi's CSV — the same.
func TestCensusGPUsWithAFakeDriver(t *testing.T) {
	saved := gpuTelemetry
	t.Cleanup(func() { gpuTelemetry = saved })
	calls := 0
	hot := idleInfo(cardA)
	hot.UtilGPU, hot.TempC, hot.ThrottleMask, hot.PCIeGen, hot.ClockSMMHz = protocol.Ptr(97), 88, 0x440, 5, 2300
	gpuTelemetry = func() ([]protocol.GPUInfo, string) { calls++; return []protocol.GPUInfo{hot}, "nvml" }

	inv := &protocol.InventoryInfo{}
	sys := sysFixture(t, nvidiaCard(cardA, "nvidia"), nvidiaCard(cardB, "vfio-pci"))
	censusGPUs(inv, sys, hostDomains{hypervisor: true, devices: []domainDevices{{name: "app01", running: true, pci: []string{cardB}}}})
	if calls != 1 || len(inv.GPUs) != 2 {
		t.Fatalf("calls=%d gpus=%+v", calls, inv.GPUs)
	}
	g := inv.GPUs[0]
	if !reflect.DeepEqual(g.Reasons, []string{"hw-thermal", "0x400"}) || !reflect.DeepEqual(g.Flags, []string{"gpu-throttled", "gpu-hot"}) || g.Info.ThrottleMask != 0x440 {
		t.Errorf("hot card: reasons=%v flags=%v", g.Reasons, g.Flags)
	}
	if s := sourceOf(inv, gpuArea); s == nil || s.Status != "ok" {
		t.Errorf("source = %+v", s)
	}

	// No card under the NVIDIA driver: the driver is not asked at all.
	calls = 0
	inv = &protocol.InventoryInfo{}
	censusGPUs(inv, sysFixture(t, nvidiaCard(cardB, "vfio-pci")), hostDomains{hypervisor: true})
	if calls != 0 || inv.GPUs[0].Placement != PlacementUnbound {
		t.Errorf("calls=%d card=%+v", calls, inv.GPUs)
	}
	// The driver holds a card and nothing answers for it: an error, not "ok".
	gpuTelemetry = func() ([]protocol.GPUInfo, string) { return nil, "" }
	inv = &protocol.InventoryInfo{}
	censusGPUs(inv, sysFixture(t, nvidiaCard(cardA, "nvidia")), hostDomains{})
	if s := sourceOf(inv, gpuArea); s.Status != "error" || !strings.Contains(s.Note, cardA) {
		t.Errorf("silent driver: %+v", s)
	}
	// libvirt is there and could not be asked: placement is incomplete.
	gpuTelemetry = func() ([]protocol.GPUInfo, string) { return []protocol.GPUInfo{idleInfo(cardA)}, "nvml" }
	inv = &protocol.InventoryInfo{}
	censusGPUs(inv, sysFixture(t, nvidiaCard(cardA, "nvidia")), hostDomains{hypervisor: true, note: "libvirt could not be asked which domains hold a card: permission denied"})
	if s := sourceOf(inv, gpuArea); s.Status != "error" || !strings.Contains(s.Note, "placement incomplete") {
		t.Errorf("no libvirt answer: %+v", s)
	}
	// No GPU at all.
	inv = &protocol.InventoryInfo{}
	censusGPUs(inv, t.TempDir(), hostDomains{})
	if s := sourceOf(inv, gpuArea); s.Status != "absent" || inv.GPUs != nil {
		t.Errorf("no card: %+v", inv.Sources)
	}
}

func TestParseSmiCensus(t *testing.T) {
	out := "00000000:01:00.0, 0, NVIDIA Example GPU 96G, 0, 1, 97887, 35, 32.41, 600.00, 600.00, [N/A], P8, 1, 5, 16, 16, 420, 2400, 0x0000000000000400, Disabled, 0\n" +
		"00000000:41:00.0, 1, NVIDIA Example GPU 96G, 96, 80211, 97887, 71, 588.10, 300.00, 600.00, [N/A], P0, 5, 5, 16, 16, 2380, 2400, 0x0000000000000004, Enabled, 41\n"
	gpus := parseSmiCensus(out, smiCensusFields)
	if len(gpus) != 2 {
		t.Fatalf("gpus = %+v", gpus)
	}
	a, b := gpus[0], gpus[1]
	if normPCI(a.PCIBusID) != cardA || a.PerfState != "P8" || a.PCIeGen != 1 || a.PCIeMaxGen != 5 || a.FanSpeedPct != nil ||
		!a.ThrottleMaskRead || a.ThrottleMask != 0x400 || a.MIGEnabled || a.PowerDefaultLimitW != 600 {
		t.Errorf("idle card = %+v", a)
	}
	if !b.MIGEnabled || b.ThrottleMask != 0x4 || !reflect.DeepEqual(gpuFlags(&b), []string{"gpu-throttled", "gpu-capped", "gpu-power-max"}) {
		t.Errorf("capped card = %+v flags=%v", b, gpuFlags(&b))
	}
	// A card in MIG mode: [N/A] utilization is unknown, not idle, and the
	// clock and link rules are not judged on it.
	migRow := "00000000:01:00.0, 0, NVIDIA Example GPU 96G, [N/A], 46746, 97887, 64, 249.83, 600.00, 600.00, [N/A], P0, 5, 5, 16, 16, 1500, 2430, 0x0000000000000000, Enabled, [N/A]\n"
	m := parseSmiCensus(migRow, smiCensusFields)
	if len(m) != 1 || m[0].UtilGPU != nil || m[0].UtilMem != nil || m[0].UtilNote != "nvidia-smi printed [N/A] in MIG mode" || !m[0].MIGEnabled || m[0].FanSpeedPct != nil {
		t.Errorf("MIG card = %+v", m)
	} else if flags := gpuFlags(&m[0]); len(flags) != 0 {
		t.Errorf("a low clock on a card of unknown utilization was judged: %v", flags)
	}
	// The basic field list: what every driver generation answers.
	basic := parseSmiCensus("00000000:01:00.0, 0, Tesla T4, 3, 120, 15360, 44, 27.5, 70.00, P8, 1\n", smiCensusBasic)
	if len(basic) != 1 || basic[0].Name != "Tesla T4" || basic[0].ThrottleMaskRead || protocol.Deref(basic[0].MemTotalMiB) != 15360 {
		t.Errorf("basic = %+v", basic)
	}
	if got := parseSmiCensus("garbage\n", smiCensusFields); got != nil {
		t.Errorf("a short row is not a card: %+v", got)
	}
	if migProfile("NVIDIA Example GPU 96G MIG 1g.24gb") != "1g.24gb" {
		t.Error("migProfile")
	}
	for in, want := range map[string]string{"00000000:01:00.0": cardA, "0000:41:00.0": cardB, "00000000:C1:00.0": "0000:c1:00.0"} {
		if got := normPCI(in); got != want {
			t.Errorf("normPCI(%q) = %q", in, got)
		}
	}
	// The MIG instances of the fallback: `nvidia-smi -L`, by GPU index.
	list := "GPU 0: NVIDIA Example GPU 96G (UUID: GPU-0f3a)\n" +
		"GPU 1: NVIDIA Example GPU 96G (UUID: GPU-77c1)\n" +
		"  MIG 1g.24gb     Device  0: (UUID: MIG-aa)\n" +
		"  MIG 2g.48gb     Device  1: (UUID: MIG-bb)\n"
	if got := parseSmiMIG(list); len(got) != 1 || !reflect.DeepEqual(got[1], []protocol.GPUInstance{{Index: 0, Profile: "1g.24gb", UUID: "MIG-aa"}, {Index: 1, Profile: "2g.48gb", UUID: "MIG-bb"}}) {
		t.Errorf("nvidia-smi -L: %+v", got)
	}
	if got := parseSmiMIG("No devices found.\n"); len(got) != 0 {
		t.Errorf("no devices: %+v", got)
	}
	// gpusFromSMICensus never runs a binary that is not there.
	ran := false
	if _, ok := gpusFromSMICensus(func(string, ...string) (string, string, error) { ran = true; return "", "", errors.New("x") }); ok && !ran {
		t.Error("claimed telemetry without running anything")
	}
}

// After nesting: a card a guest holds whose telemetry did not come back says
// so on the HOST's line, and that is a blind spot — unless the guest was
// simply out of scope.
func TestUnreadGuestGPUIsABlindSpot(t *testing.T) {
	card := func(dom string) protocol.GPUCard {
		return protocol.GPUCard{PCI: cardB, Vendor: "10de", Driver: "vfio-pci", Placement: "vm:" + dom, Telemetry: protocol.TelemetryInGuest, Flags: []string{}}
	}
	guestCard := protocol.GPUCard{PCI: "0000:07:00.0", Vendor: "10de", Driver: "none", Telemetry: protocol.TelemetryUnavailable, Flags: []string{}}
	src := []protocol.SourceInfo{{Area: "units", Status: "ok"}}

	// Read in the guest (even "no driver there" is an answer): nothing to add.
	inv := &protocol.InventoryInfo{Sources: src, GPUs: []protocol.GPUCard{card("app01")},
		VMs: []protocol.VMInfo{{Name: "app01", State: "running", NestedVia: "guest-agent", Nested: &protocol.InventoryInfo{Sources: src, GPUs: []protocol.GPUCard{guestCard}}}}}
	markUnreadGuestGPUs(inv, nil)
	protocol.BuildVisibility(inv)
	if inv.GPUs[0].Telemetry != protocol.TelemetryInGuest || !inv.Visibility.Complete {
		t.Errorf("read in the guest: %q %v", inv.GPUs[0].Telemetry, inv.Visibility.BlindSpots)
	}
	// The guest could not be read.
	inv = &protocol.InventoryInfo{Sources: src, GPUs: []protocol.GPUCard{card("app01")},
		VMs: []protocol.VMInfo{{Name: "app01", State: "running", Agent: &protocol.GuestAgent{Detail: "agent not answering"}}}}
	markUnreadGuestGPUs(inv, nil)
	protocol.BuildVisibility(inv)
	if inv.GPUs[0].Telemetry != "in-guest (not readable: agent not answering)" {
		t.Errorf("telemetry = %q", inv.GPUs[0].Telemetry)
	}
	found := false
	for _, b := range inv.Visibility.BlindSpots {
		found = found || strings.Contains(b, "gpu "+cardB) && strings.Contains(b, "vm:app01")
	}
	if !found {
		t.Errorf("no blind spot for the unread card: %v", inv.Visibility.BlindSpots)
	}
	// Exec-blocked guest (agent-info): not readable either.
	inv = &protocol.InventoryInfo{Sources: src, GPUs: []protocol.GPUCard{card("rhel9")},
		VMs: []protocol.VMInfo{{Name: "rhel9", State: "running", NestedTier: protocol.TierAgentInfo, NestNote: "x", Nested: &protocol.InventoryInfo{}}}}
	markUnreadGuestGPUs(inv, nil)
	if !strings.Contains(inv.GPUs[0].Telemetry, "not readable: the guest agent refuses guest-exec") {
		t.Errorf("telemetry = %q", inv.GPUs[0].Telemetry)
	}
	// Out of scope by --vm-match: said, and NOT a blind spot.
	inv = &protocol.InventoryInfo{Sources: src, GPUs: []protocol.GPUCard{card("app01")}}
	markUnreadGuestGPUs(inv, []string{"qa-*"})
	protocol.BuildVisibility(inv)
	if inv.GPUs[0].Telemetry != "in-guest (not asked: outside --vm-match)" || !inv.Visibility.Complete {
		t.Errorf("out of scope: %q %v", inv.GPUs[0].Telemetry, inv.Visibility.BlindSpots)
	}
}
