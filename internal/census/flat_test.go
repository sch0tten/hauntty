package census

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fmt"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestFlatGolden(t *testing.T) {
	inv := censustest.FlatFixture()
	StampOwnRootless(inv, "ops")
	var buf bytes.Buffer
	doc := Doc{Single: inv}
	WriteFlat(&buf, FlatHdr{Taken: doc.Taken(), Saved: "/home/u/.hauntty/census/x/20261201T100000.000Z.flat", Reach: "nest+agent"}, doc.Entries())
	golden := filepath.Join("testdata", "census_flat_v1.golden")
	if censustest.Update() {
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run: go test ./internal/census -run TestFlatGolden -update)", err)
	}
	if got := buf.String(); got != string(want) {
		t.Errorf("flat rendering drifted from %s:\n--- got\n%s--- want\n%s", golden, got, want)
	}
	out := buf.String()
	for _, must := range []string{
		"node03 ctr podman/user:ops notes ", // own rootless rows carry the owner
		"infra=1",
		"node03/db01 svc k8s vec/qdrant type=NodePort ports=30633->6333/tcp,6334/tcp",
		"node03/db01 ctr containerd/k8s qdrant ",
		"node03 port tcp/22 sshd addrs=[::] ",
		"vm=db01",
		"node03/lab-dark machine censused=false complete=false",
		`node03 ctr podman/user:alice "web app"`,
		`desc="Redis = cache"`,
		`state="shut off"`,
	} {
		if !strings.Contains(out, must) {
			t.Errorf("flat output lacks %q", must)
		}
	}
	for _, never := range []string{"Up 2 days", "4242", "Exited (0)", "203.0.113.9"} {
		if strings.Contains(out, never) {
			t.Errorf("flat output carries volatile/noise field %q", never)
		}
	}
	// Parsing the rendered lines gives back the same lines.
	es, err := ParseFlat(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != len(doc.Entries()) {
		t.Fatalf("parsed %d entries, rendered %d", len(es), len(doc.Entries()))
	}
	for i, e := range doc.Entries() {
		if es[i].String() != e.String() || es[i].identity() != e.identity() {
			t.Errorf("round trip line %d:\n got %s\nwant %s", i, es[i], e)
		}
	}
}

func TestFlatIsStableAcrossVolatileFields(t *testing.T) {
	a := (Doc{Single: censustest.FlatFixture()}).Entries()
	inv := censustest.FlatFixture()
	inv.TakenAt = "2026-12-01T11:00:00Z"
	inv.Ports[0].PID = 9999
	inv.Containers[0].Status = "Up 3 days"
	inv.VMs[0].IPs = []string{"192.0.2.5", "192.0.2.50"} // another order
	d := DiffFlat(a, (Doc{Single: inv}).Entries())
	if d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
		t.Errorf("volatile fields leaked into the diff: %+v", d)
	}
}

func TestDiffIdentityAndChangedFields(t *testing.T) {
	old := (Doc{Single: censustest.FlatFixture()}).Entries()
	inv := censustest.FlatFixture()
	inv.Containers[0].State = "exited"                    // redis: changed
	inv.Containers[0].Image = "docker.io/library/redis:8" // … two fields
	inv.Containers = inv.Containers[:3]                   // web app: removed (and its line only)
	inv.Ports = append(inv.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 8080, Comm: "caddy"})
	inv.VMs[0].Nested.Containers[0].Pod = "qdrant-1" // a pod is identity: remove + add
	d := DiffFlat(old, (Doc{Single: inv}).Entries())

	if d.Summary.Changed != 1 || len(d.Changed) != 1 {
		t.Fatalf("changed = %+v", d.Changed)
	}
	c := d.Changed[0]
	if !strings.HasPrefix(c.Key, "node03 ctr podman/system redis") || c.From["state"] != "running" || c.To["state"] != "exited" ||
		c.To["image"] != "docker.io/library/redis:8" || len(c.From) != 2 {
		t.Errorf("change = %+v", c)
	}
	if d.Summary.Added != 2 || d.Summary.Removed != 2 {
		t.Errorf("added %v removed %v", d.Added, d.Removed)
	}
	if !strings.Contains(strings.Join(d.Added, "\n"), "node03 port tcp/8080 caddy addrs=0.0.0.0") {
		t.Errorf("added = %v", d.Added)
	}
	var buf bytes.Buffer
	WriteDiffText(&buf, d, DiffTextOpts{})
	txt := buf.String()
	for _, must := range []string{"~ node03 ctr podman/system redis ", "=> image: docker.io/library/redis:7 → docker.io/library/redis:8; state: running → exited",
		"+ node03 port tcp/8080 caddy", `- node03 ctr podman/user:alice "web app"`, "-- 2 added, 2 removed, 1 changed"} {
		if !strings.Contains(txt, must) {
			t.Errorf("diff text lacks %q:\n%s", must, txt)
		}
	}
	js, _ := marshalNoEscape(d)
	var m map[string]any
	if err := json.Unmarshal(js, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"added", "removed", "changed", "summary"} {
		if _, ok := m[k]; !ok {
			t.Errorf("diff json lacks %q: %s", k, js)
		}
	}
}

