package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// ---------------------------------------------------------- deploy + gating

// The versions below sit on either side of scopedCensusMin.
func TestGuestKnowsScopedCensus(t *testing.T) {
	for _, tt := range []struct {
		bin  *protocol.GuestBin
		want bool
	}{
		{nil, false},
		{&protocol.GuestBin{Version: "hauntty v0.11.1 (e67e7b1, 2026-12-01T08:21:47Z)"}, false},
		{&protocol.GuestBin{Version: "hauntty v0.10.0 (abc, x)"}, false},
		{&protocol.GuestBin{Version: ""}, false},            // unknown: never assumed new
		{&protocol.GuestBin{Version: "hauntty dev"}, false}, // unparseable: never assumed new
		{&protocol.GuestBin{Version: "hauntty v0.11.1-4-gabc1234 (abc1234, x)"}, false},
		{&protocol.GuestBin{Version: "hauntty v0.11.2 (abc, x)"}, true},
		{&protocol.GuestBin{Version: "hauntty v0.12.0 (abc, x)"}, true},
		{&protocol.GuestBin{Version: "hauntty v1.0.0 (abc, x)"}, true},
		{&protocol.GuestBin{Version: "hauntty v0.11.1 (abc, x)", Current: true}, true}, // this very build
		{&protocol.GuestBin{Version: "", Current: true}, true},
	} {
		if got := guestKnowsScopedCensus(tt.bin); got != tt.want {
			t.Errorf("guestKnowsScopedCensus(%+v) = %v, want %v", tt.bin, got, tt.want)
		}
	}
}

// Never pass a flag to a guest binary that predates it — and say which
// facets were therefore not asked.
func TestStaleGuestBinaryGetsNoNewFlags(t *testing.T) {
	ask := CensusOpts{NestDepth: 1, NoSudo: true, VMMatch: []string{"app-*"}, GuestParallel: 12, Deploy: true,
		Kernel: true, Packages: []string{"openssl", "curl"}, Units: []string{"metrics-agent.service"}}
	old := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (e67e7b1, x)"}

	args, notAsked := guestCensusArgs(old, ask)
	if args != "inventory --self --json --no-sudo" {
		t.Errorf("a guest binary below scopedCensusMin was passed more than it knows: %q", args)
	}
	for _, f := range []string{"--vm-match", "--guest-parallel", "--deploy", "--kernel", "--pkg", "--unit"} {
		if strings.Contains(args, f) {
			t.Errorf("stale binary was passed %s: %q", f, args)
		}
	}
	if !reflect.DeepEqual(notAsked, []string{"--kernel", "--pkg", "--unit"}) {
		t.Errorf("notAsked = %v", notAsked)
	}

	// The same ask of this build: every facet travels, quoted.
	cur := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustDigest, Current: true}
	args, notAsked = guestCensusArgs(cur, ask)
	if len(notAsked) != 0 {
		t.Errorf("a current binary is asked everything: %v", notAsked)
	}
	for _, want := range []string{"--no-sudo", "--kernel", "--pkg 'curl,openssl'", "--unit 'metrics-agent.service'"} {
		if !strings.Contains(args, want) && !strings.Contains(args, strings.Replace(want, "curl,openssl", "openssl,curl", 1)) {
			t.Errorf("current binary args lack %s: %q", want, args)
		}
	}
	// At the last hop there is nothing below to scope, parallelise or deploy to.
	for _, f := range []string{"--vm-match", "--guest-parallel", "--deploy", "--via-agent"} {
		if strings.Contains(args, f) {
			t.Errorf("last hop was passed %s: %q", f, args)
		}
	}
}

// With depth > 1 the filter must travel with the cascade — or the cascade
// must not happen: an older binary would nest EVERY guest of its own.
func TestFilterNeverWidensDownACascade(t *testing.T) {
	ask := CensusOpts{NestDepth: 3, VMMatch: []string{"app-*"}, GuestParallel: 8, Deploy: true}
	old := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (x, y)"}
	args, notAsked := guestCensusArgs(old, ask)
	if strings.Contains(args, "--via-agent") || strings.Contains(args, "--depth") {
		t.Fatalf("a filtered cascade went through a binary that cannot filter: %q", args)
	}
	if len(notAsked) != 1 || !strings.Contains(notAsked[0], "--vm-match could not be passed down") {
		t.Errorf("notAsked = %v", notAsked)
	}
	// Unfiltered, the old binary cascades as it always did.
	args, _ = guestCensusArgs(old, CensusOpts{NestDepth: 3})
	if !strings.Contains(args, "--via-agent --depth 2") {
		t.Errorf("unfiltered cascade through an old binary: %q", args)
	}
	// This build: the cascade carries the filter, the bound and the deploy.
	cur := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustDigest, Current: true}
	args, _ = guestCensusArgs(cur, ask)
	for _, want := range []string{"--via-agent --depth 2", "--vm-match 'app-*'", "--guest-parallel 8", "--deploy"} {
		if !strings.Contains(args, want) {
			t.Errorf("cascade args lack %q: %q", want, args)
		}
	}
	// auto travels as "let the next hypervisor decide": no flag at all.
	args, _ = guestCensusArgs(cur, CensusOpts{NestDepth: 2})
	if strings.Contains(args, "--guest-parallel") {
		t.Errorf("auto must not be pinned to this hypervisor's number: %q", args)
	}
}

