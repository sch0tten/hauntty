package census

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"reflect"
	"sort"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --by-fact.

func factLinesOf(t *testing.T, v FactView) (string, []string) {
	t.Helper()
	var buf bytes.Buffer
	WriteFactView(&buf, v, FactOpts{All: true, FullNames: true})
	out := buf.String()
	return out, strings.Split(strings.TrimRight(out, "\n"), "\n")
}

func findFact(v FactView, level, prefix string) *FactLine {
	for i := range v.Levels {
		if v.Levels[i].Name != level {
			continue
		}
		for j := range v.Levels[i].Facts {
			if strings.HasPrefix(v.Levels[i].Facts[j].Fact, prefix) {
				return &v.Levels[i].Facts[j]
			}
		}
	}
	return nil
}

// The target: the full one-liner's census of a 248-guest fleet in at most
// 150 lines — against 2,000+ flat lines — with every anomaly on its own line.
func TestByFactFleetFitsTheBudget(t *testing.T) {
	doc := Doc{Fleet: qaFleet(124), Reach: "nest+agent+kernel+pkg=openssl+unit=metrics-agent.service"}
	flat := len(doc.Entries())
	v := FactViewOf(doc, "/home/u/.hauntty/census/x/20261201T180000.000Z.flat")
	out, lines := factLinesOf(t, v)
	if len(lines) > 150 {
		t.Errorf("by-fact view is %d lines, target <= 150 (flat: %d)\n%s", len(lines), flat, out)
	}
	if flat < 10*len(lines) {
		t.Errorf("the view saved too little: %d flat lines → %d fact lines", flat, len(lines))
	}
	t.Logf("flat %d lines → by-fact %d lines, %d bytes", flat, len(lines), len(out))

	if !strings.HasPrefix(lines[0], "# hauntty census by-fact v1 taken=2026-12-01T18:00:00Z machines=250 complete=false read=244 unread=6 facts=") ||
		!strings.Contains(lines[0], " saved=/home/u/.hauntty/census/x/20261201T180000.000Z.flat") {
		t.Errorf("header = %s", lines[0])
	}
	for _, sec := range []string{"# hosts: read=2 unread=0", "# guests: read=242 unread=6 domains=250"} {
		if !strings.Contains(out, sec+"\n") {
			t.Errorf("no level line %q", sec)
		}
	}

	// The anomalies, each one line, each naming its machines in full.
	nc := findFact(v, "guests", "port tcp/4444 nc unit=metrics-agent.service user=root")
	if nc == nil || nc.Count != 20 || nc.Of != 242 || len(nc.On) != 20 || nc.On[0] != "n02/qa-n02-006" || !strings.HasSuffix(nc.Fact, " bind=any") {
		t.Errorf("planted listener = %+v", nc)
	}
	old := findFact(v, "guests", "pkg openssl version=3.0.13-0ubuntu3.4 mgr=dpkg")
	cur := findFact(v, "guests", "pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg")
	if old == nil || cur == nil || old.Count+cur.Count != 242 || len(old.On) != old.Count || len(cur.Except) != old.Count || len(cur.On) != 0 {
		t.Errorf("openssl: old=%+v cur=%+v", old, cur)
	}
	if f := findFact(v, "guests", "unit system data.mount state=failed"); f == nil || f.Count != 10 || len(f.On) != 10 {
		t.Errorf("failed unit = %+v", f)
	}
	if f := findFact(v, "guests", "machine kerr>0"); f == nil || f.Count != 10 {
		t.Errorf("kernel errors = %+v", f)
	}
	// The kerr group's count differs from guest to guest (five distinct
	// values over the ten): one line, count=*.
	if f := findFact(v, "guests", `kerr "EXT4-fs error (device vdb<n>): ext<n>_find_entry:<n>" count=*(5) prio=err`); f == nil || f.Count != 10 {
		t.Errorf("kerr group = %+v\n%s", f, out)
	}
	// The unreachable guests: a blind fact, first, with no denominator.
	blind := v.Levels[1].Facts[0]
	if !blind.Blind || blind.Count != 6 || blind.Of != 0 || len(blind.On) != 6 || blind.Fact != "blind contents not censused — agent not answering" {
		t.Errorf("blind fact = %+v", blind)
	}
	// What every guest shares is one line with no list at all.
	for _, common := range []string{
		"port tcp/22 sshd unit=ssh.service user=root bind=any",
		"port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo",
		"port tcp/9100 node_exporter unit=node-exporter.service user=prometheus bind=addr",
		"machine os=ubuntu-24.04", "machine init=systemd", "machine tier=shell-probe",
		"unit system metrics-agent.service state=active enabled=enabled",
	} {
		f := findFact(v, "guests", common)
		if f == nil || f.Count != 242 || f.Of != 242 || len(f.On)+len(f.Except) != 0 {
			t.Errorf("common fact %q = %+v", common, f)
		}
	}
	// The same container, a different published port on every guest: one
	// line, the port a wildcard — and never its name or its image.
	web := findFact(v, "guests", "ctr podman/system web1 image=docker.io/library/nginx:alpine state=running ports=*(242)")
	if web == nil || web.Count != 242 {
		t.Errorf("web1 = %+v\n%s", web, out)
	}
	// Domains: the stopped template and the six unreachable ones are vm
	// facts, counted over the 250 domains listed.
	if f := findFact(v, "guests", `vm state="shut off"`); f == nil || f.Count != 2 || f.Of != 250 || len(f.On) != 2 {
		t.Errorf("stopped domains = %+v", f)
	}
	if f := findFact(v, "guests", "vm agent=absent"); f == nil || f.Count != 6 || f.Of != 250 {
		t.Errorf("agent-less domains = %+v", f)
	}
	// A hypervisor's 124 guest consoles are one line, not 124.
	if f := findFact(v, "hosts", "port tcp/* qemu-system-x86 vm=* bind=lo"); f == nil || f.Count != 2 || f.Of != 2 {
		t.Errorf("guest consoles = %+v\n%s", f, out)
	}
	// Nothing volatile or per-instance survives.
	for _, never := range []string{"198.51.100.", "Up 3 hours", "hostname=", "ips=", "tcp/5901"} {
		if strings.Contains(out, never) {
			t.Errorf("the view carries per-instance noise %q", never)
		}
	}
	// Order within a level: blind first, then rare first, ties by kind (the
	// contract's order), then by text.
	facts := v.Levels[1].Facts
	for i := 1; i < len(facts); i++ {
		a, b := facts[i-1], facts[i]
		switch {
		case a.Blind != b.Blind:
			if !a.Blind {
				t.Fatalf("a blind fact after a fact: %q then %q", a.Fact, b.Fact)
			}
		case a.Count > b.Count,
			a.Count == b.Count && kindOrder(factKind(a.Fact)) > kindOrder(factKind(b.Fact)),
			a.Count == b.Count && factKind(a.Fact) == factKind(b.Fact) && a.Fact > b.Fact:
			t.Fatalf("order: %d %q before %d %q", a.Count, a.Fact, b.Count, b.Fact)
		}
	}
}

