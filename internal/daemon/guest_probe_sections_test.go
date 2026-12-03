package daemon

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestParseProcNetAddr(t *testing.T) {
	for in, want := range map[string]string{
		"00000000:0016":                         "0.0.0.0:22",
		"0100007F:0035":                         "127.0.0.1:53",
		"3500007F:0035":                         "127.0.0.53:53",
		"0B0200C0:1F90":                         "192.0.2.11:8080",
		"00000000000000000000000000000000:0016": ":::22",
		"00000000000000000000000001000000:18EB": "::1:6379",
		"0000000000000000FFFF00000100007F:0050": "127.0.0.1:80", // v4-mapped, as net.IP prints it
		"000080FE00000000FF005452A6B31CFE:0044": "fe80::5254:ff:fe1c:b3a6:68",
	} {
		addr, port, ok := parseProcNetAddr(in)
		if got := fmt.Sprintf("%s:%d", addr, port); !ok || got != want {
			t.Errorf("parseProcNetAddr(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "0016", "zz000000:0016", "000000:0016", "00000000:zz", "00000000:10000"} {
		if _, _, ok := parseProcNetAddr(bad); ok {
			t.Errorf("parseProcNetAddr(%q) must be refused", bad)
		}
	}
}

// The shell tier's health section goes through the same parser.
func TestShellProbeHealth(t *testing.T) {
	stat1 := strings.Split(strings.TrimSpace(procStat(1, 100, 0, 100, 1000, 0, 0, 0, 100)), "\n")
	stat2 := strings.Split(strings.TrimSpace(procStat(1, 150, 0, 120, 1100, 0, 0, 0, 130)), "\n")
	var lines []string
	lines = append(lines, "U 14280.50 14000.00", "L 0.02 0.05 0.01 1/120 4411",
		"P cpu avg10=0.10 avg60=0.00 avg300=0.00 total=5", "P memory avg10=0.00 avg60=0.00 avg300=0.00 total=0", "P io avg10=0.00 avg60=0.00 avg300=0.00 total=9",
		"M MemTotal:         344064 kB", "M MemAvailable:     143360 kB", "M SwapTotal:             0 kB", "M SwapFree:              0 kB")
	for _, l := range stat1 {
		if strings.HasPrefix(l, "cpu") {
			lines = append(lines, "1 "+l)
		}
	}
	for _, l := range stat2 {
		if strings.HasPrefix(l, "cpu") {
			lines = append(lines, "2 "+l)
		}
	}
	base := []probeSec{
		psec("facts", "I 0", "H app-002", "C systemd", "D /run/systemd/system", "B systemctl", "O ID=ubuntu"),
		psec("passwd", "0 root"), psec("ports"),
		psec("units.running").status(0), psec("units.failed").status(0),
		psec("ctr", "docker.sock "), psec("ctr.pids"), psec("vms"), psec("k8s", "crictl=", "kubectl="),
	}
	inv := mustProbe(t, probeReply(append(base, psec("health", lines...))...), CensusOpts{Health: true, NoGPUs: true})
	h := inv.Health
	if h == nil || h.CPUs != 1 || h.MemTotalKB != 344064 || h.PSI == nil || h.PSI.CPU != 0.1 || h.StealPct == nil || *h.StealPct != 15 ||
		!reflect.DeepEqual(h.Flags, []string{"steal-high"}) {
		t.Fatalf("health = %+v", h)
	}
	if s := sourceOf(inv, healthArea); s == nil || s.Source != shellSource || s.Status != "ok" || inv.HealthThresholds == nil {
		t.Errorf("source = %+v", s)
	}
	// A guest that holds no card was not asked about GPUs: no gpus area.
	if sourceOf(inv, gpuArea) != nil || inv.GPUs != nil {
		t.Errorf("a guest with no card was given a GPU census: %+v", inv.GPUs)
	}
	// No PSI in the guest.
	var noPSI []string
	for _, l := range lines {
		if !strings.HasPrefix(l, "P ") {
			noPSI = append(noPSI, l)
		}
	}
	if inv := mustProbe(t, probeReply(append(base, psec("health", noPSI...))...), CensusOpts{Health: true, NoGPUs: true}); inv.Health.PSI != nil {
		t.Errorf("psi = %+v", inv.Health.PSI)
	}
	// The section missing from the reply is an error, never a healthy machine.
	if inv := mustProbe(t, probeReply(base...), CensusOpts{Health: true, NoGPUs: true}); inv.Health != nil || sourceOf(inv, healthArea).Status != "error" {
		t.Errorf("no health section: %+v %+v", inv.Health, inv.Sources)
	}
}

// A guest that holds a card: its own PCI bus, and nvidia-smi only where the
// guest has it. With no driver in the guest the card is there and unreadable.
func TestShellProbeGPUs(t *testing.T) {
	base := []probeSec{
		psec("facts", "I 0", "H app01", "C systemd", "D /run/systemd/system", "B systemctl", "O ID=ubuntu"),
		psec("passwd", "0 root"), psec("ports"),
		psec("units.running").status(0), psec("units.failed").status(0),
		psec("ctr", "docker.sock "), psec("ctr.pids"), psec("vms"), psec("k8s", "crictl=", "kubectl="),
		psec("health", "U 100.0 90.0", "L 0.00 0.00 0.00 1/90 300", "M MemTotal: 8000000 kB", "M MemAvailable: 7000000 kB"),
	}
	ask := CensusOpts{Health: true}

	// No NVIDIA driver in the guest.
	inv := mustProbe(t, probeReply(append(base, psec("gpu.pci", "0000:07:00.0 0x10de 0x2bb5 none"))...), ask)
	if len(inv.GPUs) != 1 {
		t.Fatalf("gpus = %+v", inv.GPUs)
	}
	if g := inv.GPUs[0]; g.PCI != "0000:07:00.0" || g.Vendor != "10de" || g.Device != "2bb5" || g.Driver != "none" || g.Placement != "" ||
		g.Telemetry != protocol.TelemetryUnavailable || g.Info != nil || len(g.Flags) != 0 {
		t.Errorf("card without a driver = %+v", g)
	}
	if s := sourceOf(inv, gpuArea); s == nil || s.Source != shellSource || s.Status != "ok" {
		t.Errorf("source = %+v", s)
	}

	// The driver and its tool are there.
	smi := "00000000:07:00.0, 0, NVIDIA Example GPU 96G, 0, 1, 97887, 35, 32.41, 600.00, 600.00, [N/A], P8, 1, 5, 16, 16, 420, 2400, 0x0000000000000400, Disabled, 0"
	inv = mustProbe(t, probeReply(append(base, psec("gpu.pci", "0000:07:00.0 0x10de 0x2bb5 nvidia"), psec("gpu.smi", smi).status(0))...), ask)
	if g := inv.GPUs[0]; g.Placement != PlacementHost || g.Info == nil || g.Source != "nvidia-smi" || !reflect.DeepEqual(g.Reasons, []string{"0x400"}) || len(g.Flags) != 0 {
		t.Errorf("card with the driver = %+v", g)
	}
	// An older driver refused the census query and answered the basic one.
	inv = mustProbe(t, probeReply(append(base, psec("gpu.pci", "0000:07:00.0 0x10de 0x1eb8 nvidia"),
		psec("gpu.smi").status(2, "Field \"clocks_throttle_reasons.active\" is not a valid field to query."),
		psec("gpu.smi.basic", "00000000:07:00.0, 0, Tesla T4, 3, 120, 15360, 44, 27.5, 70.00, P8, 1").status(0))...), ask)
	if g := inv.GPUs[0]; g.Info == nil || g.Name != "Tesla T4" || g.Info.ThrottleMaskRead {
		t.Errorf("basic query = %+v", g)
	}
	// The driver holds the card and the guest has no nvidia-smi: said.
	inv = mustProbe(t, probeReply(append(base, psec("gpu.pci", "0000:07:00.0 0x10de 0x2bb5 nvidia"))...), ask)
	if s := sourceOf(inv, gpuArea); s.Status != "error" || inv.GPUs[0].Telemetry != protocol.TelemetryUnavailable {
		t.Errorf("driver without its tool: %+v %+v", s, inv.GPUs[0])
	}
}

// fuzzProbeSections are the sections of the Ubuntu fixture plus the health
// and GPU sections, in a fixed order. FuzzProbeSectionParsers replaces the
// content of one of them.
func fuzzProbeSections(tb testing.TB) []probeSec {
	tb.Helper()
	p, err := parseProbe(ubuntuProbe())
	if err != nil {
		tb.Fatal(err)
	}
	names := make([]string, 0, len(p.sections))
	for n := range p.sections {
		names = append(names, n)
	}
	sort.Strings(names)
	var secs []probeSec
	for _, n := range names {
		s := p.sections[n]
		secs = append(secs, probeSec{name: n, data: s.lines, errs: s.errs, rc: s.rc, hasRC: true, cut: s.cut})
	}
	return append(secs,
		psec("ctr.docker", "0a1b2c3d4e5f\tweb\tnginx:1.27\trunning\tUp 2 hours\t0.0.0.0:80->80/tcp").status(0),
		// The keys probeHealth reads: U, L, P <resource>, M, and 1 / 2 for
		// the two samples of /proc/stat.
		psec("health", "U 100.0 90.0", "L 0.10 0.20 0.30 1/90 300",
			"P cpu avg10=0.50 avg60=0.20 avg300=0.10 total=12345", "P memory avg10=0.00 avg60=0.00 avg300=0.00 total=0",
			"P io avg10=1.50 avg60=0.70 avg300=0.20 total=67890",
			"M MemTotal: 8000000 kB", "M MemAvailable: 7000000 kB", "M SwapTotal: 1000000 kB", "M SwapFree: 900000 kB",
			"1 cpu  100 0 100 800 0 0 0 0 0 0", "1 cpu0 100 0 100 800 0 0 0 0 0 0",
			"2 cpu  110 0 110 880 0 0 0 0 0 0", "2 cpu0 110 0 110 880 0 0 0 0 0 0"),
		psec("gpu.pci", "0000:07:00.0 0x10de 0x1eb8 nvidia"),
		psec("gpu.smi.basic", "00000000:07:00.0, 0, Tesla T4, 3, 120, 15360, 44, 27.5, 70.00, P8, 1").status(0),
	)
}

// The fixed sections are seeds only if their parsers read them: a health
// section in keys the parser skips, or a GPU listing it drops, would leave
// the fuzzer to find those parsers' input format by chance.
func TestFuzzProbeSectionsReachTheirParsers(t *testing.T) {
	inv, err := shellProbeCensus(probeReply(fuzzProbeSections(t)...), CensusOpts{NestDepth: 1, Health: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := inv.Health
	if h == nil || h.MemTotalKB != 8000000 || len(h.Load) != 3 || h.PSI == nil || h.PSI.CPU != 0.5 || h.PSI.IO != 1.5 || h.CPUs != 1 || h.StealPct == nil {
		t.Errorf("the health seed was not read: %+v", h)
	}
	if len(inv.GPUs) != 1 {
		t.Errorf("the GPU seeds were not read: %+v", inv.GPUs)
	}
}

// FuzzProbeSectionParsers keeps the frame valid and puts arbitrary lines in
// ONE section, so the bytes reach that section's parser instead of being
// stopped by the framing: unit lists and `systemctl show` blocks, container
// listings, the port table with its process and cgroup lines, package
// answers, the kernel brief, the health files, the GPU listings.
//
// No section's text may fault its parser. And the machine's identity comes
// from the facts section alone: whatever another section says, the census is
// still of the same host name and machine id, read as root.
func FuzzProbeSectionParsers(f *testing.F) {
	secs := fuzzProbeSections(f)
	for i, s := range secs {
		f.Add(uint(i), strings.Join(s.data, "\n"), strings.Join(s.errs, "\n"), s.rc, uint(0))
	}
	at := func(name string) uint {
		for i, s := range secs {
			if s.name == name {
				return uint(i)
			}
		}
		f.Fatalf("the fixture has no section %q", name)
		return 0
	}
	f.Add(at("ports"), "N tcp 00000000:0016 0 5120\nS 5120 1\nP 1 systemd\nG 1 0::/init.scope\nP 1 sshd\nS 5120 99999999999999999999", "", 0, uint(0))
	f.Add(at("ports"), "N tcp zz:zz x y\nN\nS\nP\nG\nN tcp6 :: 0 0\nN udp 00000000:FFFFF 0 1", "", 0, uint(0))
	f.Add(at("ctr"), "docker.sock /run/docker.sock\ndocker.cli 1\npodman.cli 1\nproc conmon x\nrundir -1 state", "", 0, uint(0))
	f.Add(at("kernel"), "R x y z\nS\nT -1 -1\nG 1\t2\nG \t\t\t\t\t\t\nF journal: failed", "", 0, uint(0))
	f.Add(at("units.show"), "\t\t\t\t\t\n\x00\n"+strings.Repeat("a\t", 40), "boom", 124, uint(3))
	f.Add(at("k8s"), "crictl=/usr/bin/crictl\nkubectl=\nsock=\n=\n\n", "", 0, uint(0))

	// Found by this target: a line of only white space in the vms section
	// indexed an empty field list and panicked the census, in a goroutine
	// nothing recovered.
	f.Add(at("vms"), " ", "", 0, uint(0))
	f.Add(at("vms"), "sock /run/libvirt/libvirt-sock\n\t\nvirsh 1\nqemu 1", "", 0, uint(0))

	f.Fuzz(func(t *testing.T, which uint, output, errText string, rc int, cutCount uint) {
		all := append([]probeSec(nil), secs...)
		i := int(which % uint(len(all)))
		all[i] = probeSec{name: all[i].name, data: fuzzLines(output), errs: fuzzLines(errText), rc: rc, hasRC: true, cut: int(cutCount % 5)}
		o := CensusOpts{NestDepth: 1, Kernel: true, Health: true, Packages: []string{"ghost", "openssl"}, Units: ubuntuNamed}
		inv, err := shellProbeCensus(probeReply(all...), o, nil)
		fuzzNoParserFault(t, err)
		if all[i].name == "facts" {
			// The identity section itself: it may be refused, and then there
			// is no census.
			if err != nil && inv != nil {
				t.Fatalf("a refused reply produced a census: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("the content of section %q made the reply unreadable: %v", all[i].name, err)
		}
		if inv.Hostname != "app-014" || inv.MachineID != "4f6c1d2e3a4b5c6d7e8f901234567890" {
			t.Fatalf("section %q changed the machine's identity to %q / %q", all[i].name, inv.Hostname, inv.MachineID)
		}
		if inv.Access == nil || !inv.Access.Root {
			t.Fatalf("section %q changed the vantage: %+v", all[i].name, inv.Access)
		}
		if inv.OS == nil || inv.OS.ID != "ubuntu" {
			t.Fatalf("section %q changed the operating system facts: %+v", all[i].name, inv.OS)
		}
	})
}

// The vms section of a probe reply is text printed inside the guest. A data
// line of nothing but blanks has no fields; a parser that indexed the first
// one would panic in a per-guest goroutine, which ends the hypervisor's
// daemon and every session on it, and any guest could print that line.
func TestProbeReplyWithABlankVMLineDoesNotPanic(t *testing.T) {
	facts := psec("facts", "I 0", "H h", "C systemd", "B systemctl", "O ID=debian")
	for _, data := range [][]string{{" "}, {"\t \t"}, {" ", "sock /run/libvirt/libvirt-sock"}, {"", "qemu 1"}} {
		inv, err := shellProbeCensus(probeReply(facts, psec("vms", data...)), CensusOpts{}, nil)
		if err != nil || inv == nil {
			t.Fatalf("vms data %q: census %v, err %v; a blank line is not a reason to lose the guest", data, inv != nil, err)
		}
		status := ""
		for _, s := range inv.Sources {
			if s.Area == "vms" {
				status = s.Status
			}
		}
		want := "absent"
		if len(data) > 1 {
			want = "detected"
		}
		if status != want {
			t.Errorf("vms data %q: vms source is %q, want %q", data, status, want)
		}
	}
}
