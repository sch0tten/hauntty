package census

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The census data contract (ADR-0009): one registry drives the
// writers, --diff, the by-fact normalization and the contract document; the
// golden files and the validators here are what keeps them from drifting.

// contractFleet is the fixture fleet of the contract: two hypervisors and a
// target that could not be reached; guests in each tier, a guest that does
// not answer, a stopped domain; containers of every scope with their OS and
// packages; a GPU in each placement; every facet.
func contractFleet() *Fleet {
	node03 := censustest.FacetFixture()
	node03.Containers[0].ID = "0000aaaa1111"
	node03.Containers[0].OS = &protocol.ContainerOS{ID: "debian", VersionID: "12", Pkg: "dpkg"}
	node03.Containers[0].Packages = []protocol.PackageInfo{{Name: "openssl", Version: "3.0.15-1~deb12u1", Manager: "dpkg", Status: "installed"}}
	node03.Containers[3].OS = &protocol.ContainerOS{ID: "unknown"}
	node03.Containers[3].Packages = []protocol.PackageInfo{{Name: "openssl", Manager: "rpm", Status: "unsupported"}}
	// The state facet (one inspect per scope): a restart count and policy on
	// every row; the exit status of the one that is not running; addresses
	// on one network, and on two.
	n := func(i int) *int { return &i }
	state := []struct {
		restarts int
		policy   string
		exit     *int
		nets     []protocol.ContainerNet
	}{
		{0, "always", nil, []protocol.ContainerNet{{Name: "podman", IP: "198.51.100.30"}}},
		{0, "no", nil, []protocol.ContainerNet{{Name: "podman", IP: "198.51.100.31"}}},
		{3, "on-failure", n(1), []protocol.ContainerNet{{Name: "pasta"}}},
		{5, "always", nil, []protocol.ContainerNet{{Name: "backnet", IP: "198.51.100.32"}, {Name: "frontnet", IP: "192.0.2.14", IPv6: "2001:db8::14"}}},
	}
	for i, st := range state {
		c := &node03.Containers[i]
		c.Restarts, c.RestartPolicy, c.ExitCode, c.Networks = n(st.restarts), st.policy, st.exit, st.nets
		c.StartedAt = "2026-12-01T09:00:00Z"
	}
	node03.Containers[2].FinishedAt = "2026-12-01T09:00:05Z"
	node03.Health = &protocol.MachineHealth{UptimeS: 200000, Load: []float64{40.2, 38, 30.5}, CPUs: 16, PSI: &protocol.PressureTriple{CPU: 31.5, Mem: 0.2, IO: 12},
		MemAvailKB: 4 << 20, MemTotalKB: 64 << 20, SwapUsedKB: 3 << 20, SwapTotalKB: 8 << 20, StealPct: censustest.F64(0), Flags: []string{"psi-cpu", "psi-io", "load-high", "mem-low", "swap-used"}}
	node03.HealthThresholds = censustest.Thresholds()
	// The k8s pod in its guest: an external service, and the pod's package.
	k3s := node03.VMs[0].Nested
	k3s.K8sServices[0].ExternalIPs = []string{"192.0.2.10"}
	k3s.Containers[0].OS = &protocol.ContainerOS{ID: "alpine", VersionID: "3.20", Pkg: "apk"}
	k3s.Containers[0].Packages = []protocol.PackageInfo{{Name: "openssl", Version: "3.3.2-r0", Manager: "apk", Status: "installed"}}
	k3s.Containers[0].Restarts, k3s.Containers[0].RestartPolicy = n(2), "always"
	k3s.Containers[0].Networks = []protocol.ContainerNet{{IP: "192.0.2.40"}}
	node03.Sources = append(node03.Sources, protocol.SourceInfo{Area: "gpus", Source: "sysfs", Status: "absent", Note: "no display-class PCI device"})

	node02 := censustest.HealthFixture()
	node02.Hostname = "node02"
	node02.OS = &protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Kernel: "6.8.0-88-generic", Arch: "x86_64", Init: "systemd", Pkg: "dpkg"}
	node02.GPUs = append(node02.GPUs, protocol.GPUCard{PCI: "0000:e1:00.0", Vendor: "10de", Device: "2bb5", Name: "Example GPU 96G", Driver: "nvidia",
		Placement: "vgpu", Source: "nvml", Info: node02.GPUs[0].Info, Flags: []string{},
		VGPUs: []protocol.GPUMdev{{UUID: "aa618089-8b16-4d01-a136-25a0f3c73123", Type: "nvidia-558", Domain: "qa-n02-001"}, {UUID: "bb618089-8b16-4d01-a136-25a0f3c73124", Type: "nvidia-558"}}})
	hot := *node02.GPUs[0].Info
	hot.UtilGPU, hot.TempC, hot.PowerW, hot.ThrottleMask, hot.PCIeGen, hot.PerfState, hot.ClockSMMHz, hot.ClockMaxSMMHz = protocol.Ptr(97), 91, 598, 0x60, 3, "P0", 1500, 2400
	node02.GPUs[0].Info, node02.GPUs[0].Reasons = &hot, []string{"sw-thermal", "hw-thermal"}
	node02.GPUs[0].Flags = []string{"gpu-throttled", "gpu-hot", "gpu-power-max", "gpu-clock-low", "gpu-link-degraded"}
	for i := 1; i <= 5; i++ {
		vm := censustest.NKGuest(fmt.Sprintf("qa-n02-%03d", i), i)
		g := vm.Nested
		g.Health = &protocol.MachineHealth{UptimeS: float64(86400 * i), Load: []float64{0.1 * float64(i), 0.2, 0.1}, CPUs: 2, PSI: &protocol.PressureTriple{},
			MemAvailKB: 3 << 20, MemTotalKB: 4 << 20, StealPct: censustest.F64(0.5), Flags: []string{}}
		switch i {
		case 1: // an older hauntty there, bypassed: the script answers --health
			vm.Hauntty = &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (e31f, 2026-12-01)"}
			vm.NestInfo = "a hauntty is in this guest (v0.11.1 at /tmp/hauntty-agent) and predates --health, --kernel, --pkg, --unit: bypassed — the read-only script answered instead (--deploy places this build)"
		case 2: // the most precise tier: a hauntty already in the guest
			vm.NestedTier = protocol.TierGuestBinary
		case 3: // a planted listener, an old package, a kernel that complained
			g.Ports = append(g.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 4444, Comm: "nc", Unit: "metrics-agent.service", User: "root", Origin: protocol.OriginUnit})
			g.Packages[0].Version = "3.0.13-0ubuntu3.4"
			g.Kernel = &protocol.KernelBrief{Errors: 7, Groups: []protocol.KernelBriefGroup{{Msg: "EXT4-fs error (device vdb<n>): ext<n>_find_entry:<n>", Count: 7, Prio: "err"}}}
			g.Units = append(g.Units, protocol.UnitInfo{Unit: "data.mount", Scope: "system", State: "failed", Enabled: "generated", Desc: "/data"})
		case 4:
			g.Health.Flags = []string{"mem-low", "steal-high"}
			// A census narrowed by a question says which parts it read; here
			// every part, so its counts are those of a whole one.
			g.Collected = []string{"containers", "containers/os", "ports", "units", "vms"}
			g.Health.MemAvailKB, *g.Health.StealPct = 300<<10, 14.5
		case 5: // a rootless container that publishes a port: the listener names it and its owner
			g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "user", Owner: "mlsvc", ID: "0000bbbb2222", Name: "notebook",
				Image: "quay.io/jupyter/base-notebook:latest", State: "running", Ports: []string{"0.0.0.0:8888->8888/tcp"}})
			g.Ports = append(g.Ports, protocol.PortInfo{Proto: "tcp", Addr: "::", Port: 8888, Comm: "rootlessport", Unit: "podman-1219.scope", User: "mlsvc", Origin: protocol.OriginUserUnit})
		}
		node02.VMs = append(node02.VMs, vm)
	}
	node02.VMs = append(node02.VMs,
		protocol.VMInfo{Name: "rhel9", State: "running", VCPU: 4, MemMiB: 8192, Agent: &protocol.GuestAgent{Present: true, Detail: "agent answers but guest-exec is disabled in this image"},
			NestedVia: "guest-agent", NestedTier: protocol.TierAgentInfo,
			NestNote: "agent answers but guest-exec is disabled in this image; machine facts only, from the agent's own queries (guest-get-osinfo)",
			Nested:   &protocol.InventoryInfo{Hostname: "rhel9-db", OS: &protocol.OSInfo{ID: "rocky", VersionID: "9.4", Kernel: "5.14.0-427.el9.x86_64"}}},
		protocol.VMInfo{Name: "dark", State: "running", VCPU: 2, MemMiB: 2048, Agent: &protocol.GuestAgent{Detail: "agent not answering"}},
		protocol.VMInfo{Name: "cvm-a", State: "shut off", VCPU: 8, MemMiB: 32768},
	)
	// Which domain a GPU is given to, read from the definitions on the
	// hypervisor: the holder of the mediated device, every other domain "no",
	// and one whose definition was not read (dark), which states nothing.
	for i := range node02.VMs {
		switch node02.VMs[i].Name {
		case "qa-n02-001":
			node02.VMs[i].GuestHasGPU, node02.VMs[i].GuestGPUType = protocol.GuestGPUYes, []string{"nvidia-558"}
		case "dark":
			// not read
		default:
			node02.VMs[i].GuestHasGPU = protocol.GuestGPUNo
		}
	}
	node02.Sources = append(node02.Sources, protocol.SourceInfo{Area: protocol.GuestGPUArea, Source: "libvirt", Status: "ok"})
	for _, vm := range node02.VMs {
		if vm.State == "running" {
			node02.Ports = append(node02.Ports, protocol.PortInfo{Proto: "tcp", Addr: "127.0.0.1", Port: 5900 + len(node02.Ports), Comm: "qemu-system-x86", VM: vm.Name, User: "libvirt-qemu", Origin: protocol.OriginUnit})
		}
	}
	for _, inv := range []*protocol.InventoryInfo{node02, node03} {
		protocol.BuildVisibility(inv)
	}
	f := &Fleet{TakenAt: "2026-12-01T18:00:00Z", Machines: []*protocol.InventoryInfo{node02, node03},
		Errors: []FleetError{{Target: "x-gone", ErrorCode: "session_not_found", Error: "no session named x-gone", Hint: "hauntty list"}}}
	f.Summary = SummarizeFleet(f, 3)
	return f
}