func TestByFactNoiseNormalization(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0": "any", "[::]": "any", "0.0.0.0,[::]": "any", "127.0.0.1": "lo", "127.0.0.53,127.0.0.54": "lo",
		"[::1]": "lo", "198.51.100.11": "addr", "[fe80::1]": "addr", "0.0.0.0,192.0.2.5,127.0.0.1": "addr,any,lo",
	} {
		if got := bindClasses(in); got != want {
			t.Errorf("bindClasses(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"0.0.0.0:8080->80/tcp":                    "0.0.0.0:8080->80/tcp",
		"198.51.100.11:8080->80/tcp":              "<addr>:8080->80/tcp",
		"127.0.0.1:5432->5432/tcp":                "127.0.0.1:5432->5432/tcp",
		"80/tcp":                                  "80/tcp",
		"192.0.2.5:53->53/udp,0.0.0.0:80->80/tcp": "0.0.0.0:80->80/tcp,<addr>:53->53/udp",
	} {
		if got := publishedPorts(in); got != want {
			t.Errorf("publishedPorts(%q) = %q, want %q", in, got, want)
		}
	}
	text := func(e FlatEntry) []string {
		var out []string
		for _, f := range factsOf(e) {
			out = append(out, f.String())
		}
		return out
	}
	eq := func(name string, got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
		}
	}
	// A machine line: one fact per field; its own hostname is not a fact;
	// the kerr count becomes "are there any".
	m := FlatEntry{Path: "n02/qa-1", Kind: "machine"}
	for _, kv := range [][2]string{{"complete", "true"}, {"via", "guest-agent"}, {"tier", "shell-probe"}, {"hostname", "qa-1.lan"}, {"os", "ubuntu-24.04"}, {"kerr", "37"}} {
		m.Set(kv[0], kv[1])
	}
	eq("machine", text(m), "machine complete=true", "machine via=guest-agent", "machine tier=shell-probe", "machine os=ubuntu-24.04", "machine kerr>0")
	m0 := FlatEntry{Path: "n02/qa-2", Kind: "machine"}
	m0.Set("kerr", "0")
	eq("machine kerr=0", text(m0), "machine kerr=0")
	// A vm line: the domain's facts, without its addresses or its note.
	vm := FlatEntry{Path: "n02", Kind: "vm", ID: []string{"qa-1"}}
	for _, kv := range [][2]string{{"state", "running"}, {"vcpu", "2"}, {"mem_mib", "4096"}, {"cur_mib", "2048"}, {"ips", "198.51.100.11"}, {"agent", "ok"}, {"nested", "guest-agent"}, {"note", "x"}} {
		vm.Set(kv[0], kv[1])
	}
	eq("vm", text(vm), "vm state=running", "vm vcpu=2", "vm mem_mib=4096", "vm cur_mib=2048", "vm agent=ok", "vm nested=guest-agent")
	// A port: the bind class instead of the addresses, last.
	p := FlatEntry{Path: "n02/qa-1", Kind: "port", ID: []string{"tcp/53", "systemd-resolve"}}
	p.Set("addrs", "127.0.0.53,127.0.0.54")
	p.Set("unit", "systemd-resolved.service")
	p.Set("user", "systemd-resolve")
	eq("port", text(p), "port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo")
	// A blind line keeps its area, except the placeholder one.
	eq("blind area", text(FlatEntry{Kind: "blind", ID: []string{"containers/docker-system"}, Note: "not readable — x"}), "blind containers/docker-system not readable — x")
	eq("blind census", text(FlatEntry{Kind: "blind", ID: []string{"census"}, Note: "contents not censused — why"}), "blind contents not censused — why")
}

// On all: no list. On more than half: except. Otherwise: on.
func TestByFactOnExceptThreshold(t *testing.T) {
	var es []FlatEntry
	for i := 1; i <= 10; i++ {
		path := fmt.Sprintf("h/g%02d", i)
		es = append(es, FlatEntry{Path: path, Kind: "machine", Fields: []FlatField{{"complete", "true"}}})
		unit := func(name string) FlatEntry {
			return FlatEntry{Path: path, Kind: "unit", ID: []string{"system", name}, Fields: []FlatField{{"state", "running"}}}
		}
		es = append(es, unit("all.service"))
		if i <= 6 {
			es = append(es, unit("most.service"))
		}
		if i <= 5 {
			es = append(es, unit("half.service"))
		}
		if i <= 1 {
			es = append(es, unit("one.service"))
		}
	}
	v := buildFactView(es)
	if len(v.Levels) != 1 || v.Levels[0].Name != "guests" || v.Levels[0].Read != 10 {
		t.Fatalf("levels = %+v", v.Levels)
	}
	all := findFact(v, "guests", "unit system all.service")
	most := findFact(v, "guests", "unit system most.service")
	half := findFact(v, "guests", "unit system half.service")
	one := findFact(v, "guests", "unit system one.service")
	if all.Count != 10 || all.Of != 10 || len(all.On)+len(all.Except) != 0 {
		t.Errorf("on all = %+v", all)
	}
	if most.Count != 6 || len(most.On) != 0 || strings.Join(most.Except, " ") != "h/g07 h/g08 h/g09 h/g10" {
		t.Errorf("on most = %+v", most)
	}
	if half.Count != 5 || len(half.Except) != 0 || len(half.On) != 5 {
		t.Errorf("exactly half is not 'more than half' = %+v", half)
	}
	if one.Count != 1 || strings.Join(one.On, " ") != "h/g01" {
		t.Errorf("on one = %+v", one)
	}
	out, lines := factLinesOf(t, v)
	// One level: the header, the level's totals and the facts,
	// nothing else; rare first.
	if strings.Count(out, "\n#") != 1 || len(lines) != 2+5 {
		t.Errorf("single-level output:\n%s", out)
	}
	want := []string{
		"# guests totals running_ctr=0 failed_units=0 read=10 unread=0 with_ctr=0 port_tcp=0",
		" 1/10 unit system one.service state=running   on: h/g01",
		" 5/10 unit system half.service state=running   on: h/g01 h/g02 h/g03 h/g04 h/g05",
		" 6/10 unit system most.service state=running   except: h/g07 h/g08 h/g09 h/g10",
		"10/10 machine complete=true",
		"10/10 unit system all.service state=running",
	}
	for i, w := range want {
		if lines[i+1] != w {
			t.Errorf("line %d:\n got %q\nwant %q", i+1, lines[i+1], w)
		}
	}
}