func TestGuestNeedsDeploy(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "hauntty v0.11.2 (abc, x)"
	for _, tt := range []struct {
		name string
		bin  *protocol.GuestBin
		want bool
	}{
		{"no hauntty in the guest", nil, true},
		{"this build", &protocol.GuestBin{Trust: protocol.TrustDigest, Current: true}, false},
		{"an older build", &protocol.GuestBin{Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (e, x)"}, true},
		{"a binary that may not run as root", &protocol.GuestBin{Trust: protocol.TrustUntrusted}, true},
		{"a NEWER release is never downgraded", &protocol.GuestBin{Trust: protocol.TrustRoot, Version: "hauntty v0.12.0 (e, x)"}, false},
		{"same release, another build", &protocol.GuestBin{Trust: protocol.TrustRoot, Version: "hauntty v0.11.2 (zzz, y)"}, true},
		{"version unreadable", &protocol.GuestBin{Trust: protocol.TrustRoot}, true},
	} {
		if got := guestNeedsDeploy(tt.bin); got != tt.want {
			t.Errorf("%s: guestNeedsDeploy = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// ------------------------------------------------------- tiers, tried in order

// The tiers: censusGuest tries them in order, the first that answers is
// named on the guest (nested_tier), a tier that does not apply is skipped,
// and when none answers the guest carries every tier's reason. Driven with
// stand-in tiers — no libvirt.
func TestGuestTiersAreTriedInOrderAndNamed(t *testing.T) {
	saved := guestTiers
	t.Cleanup(func() { guestTiers = saved })
	if len(saved) == 0 || saved[0].name != protocol.TierGuestBinary {
		t.Fatalf("the first tier must be a hauntty already in the guest: %+v", saved)
	}

	var tried []string
	tier := func(name string, applies, answers bool, note string) guestTier {
		return guestTier{name: name,
			applies: func(*guestReach) bool { return applies },
			census: func(*censusRun, *guestReach) (*protocol.InventoryInfo, string, bool) {
				tried = append(tried, name)
				if !answers {
					return nil, note, false
				}
				return &protocol.InventoryInfo{Hostname: name}, note, true
			}}
	}
	run := func(tiers ...guestTier) (*protocol.VMInfo, *protocol.InventoryInfo, string) {
		tried = nil
		guestTiers = tiers
		vm := &protocol.VMInfo{Name: "app-001", State: "running", Agent: &protocol.GuestAgent{Present: true}} // no exec: nothing is probed
		r := &censusRun{o: CensusOpts{NestDepth: 1}}
		inv, note := r.censusByTiers(&guestReach{vm: vm, self: &selfBinary{}})
		return vm, inv, note
	}

	// The first tier misses, the second answers: the second is named.
	vm, inv, note := runTiers(t, run, tier("one", true, false, "no binary there"), tier("two", true, true, ""), tier("three", true, true, ""))
	if inv == nil || inv.Hostname != "two" || vm.NestedTier != "two" || note != "" || !reflect.DeepEqual(tried, []string{"one", "two"}) {
		t.Errorf("tier=%q note=%q tried=%v", vm.NestedTier, note, tried)
	}
	// A tier that does not apply to this guest is never tried.
	vm, inv, _ = runTiers(t, run, tier("one", false, true, ""), tier("two", true, true, "partial: --pkg not asked"))
	if inv == nil || vm.NestedTier != "two" || !reflect.DeepEqual(tried, []string{"two"}) {
		t.Errorf("tier=%q tried=%v", vm.NestedTier, tried)
	}
	// None answers: no census, no tier named, every reason kept.
	vm, inv, note = runTiers(t, run, tier("one", true, false, "no binary there"), tier("two", true, false, "probe exited 1"))
	if inv != nil || vm.NestedTier != "" || note != "no binary there; probe exited 1" {
		t.Errorf("inv=%v tier=%q note=%q", inv, vm.NestedTier, note)
	}
	// None applies: nothing to add to what the collector recorded.
	if _, inv, note = runTiers(t, run, tier("one", false, true, "")); inv != nil || note != "" {
		t.Errorf("no applicable tier: inv=%v note=%q", inv, note)
	}
}

func runTiers(t *testing.T, run func(...guestTier) (*protocol.VMInfo, *protocol.InventoryInfo, string), tiers ...guestTier) (*protocol.VMInfo, *protocol.InventoryInfo, string) {
	t.Helper()
	return run(tiers...)
}

// The binary tier without a binary: it declines, naming --deploy. And where
// a guest's agent refuses guest-exec nothing is looked for and nothing is
// placed, whether or not --deploy was asked (a census that was not asked
// never writes at all: TestNestWritesNothingUnlessAskedToDeploy).
func TestBinaryTierDeclinesWithoutABinaryAndNeverDeploysUnasked(t *testing.T) {
	vm := &protocol.VMInfo{Name: "app-001", State: "running", Agent: &protocol.GuestAgent{Present: true}}
	r := &censusRun{o: CensusOpts{NestDepth: 1}}
	// No hauntty in the guest is the ordinary case: the tier steps aside
	// without a word, and the shell probe looks instead.
	inv, note, ok := r.tierGuestBinary(&guestReach{vm: vm, self: &selfBinary{}})
	if ok || inv != nil || note != "" {
		t.Errorf("no binary: ok=%v note=%q", ok, note)
	}
	// An untrusted candidate is reported and never run.
	g := &guestReach{vm: vm, self: &selfBinary{}, bin: &protocol.GuestBin{Path: "/tmp/hauntty", Trust: protocol.TrustUntrusted}}
	if _, note, ok := r.tierGuestBinary(g); ok || !strings.Contains(note, "not run as root") || vm.Hauntty != g.bin {
		t.Errorf("untrusted: ok=%v note=%q", ok, note)
	}
	// Restricted to this tier, a --deploy that failed is the reason given.
	only := &censusRun{o: CensusOpts{NestDepth: 1, Deploy: true, Tiers: []string{protocol.TierGuestBinary}}}
	g = &guestReach{vm: vm, self: &selfBinary{}, deployNote: "--deploy could not place this build: guest-file-* disabled"}
	if _, note, ok := only.tierGuestBinary(g); ok || !strings.Contains(note, g.deployNote) {
		t.Errorf("failed deploy: note=%q", note)
	}

	for _, deploy := range []bool{false, true} {
		h := newFakeHypervisor(t)
		blocked := h.addGuest("db01")
		blocked.agent.disable("guest-exec")
		c := h.conn()
		r := &censusRun{o: CensusOpts{NestDepth: 1, Deploy: deploy}}
		g := &guestReach{c: c, dom: blocked.dom, self: deployBuild("echo a build"),
			vm: &protocol.VMInfo{Name: "db01", Agent: agentProbeQuick(c.l, blocked.dom, censusAgentTimeoutS)}}
		sent := len(blocked.agent.names())
		r.prepareGuest(g)
		if after := blocked.agent.names(); len(after) != sent || g.bin != nil || g.vm.Deployed {
			t.Errorf("deploy=%v: a guest without guest-exec was sent %v", deploy, after[sent:])
		}
	}
	if _, err := censusOptsFromRequest(&protocol.Request{NestDeploy: true}); err == nil {
		t.Error("nest_deploy without nest_agent must be refused")
	}
}

// Step 3: only a guest that holds a card is asked about GPUs.
func TestOnlyGPUHoldersAreAskedAboutGPUs(t *testing.T) {
	r := &censusRun{o: CensusOpts{NestDepth: 1, Health: true}}
	holder, other := r.guestOpts(true), r.guestOpts(false)
	if holder.NoGPUs || !other.NoGPUs || !holder.Health || !other.Health {
		t.Fatalf("holder=%+v other=%+v", holder, other)
	}
	// Shell tier: the script for a guest with no card has no GPU query at
	// all — no sysfs PCI walk, no nvidia-smi — but still has the health part.
	plain, withCard := GuestProbeScript(other), GuestProbeScript(holder)
	for _, gpu := range []string{"nvidia-smi", "/sys/bus/pci", "gpu.pci", "gpu.smi"} {
		if strings.Contains(plain, gpu) {
			t.Errorf("a guest that holds no card is asked %q", gpu)
		}
		if !strings.Contains(withCard, gpu) {
			t.Errorf("a guest that holds a card is not asked %q", gpu)
		}
	}
	for _, s := range []string{plain, withCard} {
		if !strings.Contains(s, "#S health") || !strings.Contains(s, "/proc/pressure/") {
			t.Error("the health section is for every guest")
		}
	}
	// nvidia-smi is never a bare probe: it runs only behind an artifact check.
	if !strings.Contains(withCard, "if command -v nvidia-smi >/dev/null 2>&1; then") {
		t.Error("nvidia-smi must be checked for before it is run")
	}
	// Without --health nothing of either is in the script.
	if s := GuestProbeScript(CensusOpts{}); strings.Contains(s, "#S health") || strings.Contains(s, "nvidia-smi") || strings.Contains(s, "sleep") {
		t.Error("health was not asked and is in the script")
	}
	// Binary tier: --health only for this very build (no release number
	// says who knows it), --no-gpu for a guest that holds no card.
	cur := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustDigest, Current: true}
	if args, _ := guestCensusArgs(cur, other); !strings.Contains(args, " --health --no-gpu") {
		t.Errorf("no-card guest args = %q", args)
	}
	if args, _ := guestCensusArgs(cur, holder); !strings.Contains(args, " --health") || strings.Contains(args, "--no-gpu") {
		t.Errorf("holder args = %q", args)
	}
	sameRelease := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.2 (eeff47b, x)"}
	args, notAsked := guestCensusArgs(sameRelease, CensusOpts{NestDepth: 1, Health: true, Kernel: true})
	if strings.Contains(args, "--health") || !strings.Contains(args, "--kernel") || !reflect.DeepEqual(notAsked, []string{"--health"}) {
		t.Errorf("an earlier build of a release at scopedCensusMin: args=%q notAsked=%v", args, notAsked)
	}
	old := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (e, x)"}
	if args, notAsked := guestCensusArgs(old, CensusOpts{NestDepth: 1, Health: true}); strings.Contains(args, "--health") || !reflect.DeepEqual(notAsked, []string{"--health"}) {
		t.Errorf("an old build: args=%q notAsked=%v", args, notAsked)
	}
}

// A stale guest binary does not shadow the shell probe: the binary tier
// applies only when the hauntty in the guest can answer everything asked.
func TestStaleGuestBinaryIsBypassed(t *testing.T) {
	old := func() *protocol.GuestBin {
		return &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (e31, 2026-12-01)"}
	}
	sameRelease := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.2 (eeff47b, x)"}
	current := &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustDigest, Current: true, Version: "hauntty v0.11.2 (x, y)"}
	for name, tt := range map[string]struct {
		bin    *protocol.GuestBin
		o      CensusOpts
		bypass bool
	}{
		"a release below the threshold and --health":         {old(), CensusOpts{NestDepth: 1, Health: true}, true},
		"a release below the threshold and --kernel --pkg":   {old(), CensusOpts{NestDepth: 1, Kernel: true, Packages: []string{"openssl"}}, true},
		"a release below the threshold, asked what it knows": {old(), CensusOpts{NestDepth: 1}, false},
		"an earlier build at the threshold and --health":     {sameRelease, CensusOpts{NestDepth: 1, Health: true}, true},
		"an earlier build at the threshold and --kernel":     {sameRelease, CensusOpts{NestDepth: 1, Kernel: true}, false},
		"this build (found, or just deployed)":               {current, CensusOpts{NestDepth: 1, Health: true, Kernel: true, Deploy: true}, false},
		"no binary in the guest":                             {nil, CensusOpts{NestDepth: 1, Health: true}, false},
		"--guest-tier guest-binary":                          {old(), CensusOpts{NestDepth: 1, Health: true, Tiers: []string{protocol.TierGuestBinary}}, false},
		"--guest-tier guest-binary,agent-info":               {old(), CensusOpts{NestDepth: 1, Health: true, Tiers: []string{protocol.TierGuestBinary, protocol.TierAgentInfo}}, false},
		"an untrusted binary is never run anyway":            {&protocol.GuestBin{Path: "/tmp/hauntty", Trust: protocol.TrustUntrusted, Version: "hauntty v0.11.1 (a, b)"}, CensusOpts{NestDepth: 1, Health: true}, false},
		"only a cascade it cannot scope (no facet)":          {old(), CensusOpts{NestDepth: 2, VMMatch: []string{"app-*"}}, false},
	} {
		r := &censusRun{o: tt.o}
		note := r.staleGuestBinary(&guestReach{vm: &protocol.VMInfo{Name: "g"}, self: &selfBinary{}, bin: tt.bin})
		if (note != "") != tt.bypass {
			t.Errorf("%s: bypass note = %q, want bypass=%v", name, note, tt.bypass)
		}
	}
	r := &censusRun{o: CensusOpts{NestDepth: 1, Health: true, Kernel: true}}
	note := r.staleGuestBinary(&guestReach{vm: &protocol.VMInfo{Name: "g"}, self: &selfBinary{}, bin: old()})
	for _, want := range []string{"v0.11.1", "/tmp/hauntty-agent", "--health", "--kernel", "bypassed", "--deploy"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %q: %s", want, note)
		}
	}

	// Through the tiers, with stand-ins (no libvirt).
	saved := guestTiers
	t.Cleanup(func() { guestTiers = saved })
	var tried []string
	shellOK := true
	guestTiers = []guestTier{
		{name: protocol.TierGuestBinary, applies: func(*guestReach) bool { return true },
			census: func(_ *censusRun, g *guestReach) (*protocol.InventoryInfo, string, bool) {
				tried = append(tried, protocol.TierGuestBinary)
				return &protocol.InventoryInfo{Hostname: "by-binary", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}},
					"its hauntty (v0.11.1 at /tmp/hauntty-agent) predates --health, so that was not asked of it — add --deploy to place this build", true
			}},
		{name: protocol.TierShellProbe, applies: func(*guestReach) bool { return true },
			census: func(*censusRun, *guestReach) (*protocol.InventoryInfo, string, bool) {
				tried = append(tried, protocol.TierShellProbe)
				if !shellOK {
					return nil, "shell probe: no awk in this guest", false
				}
				return &protocol.InventoryInfo{Hostname: "by-script", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}},
					Health: &protocol.MachineHealth{Flags: []string{}}}, "", true
			}},
	}
	run := func(o CensusOpts, bin *protocol.GuestBin) (*protocol.VMInfo, *protocol.InventoryInfo, string) {
		tried = nil
		// No exec on the agent: prepareGuest looks for nothing, bin is the fixture's.
		vm := &protocol.VMInfo{Name: "app-001", State: "running", Agent: &protocol.GuestAgent{Present: true}, NestedVia: "guest-agent"}
		inv, note := (&censusRun{o: o}).censusByTiers(&guestReach{vm: vm, self: &selfBinary{}, bin: bin})
		vm.Nested, vm.NestNote = inv, note
		return vm, inv, note
	}

	// The stale binary is bypassed: the script answers, with the facet, and
	// the guest carries a note that is NOT a blind spot.
	vm, inv, note := run(CensusOpts{NestDepth: 1, Health: true}, old())
	if inv == nil || inv.Hostname != "by-script" || inv.Health == nil || vm.NestedTier != protocol.TierShellProbe || note != "" ||
		!reflect.DeepEqual(tried, []string{protocol.TierShellProbe}) {
		t.Fatalf("tier=%q note=%q tried=%v", vm.NestedTier, note, tried)
	}
	if !strings.Contains(vm.NestInfo, "bypassed") || vm.Hauntty == nil || vm.Hauntty.Version == "" {
		t.Errorf("the bypass is not said: info=%q hauntty=%+v", vm.NestInfo, vm.Hauntty)
	}
	host := &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}, VMs: []protocol.VMInfo{*vm}}
	protocol.BuildVisibility(host)
	if !host.Visibility.Complete {
		t.Errorf("a bypassed binary is a note, not a blind spot: %v", host.Visibility.BlindSpots)
	}

	// Nothing asked beyond what it knows: the binary tier, as before.
	vm, inv, _ = run(CensusOpts{NestDepth: 1}, old())
	if inv.Hostname != "by-binary" || vm.NestedTier != protocol.TierGuestBinary || vm.NestInfo != "" || !reflect.DeepEqual(tried, []string{protocol.TierGuestBinary}) {
		t.Errorf("no facet: tier=%q info=%q tried=%v", vm.NestedTier, vm.NestInfo, tried)
	}
	// This build in the guest: the binary tier.
	vm, _, _ = run(CensusOpts{NestDepth: 1, Health: true}, current)
	if vm.NestedTier != protocol.TierGuestBinary || vm.NestInfo != "" {
		t.Errorf("current: tier=%q info=%q", vm.NestedTier, vm.NestInfo)
	}
	// --guest-tier guest-binary keeps its meaning: the older binary, and the
	// facet it was not asked is a blind spot.
	vm, inv, note = run(CensusOpts{NestDepth: 1, Health: true, Tiers: []string{protocol.TierGuestBinary}}, old())
	if inv.Hostname != "by-binary" || vm.NestedTier != protocol.TierGuestBinary || vm.NestInfo != "" || !strings.Contains(note, "predates --health") {
		t.Errorf("binary only: tier=%q info=%q note=%q", vm.NestedTier, vm.NestInfo, note)
	}
	// The script does not answer either: the older binary is the last
	// resort, and what it lacks — and why the script failed — is said.
	shellOK = false
	vm, inv, note = run(CensusOpts{NestDepth: 1, Health: true}, old())
	if inv == nil || inv.Hostname != "by-binary" || vm.NestedTier != protocol.TierGuestBinary || vm.NestInfo != "" ||
		!strings.Contains(note, "predates --health") || !strings.Contains(note, "no awk") || !reflect.DeepEqual(tried, []string{protocol.TierShellProbe, protocol.TierGuestBinary}) {
		t.Errorf("fallback: tier=%q info=%q note=%q tried=%v", vm.NestedTier, vm.NestInfo, note, tried)
	}
	host = &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}, VMs: []protocol.VMInfo{*vm}}
	protocol.BuildVisibility(host)
	if host.Visibility.Complete {
		t.Error("a census by an older binary that was not asked a facet is incomplete")
	}
}

