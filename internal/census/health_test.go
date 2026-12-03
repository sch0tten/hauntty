package census

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --health in the client views (ADR-0008).

func healthLines(t *testing.T, inv *protocol.InventoryInfo) []string {
	t.Helper()
	var out []string
	for _, e := range flatMachines(inv, "node03") {
		if isHealthKind(e.Kind) {
			out = append(out, e.String())
		}
	}
	return out
}

// The lines, as the census contract words them.
func TestFlatHealthLines(t *testing.T) {
	got := healthLines(t, censustest.HealthFixture())
	want := []string{
		`node03 health up=17h49m load=0.49/0.98/1.17 cpus=32 psi=0.0/0.0/0.0 mem_avail=36G/93G swap=0 steal=0.0% flags=ok`,
		`node03 gpu 0000:01:00.0 "Example GPU 96G" placement=host driver=nvidia util=0% mem=1/96G temp=35C slowdown=95C power=32/600W default=600W fan=n/a pstate=P8 link=1/5x16 reasons=0x400 procs=appd flags=ok`,
		`node03 gpu 0000:41:00.0 "Example GPU 96G" placement=host+mig driver=nvidia util=0% mem=1/96G temp=35C slowdown=95C power=32/300W default=600W fan=n/a pstate=P8 link=1/5x16 reasons=0x400 flags=gpu-capped`,
		// As the census contract words it: the card a guest holds, named by its model,
		// with no verdict of the host's (the guest's line has the flags).
		`node03 gpu 0000:81:00.0 "Example GPU 96G" placement=vm:app01 driver=vfio-pci telemetry=in-guest`,
		`node03 gpu 0000:c1:00.0 vendor=10de device=1eb8 placement=unbound driver=vfio-pci reserved_for=cvm-a,cvm-b telemetry=unavailable flags=ok`,
		`node03 gpu 0000:c4:00.0 vendor=1a03 device=2000 placement=host driver=ast telemetry=unsupported flags=ok`,
		`node03 gpu-mig 0000:41:00.0/0 profile=1g.24gb mem=0/24G`,
		`node03 gpu-mig 0000:41:00.0/1 profile=1g.24gb mem=2/24G`,
		// The guest: no PSI there (n/a, no flag), no swap (no field), steal.
		`node03/app01 health up=5m load=0.00/0.01/0.00 cpus=4 psi=n/a mem_avail=140M/336M steal=12.5% flags=steal-high`,
		`node03/app01 gpu 0000:07:00.0 vendor=10de device=2bb5 driver=none telemetry=unavailable flags=ok`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("health lines:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Without --health there is no such line.
	if l := healthLines(t, censustest.FlatFixture()); len(l) != 0 {
		t.Errorf("no health was asked: %v", l)
	}
	// Swap in use, a degraded link, a fan, vGPU holders.
	inv := censustest.HealthFixture()
	inv.Health.SwapUsedKB = 2 << 20
	inv.Health.Flags = []string{"swap-used"}
	i := *inv.GPUs[0].Info
	i.FanSpeedPct, i.PCIeGen, i.PCIeWidth, i.UtilGPU = protocol.Ptr(40), 3, 8, protocol.Ptr(90)
	inv.GPUs[0].Info = &i
	inv.GPUs[0].Placement = "vgpu"
	inv.GPUs[0].VGPUs = []protocol.GPUMdev{{UUID: "a", Type: "nvidia-558", Domain: "vdi-01"}, {UUID: "b", Type: "nvidia-558"}}
	l := healthLines(t, inv)
	if !strings.Contains(l[0], " swap=2G/8G ") || !strings.Contains(l[0], " flags=swap-used") {
		t.Errorf("swap in use: %s", l[0])
	}
	for _, want := range []string{" fan=40% ", " link=3/5x8/16 ", " vgpu=vdi-01,- ", " util=90% "} {
		if !strings.Contains(l[1], want) {
			t.Errorf("missing %q in %s", want, l[1])
		}
	}
}

// Every line parses back to the entry that wrote it — with and without the
// card's name.
func TestFlatHealthRoundTrip(t *testing.T) {
	es := flatMachines(censustest.HealthFixture(), "node03")
	var buf bytes.Buffer
	WriteFlat(&buf, FlatHdr{}, es)
	back, err := ParseFlat(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(back) != len(es) {
		t.Fatalf("%d lines back, %d written", len(back), len(es))
	}
	for i := range es {
		if back[i].String() != es[i].String() || back[i].identity() != es[i].identity() {
			t.Errorf("line %d:\n wrote %s\n  read %s", i, es[i], back[i])
		}
	}
	// A one-word name is a bare token, and still the name.
	e, err := parseFlatLine(`node03 gpu 0000:01:00.0 T4 placement=host driver=nvidia flags=ok`)
	if err != nil || !reflect.DeepEqual(e.ID, []string{"0000:01:00.0", "T4"}) || e.Field("placement") != "host" {
		t.Errorf("bare name: %+v %v", e, err)
	}
	// A card is its address: the name the driver gives it is not identity.
	named, _ := parseFlatLine(`node03 gpu 0000:01:00.0 "Example GPU 96G" placement=host driver=nvidia flags=ok`)
	bare, _ := parseFlatLine(`node03 gpu 0000:01:00.0 vendor=10de device=2bb5 placement=unbound driver=vfio-pci flags=ok`)
	inGuest, _ := parseFlatLine(`node03 gpu 0000:01:00.0 "Example GPU 96G" placement=vm:app01 driver=vfio-pci telemetry=in-guest`)
	if inGuest.identity() != bare.identity() || inGuest.Field("flags") != "" {
		t.Errorf("a card in a guest: %+v", inGuest)
	}
	if named.identity() != bare.identity() {
		t.Errorf("identity differs: %q vs %q", named.identity(), bare.identity())
	}
}

// --diff: the numbers of a health or GPU line are readings and never a
// change; a flag, a placement, a driver is.
func TestDiffTreatsHealthByIdentityAndFlags(t *testing.T) {
	old := flatMachines(censustest.HealthFixture(), "node03")

	// Everything that moves on a live machine moved.
	inv := censustest.HealthFixture()
	inv.Health.UptimeS, inv.Health.Load, inv.Health.MemAvailKB = 99999, []float64{9, 9, 9}, 20<<20
	inv.Health.PSI, inv.Health.StealPct = &protocol.PressureTriple{CPU: 3, Mem: 1, IO: 2}, censustest.F64(4)
	i := *inv.GPUs[0].Info
	i.UtilGPU, i.MemUsedMiB, i.TempC, i.PowerW, i.PerfState, i.PCIeGen, i.ThrottleMask, i.FanSpeedPct = protocol.Ptr(80), protocol.Ptr(50000), 70, 400, "P0", 5, 0x0, protocol.Ptr(30)
	inv.GPUs[0].Info, inv.GPUs[0].Procs = &i, []string{"other"}
	inv.GPUs[1].MIG[0].MemUsedMiB = protocol.Ptr(9999)
	if d := DiffFlat(old, flatMachines(inv, "node03")); d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
		var buf bytes.Buffer
		WriteDiffText(&buf, d, DiffTextOpts{})
		t.Errorf("readings were reported as changes:\n%s", buf.String())
	}

	// A new flag is a fact that moved by itself: a threshold was
	// crossed, nobody changed the estate. --diff counts it and leaves it out;
	// --volatile reports it — and then the readings beside it too.
	inv = censustest.HealthFixture()
	inv.Health.Flags = []string{"mem-low"}
	inv.GPUs[0].Flags = []string{"gpu-throttled"}
	d := DiffFlat(old, flatMachines(inv, "node03"))
	if d.Summary.Changed != 0 || d.Summary.VolatileSkipped != 2 || d.Summary.Added+d.Summary.Removed != 0 {
		t.Fatalf("flags by default: %+v", d.Summary)
	}
	var foot bytes.Buffer
	WriteDiffText(&foot, d, DiffTextOpts{})
	if !strings.Contains(foot.String(), "# 2 change(s) of fields that move by themselves are not shown (gpu flags, health flags): the same call with --volatile shows them\n") {
		t.Errorf("the diff must say what it left out and how to see it:\n%s", foot.String())
	}
	d = DiffFlatOpts(old, flatMachines(inv, "node03"), DiffOpts{Volatile: true})
	if d.Summary.Changed != 2 || d.Summary.VolatileSkipped != 0 || d.Summary.Added+d.Summary.Removed != 0 {
		t.Fatalf("flags with --volatile: %+v", d.Summary)
	}
	for _, c := range d.Changed {
		if !reflect.DeepEqual(c.From, map[string]string{"flags": "ok"}) {
			t.Errorf("change = %+v", c)
		}
	}

	// A placement change: the card went into a guest — one "~" line, never
	// a remove plus an add.
	inv = censustest.HealthFixture()
	inv.GPUs[0] = protocol.GPUCard{PCI: "0000:01:00.0", Vendor: "10de", Device: "2bb5", Name: inv.GPUs[0].Name, Driver: "vfio-pci", Placement: "vm:app01", Telemetry: "in-guest", Flags: []string{}}
	d = DiffFlat(old, flatMachines(inv, "node03"))
	if d.Summary.Changed != 1 || d.Summary.Added+d.Summary.Removed != 0 {
		t.Fatalf("placement: %+v added=%v removed=%v", d.Summary, d.Added, d.Removed)
	}
	c := d.Changed[0]
	if c.From["placement"] != "host" || c.To["placement"] != "vm:app01" || c.From["driver"] != "nvidia" || c.To["telemetry"] != "in-guest" {
		t.Errorf("placement change = %+v → %+v", c.From, c.To)
	}
	if _, moved := c.From["util"]; moved {
		t.Errorf("a reading is in the change: %+v", c.From)
	}
	// A MIG instance that went away is a removed line.
	inv = censustest.HealthFixture()
	inv.GPUs[1].MIG = inv.GPUs[1].MIG[:1]
	if d := DiffFlat(old, flatMachines(inv, "node03")); len(d.Removed) != 1 || !strings.Contains(d.Removed[0], "gpu-mig 0000:41:00.0/1") {
		t.Errorf("mig removed: %+v", d.Removed)
	}
}

// --by-fact: a health line is its flags, a card its placement, driver and
// flags — never a number.
func TestByFactTreatsHealthByFlags(t *testing.T) {
	var all []fact
	for _, e := range flatMachines(censustest.HealthFixture(), "node03") {
		if isHealthKind(e.Kind) {
			all = append(all, factsOf(e)...)
		}
	}
	var got []string
	for _, f := range all {
		got = append(got, f.String())
	}
	want := []string{
		`health flags=ok`,
		`gpu 0000:01:00.0 "Example GPU 96G" placement=host driver=nvidia flags=ok`,
		`gpu 0000:41:00.0 "Example GPU 96G" placement=host+mig driver=nvidia flags=gpu-capped`,
		`gpu 0000:81:00.0 "Example GPU 96G" placement=vm:app01 driver=vfio-pci telemetry=in-guest`,
		`gpu 0000:c1:00.0 vendor=10de device=1eb8 placement=unbound driver=vfio-pci reserved_for=cvm-a,cvm-b telemetry=unavailable flags=ok`,
		`gpu 0000:c4:00.0 vendor=1a03 device=2000 placement=host driver=ast telemetry=unsupported flags=ok`,
		`gpu-mig 0000:41:00.0/0 profile=1g.24gb`,
		`gpu-mig 0000:41:00.0/1 profile=1g.24gb`,
		`health flags=steal-high`,
		`gpu 0000:07:00.0 vendor=10de device=2bb5 driver=none telemetry=unavailable flags=ok`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("facts:\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Two flags are two facts: "which machines are short of memory" is one line.
	e, _ := parseFlatLine(`g1 health up=1m load=9/9/9 cpus=1 psi=30.0/9.0/0.0 mem_avail=10M/336M flags=psi-cpu,psi-mem,mem-low`)
	if fs := factsOf(e); len(fs) != 3 || fs[2].String() != "health flags=mem-low" {
		t.Errorf("flags → facts: %v", fs)
	}
	// Across a fleet: the healthy majority is one line, the flagged few listed.
	f := qaFleet(30)
	for _, m := range f.Machines {
		for i := range m.VMs {
			if g := m.VMs[i].Nested; g != nil {
				g.Health = &protocol.MachineHealth{UptimeS: float64(1000 * (i + 1)), Load: []float64{float64(i) / 10, 0, 0}, CPUs: 2, MemAvailKB: uint64(3000000 + i), MemTotalKB: 4000000, Flags: []string{}}
				if i == 4 {
					g.Health.Flags = []string{"mem-low"}
				}
			}
		}
	}
	var buf bytes.Buffer
	WriteFactView(&buf, buildFactView(Doc{Fleet: f}.Entries()), FactOpts{All: true, FullNames: true})
	out := buf.String()
	if !strings.Contains(out, "health flags=mem-low   on: n02/qa-n02-005 n03/qa-n03-005") || strings.Count(out, "health flags=ok") != 1 {
		t.Errorf("fleet health facts:\n%s", out)
	}
	if strings.Contains(out, "up=") || strings.Contains(out, "load=") || strings.Contains(out, "mem_avail=") {
		t.Errorf("a reading is in the fact view:\n%s", out)
	}
}

// Used GPU memory: zero prints 0; only a non-zero value rounds up.
func TestGPUMemoryFormat(t *testing.T) {
	for _, tt := range []struct {
		used, total int
		want        string
	}{
		{0, 97887, "0/96G"}, {1, 97887, "1/96G"}, {1023, 97887, "1/96G"}, {1024, 97887, "1/96G"}, {1025, 97887, "2/96G"},
		{80211, 97887, "79/96G"}, {97887, 97887, "96/96G"},
		{0, 24576, "0/24G"}, {12, 24576, "1/24G"}, {2048, 24576, "2/24G"},
		{0, 512, "0/512M"}, {40, 512, "40/512M"},
	} {
		if got := fmtMiBPair(tt.used, tt.total); got != tt.want {
			t.Errorf("fmtMiBPair(%d, %d) = %q, want %q", tt.used, tt.total, got, tt.want)
		}
	}
	// On the lines: an idle card and an empty MIG instance say 0.
	inv := censustest.HealthFixture()
	idle := *inv.GPUs[0].Info
	idle.MemUsedMiB = protocol.Ptr(0)
	inv.GPUs[0].Info = &idle
	l := healthLines(t, inv)
	if !strings.Contains(l[1], " mem=0/96G ") || !strings.Contains(strings.Join(l, "\n"), "gpu-mig 0000:41:00.0/0 profile=1g.24gb mem=0/24G") {
		t.Errorf("idle memory:\n%s", strings.Join(l, "\n"))
	}
}

// A card whose driver reports no utilization (MIG mode) is util=n/a on its
// line: unknown, never util=0%, which reads as idle. A fan the card reports
// stopped is fan=0%; one it does not report is fan=n/a. Both lines are
// lines of the registry.
func TestFlatGPUUtilizationNotReported(t *testing.T) {
	inv := censustest.HealthFixture()
	mig := *inv.GPUs[1].Info
	mig.UtilGPU, mig.UtilMem, mig.UtilNote = nil, nil, "not supported in MIG mode"
	inv.GPUs[1].Info = &mig
	idle := *inv.GPUs[0].Info
	idle.FanSpeedPct = protocol.Ptr(0)
	inv.GPUs[0].Info = &idle
	var lines []string
	for _, e := range flatMachines(inv, "node01") {
		if e.Kind != "gpu" || !strings.Contains(e.String(), "driver=nvidia") {
			continue
		}
		if err := validateEntry(e, true); err != nil {
			t.Errorf("%v\n%s", err, e)
		}
		lines = append(lines, e.String())
	}
	if len(lines) != 2 || !strings.Contains(lines[0], " util=0% ") || !strings.Contains(lines[0], " fan=0% ") ||
		!strings.Contains(lines[1], " util=n/a ") || strings.Contains(lines[1], "util=0%") || !strings.Contains(lines[1], " fan=n/a ") {
		t.Errorf("gpu lines:\n%s", strings.Join(lines, "\n"))
	}
}