// Five facts identical but for ONE field become one line with that field as
// "*" — four do not, and the name, the image, the unit and the package
// version are never the wildcard.
func TestByFactWildcardRuleAndItsExclusions(t *testing.T) {
	build := func(n int, mk func(i int) FlatEntry) FactView {
		var es []FlatEntry
		for i := 1; i <= n; i++ {
			e := mk(i)
			e.Path = fmt.Sprintf("h/g%02d", i)
			es = append(es, FlatEntry{Path: e.Path, Kind: "machine"}, e)
		}
		return buildFactView(es)
	}
	ctr := func(name, image, ports string) FlatEntry {
		e := FlatEntry{Kind: "ctr", ID: []string{"podman/system", name}}
		e.Set("image", image)
		e.Set("state", "running")
		e.Set("ports", ports)
		return e
	}
	count := func(v FactView) int { return len(v.Levels[0].Facts) }

	// Published port differs per guest: one line at five…
	v := build(5, func(i int) FlatEntry {
		return ctr("web1", "nginx:alpine", fmt.Sprintf("0.0.0.0:%d->80/tcp", 8000+i))
	})
	if f := findFact(v, "guests", "ctr podman/system web1 image=nginx:alpine state=running ports=*(5)"); f == nil || f.Count != 5 || f.Of != 5 || count(v) != 1 {
		t.Errorf("five near-duplicates: %+v", v.Levels[0].Facts)
	}
	// …four stay four.
	if v := build(4, func(i int) FlatEntry {
		return ctr("web1", "nginx:alpine", fmt.Sprintf("0.0.0.0:%d->80/tcp", 8000+i))
	}); count(v) != 4 {
		t.Errorf("four near-duplicates must stay apart: %+v", v.Levels[0].Facts)
	}
	// Two fields differ: not near-duplicates.
	if v := build(6, func(i int) FlatEntry {
		e := ctr("web1", "nginx:alpine", fmt.Sprintf("0.0.0.0:%d->80/tcp", 8000+i))
		e.Set("ns", fmt.Sprintf("ns%d", i))
		return e
	}); count(v) != 6 {
		t.Errorf("two differing fields were folded: %+v", v.Levels[0].Facts)
	}
	// Never the entity's name…
	if v := build(6, func(i int) FlatEntry { return ctr(fmt.Sprintf("web%d", i), "nginx:alpine", "80/tcp") }); count(v) != 6 {
		t.Errorf("container names were wildcarded: %+v", v.Levels[0].Facts)
	}
	// …the image…
	if v := build(6, func(i int) FlatEntry { return ctr("web1", fmt.Sprintf("nginx:1.%d", i), "80/tcp") }); count(v) != 6 {
		t.Errorf("images were wildcarded: %+v", v.Levels[0].Facts)
	}
	// …the package version…
	if v := build(6, func(i int) FlatEntry {
		e := FlatEntry{Kind: "pkg", ID: []string{"openssl"}}
		e.Set("version", fmt.Sprintf("3.0.%d", i))
		e.Set("mgr", "dpkg")
		return e
	}); count(v) != 6 {
		t.Errorf("package versions were wildcarded: %+v", v.Levels[0].Facts)
	}
	// …or the unit a port belongs to.
	if v := build(6, func(i int) FlatEntry {
		e := FlatEntry{Kind: "port", ID: []string{"tcp/8080", "app"}}
		e.Set("addrs", "0.0.0.0")
		e.Set("unit", fmt.Sprintf("app%d.service", i))
		return e
	}); count(v) != 6 {
		t.Errorf("units were wildcarded: %+v", v.Levels[0].Facts)
	}
	// A machine fact is nothing but its one field: seven kernels are seven lines.
	if v := build(7, func(i int) FlatEntry {
		return FlatEntry{Kind: "unit", ID: []string{"system", "x.service"}, Fields: []FlatField{{"state", "running"}}}
	}); count(v) != 1 {
		t.Errorf("identical facts = %+v", v.Levels[0].Facts)
	}
	var es []FlatEntry
	for i := 1; i <= 7; i++ {
		es = append(es, FlatEntry{Path: fmt.Sprintf("h/g%d", i), Kind: "machine", Fields: []FlatField{{"kernel", fmt.Sprintf("6.8.0-%d", i)}}})
	}
	if v := buildFactView(es); len(v.Levels[0].Facts) != 7 {
		t.Errorf("machine facts were wildcarded: %+v", v.Levels[0].Facts)
	}
	// The result does not depend on map order.
	a, _ := factLinesOf(t, build(9, func(i int) FlatEntry {
		return ctr("web1", "nginx:alpine", fmt.Sprintf("0.0.0.0:%d->80/tcp", 8000+i))
	}))
	for k := 0; k < 20; k++ {
		if b, _ := factLinesOf(t, build(9, func(i int) FlatEntry {
			return ctr("web1", "nginx:alpine", fmt.Sprintf("0.0.0.0:%d->80/tcp", 8000+i))
		})); a != b {
			t.Fatalf("the view is not deterministic:\n%s\n---\n%s", a, b)
		}
	}
}