// ---------------------------------------------------------------- the tiers

// The order: a trusted binary first, the read-only script by default, the
// agent's own queries where guest-exec is refused.
func TestGuestTierOrderAndApplicability(t *testing.T) {
	var names []string
	for _, tier := range guestTiers {
		names = append(names, tier.name)
	}
	if !reflect.DeepEqual(names, []string{protocol.TierGuestBinary, protocol.TierShellProbe, protocol.TierAgentInfo}) || !reflect.DeepEqual(names, GuestTierNames) {
		t.Fatalf("tiers = %v", names)
	}
	exec := &guestReach{vm: &protocol.VMInfo{Agent: &protocol.GuestAgent{Present: true, Exec: true}}}
	noExec := &guestReach{vm: &protocol.VMInfo{Agent: &protocol.GuestAgent{Present: true}}}
	gone := &guestReach{vm: &protocol.VMInfo{Agent: &protocol.GuestAgent{}}}
	applies := func(g *guestReach) []string {
		var out []string
		for _, tier := range guestTiers {
			if tier.applies(g) {
				out = append(out, tier.name)
			}
		}
		return out
	}
	if got := applies(exec); !reflect.DeepEqual(got, []string{protocol.TierGuestBinary, protocol.TierShellProbe}) {
		t.Errorf("a guest with guest-exec: %v", got)
	}
	if got := applies(noExec); !reflect.DeepEqual(got, []string{protocol.TierAgentInfo}) {
		t.Errorf("an exec-blocked guest: %v", got)
	}
	if got := applies(gone); got != nil {
		t.Errorf("a guest whose agent does not answer: %v", got)
	}
	// With no hauntty in the guest the binary tier steps aside silently —
	// that is the ordinary case now, not a gap to report.
	r := &censusRun{o: CensusOpts{NestDepth: 1}}
	if inv, note, ok := r.tierGuestBinary(&guestReach{vm: exec.vm, self: &selfBinary{}}); ok || inv != nil || note != "" {
		t.Errorf("binary tier without a binary: ok=%v note=%q", ok, note)
	}
}