func TestDiffRepeatedIdentity(t *testing.T) {
	mk := func(comms ...string) []FlatEntry {
		inv := &protocol.InventoryInfo{Hostname: "h", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
		for _, c := range comms {
			inv.Ports = append(inv.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 80, Comm: c})
		}
		return (Doc{Single: inv}).Entries()
	}
	if d := DiffFlat(mk("nginx", "nginx"), mk("nginx", "nginx")); d.Summary != (FlatDiff{}).Summary {
		t.Errorf("identical repeated lines must diff empty: %+v", d.Summary)
	}
	// Identical sockets (SO_REUSEPORT workers) are one fact: one line, no diff.
	if d := DiffFlat(mk("nginx"), mk("nginx", "nginx")); d.Summary != (FlatDiff{}).Summary {
		t.Errorf("a duplicate listener folds into its line: %+v", d.Summary)
	}
	// A second process on the same port is its own line.
	if d := DiffFlat(mk("nginx"), mk("nginx", "caddy")); d.Summary.Added != 1 || d.Summary.Changed != 0 {
		t.Errorf("a second process on the port is one added line: %+v", d.Summary)
	}
}

// The owning unit/vm is part of a port line's identity. Two
// same-name processes on one port in different units are two listeners (no
// "#2" numbering), and one of them going away is a removal, not
// "~ unit: A → B".
func TestDiffPortIdentityIncludesOwner(t *testing.T) {
	mk := func(units ...string) []FlatEntry {
		inv := &protocol.InventoryInfo{Hostname: "h", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
		for _, u := range units {
			inv.Ports = append(inv.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 8080, Comm: "python3", Unit: u})
		}
		return (Doc{Single: inv}).Entries()
	}
	_, keys := keyedEntries(mk("a.service", "b.service"))
	for _, k := range keys {
		if strings.Contains(k, "#") {
			t.Errorf("two owners must be two identities, not numbered: %v", keys)
		}
	}
	d := DiffFlat(mk("a.service", "b.service"), mk("b.service"))
	if d.Summary.Removed != 1 || d.Summary.Changed != 0 || !strings.Contains(d.Removed[0], "unit=a.service") {
		t.Errorf("removing A's listener must be one removal: %+v", d)
	}
	d = DiffFlat(mk("a.service"), mk("b.service"))
	if d.Summary.Removed != 1 || d.Summary.Added != 1 || d.Summary.Changed != 0 {
		t.Errorf("a listener moving units is - and +: %+v", d.Summary)
	}
	// A vm-owned listener: vm is identity the same way.
	vm := func(dom string) []FlatEntry {
		inv := &protocol.InventoryInfo{Hostname: "h", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}},
			Ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 5900, Comm: "qemu-system-x86", VM: dom}}}
		return (Doc{Single: inv}).Entries()
	}
	if d := DiffFlat(vm("web01"), vm("db01")); d.Summary.Changed != 0 || d.Summary.Added != 1 {
		t.Errorf("vm owner is identity: %+v", d.Summary)
	}
	// The rendered line is unchanged by this: identity only.
	for _, e := range mk("a.service") {
		if l := e.String(); e.Kind == "port" && l != "h port tcp/8080 python3 addrs=0.0.0.0 unit=a.service" {
			t.Errorf("port line = %q", l)
		}
	}
}