// Hosts with hosts, guests with guests: each level has its own denominator,
// an unread machine appears only in blind facts, and a guest known only by
// its agent's queries is unread.
func TestByFactMixedLevels(t *testing.T) {
	host := &protocol.InventoryInfo{
		Hostname: "n02", Via: "staged-binary", Access: &protocol.AccessInfo{Sudo: "ok"},
		OS:      &protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Init: "systemd", Pkg: "dpkg"},
		Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
		Ports:   []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"}},
		VMs: []protocol.VMInfo{
			censustest.NKGuest("qa-1", 1), censustest.NKGuest("qa-2", 2), censustest.NKGuest("qa-3", 3),
			{Name: "rhel9", State: "running", Agent: &protocol.GuestAgent{Present: true, Detail: "agent answers but guest-exec is disabled in this image"},
				NestedVia: "guest-agent", NestedTier: protocol.TierAgentInfo,
				NestNote: "agent answers but guest-exec is disabled in this image; machine facts only, from the agent's own queries (guest-get-osinfo)",
				Nested:   &protocol.InventoryInfo{Hostname: "rhel9-db", OS: &protocol.OSInfo{ID: "rocky", VersionID: "9.4", Kernel: "5.14.0-427.el9.x86_64"}}},
			{Name: "dark", State: "running", Agent: &protocol.GuestAgent{Detail: "agent not answering"}},
		},
	}
	protocol.BuildVisibility(host)
	doc := Doc{Single: host, Reach: "nest+agent"}

	// The flat view first: the agent-info guest has its machine facts, is
	// marked not censused, and its blind spot sits on ITS path.
	var flat bytes.Buffer
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	for _, want := range []string{
		"n02/rhel9 machine censused=false complete=false via=guest-agent tier=agent-info hostname=rhel9-db os=rocky-9.4 kernel=5.14.0-427.el9.x86_64",
		"n02/rhel9 blind census contents not censused — agent answers but guest-exec is disabled in this image; machine facts only",
		"n02/dark machine censused=false complete=false",
		"n02/dark blind census contents not censused — agent not answering",
		"n02 machine complete=true ",
	} {
		if !strings.Contains(flat.String(), want) {
			t.Errorf("flat view lacks %q\n%s", want, flat.String())
		}
	}
	sum := BuildSummary(host)
	for _, m := range sum.Machines {
		if (m.Machine == "n02/rhel9" || m.Machine == "n02/dark") && (m.Censused || len(m.BlindSpots) != 1) {
			t.Errorf("summary row %+v: an agent-info guest is not censused", m)
		}
		if m.Machine == "n02" && len(m.BlindSpots) != 0 {
			t.Errorf("the guests' blind spots must not sit on the host row: %+v", m)
		}
	}

	v := FactViewOf(doc, "")
	if len(v.Levels) != 2 || v.Levels[0].Name != "hosts" || v.Levels[1].Name != "guests" {
		t.Fatalf("levels = %+v", v.Levels)
	}
	if h := v.Levels[0]; h.Read != 1 || h.Unread != 0 {
		t.Errorf("hosts = %+v", h)
	}
	if g := v.Levels[1]; g.Read != 3 || g.Unread != 2 || g.Domains != 5 {
		t.Errorf("guests: read=%d unread=%d domains=%d", g.Read, g.Unread, g.Domains)
	}
	if v.Machines != 6 || v.Read != 4 || v.Unread != 2 {
		t.Errorf("totals: %+v", v)
	}
	// sshd on the host is a host fact over 1; sshd in the guests a guest
	// fact over the 3 that were read.
	if f := findFact(v, "hosts", "port tcp/22 sshd"); f == nil || f.Count != 1 || f.Of != 1 {
		t.Errorf("host sshd = %+v", f)
	}
	if f := findFact(v, "guests", "port tcp/22 sshd"); f == nil || f.Count != 3 || f.Of != 3 || len(f.On)+len(f.Except) != 0 {
		t.Errorf("guest sshd = %+v", f)
	}
	// The unread guests state no fact — the rocky one's os included — but
	// their blind ones, which come first.
	if f := findFact(v, "guests", "machine os=rocky"); f != nil {
		t.Errorf("an unread machine stated a fact: %+v", f)
	}
	g := v.Levels[1].Facts
	if !g[0].Blind || !g[1].Blind || g[2].Blind || strings.Join(g[0].On, " ") != "n02/rhel9" || strings.Join(g[1].On, " ") != "n02/dark" {
		t.Errorf("blind facts first, ties by text: %+v", g[:3])
	}
	// Domain facts count all five domains.
	if f := findFact(v, "guests", "vm agent=ok"); f == nil || f.Count != 3 || f.Of != 5 || strings.Join(f.Except, " ") != "n02/dark n02/rhel9" {
		t.Errorf("vm agent=ok = %+v", f)
	}
	out, _ := factLinesOf(t, v)
	for _, want := range []string{"# hosts: read=1 unread=0\n", "# guests: read=3 unread=2 domains=5\n", "1   blind contents not censused — agent not answering   on: n02/dark\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q\n%s", want, out)
		}
	}
}