// --guest-tier restricts the tiers a census may use.
func TestGuestTierRestriction(t *testing.T) {
	got, err := CleanGuestTiers([]string{" shell-probe", "agent-info", "", "shell-probe"})
	if err != nil || !reflect.DeepEqual(got, []string{protocol.TierShellProbe, protocol.TierAgentInfo}) {
		t.Errorf("CleanGuestTiers = %v, %v (canonical order)", got, err)
	}
	if _, err := CleanGuestTiers([]string{"binary"}); err == nil {
		t.Error("an unknown tier must be refused")
	}
	if all, _ := CleanGuestTiers(nil); all != nil {
		t.Errorf("no restriction = %v", all)
	}

	saved := guestTiers
	t.Cleanup(func() { guestTiers = saved })
	var tried []string
	mk := func(name string) guestTier {
		return guestTier{name: name, applies: func(*guestReach) bool { return true },
			census: func(*censusRun, *guestReach) (*protocol.InventoryInfo, string, bool) {
				tried = append(tried, name)
				return &protocol.InventoryInfo{}, "", true
			}}
	}
	guestTiers = []guestTier{mk(protocol.TierGuestBinary), mk(protocol.TierShellProbe)}
	vm := &protocol.VMInfo{Name: "g", Agent: &protocol.GuestAgent{Present: true}}
	r := &censusRun{o: CensusOpts{NestDepth: 1, Tiers: []string{protocol.TierShellProbe}}}
	r.censusByTiers(&guestReach{vm: vm, self: &selfBinary{}})
	if !reflect.DeepEqual(tried, []string{protocol.TierShellProbe}) || vm.NestedTier != protocol.TierShellProbe {
		t.Errorf("tried %v, tier %q", tried, vm.NestedTier)
	}
	// Restricted to the binary tier, a guest without one says what to do.
	r = &censusRun{o: CensusOpts{NestDepth: 1, Tiers: []string{protocol.TierGuestBinary}}}
	if _, note, ok := r.tierGuestBinary(&guestReach{vm: &protocol.VMInfo{Name: "g"}, self: &selfBinary{}}); ok || !strings.Contains(note, "--deploy") {
		t.Errorf("binary-only without a binary: %q", note)
	}
	// --deploy places a binary: it cannot be combined with tiers that exclude it.
	if _, err := censusOptsFromRequest(&protocol.Request{NestAgent: true, NestDeploy: true, NestTiers: []string{protocol.TierShellProbe}}); err == nil {
		t.Error("nest_deploy with the binary tier excluded must be refused")
	}
	if o, err := censusOptsFromRequest(&protocol.Request{NestAgent: true, NestTiers: []string{protocol.TierShellProbe}}); err != nil || !reflect.DeepEqual(o.Tiers, []string{protocol.TierShellProbe}) {
		t.Errorf("opts = %+v, %v", o, err)
	}
	// A cascade carries the restriction to a binary that knows it.
	args, _ := guestCensusArgs(&protocol.GuestBin{Current: true}, CensusOpts{NestDepth: 2, Tiers: []string{protocol.TierGuestBinary, protocol.TierShellProbe}})
	if !strings.Contains(args, "--guest-tier 'guest-binary,shell-probe'") {
		t.Errorf("cascade args = %q", args)
	}
}