func TestSummaryNamesOwnRootlessOwner(t *testing.T) {
	// The session user's own rootless rows came back with no owner and
	// --summary showed a bare "podman/user" beside "podman/user:alice".
	inv := &protocol.InventoryInfo{Hostname: "h", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}},
		Containers: []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "user", Name: "mine", State: "running"},
			{Runtime: "podman", Scope: "user", Owner: "alice", Name: "hers", State: "running"},
			{Runtime: "podman", Scope: "system", Name: "sys", State: "running"},
		}}
	StampOwnRootless(inv, "ops")
	got := BuildSummary(inv).Machines[0].ByScope
	if got["podman/user:ops"] != 1 || got["podman/user:alice"] != 1 || got["podman/system"] != 1 || got["podman/user"] != 0 {
		t.Errorf("by_scope = %v", got)
	}
}

// A token starting with '#' was left bare, so a line whose
// machine path began with '#' (a guest named "#lab") read as a comment and
// parseFlat silently dropped it. Such tokens are quoted; the round trip holds.
func TestFlatHashTokensRoundTrip(t *testing.T) {
	es := []FlatEntry{
		{Path: "#lab", Kind: "machine"},
		{Path: "node02/#lab", Kind: "ctr", ID: []string{"podman/system", "#web"}, Fields: []FlatField{{"state", "running"}, {"image", "#img"}}},
		{Path: "node02", Kind: "unit", ID: []string{"system", "a#b.service"}, Fields: []FlatField{{"state", "running"}}},
	}
	var b strings.Builder
	for _, e := range es {
		b.WriteString(e.String() + "\n")
	}
	if !strings.HasPrefix(b.String(), `"#lab" machine`) || !strings.Contains(b.String(), " a#b.service ") {
		t.Errorf("a leading '#' must be quoted, an inner one need not be:\n%s", b.String())
	}
	got, err := ParseFlat(strings.NewReader("# a real comment\n" + b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(es) {
		t.Fatalf("parsed %d entries, want %d:\n%s", len(got), len(es), b.String())
	}
	for i := range es {
		if got[i].String() != es[i].String() || got[i].identity() != es[i].identity() {
			t.Errorf("round trip %d: got %s want %s", i, got[i], es[i])
		}
	}
}

// ------------------------------------- facet lines and the header of a fleet

func renderFlat(t *testing.T, doc Doc) string {
	t.Helper()
	var buf bytes.Buffer
	WriteFlat(&buf, doc.FlatHdr("/home/u/.hauntty/census/x/20261201T100000.000Z.flat"), doc.Entries())
	return buf.String()
}

// The flat forms the census contract fixes, verbatim.
func TestFlatFacetLines(t *testing.T) {
	inv := censustest.FacetFixture()
	StampOwnRootless(inv, "ops")
	doc := Doc{Single: inv, Reach: "nest+agent+match=lab-*+kernel+pkg=ghost,openssl+unit=ghost.service,metrics-agent.service"}
	out := renderFlat(t, doc)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")

	hdr := lines[0]
	for _, want := range []string{"# hauntty census flat v1 ", " reach=nest+agent+match=lab-*+kernel+pkg=ghost,openssl+unit=ghost.service,metrics-agent.service",
		" vms_filtered=7", " guest_parallel=32 guest_parallel_min=8 throttled=12.5", " deployed=1"} {
		if !strings.Contains(hdr, want) {
			t.Errorf("header lacks %q:\n%s", want, hdr)
		}
	}
	if strings.Contains(hdr, "pressure_guard") {
		t.Errorf("the guard was on: %s", hdr)
	}
	for _, want := range []string{
		// D: the machine line, in the census contract's words
		"node03 machine complete=false root=false sudo=ok via=staged-binary os=ubuntu-24.04 kernel=6.8.0-88-generic init=systemd pkg=dpkg kerr=3812 kring=wrapped vms_filtered=7",
		"node03/db01 machine complete=true root=true sudo=ok via=guest-agent tier=guest-binary hostname=db01-os os=alpine-3.20.3 kernel=6.6.58-0-virt init=openrc pkg=apk",
		// E: packages
		"node03 pkg openssl version=3.0.13-0ubuntu3 mgr=dpkg",
		"node03 pkg ghost mgr=dpkg status=absent",
		// E: ports carry the user
		"node03 port tcp/6379 conmon addrs=0.0.0.0 unit=redis.service user=redis",
		"node03 port tcp/22 sshd addrs=[::] unit=ssh.service user=root",
		// E: units carry enabled; a named unit is reported whatever it does
		`node03 unit system redis.service state=running enabled=enabled desc="Redis = cache"`,
		`node03 unit system metrics-agent.service state=inactive enabled=disabled desc="Metrics agent"`,
		"node03 unit system ghost.service state=absent",
		// E: one kerr line per group
		`node03 kerr "nvme nvme<n>: I/O <n> QID <n> timeout, aborting" count=3800 prio=err`,
		`node03 kerr "NVRM: Xid (PCI:<pci>): <n>, GPU has fallen off the bus" count=1 prio=crit injected=1`,
		// F: cur_mib only where it differs from mem_mib
		"node03 vm db01 state=running vcpu=4 mem_mib=8192 cur_mib=4096 ",
	} {
		found := false
		for _, l := range lines {
			if strings.HasPrefix(l, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("flat output lacks the line %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "mem_mib=2048 cur_mib") {
		t.Errorf("cur_mib printed where it equals mem_mib:\n%s", out)
	}
	if strings.Contains(strings.Join(lines[1:], "\n"), "deployed") {
		t.Errorf("deployed is a header fact, not a (diffable) vm field:\n%s", out)
	}

	// The round trip: every line parses back to itself, identity included.
	es, err := ParseFlat(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	want := doc.Entries()
	if len(es) != len(want) {
		t.Fatalf("parsed %d entries, rendered %d", len(es), len(want))
	}
	kinds := map[string]int{}
	for i, e := range want {
		kinds[e.Kind]++
		if es[i].String() != e.String() || es[i].identity() != e.identity() {
			t.Errorf("round trip line %d:\n got %s\nwant %s", i, es[i], e)
		}
	}
	if kinds["pkg"] != 2 || kinds["kerr"] != 2 {
		t.Errorf("kinds = %v", kinds)
	}
	// And a census compared with itself has nothing to report.
	if d := DiffFlat(es, want); d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
		t.Errorf("a census differs from its own flat file: %+v", d)
	}
}

// The header's guard and worst case over a fleet.
func TestFlatHeaderOverAFleet(t *testing.T) {
	a := censustest.FacetFixture()
	b := censustest.FacetFixture()
	b.Hostname = "node02"
	zero := 0.0
	b.GuestParallel, b.ParallelMin, b.ThrottledS, b.PressureGuard = 16, 16, &zero, "off: this hypervisor exposes no PSI (/proc/pressure)"
	b.VMsFiltered = 3
	b.VMs[0].Deployed = false
	hdr := strings.SplitN(renderFlat(t, Doc{Fleet: &Fleet{TakenAt: "t", Machines: []*protocol.InventoryInfo{a, b}}, Reach: "nest+agent"}), "\n", 2)[0]
	for _, want := range []string{" vms_filtered=10", " guest_parallel=16 guest_parallel_min=8 throttled=12.5", " pressure_guard=off", " deployed=1"} {
		if !strings.Contains(hdr, want) {
			t.Errorf("fleet header lacks %q:\n%s", want, hdr)
		}
	}
	// A census that fanned out over nothing and filtered nothing says neither.
	plain := strings.SplitN(renderFlat(t, Doc{Single: censustest.FlatFixture(), Reach: "host"}), "\n", 2)[0]
	for _, never := range []string{"vms_filtered", "guest_parallel", "throttled", "deployed", "pressure_guard"} {
		if strings.Contains(plain, never) {
			t.Errorf("plain header carries %s: %s", never, plain)
		}
	}
	// A filter that left nothing out still says it was applied.
	all := censustest.FlatFixture()
	all.VMMatch = []string{"*"}
	if h := strings.SplitN(renderFlat(t, Doc{Single: all}), "\n", 2)[0]; !strings.Contains(h, " vms_filtered=0") {
		t.Errorf("a filtered census must say so even at 0: %s", h)
	}
}

// A bypassed older binary in a guest is said on the vm line (info=) and is
// not a blind line.
func TestBypassedGuestBinaryIsInfoNotBlind(t *testing.T) {
	inv := censustest.HealthFixture()
	inv.VMs[0].Hauntty = &protocol.GuestBin{Path: "/tmp/hauntty-agent", Trust: protocol.TrustRoot, Version: "hauntty v0.11.1 (a, b)"}
	inv.VMs[0].NestInfo = "a hauntty is in this guest (v0.11.1 at /tmp/hauntty-agent) and predates --health: bypassed — the read-only script answered instead (--deploy places this build)"
	protocol.BuildVisibility(inv)
	var vmLine string
	blind := 0
	for _, e := range flatMachines(inv, "node03") {
		switch {
		case e.Kind == "vm":
			vmLine = e.String()
			if err := validateEntry(e, true); err != nil {
				t.Errorf("%v: %s", err, vmLine)
			}
			if fs := factsOf(e); len(fs) == 0 || strings.Contains(fmt.Sprint(fs), "bypassed") {
				t.Errorf("info is not a fact: %v", fs)
			}
		case e.Kind == "blind":
			blind++
		case e.Kind == "machine" && e.Path == "node03/app01":
			if e.Field("tier") != protocol.TierShellProbe || e.Field("complete") != "true" {
				t.Errorf("guest machine line: %s", e)
			}
		}
	}
	if !strings.Contains(vmLine, ` nested=guest-agent info="a hauntty is in this guest (v0.11.1 at /tmp/hauntty-agent) and predates --health: bypassed`) || strings.Contains(vmLine, " note=") {
		t.Errorf("vm line: %s", vmLine)
	}
	if blind != 0 {
		t.Errorf("%d blind line(s) for a bypassed binary", blind)
	}
}

// guest_has_gpu / guest_gpu_type: written where the hypervisor's
// definition was read, absent where it was not — never no.
func TestFlatGuestGPUFields(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node01",
		TakenAt:  "2026-12-01T18:00:00Z",
		Sources:  []protocol.SourceInfo{{Area: "vms", Source: "libvirt", Status: "ok"}},
		VMs: []protocol.VMInfo{
			{Name: "app01", State: "running", GuestHasGPU: "yes", GuestGPUType: []string{"Example GPU 96G", "Example GPU 96G"}},
			{Name: "db01", State: "shut off", GuestHasGPU: "no"},
			{Name: "gw01", State: "running"},
		},
	}
	out := renderFlat(t, Doc{Single: inv})
	for _, want := range []struct{ prefix, suffix string }{
		{"node01 vm app01 state=running", ` guest_has_gpu=yes guest_gpu_type="Example GPU 96G"`},
		{"node01 vm db01 state=", " guest_has_gpu=no"},
	} {
		found := false
		for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.HasPrefix(l, want.prefix) && strings.HasSuffix(l, want.suffix) {
				found = true
			}
		}
		if !found {
			t.Errorf("flat output lacks the line %q…%q\n%s", want.prefix, want.suffix, out)
		}
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "node01 vm gw01 ") && (strings.Contains(l, "guest_has_gpu") || strings.Contains(l, "guest_gpu_type")) {
			t.Errorf("not read must write nothing, not no: %s", l)
		}
	}
}