// §J in the views: a running container's image on its ctr line, its
// packages as pkg lines of the machine that name the container — and both
// are facts like any other in --by-fact.
func TestContainerOSAndPackagesInTheViews(t *testing.T) {
	guest := func(name string, i int, redisOpenSSL string) protocol.VMInfo {
		vm := censustest.NKGuest(name, i)
		g := vm.Nested
		g.Containers = []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "system", ID: "aaaaaaaaaaaa", Name: "redis", Image: "docker.io/library/redis:7-alpine", State: "running",
				OS:       &protocol.ContainerOS{ID: "alpine", VersionID: "3.20.3", Pkg: "apk"},
				Packages: []protocol.PackageInfo{{Name: "openssl", Version: redisOpenSSL, Manager: "apk", Status: "installed"}}},
			{Runtime: "podman", Scope: "user", Owner: "app", ID: "bbbbbbbbbbbb", Name: "api", Image: "docker.io/library/python:3.12-slim", State: "running",
				OS:       &protocol.ContainerOS{ID: "debian", VersionID: "12", Pkg: "dpkg"},
				Packages: []protocol.PackageInfo{{Name: "openssl", Version: "3.0.15-1~deb12u1", Manager: "dpkg", Status: "installed"}}},
			{Runtime: "podman", Scope: "system", ID: "cccccccccccc", Name: "static", Image: "gcr.io/distroless/static", State: "running",
				OS: &protocol.ContainerOS{ID: "unknown"}, Packages: []protocol.PackageInfo{{Name: "openssl", Status: "unsupported"}}},
			{Runtime: "podman", Scope: "system", ID: "dddddddddddd", Name: "old", Image: "busybox", State: "exited"},
		}
		return vm
	}
	host := &protocol.InventoryInfo{Hostname: "n02", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}}}
	for i := 1; i <= 6; i++ {
		v := "3.3.2-r0"
		if i == 4 {
			v = "3.1.4-r5" // one guest runs an old redis image
		}
		host.VMs = append(host.VMs, guest(fmt.Sprintf("qa-%d", i), i, v))
	}
	protocol.BuildVisibility(host)
	doc := Doc{Single: host, Reach: "nest+agent+pkg=openssl"}

	var buf bytes.Buffer
	WriteFlat(&buf, doc.FlatHdr(""), doc.Entries())
	flat := buf.String()
	for _, want := range []string{
		"n02/qa-1 ctr podman/system redis image=docker.io/library/redis:7-alpine state=running os=alpine-3.20.3 pkg=apk\n",
		"n02/qa-1 ctr podman/user:app api image=docker.io/library/python:3.12-slim state=running os=debian-12 pkg=dpkg\n",
		// No os-release in the image: stated, not omitted.
		"n02/qa-1 ctr podman/system static image=gcr.io/distroless/static state=running os=unknown\n",
		// A stopped container has no process: no os, no claim.
		"n02/qa-1 ctr podman/system old image=busybox state=exited\n",
		// The machine's own package first, then each container's.
		"n02/qa-1 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg\n",
		"n02/qa-1 pkg openssl version=3.3.2-r0 mgr=apk ctr=redis scope=podman/system\n",
		"n02/qa-1 pkg openssl version=3.0.15-1~deb12u1 mgr=dpkg ctr=api scope=podman/user owner=app\n",
		"n02/qa-1 pkg openssl status=unsupported ctr=static scope=podman/system\n",
		"n02/qa-4 pkg openssl version=3.1.4-r5 mgr=apk ctr=redis scope=podman/system\n",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("flat view lacks %q\n%s", want, flat)
		}
	}
	// The round trip, and distinct identities for the four openssl lines of
	// one machine (the diff must never number them #2, #3).
	es, err := ParseFlat(strings.NewReader(flat))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for i, e := range doc.Entries() {
		if es[i].String() != e.String() || es[i].identity() != e.identity() {
			t.Errorf("round trip line %d: %s", i, e)
		}
		if e.Kind == "pkg" && e.Path == "n02/qa-1" {
			if ids[e.identity()] {
				t.Errorf("two pkg lines share the identity %q", e.identity())
			}
			ids[e.identity()] = true
		}
	}
	if len(ids) != 4 {
		t.Errorf("pkg identities on one machine = %d", len(ids))
	}
	// A container's package changing version is ONE changed line.
	later := Doc{Single: func() *protocol.InventoryInfo {
		h := *host
		h.VMs = append([]protocol.VMInfo{}, host.VMs...)
		vm := guest("qa-1", 1, "3.3.3-r0")
		h.VMs[0] = vm
		return &h
	}()}
	d := DiffFlat(doc.Entries(), later.Entries())
	if d.Summary.Changed != 1 || d.Summary.Added+d.Summary.Removed != 0 || d.Changed[0].To["version"] != "3.3.3-r0" || !strings.Contains(d.Changed[0].Key, "ctr=redis") {
		t.Errorf("diff = %+v", d)
	}

	// --by-fact: the image and its openssl are facts; the one old redis is
	// the line an operator reads.
	v := FactViewOf(doc, "")
	for fact, n := range map[string]int{
		"ctr podman/system redis image=docker.io/library/redis:7-alpine state=running os=alpine-3.20.3 pkg=apk": 6,
		"pkg openssl version=3.3.2-r0 mgr=apk ctr=redis scope=podman/system":                                    5,
		"pkg openssl version=3.1.4-r5 mgr=apk ctr=redis scope=podman/system":                                    1,
		"pkg openssl version=3.0.15-1~deb12u1 mgr=dpkg ctr=api scope=podman/user owner=app":                     6,
		"pkg openssl status=unsupported ctr=static scope=podman/system":                                         6,
		"pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg":                                                       6,
		"ctr podman/system static image=gcr.io/distroless/static state=running os=unknown":                      6,
	} {
		f := findFact(v, "guests", fact)
		if f == nil || f.Fact != fact || f.Count != n {
			t.Errorf("fact %q = %+v", fact, f)
		}
	}
	if f := findFact(v, "guests", "pkg openssl version=3.1.4-r5"); f == nil || strings.Join(f.On, " ") != "n02/qa-4" {
		t.Errorf("the old redis image = %+v", f)
	}
	// JSON: under the container.
	b, _ := json.Marshal(host.VMs[0].Nested.Containers[0])
	if !strings.Contains(string(b), `"os":{"id":"alpine","version_id":"3.20.3","pkg":"apk"},"packages":[{"name":"openssl","version":"3.3.2-r0","manager":"apk","status":"installed"}]`) {
		t.Errorf("container JSON = %s", b)
	}
}

// Prefix compression: exact, complete, reversible.
func TestMachineListCompressionRoundTrips(t *testing.T) {
	for _, tt := range []struct {
		in   []string
		want string
	}{
		{[]string{"node02/qa-n02-014", "node02/qa-n02-028", "node03/qa-n03-008", "node03/qa-n03-024", "node03/qa-n03-039"},
			"node02/qa-n02-{014,028} node03/qa-n03-{008,024,039}"},
		// A single name is itself.
		{[]string{"node03/qa-n03-008"}, "node03/qa-n03-008"},
		{[]string{"node02"}, "node02"},
		// No common prefix: nothing is folded.
		{[]string{"alpha", "beta", "gamma"}, "alpha beta gamma"},
		// Hosts that are numbered siblings.
		{[]string{"node02", "node03", "workstation"}, "node{02,03} workstation"},
		// Names with no number fold under their hypervisor.
		{[]string{"node02/cache", "node02/db", "node02/web"}, "node02/{cache,db,web}"},
		// Mixed: numbered and not, two depths, one of a kind left whole.
		{[]string{"node02/db", "node02/k8s-w1", "node02/k8s-w2", "node02/k8s-w2/pod-vm1", "node03/db"},
			"node02/db node02/k8s-w{1,2} node02/k8s-w2/pod-vm1 node03/db"},
		// Different widths of number are different members, never a range.
		{[]string{"h/n1", "h/n10", "h/n2"}, "h/n{1,10,2}"},
		// A name that is all digits under its hypervisor.
		{[]string{"h/100", "h/101"}, "h/{100,101}"},
		// A name a bare token could not carry: quoted, never folded.
		{[]string{"h/a b1", "h/a b2"}, `"h/a b1" "h/a b2"`},
		{[]string{"h/x{1}", "h/x{2}"}, `"h/x{1}" "h/x{2}"`},
		{[]string{"h/a,1", "h/a,2"}, `"h/a,1" "h/a,2"`},
		{nil, ""},
	} {
		got := strings.Join(CompressMachines(tt.in), " ")
		if got != tt.want {
			t.Errorf("compress(%q) = %q, want %q", tt.in, got, tt.want)
		}
		back, err := ExpandMachines(got)
		if err != nil {
			t.Errorf("expand(%q): %v", got, err)
			continue
		}
		a, b := append([]string{}, tt.in...), append([]string{}, back...)
		sort.Strings(a)
		sort.Strings(b)
		if len(a)+len(b) > 0 && !reflect.DeepEqual(a, b) {
			t.Errorf("expand(compress(%q)) = %q", tt.in, back)
		}
		// --full-names: the same machines, one token each.
		full, err := ExpandMachines(machineList(tt.in, FactOpts{FullNames: true}))
		if err != nil || len(tt.in) > 0 && !reflect.DeepEqual(full, tt.in) {
			t.Errorf("full names of %q = %q (%v)", tt.in, full, err)
		}
	}
	// Order within braces is the order given, and an interleaved stem still
	// expands to exactly the same set.
	in := []string{"h/a1", "h/a1b", "h/a2"}
	got := strings.Join(CompressMachines(in), " ")
	back, _ := ExpandMachines(got)
	sort.Strings(back)
	if got != "h/a{1,2} h/a1b" || !reflect.DeepEqual(back, in) {
		t.Errorf("interleaved: %q → %q", got, back)
	}
}