const contractReach = "nest+agent+match=lab-*+health+kernel+pkg=ghost,openssl+unit=ghost.service,metrics-agent.service"

func contractDocFixture() Doc {
	f := contractFleet()
	f.Reach = contractReach
	// The hypervisor's hardware: its NICs, and a BMC report that names one.
	for _, m := range f.Machines {
		if m.Hostname == "node03" {
			m.NICMACs = []string{"02:00:00:00:00:0a", "02:00:00:00:00:0b"}
		}
	}
	d := Doc{Fleet: f, Reach: contractReach}
	d.JoinBMC([]*BMCReport{bmcFixtureReport()})
	return d
}

// bmcFixtureReport is a BMC report in the public cast: every field of the
// bmc, hw and fw lines, an empty DIMM slot, a fan with no reading.
func bmcFixtureReport() *BMCReport {
	return &BMCReport{Address: "192.0.2.16", ReadAt: "2026-12-01T17:55:00Z", Complete: true, Redfish: "1.11.0",
		SecureBoot: "off", CredBootstrap: "on", ClockSkewS: "14387", OEMUnreadable: 2, Blind: 1,
		HostMACs: []string{"02:00:00:00:00:0A"},
		Parts: []BMCPart{
			{Kind: "system", Name: "System", State: "Enabled", Health: "OK", Blank: []string{"manufacturer", "model", "serial"}},
			{Kind: "memory", Name: "DIMM0", State: "Enabled", Health: "OK", Manufacturer: "Example RAM", PartNumber: "EX-16G", Serial: "SN-0001"},
			{Kind: "memory", Name: "DIMM1", State: "Absent"},
			{Kind: "drive", Name: "M.2#1", State: "Enabled", Model: "Example NVMe 1TB", Serial: "SN-0002", Firmware: "2.0.2"},
			{Kind: "fan", Name: "FAN1", State: "Enabled", Reading: "1680", Units: "RPM"},
			{Kind: "fan", Name: "FAN2", State: "Absent"},
		},
		Firmware: []BMCFirmware{
			{Component: "BIOS", Version: "2.04", Source: "system"},
			{Component: "BMC", Version: "2.01.00", Source: "firmware_inventory", Updateable: "yes"},
		},
	}
}