// The exec-blocked guest stays INCOMPLETE with the blind spot it always had:
// knowing its OS is not having looked inside.
func TestAgentInfoGuestStaysIncomplete(t *testing.T) {
	detail := "agent answers but guest-exec is disabled in this image"
	inv := &protocol.InventoryInfo{
		Hostname: "node03",
		Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}},
		VMs: []protocol.VMInfo{
			{Name: "rhel9-db", State: "running", Agent: &protocol.GuestAgent{Present: true, Detail: detail},
				NestedVia: "guest-agent", NestedTier: protocol.TierAgentInfo,
				NestNote: detail + "; machine facts only, from the agent's own queries (guest-get-osinfo)",
				Nested:   &protocol.InventoryInfo{Hostname: "rhel9-db", OS: &protocol.OSInfo{ID: "rocky", VersionID: "9.4"}}},
			{Name: "rhel9-plain", State: "running", Agent: &protocol.GuestAgent{Present: true, Detail: detail}},
		},
	}
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete || len(inv.Visibility.BlindSpots) != 2 {
		t.Fatalf("visibility = %+v", inv.Visibility)
	}
	for i, vm := range []string{"rhel9-db", "rhel9-plain"} {
		if b := inv.Visibility.BlindSpots[i]; !strings.HasPrefix(b, "vm "+vm+": contents not censused — "+detail) {
			t.Errorf("blind spot %d = %q (the same words with or without agent-info)", i, b)
		}
	}
}