// bigFleet is a 250-guest census with every facet, shaped like a real
// same-image fleet: forty-odd units, a dozen listeners, containers, packages,
// health, kernel errors — and anomalies whose machine lists are long.
func bigFleet() *Fleet {
	f := qaFleet(125)
	units := []string{"cron", "dbus", "systemd-journald", "systemd-logind", "systemd-networkd", "systemd-resolved", "systemd-timesyncd", "systemd-udevd",
		"rsyslog", "ssh", "unattended-upgrades", "polkit", "multipathd", "qemu-guest-agent", "chrony", "containerd", "podman", "snapd", "udisks2",
		"ModemManager", "networkd-dispatcher", "irqbalance", "fwupd", "thermald", "upower", "packagekit", "user@1000", "getty@tty1", "serial-getty@ttyS0",
		"auditd", "apparmor", "ufw", "lvm2-lvmetad", "nfs-client", "rpcbind", "atd", "smartd", "lldpd", "node-exporter-textfile", "vector", "telegraf", "falco"}
	for h, m := range f.Machines {
		m.Health = &protocol.MachineHealth{UptimeS: 64140, Load: []float64{0.49, 0.98, 1.17}, CPUs: 32, PSI: &protocol.PressureTriple{},
			MemAvailKB: 37748736, MemTotalKB: 97517568, StealPct: censustest.F64(0), Flags: []string{}}
		m.GPUs = censustest.HealthFixture().GPUs[:2]
		for i := range m.VMs {
			g := m.VMs[i].Nested
			if g == nil {
				continue
			}
			n := h*125 + i
			g.Health = &protocol.MachineHealth{UptimeS: float64(3600 * (n + 1)), Load: []float64{float64(n%7) / 10, 0.1, 0.05}, CPUs: 2,
				PSI: &protocol.PressureTriple{CPU: float64(n % 3)}, MemAvailKB: uint64(3000000 - 1000*n), MemTotalKB: 4000000, StealPct: censustest.F64(float64(n%4) / 2), Flags: []string{}}
			switch {
			case n%31 == 4:
				g.Health.Flags = []string{"mem-low"}
			case n%53 == 9:
				g.Health.Flags = []string{"steal-high", "psi-cpu"}
			}
			for _, u := range units {
				row := protocol.UnitInfo{Unit: u + ".service", Scope: "system", State: "running", Enabled: "enabled", Desc: "The " + u + " service of the base image"}
				if u == "falco" && n%3 == 0 { // a rollout a third of the way through
					row.Enabled = "disabled"
				}
				g.Units = append(g.Units, row)
			}
			for p, comm := range map[int]string{25: "master", 111: "rpcbind", 323: "chronyd", 2049: "nfsd", 5355: "systemd-resolve", 8125: "telegraf", 9090: "vector", 9273: "telegraf", 10250: "kubelet"} {
				g.Ports = append(g.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: p, Comm: comm, Unit: comm + ".service", User: "root"})
			}
			g.Packages = append(g.Packages,
				protocol.PackageInfo{Name: "libssl3", Version: "3.0.13-0ubuntu3.11", Manager: "dpkg", Status: "installed"},
				protocol.PackageInfo{Name: "curl", Version: "8.5.0-2ubuntu10.6", Manager: "dpkg", Status: "installed"})
			if n%5 < 2 { // two fifths of the fleet are a version behind: a hundred-machine list
				g.Packages[1].Version = "3.0.13-0ubuntu3.9"
			}
			g.Containers = append(g.Containers,
				protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("a%011x", n), Name: "agent", Image: "registry.lab/agent:1.4", State: "running",
					OS:       &protocol.ContainerOS{ID: "alpine", VersionID: "3.20", Pkg: "apk"},
					Packages: []protocol.PackageInfo{{Name: "openssl", Version: "3.3.2-r0", Manager: "apk", Status: "installed"}}},
				protocol.ContainerInfo{Runtime: "podman", Scope: "rootless", Owner: "svc", ID: fmt.Sprintf("b%011x", n), Name: "sidecar", Image: "registry.lab/sidecar:0.9", State: "running"})
			if n%7 == 1 {
				g.Containers[len(g.Containers)-1].State = "exited"
			}
		}
	}
	return f
}