const contractSaved = "/home/u/.hauntty/census/x-node02+x-node03+x-gone/20261201T180000.000Z.flat"

// The golden files: the fixture fleet rendered to every output under
// contract, compared byte for byte. A change here is a change of the
// contract — additive, or a new major version.
func TestGoldenContractOutputs(t *testing.T) {
	doc := contractDocFixture()
	dir := filepath.Join("testdata", "contract")

	var flat bytes.Buffer
	WriteFlat(&flat, doc.FlatHdr(contractSaved), doc.Entries())
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.flat"), flat.String())

	v := FactViewOf(doc, contractSaved)
	var byFact, byFactAll bytes.Buffer
	WriteFactView(&byFact, v, FactOpts{})
	WriteFactView(&byFactAll, v, FactOpts{All: true, FullNames: true})
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.by-fact"), byFact.String())
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.by-fact-all"), byFactAll.String())

	js, err := marshalNoEscape(doc.Value())
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, js, "", "  "); err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.json"), pretty.String()+"\n")
	fj, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.by-fact.json"), string(fj)+"\n")

	// The fixture is worth its name: every kind, every tier, every placement.
	out := flat.String()
	for _, k := range kinds {
		if k.Comment || k.Name == "totals" {
			continue
		}
		if !strings.Contains(out, " "+k.Name+" ") {
			t.Errorf("the fixture fleet has no %q line", k.Name)
		}
	}
	for _, want := range []string{
		"tier=guest-binary", "tier=shell-probe", "tier=agent-info", "node02/dark machine censused=false", "x-gone machine censused=false",
		"placement=host ", "placement=host+mig ", "placement=vgpu ", "placement=vm:app01 ", "placement=unbound ", "reserved_for=cvm-a,cvm-b",
		"telemetry=unsupported", "node02 gpu-mig 0000:41:00.0/1 ", "flags=gpu-throttled,gpu-hot,gpu-power-max,gpu-clock-low,gpu-link-degraded",
		"flags=psi-cpu,psi-io,load-high,mem-low,swap-used", "status=unsupported", "status=absent", "state=absent", "podman/user:alice", "containerd/k8s",
		" svc k8s ", "injected=1", "kring=wrapped",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the fixture fleet's flat view lacks %q", want)
		}
	}
	// Every field the registry has is written by the fixture at least once,
	// or is listed here as one this fixture cannot produce.
	seen := map[string]bool{}
	es, err := ParseFlat(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		for _, f := range e.Fields {
			seen[e.Kind+"."+f.K] = true
		}
	}
	for _, k := range kinds {
		if k.Comment || k.Name == "totals" {
			continue
		}
		for _, f := range k.Fields {
			switch {
			case f.Of != "" && seen[k.Name+"."+f.Name]:
				t.Errorf("a flat line carries %s %s=, which is computed from %s and never written there", k.Name, f.Name, f.Of)
			case f.Of == "" && !seen[k.Name+"."+f.Name]:
				t.Errorf("no line of the fixture fleet carries %s %s=", k.Name, f.Name)
			}
		}
	}
}