// The nested census on a connection to the test's hypervisor
// (guest_agent_fake_test.go).

// guestTree is every path in a guest's filesystem with its size and mode:
// what a census that writes nothing leaves exactly as it found it.
func guestTree(t *testing.T, agent *fakeAgent) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(agent.root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %v %d", strings.TrimPrefix(p, agent.root), fi.Mode(), fi.Size()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// answerProbe makes a guest answer the read-only script with a canned
// reply; every other script runs in the guest as usual.
func answerProbe(agent *fakeAgent, reply string) {
	agent.script = func(script string) (string, string, int, bool) {
		if strings.Contains(script, probeHeader) {
			return reply, "", 0, true
		}
		return "", "", 0, false
	}
}

// A census that was not asked to deploy takes a guest's census with the
// read-only script, and sends the guest no command that writes: no file is
// opened over the agent, and the guest's filesystem is as it was.
func TestNestWritesNothingUnlessAskedToDeploy(t *testing.T) {
	h := newFakeHypervisor(t)
	web := h.addGuest("web01")
	answerProbe(web.agent, ubuntuProbe())
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(c, inv)
	before := guestTree(t, web.agent)

	r.nestOn(c, inv, deployBuild("echo a build"))
	r.finish(inv)

	vm := inv.VMs[0]
	if vm.Nested == nil || vm.NestedVia != "guest-agent" || vm.NestedTier != protocol.TierShellProbe || vm.Deployed || vm.NestNote != "" {
		t.Fatalf("tier=%q via=%q deployed=%v note=%q nested=%v", vm.NestedTier, vm.NestedVia, vm.Deployed, vm.NestNote, vm.Nested != nil)
	}
	if vm.Nested.Hostname != "app-014" || vm.Nested.OS == nil || vm.Nested.OS.ID != "ubuntu" {
		t.Errorf("nested census: host=%q os=%+v", vm.Nested.Hostname, vm.Nested.OS)
	}
	for _, name := range web.agent.names() {
		if strings.HasPrefix(name, "guest-file-") {
			t.Errorf("a census without --deploy sent %s", name)
		}
	}
	if after := guestTree(t, web.agent); !reflect.DeepEqual(before, after) {
		t.Errorf("the guest's filesystem changed:\nbefore %v\nafter  %v", before, after)
	}
	web.agent.requireSafe(t)
}

// With --deploy the build is placed in a guest that lacks it, and that
// build then takes the census, run under the guest-binary trust rule.
func TestNestWithDeployPlacesAndRunsThisBuild(t *testing.T) {
	t.Parallel()
	h := newFakeHypervisor(t)
	web := h.addGuest("web01")
	build := deployBuild(`case "$1" in
version) echo "hauntty v0.0.1 (test build)" ;;
inventory) echo '{"hostname": "web01-inside", "taken_at": "2001-01-01T00:00:00Z"}' ;;
esac`)
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1, Deploy: true}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(c, inv)
	r.nestOn(c, inv, build)
	r.finish(inv)

	vm := inv.VMs[0]
	if vm.Nested == nil || vm.NestedTier != protocol.TierGuestBinary || !vm.Deployed || vm.NestNote != "" {
		t.Fatalf("tier=%q deployed=%v note=%q nested=%v", vm.NestedTier, vm.Deployed, vm.NestNote, vm.Nested != nil)
	}
	if vm.Nested.Hostname != "web01-inside" {
		t.Errorf("the census is not the one the placed build printed: %+v", vm.Nested)
	}
	if vm.Hauntty == nil || !vm.Hauntty.Current || vm.Hauntty.Path != defaultGuestDest || vm.Hauntty.Trust != protocol.TrustDigest {
		t.Errorf("hauntty in the guest: %+v", vm.Hauntty)
	}
	if got, err := os.ReadFile(web.agent.hostPath(defaultGuestDest)); err != nil || string(got) != string(build.data) {
		t.Errorf("the guest holds %q (%v)", got, err)
	}
	// The private copy the build ran from is gone.
	if extra := leftovers(t, web.agent.hostPath("/tmp"), filepath.Base(defaultGuestDest)); len(extra) != 0 {
		t.Errorf("left in the guest's /tmp: %v", extra)
	}
	web.agent.requireSafe(t)

	// A second census finds this build there and writes nothing.
	opens := web.agent.count("guest-file-open")
	inv = &protocol.InventoryInfo{}
	r = &censusRun{o: CensusOpts{NestDepth: 1, Deploy: true}}
	r.gatherVMsOn(c, inv)
	r.nestOn(c, inv, build)
	r.finish(inv)
	if vm := inv.VMs[0]; vm.Deployed || vm.NestedTier != protocol.TierGuestBinary || web.agent.count("guest-file-open") != opens {
		t.Errorf("second census: deployed=%v tier=%q, files opened since: %d", vm.Deployed, vm.NestedTier, web.agent.count("guest-file-open")-opens)
	}
}