// The size target of --by-fact: the whole fleet census, every facet, in one tool
// result — 20 KB at most — with every anomaly still on its own line and
// every machine of every list still there.
func TestFleetCensusFitsOneToolResult(t *testing.T) {
	doc := Doc{Fleet: bigFleet(), Reach: "nest+agent+health+kernel+pkg=openssl,libssl3,curl+unit=metrics-agent.service"}
	v := FactViewOf(doc, "/home/u/.hauntty/census/x-node02+x-node03/20261201T180000.000Z.flat")
	var def, full, flat bytes.Buffer
	WriteFactView(&def, v, FactOpts{})
	WriteFactView(&full, v, FactOpts{All: true, FullNames: true})
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	t.Logf("250 guests, all facets: flat %d lines / %d KB; by-fact --all --full-names %d lines / %d KB; default %d lines / %d bytes",
		strings.Count(flat.String(), "\n"), flat.Len()/1024, strings.Count(full.String(), "\n"), full.Len()/1024, strings.Count(def.String(), "\n"), def.Len())
	if def.Len() > 20*1000 {
		t.Errorf("the default view is %d bytes, the limit is 20,000:\n%s", def.Len(), def.String())
	}
	if full.Len() < 2*def.Len() {
		t.Errorf("the fixture does not exercise the compaction: full %d bytes, default %d", full.Len(), def.Len())
	}
	// (a list that repeats is written once and labelled; the
	// reading rule — expandFactLabels — gives every line its machines back.)
	out, err := ExpandFactLabels(def.String())
	if err != nil {
		t.Fatal(err)
	}

	// Nothing is lost that an operator acts on: every fact that is not on
	// every machine is in the default view, and its machine list expands to
	// exactly the machines the JSON names.
	lines := map[string]string{} // the fact's text → its list, as printed
	printed := map[string]bool{} // every fact line of the default text
	named := map[string]bool{}   // kind + machine: on an on: list of a line of that kind
	for _, l := range strings.Split(out, "\n") {
		if m := factCountRE.FindStringSubmatch(l); m != nil && !strings.HasPrefix(l, "#") {
			body := m[4]
			for _, sep := range []string{"   on: ", "   except: "} {
				if i := strings.LastIndex(body, sep); i >= 0 {
					body = body[:i]
				}
			}
			printed[body] = true
		}
		for _, sep := range []string{"   on: ", "   except: "} {
			if i := strings.LastIndex(l, sep); i >= 0 {
				head := strings.TrimSpace(l[:i])
				if _, fact, ok := strings.Cut(head, " "); ok {
					lines[strings.TrimSpace(fact)] = l[i+len(sep):]
					if sep == "   on: " {
						ms, _ := ExpandMachines(l[i+len(sep):])
						for _, m := range ms {
							named[factKind(strings.TrimSpace(fact))+" "+m] = true
						}
					}
				}
			}
		}
	}
	checked := 0
	for _, lvl := range v.Levels {
		if lvl.Read+lvl.Unread < factSmallLevel {
			continue
		}
		for _, f := range lvl.Facts {
			want := append(append([]string{}, f.On...), f.Except...)
			if len(want) == 0 {
				continue
			}
			if nullFact(f.f) {
				continue // a zero, "absent", "ok": the level's summary lines count them
			}
			list, ok := lines[f.Fact]
			if !ok && printed[f.Fact] && len(f.Except) > 0 {
				// A majority line with no list: allowed only when every
				// machine it leaves out is named by a line of the same kind.
				for _, m := range f.Except {
					if !named[factKind(f.Fact)+" "+m] {
						t.Errorf("%s: printed with no list, and %s is on no on: list of a %s line", f.Fact, m, factKind(f.Fact))
					}
				}
				checked++
				continue
			}
			if !ok {
				t.Errorf("the default view dropped a fact that is not on every machine: %s", f.Fact)
				continue
			}
			got, err := ExpandMachines(list)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: the list expands to %d machines, the view has %d (%v)", f.Fact, len(got), len(want), err)
			}
			checked++
		}
	}
	if checked < 15 {
		t.Errorf("only %d listed facts were checked", checked)
	}
	// The anomalies are there, by name.
	for _, want := range []string{
		"health flags=mem-low   on: ", "health flags=steal-high   on: ", "port tcp/4444 nc ", "pkg libssl3 version=3.0.13-0ubuntu3.9 mgr=dpkg   on: ",
		"unit system falco.service state=running enabled=disabled ", "blind contents not censused — agent not answering   on: ",
		"n02/qa-n02-{", "n03/qa-n03-{",
	} {
		// (the folded names are in the text as printed; `out` has them written out)
		if !strings.Contains(out, want) && !strings.Contains(def.String(), want) {
			t.Errorf("the default view lacks %q", want)
		}
	}
	// The common facts are capped, and the cap says how to lift it.
	common := 0
	for _, f := range v.Levels[1].Facts {
		if !f.Blind && len(f.On)+len(f.Except) == 0 {
			common++
		}
	}
	if common <= factCommonMax {
		t.Fatalf("the fixture has only %d common facts", common)
	}
	// The facts every machine shares are counted, not listed, and
	// the null ones (kerr=0, flags=ok, an absent unit) are in the summary
	// lines — so the count is of the default text's own facts.
	shared := 0
	for _, f := range v.folded[len(v.folded)-1].Facts {
		if !f.Blind && len(f.On)+len(f.Except) == 0 {
			shared++
		}
	}
	if want := fmt.Sprintf("# common: %d facts on all 244 (--common lists them)\n", shared); !strings.Contains(out, want) || shared < factCommonMax {
		t.Errorf("no common line %q", want)
	}
	for _, gone := range []string{"machine os=ubuntu-24.04\n", "machine kernel=6.8.0-88-generic\n", "health flags=ok", "more common facts"} {
		if strings.Contains(out, gone) {
			t.Errorf("the default view still lists %q", gone)
		}
	}
	if !strings.Contains(out, "\n# health: ") || !strings.Contains(out, " ok; 6 unread\n") {
		t.Errorf("the default view has no health summary:\n%s", out)
	}
	// --common lists them, what a guest IS before what runs on it.
	var withCommon bytes.Buffer
	WriteFactView(&withCommon, v, FactOpts{Common: true})
	for _, want := range []string{"machine os=ubuntu-24.04\n", "machine kernel=6.8.0-88-generic\n", "machine tier=shell-probe\n"} {
		if !strings.Contains(withCommon.String(), want) {
			t.Errorf("--common lacks %q", want)
		}
	}
	// --all prints every one of them and no cap line.
	if strings.Contains(full.String(), "more common facts") || !strings.Contains(full.String(), "unit system lldpd.service state=running enabled=enabled") {
		t.Error("--all must list every common fact")
	}
	// The header: complete=, the saved FLAT file, what was asked.
	hdr, _, _ := strings.Cut(out, "\n")
	for _, want := range []string{"# hauntty census by-fact v2 ", " machines=252 ", " complete=false ", " saved=/home/u/.hauntty/census/x-node02+x-node03/20261201T180000.000Z.flat ", " reach=nest+agent+health+kernel+pkg="} {
		if !strings.Contains(hdr, want) {
			t.Errorf("header lacks %q: %s", want, hdr)
		}
	}
	if err := ValidateCommentLine(hdr); err != nil {
		t.Errorf("header: %v", err)
	}
}