// Every line this build emits is a line of the contract: a known kind, its
// positional tokens, known fields in the registry's order, values of the
// declared type — and, strictly, enum values the registry lists.
func TestEveryEmittedLineMatchesTheRegistry(t *testing.T) {
	docs := map[string]Doc{
		"contract fleet": contractDocFixture(),
		"flat fixture":   {Single: censustest.FlatFixture()},
		"facet fixture":  {Single: censustest.FacetFixture(), Reach: "nest+agent+kernel"},
		"health fixture": {Single: censustest.HealthFixture(), Reach: "nest+agent+health"},
		"qa fleet":       {Fleet: qaFleet(20), Reach: "nest+agent"},
		"big fleet":      {Fleet: bigFleet(), Reach: "nest+agent+health+kernel"},
	}
	for name, doc := range docs {
		var buf bytes.Buffer
		WriteFlat(&buf, doc.FlatHdr(contractSaved), doc.Entries())
		lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
		if err := ValidateCommentLine(lines[0]); err != nil {
			t.Errorf("%s: header: %v\n%s", name, err, lines[0])
		}
		if err := ValidateCommentLine(lines[len(lines)-1]); err != nil {
			t.Errorf("%s: totals: %v\n%s", name, err, lines[len(lines)-1])
		}
		bad := 0
		for _, l := range lines[1 : len(lines)-1] {
			e, err := parseFlatLine(l)
			if err == nil {
				err = validateEntry(e, true)
			}
			if err == nil && e.String() != l {
				err = fmt.Errorf("does not round-trip: %s", e.String())
			}
			if err != nil {
				if bad++; bad <= 5 {
					t.Errorf("%s: %v\n%s", name, err, l)
				}
			}
		}
		// The by-fact view: its header and level lines, and every fact a
		// flat line of the registry once its machine is put back.
		var fb bytes.Buffer
		WriteFactView(&fb, FactViewOf(doc, contractSaved), FactOpts{})
		flines := strings.Split(strings.TrimRight(fb.String(), "\n"), "\n")
		if err := ValidateCommentLine(flines[0]); err != nil {
			t.Errorf("%s: by-fact header: %v\n%s", name, err, flines[0])
		}
		for _, l := range flines[1:] {
			if err := validateFactLine(l); err != nil {
				t.Errorf("%s: by-fact: %v\n%s", name, err, l)
			}
		}
	}
	// The validator itself refuses what is outside the contract.
	for line, want := range map[string]string{
		`h machine complete=maybe`:                    "not true|false",
		`h machine tier=psychic`:                      "not one of",
		`h machine color=red`:                         "not in the contract",
		`h machine os=ubuntu complete=true`:           "out of the contract's order",
		`h vm state=running`:                          "", // "state=running" is taken as the name: valid, if odd
		`h port tcp/22`:                               "missing token",
		`h health up=soon flags=ok`:                   "not of the form",
		`h health flags=ok,`:                          "is not one of",
		`h gpu 0000:01:00.0 placement=cloud flags=ok`: "not of the form",
		`h gpu 0000:01:00.0 placement=host flags=meh`: "must list its own values",
		`h unit system x.service state=reloading`:     "must list its own values",
		`h kerr "boom" count=many`:                    "not an integer",
		`h widget x`:                                  "unknown kind",
		`h totals running_ctr=1`:                      "unknown kind",
	} {
		e, err := parseFlatLine(line)
		if err == nil {
			err = validateEntry(e, true)
		}
		switch {
		case want == "" && err != nil:
			t.Errorf("%q: %v", line, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%q: error = %v, want one that says %q", line, err, want)
		}
	}
	// An open enum takes a value this build does not list — from a NEWER
	// writer — when it is not being strict about its own.
	e, _ := parseFlatLine(`h unit system x.service state=reloading`)
	if err := validateEntry(e, false); err != nil {
		t.Errorf("an open enum must admit a new value: %v", err)
	}
	e, _ = parseFlatLine(`h machine tier=psychic`)
	if err := validateEntry(e, false); err == nil {
		t.Error("a closed enum must not")
	}
}

var (
	factCountRE = regexp.MustCompile(`^ *(\d+)(/(\d+) *| +)(.*)$`)
	levelRE     = regexp.MustCompile(`^# (hosts|guests|guests/\d+): read=\d+ unread=\d+( domains=\d+)?( — .*)?$`)
	capRE       = regexp.MustCompile(`^# … \+\d+ more common facts \(--by-fact --all\)$`)
	lvlTotalsRE = regexp.MustCompile(`^# (hosts|guests|guests/\d+) (totals .*)$`)
	// What is not listed, stated — per collected facet, and the facts every
	// machine shares.
	summaryRE = regexp.MustCompile(`^# (ctr|unit failed|kerr|health|unit \S+|pkg \S+): .*; \d+ unread$`)
	commonRE  = regexp.MustCompile(`^# common: \d+ facts on all \d+ \(--common lists them\)$`)
)

// validateFactLine checks one line of the by-fact text against the grammar
// of the contract (§2.2).
func validateFactLine(l string) error {
	switch {
	case strings.HasPrefix(l, "# "):
		if m := lvlTotalsRE.FindStringSubmatch(l); m != nil {
			return ValidateCommentLine("# " + m[2])
		}
		if !levelRE.MatchString(l) && !capRE.MatchString(l) && !summaryRE.MatchString(l) && !commonRE.MatchString(l) {
			return fmt.Errorf("a comment line that is neither a level nor the cap")
		}
		return nil
	case strings.Contains(l, " totals "):
		body, rest, ok := strings.Cut(l, "   rest: ")
		if !ok || rest == "" {
			return fmt.Errorf("a totals line with no rest:")
		}
		return ValidateCommentLine("# " + strings.SplitN(body, " ", 2)[1])
	}
	m := factCountRE.FindStringSubmatch(l)
	if m == nil {
		// A small level's blind and flagged lines are flat lines.
		e, err := parseFlatLine(l)
		if err != nil {
			return err
		}
		return validateEntry(e, true)
	}
	body := m[4]
	for _, sep := range []string{"   on: ", "   except: "} {
		if i := strings.LastIndex(body, sep); i >= 0 {
			if _, err := ExpandMachines(body[i+len(sep):]); err != nil {
				return fmt.Errorf("machine list: %w", err)
			}
			body = body[:i]
		}
	}
	kind := factKind(body)
	spec := kindOf(kind)
	if spec == nil || spec.Facts == factsNone {
		return fmt.Errorf("a fact of unknown kind %q", kind)
	}
	if spec.Rest != "" {
		return nil // blind: free text
	}
	rest := strings.TrimPrefix(body, kind)
	// Positional tokens: all of them (a line kind), none (a per-field kind).
	if spec.Facts == factsLine {
		fixed, _ := spec.positional()
		for i := 0; i < fixed; i++ {
			var err error
			if _, rest, err = nextToken(rest); err != nil {
				return fmt.Errorf("%s fact: positional %d: %w", kind, i+1, err)
			}
		}
		if t := strings.TrimLeft(rest, " "); t != "" && t[0] == '"' {
			_, rest, _ = nextToken(rest) // an optional name
		}
	}
	for strings.TrimSpace(rest) != "" {
		rest = strings.TrimLeft(rest, " ")
		tok, r, _ := strings.Cut(rest, " ")
		name, val, hasVal := strings.Cut(tok, "=")
		if hasVal && strings.HasPrefix(val, `"`) {
			var err error
			if val, r, err = nextToken(rest[len(name)+1:]); err != nil {
				return err
			}
		}
		rest = r
		name = strings.TrimSuffix(name, ">0")
		if name == "bind" && kind == "port" {
			for _, c := range strings.Split(val, ",") {
				if c != "any" && c != "lo" && c != "addr" {
					return fmt.Errorf("bind=%q", val)
				}
			}
			continue
		}
		f := spec.Field(name)
		if f == nil {
			return fmt.Errorf("%s fact: field %q is not in the contract", kind, name)
		}
		if factRule(kind, name) == factDropped {
			return fmt.Errorf("%s fact: field %q must not be in a fact (by-fact: dropped)", kind, name)
		}
	}
	return nil
}

// ---------------------------------------------------------- JSON Schema

// The schemas are generated, the checked-in copies are current, and every
// --json output validates against its schema.
func TestSchemasAreCurrent(t *testing.T) {
	for which, file := range map[string]string{"census": "census-v1.schema.json", "by-fact": "by-fact-v1.schema.json", "ask": "ask-v1.schema.json", "by-class": "by-class-v1.schema.json", "agreements": "agreements-v1.schema.json"} {
		text, err := SchemaText(which)
		if err != nil {
			t.Fatal(err)
		}
		censustest.GoldenFile(t, filepath.Join("..", "..", "docs", "schema", file), text)
	}
	if _, err := SchemaText("tree"); err == nil {
		t.Error("--schema tree must be refused")
	}
	census, byFact := mustSchema(t, "census"), mustSchema(t, "by-fact")
	docs := map[string]Doc{
		"contract fleet": contractDocFixture(),
		"flat fixture":   {Single: censustest.FlatFixture()},
		"facet fixture":  {Single: censustest.FacetFixture()},
		"health fixture": {Single: censustest.HealthFixture()},
		"qa fleet":       {Fleet: qaFleet(5)},
		"empty census":   {Single: &protocol.InventoryInfo{}},
	}
	for name, doc := range docs {
		censustest.ValidateJSON(t, census, doc.Value(), name+" --json")
		censustest.ValidateJSON(t, byFact, FactViewOf(doc, contractSaved), name+" --by-fact --json")
	}
	// The validator is not a rubber stamp.
	var decoded any
	json.Unmarshal([]byte(`{"hostname":"x","taken_at":"t","vms":[{"name":7}]}`), &decoded)
	if err := censustest.SchemaCheck(census, census, decoded, "$"); err == nil {
		t.Error("a vm whose name is a number validated")
	}
	bad := censustest.HealthFixture()
	bad.VMs[0].NestedTier = "psychic"
	rawBad, _ := json.Marshal(bad)
	json.Unmarshal(rawBad, &decoded)
	if err := censustest.SchemaCheck(census, census, decoded, "$"); err == nil || !strings.Contains(err.Error(), "not one of") {
		t.Errorf("an unknown tier validated: %v", err)
	}
	json.Unmarshal([]byte(`{"machines":3,"complete":true,"read":3,"unread":0,"facts":1,"levels":[{"depth":0,"level":"hosts","read":3,"unread":0,"facts":[{"count":"3","fact":"machine os=x"}]}]}`), &decoded)
	if err := censustest.SchemaCheck(byFact, byFact, decoded, "$"); err == nil {
		t.Error("a fact whose count is a string validated")
	}
	// The JSON keeps full names: nothing is folded there.
	raw, _ := json.Marshal(FactViewOf(contractDocFixture(), contractSaved))
	if strings.Contains(string(raw), "{00") || strings.Contains(string(raw), "more common facts") {
		t.Error("the by-fact JSON carries the text view's folding or cap")
	}
}

// The contract document documents every kind and every field of the
// registry, by name, and the registry is well-formed.
func TestContractDocNamesTheRegistry(t *testing.T) {
	doc := ContractDoc(ContractParams{})
	// It documents every kind and every field, by name.
	for _, k := range kinds {
		if !strings.Contains(doc, "`"+k.Name+"`") {
			t.Errorf("the contract does not name the kind %s", k.Name)
		}
		for _, f := range k.Fields {
			if !strings.Contains(doc, "| `"+f.Name+"` |") {
				t.Errorf("the contract does not name %s %s", k.Name, f.Name)
			}
		}
	}
	for _, want := range []string{"additive only", "must ignore what it does not know", "never elided", "complete=false", "reach=", "Exit status",
		"node03/qa-n03-{008,024}", "--schema", "identity", "stable", "volatile"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the contract lacks %q", want)
		}
	}
	// The registry is well-formed: every field classed, every enum valued,
	// every form checkable, no name twice.
	for _, k := range kinds {
		names := map[string]bool{}
		if k.Facts == "" {
			t.Errorf("%s: no by-fact mode", k.Name)
		}
		for _, p := range k.Pos {
			if !k.Comment && p.Class == "" {
				t.Errorf("%s: positional %s has no class", k.Name, p.Name)
			}
		}
		for i := range k.Fields {
			f := &k.Fields[i]
			if names[f.Name] {
				t.Errorf("%s: field %s twice", k.Name, f.Name)
			}
			names[f.Name] = true
			switch {
			case f.Class == "":
				t.Errorf("%s.%s: no class", k.Name, f.Name)
			case (f.Type == "enum" || f.Type == "flags") && len(f.Values) == 0:
				t.Errorf("%s.%s: an enum with no values", k.Name, f.Name)
			case f.Type == "form" && f.Form == "":
				t.Errorf("%s.%s: a form with no shape", k.Name, f.Name)
			case f.Class == classVolatile && f.Fact != "":
				t.Errorf("%s.%s: a volatile field is never a fact", k.Name, f.Name)
			}
			switch f.Type {
			case "string", "int", "bool", "enum", "list", "flags", "form":
			default:
				t.Errorf("%s.%s: unknown type %q", k.Name, f.Name, f.Type)
			}
		}
	}
	// The registry holds exactly these kinds, in this order.
	var names []string
	for _, k := range kinds {
		names = append(names, k.Name)
	}
	want := strings.Fields("machine count health gpu gpu-mig vm ctr svc port unit pkg kerr bmc hw fw blind hauntty totals")
	if !reflect.DeepEqual(names, want) {
		t.Errorf("kinds = %v", names)
	}
}