// Nesting reaches only running guests in scope, over a connection that can
// issue agent commands; what it cannot reach is said on the guest.
func TestNestScopeAndWhatItCannotReach(t *testing.T) {
	h, g := estate(t)
	answerProbe(g["web01"].agent, ubuntuProbe())
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1, VMMatch: []string{"web*", "quiet*"}}}
	// Listed without a filter, as a census whose listing came from an older
	// path would be: the filter still holds where guests are reached.
	inv := &protocol.InventoryInfo{}
	(&censusRun{}).gatherVMsOn(c, inv)
	seen := map[string]int{}
	for name, guest := range g {
		seen[name] = len(guest.agent.names())
	}
	r.nestOn(c, inv, deployBuild("echo a build"))
	r.finish(inv)
	for _, vm := range inv.VMs {
		reached := len(g[vm.Name].agent.names()) > seen[vm.Name]
		switch vm.Name {
		case "web01":
			if vm.Nested == nil || !reached {
				t.Errorf("web01 is in scope and was not censused (note %q)", vm.NestNote)
			}
		default:
			if vm.Nested != nil || reached {
				t.Errorf("%s: nested=%v reached=%v", vm.Name, vm.Nested != nil, reached)
			}
		}
	}

	ro := h.conn()
	ro.readOnly = true
	inv = &protocol.InventoryInfo{VMs: []protocol.VMInfo{{Name: "web01", State: "running"}}}
	before := len(g["web01"].agent.names())
	(&censusRun{o: CensusOpts{NestDepth: 1}}).nestOn(ro, inv, deployBuild("echo a build"))
	if len(inv.Warnings) != 1 || !strings.Contains(inv.Warnings[0], "read-only libvirt socket") || len(g["web01"].agent.names()) != before {
		t.Errorf("read-only: warnings=%v", inv.Warnings)
	}
}