// A level with fewer than three machines has nothing to deduplicate: each
// machine's blind lines, its flagged health / gpu lines and its totals.
func TestSmallLevelIsSummarised(t *testing.T) {
	f := qaFleet(6)
	n02 := f.Machines[0]
	n02.Health = &protocol.MachineHealth{UptimeS: 600, Load: []float64{70, 20, 5}, CPUs: 32, MemAvailKB: 9 << 20, MemTotalKB: 93 << 20, Flags: []string{"load-high"}}
	n02.GPUs = censustest.HealthFixture().GPUs[:2] // one ok, one gpu-capped
	n02.Sources = append(n02.Sources, protocol.SourceInfo{Area: "containers/docker", Source: "cli", Status: "denied", Note: "permission denied on /var/run/docker.sock"})
	n02.Units = []protocol.UnitInfo{{Unit: "libvirtd.service", Scope: "system", State: "running"}, {Unit: "backup.service", Scope: "system", State: "failed"}}
	n02.Containers = []protocol.ContainerInfo{{Runtime: "docker", Scope: "system", Name: "registry", Image: "registry:2", State: "running"}}
	doc := Doc{Fleet: f}
	v := FactViewOf(doc, "/c/x.flat")
	var buf bytes.Buffer
	WriteFactView(&buf, v, FactOpts{})
	out := buf.String()

	hosts, guests, _ := strings.Cut(out[strings.Index(out, "# hosts:"):], "# guests:")
	want := []string{
		"# hosts: read=2 unread=0 — fewer than 3 machines: each one's blind and flagged lines and its totals, not its facts (--all lists them)",
		"n02 blind containers/docker not readable — permission denied on /var/run/docker.sock",
		`n02 health up=10m load=70.00/20.00/5.00 cpus=32 psi=n/a mem_avail=9G/93G flags=load-high`,
		`n02 gpu 0000:41:00.0 "Example GPU 96G" placement=host+mig driver=nvidia util=0% mem=1/96G temp=35C slowdown=95C power=32/300W default=600W fan=n/a pstate=P8 link=1/5x16 reasons=0x400 flags=gpu-capped`,
		"n02 totals vms=6/7 running_ctr=1 ports=7 units=2 failed_units=1 gpus=2 blind=1   rest: grep '^n02 ' /c/x.flat",
		"n03 totals vms=6/7 running_ctr=0 ports=7 units=0 failed_units=0 blind=0   rest: grep '^n03 ' /c/x.flat",
		"",
	}
	if got := strings.Split(hosts, "\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("small level:\n got:\n%s\nwant:\n%s", hosts, strings.Join(want, "\n"))
	}
	// The healthy card (flags=ok) is not listed; the guests' level is facts.
	if strings.Contains(hosts, "0000:01:00.0") || strings.Contains(hosts, "machine os=") {
		t.Errorf("a small level lists more than blind, flagged and totals:\n%s", hosts)
	}
	// (a deduplicated level opens with its own "# guests totals …"
	// sums; the per-machine totals lines, which end in "rest:", are not there.)
	// (The facts every guest shares are counted, not listed.)
	if strings.Contains(guests, "machine os=ubuntu-24.04\n") || !strings.Contains(guests, "\n# common: ") || strings.Contains(guests, "   rest: ") || !strings.Contains(guests, "\n# guests totals running_ctr=12 ") {
		t.Errorf("the guests' level must be facts:\n%s", guests)
	}
	// Every line of a small level is a flat line of the contract.
	for _, l := range strings.Split(strings.TrimSpace(hosts), "\n")[1:] {
		l, _, _ = strings.Cut(l, "   rest: ")
		if strings.Contains(l, " totals ") {
			if err := ValidateCommentLine("# " + strings.SplitN(l, " ", 2)[1]); err != nil {
				t.Errorf("%s: %v", l, err)
			}
			continue
		}
		e, err := parseFlatLine(l)
		if err == nil {
			err = validateEntry(e, true)
		}
		if err != nil {
			t.Errorf("%s: %v", l, err)
		}
	}
	// --all lists the hosts fact by fact.
	buf.Reset()
	WriteFactView(&buf, v, FactOpts{All: true})
	if all := buf.String(); strings.Contains(all, "   rest: ") || strings.Contains(all, "# hosts totals ") || !strings.Contains(all, "2/2 port tcp/* qemu-system-x86 vm=* bind=lo") {
		t.Errorf("--all:\n%s", all)
	}
	// Without a saved file the rest is the flat view.
	buf.Reset()
	WriteFactView(&buf, FactViewOf(doc, ""), FactOpts{})
	if !strings.Contains(buf.String(), "   rest: --flat\n") {
		t.Errorf("no saved file:\n%s", buf.String())
	}
	// An unread machine of a small level is its blind lines, with no totals.
	f = qaFleet(6)
	f.Machines = f.Machines[:1]
	f.Errors = []FleetError{{Target: "x-gone", ErrorCode: "session_not_found", Error: "no such session"}}
	buf.Reset()
	WriteFactView(&buf, FactViewOf(Doc{Fleet: f}, "/c/x.flat"), FactOpts{})
	if out := buf.String(); !strings.Contains(out, "x-gone blind census session_not_found: no such session\n") || strings.Contains(out, "x-gone totals") {
		t.Errorf("unread host:\n%s", out)
	}
	// A census with NO level to deduplicate — one or two machines asked for
	// by fact, or a host and two guests — is listed fact by fact: totals
	// alone would answer nothing.
	buf.Reset()
	WriteFactView(&buf, FactViewOf(Doc{Single: censustest.FlatFixture()}, ""), FactOpts{})
	if out := buf.String(); strings.Contains(out, " totals ") || !strings.Contains(out, " machine ") {
		t.Errorf("a small census by fact:\n%s", out)
	}
	_ = protocol.TierShellProbe
}

// A machine whose part of the census a digest fact is about was not read is
// not on that fact's except: list and not in its denominator — its blind line
// says what was not read. Variants: ports denied, a package not read, a
// fact every KNOWN machine has (named, never folded into "common").
func TestDigestExceptListsLeaveUnreadMachinesOut(t *testing.T) {
	doc := synthDoc(3, false)
	g := doc.Fleet.Machines[0].VMs[1].Nested // hv1/vm-002
	g.Ports, g.Sources = nil, append(g.Sources, protocol.SourceInfo{Area: "ports", Status: "denied"})
	h := doc.Fleet.Machines[1].VMs[0].Nested // hv2/vm-004
	h.Packages = nil
	v := buildFactLevels(doc.Entries(), true)
	var guests FactLevel
	for _, l := range v.Levels {
		if l.Name == "guests" {
			guests = l
		}
	}
	for _, f := range guests.Facts {
		for _, m := range f.Except {
			if strings.HasPrefix(f.Fact, "port ") && m == "hv1/vm-002" {
				t.Errorf("%s: except names hv1/vm-002, whose ports were not read", f.Fact)
			}
			if strings.HasPrefix(f.Fact, "pkg zlib1g") && m == "hv2/vm-004" {
				t.Errorf("%s: except names hv2/vm-004, whose packages were not read", f.Fact)
			}
		}
		if strings.HasPrefix(f.Fact, "port tcp/22 sshd") && f.Of != guests.Read-1 {
			t.Errorf("%s is out of %d, %d machines' ports were read", f.Fact, f.Of, guests.Read-1)
		}
	}
	out := censustest.CaptureStdout(t, func() { WriteFactView(os.Stdout, v, FactOpts{}) })
	censustest.MustContain(t, out, "blind ports")
	censustest.MustNotContain(t, out, "except: hv1/vm-002")
}