// loadDocFile reads a saved census JSON as the client does: one host's
// reach is in the header of the flat file beside it.
func loadDocFile(path string) (Doc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Doc{}, err
	}
	doc, err := DecodeDoc(data)
	if err != nil || doc.Single == nil {
		return doc, err
	}
	flat, err := os.ReadFile(strings.TrimSuffix(path, ".json") + ".flat")
	if err != nil {
		return doc, nil
	}
	first, _, _ := strings.Cut(string(flat), "\n")
	for _, tok := range strings.Fields(first) {
		if v, ok := strings.CutPrefix(tok, "reach="); ok {
			doc.Reach = v
		}
	}
	return doc, nil
}

// Compatibility within the major version: a census saved before machine
// facts and derived facts existed — its JSON and its flat file, written by
// that build's own code from its own synthetic fixture — still loads, still
// validates, and diffs clean against itself rendered by this build.
func TestCensusesWithoutMachineFactsStillLoad(t *testing.T) {
	dir := filepath.Join("testdata", "contract")
	census := mustSchema(t, "census")
	for _, name := range []string{"no-machine-facts-single", "no-machine-facts-fleet"} {
		// The flat file as that build wrote it: every line is a line of
		// today's contract (the contract only grew).
		raw, err := os.ReadFile(filepath.Join(dir, name+".flat"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if err := ValidateCommentLine(lines[0]); err != nil {
			t.Errorf("%s: header: %v", name, err)
		}
		if err := ValidateCommentLine(lines[len(lines)-1]); err != nil {
			t.Errorf("%s: totals: %v", name, err)
		}
		old, err := ParseFlat(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s.flat: %v", name, err)
		}
		if len(old) != len(lines)-2 {
			t.Errorf("%s.flat: %d of %d lines were read", name, len(old), len(lines)-2)
		}
		for i, e := range old {
			if err := validateEntry(e, true); err != nil {
				t.Errorf("%s.flat: %v\n%s", name, err, lines[i+1])
			}
			if e.String() != lines[i+1] {
				t.Errorf("%s.flat does not round-trip:\n wrote %s\n  read %s", name, lines[i+1], e.String())
			}
		}
		// Its JSON loads, validates, and renders to the same lines.
		doc, err := loadDocFile(filepath.Join(dir, name+".json"))
		if err != nil {
			t.Fatalf("%s.json: %v", name, err)
		}
		if doc.Reach != "nest+agent" {
			t.Errorf("%s: reach = %q", name, doc.Reach)
		}
		censustest.ValidateJSON(t, census, doc.Value(), name+".json")
		cur := doc.Entries()
		if d := DiffFlat(old, cur); d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
			var buf bytes.Buffer
			WriteDiffText(&buf, d, DiffTextOpts{})
			t.Errorf("%s: this build renders the saved census differently from the build that saved it:\n%s", name, buf.String())
		}
		// And every view of it still works.
		var buf bytes.Buffer
		WriteFactView(&buf, FactViewOf(doc, ""), FactOpts{})
		if !strings.HasPrefix(buf.String(), "# hauntty census by-fact v2 ") {
			t.Errorf("%s: by-fact: %s", name, buf.String())
		}
	}
	// A .flat with no JSON beside it is a baseline too, and a line of a kind
	// this build does not know — a newer writer's — is skipped, its unknown
	// fields kept.
	newer := "# hauntty census flat v1 taken=2027-01-01T00:00:00Z machines=1 complete=true saved=- reach=host shiny=1\n" +
		"h machine complete=true root=true sudo=ok os=ubuntu-26.04 kernel=7.0 init=systemd pkg=dpkg mood=good\n" +
		"h widget w1 colour=red\n" +
		"h unit system x.service state=reloading enabled=enabled\n" +
		"# totals running_ctr=0 failed_units=0 blind=0\n"
	es, err := ParseFlat(strings.NewReader(newer))
	if err != nil || len(es) != 2 {
		t.Fatalf("a newer writer's file: %d lines, %v", len(es), err)
	}
	if es[0].Field("mood") != "good" || !strings.HasSuffix(es[0].String(), " pkg=dpkg mood=good") {
		t.Errorf("an unknown field must be kept, after the known: %s", es[0])
	}
	if d := DiffFlat(es, es); d.Summary.Changed != 0 {
		t.Errorf("diff of a newer file with itself: %+v", d.Summary)
	}
}