// An agent that stops answering between the listing and the visit costs the
// census its bounded calls and is a note on that guest, not a hang.
func TestNestOnAnAgentThatStoppedAnswering(t *testing.T) {
	h := newFakeHypervisor(t)
	web := h.addGuest("web01")
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(c, inv)
	web.agent.stopAnswering()
	start := time.Now()
	r.nestOn(c, inv, deployBuild("echo a build"))
	r.finish(inv)
	vm := inv.VMs[0]
	if vm.Nested != nil || !strings.Contains(vm.NestNote, "not answering") {
		t.Errorf("nested=%v note=%q", vm.Nested != nil, vm.NestNote)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s of real time", took)
	}
	web.agent.mu.Lock()
	defer web.agent.mu.Unlock()
	if len(web.agent.unbounded) != 0 || web.agent.waitedS > 4*agentTimeoutS {
		t.Errorf("unbounded=%v, waited %ds", web.agent.unbounded, web.agent.waitedS)
	}
}

// Depth is what makes a hypervisor-inside-a-guest report its own guests, and
// it is spent one level per hop. Getting the decrement wrong either stops the
// cascade a level early or lets it descend forever.
func TestGuestCensusCommandSpendsDepthPerHop(t *testing.T) {
	tests := []struct {
		name       string
		depth      int
		noSudo     bool
		wantSubstr []string
		wantAbsent []string
	}{
		{
			name:       "last hop asks for no further nesting",
			depth:      1,
			wantSubstr: []string{"inventory --self --json"},
			wantAbsent: []string{"--via-agent", "--depth", "--no-sudo"},
		},
		{
			name:       "deeper hop passes the remaining depth on",
			depth:      3,
			wantSubstr: []string{"--via-agent", "--depth 2"},
		},
		{
			name:       "the escalation gate travels with it",
			depth:      1,
			noSudo:     true,
			wantSubstr: []string{"--no-sudo"},
		},
	}
	for _, tt := range tests {
		got, _ := guestCensusCommand(&protocol.GuestBin{Path: "/tmp/hauntty", Trust: protocol.TrustRoot}, "", CensusOpts{NestDepth: tt.depth, NoSudo: tt.noSudo})
		for _, want := range tt.wantSubstr {
			if !strings.Contains(got, want) {
				t.Errorf("%s: command %q is missing %q", tt.name, got, want)
			}
		}
		for _, absent := range tt.wantAbsent {
			if strings.Contains(got, absent) {
				t.Errorf("%s: command %q should not contain %q", tt.name, got, absent)
			}
		}
	}
}

// The binary path reaches a shell, so it is quoted like every other value that
// crosses that boundary.
func TestGuestCensusCommandQuotesThePath(t *testing.T) {
	got, _ := guestCensusCommand(&protocol.GuestBin{Path: "/tmp/has space/hauntty", Trust: protocol.TrustRoot}, "", CensusOpts{NestDepth: 1})
	if !strings.Contains(got, `'/tmp/has space/hauntty'`) {
		t.Errorf("census command must quote the binary path, got %q", got)
	}
}
