package census

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Derived facts: a published port names its container, and
// every machine that was read has a count line (ADR-0010).

func TestParsePublished(t *testing.T) {
	for in, want := range map[string]publishedPort{
		"0.0.0.0:8080->80/tcp":               {"tcp", 8080, 8080, "0.0.0.0"},
		":::8080->80/tcp":                    {"tcp", 8080, 8080, "::"},
		"[::]:8443->443/tcp":                 {"tcp", 8443, 8443, "::"},
		"127.0.0.1:8000-8010->8000-8010/tcp": {"tcp", 8000, 8010, "127.0.0.1"},
		"5353->53/udp":                       {"udp", 5353, 5353, ""},
		"203.0.113.4:9000->9000/TCP":         {"tcp", 9000, 9000, "203.0.113.4"},
	} {
		got, ok := parsePublished(in)
		if !ok || got != want {
			t.Errorf("parsePublished(%q) = %+v, %v; want %+v", in, got, ok, want)
		}
	}
	// Exposed but not published, and anything that is not a port, is no join.
	for _, in := range []string{"80/tcp", "", "->80/tcp", "0.0.0.0:http->80/tcp", "0.0.0.0:90-80->80/tcp"} {
		if p, ok := parsePublished(in); ok {
			t.Errorf("parsePublished(%q) = %+v, want no published port", in, p)
		}
	}
}

func TestPortNamesItsContainer(t *testing.T) {
	cs := []protocol.ContainerInfo{
		{Runtime: "docker", Scope: "system", Name: "front", Image: "i:1", State: "running", Ports: []string{"0.0.0.0:8080->80/tcp", ":::8080->80/tcp"}},
		{Runtime: "podman", Scope: "system", Name: "edge", Image: "i:2", State: "running", Ports: []string{"0.0.0.0:9000-9002->9000-9002/tcp"}},
		{Runtime: "podman", Scope: "user", Owner: "appsvc", Name: "queue", Image: "i:3", State: "running", Ports: []string{"0.0.0.0:5672->5672/tcp"}},
		{Runtime: "podman", Scope: "user", Owner: "appsvc", Name: "dns", Image: "i:4", State: "running", Ports: []string{"0.0.0.0:5353->53/udp"}},
		{Runtime: "docker", Scope: "system", Name: "stopped", Image: "i:5", State: "exited", Ports: []string{"0.0.0.0:7000->7000/tcp"}},
		{Runtime: "docker", Scope: "system", Name: "local", Image: "i:6", State: "running", Ports: []string{"127.0.0.1:6000->6000/tcp"}},
		{Runtime: "docker", Scope: "system", Name: "exposed", Image: "i:7", State: "running", Ports: []string{"3000/tcp"}},
	}
	ps := []protocol.PortInfo{
		{Proto: "tcp", Addr: "0.0.0.0", Port: 8080, Comm: "docker-proxy", Unit: "docker.service", User: "root"},
		{Proto: "tcp6", Addr: "::", Port: 8080, Comm: "docker-proxy", Unit: "docker.service", User: "root"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 9001, Comm: "conmon", Unit: "edge.service", User: "root"},
		{Proto: "tcp", Addr: "::", Port: 5672, Comm: "rootlessport", Unit: "podman-4242.scope", User: "appsvc"},
		{Proto: "udp", Addr: "0.0.0.0", Port: 5353, Comm: "rootlessport", Unit: "podman-4243.scope", User: "appsvc"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 5353, Comm: "mdnsd", Unit: "mdns.service", User: "root"},     // same number, other protocol
		{Proto: "tcp", Addr: "0.0.0.0", Port: 7000, Comm: "leftover", Unit: "x.service", User: "root"},     // its container is not running
		{Proto: "tcp", Addr: "203.0.113.4", Port: 6000, Comm: "other", Unit: "other.service", User: "ops"}, // published on 127.0.0.1 only
		{Proto: "udp", Addr: "127.0.0.1", Port: 5353, Comm: "stub", Unit: "stub.service", User: "root"},    // published on every address; this one listens on loopback only
		{Proto: "tcp", Addr: "127.0.0.1", Port: 6000, Comm: "docker-proxy", Unit: "docker.service", User: "root"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 3000, Comm: "node", Unit: "app.service", User: "app"}, // exposed, not published
		{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"},
	}
	out := strings.Join(linesOf(oneHost(cs, ps), "hv1", "port"), "\n")
	censustest.MustContain(t, out,
		"hv1 port tcp/8080 docker-proxy addrs=0.0.0.0,[::] unit=docker.service user=root ctr=front\n",
		"hv1 port tcp/9001 conmon addrs=0.0.0.0 unit=edge.service user=root ctr=edge\n", // inside the published range
		"hv1 port tcp/5672 rootlessport addrs=[::] unit=podman-4242.scope user=appsvc ctr=queue owner=appsvc\n",
		"hv1 port udp/5353 rootlessport addrs=0.0.0.0 unit=podman-4243.scope user=appsvc ctr=dns owner=appsvc\n",
		"hv1 port tcp/6000 docker-proxy addrs=127.0.0.1 unit=docker.service user=root ctr=local\n",
	)
	// No match, no field: a listener no container publishes is recognisable
	// by the ABSENCE of ctr=.
	for _, l := range strings.Split(out, "\n") {
		for _, lone := range []string{" tcp/5353 mdnsd ", " tcp/7000 leftover ", " tcp/6000 other ", " udp/5353 stub ", " tcp/3000 node ", " tcp/22 sshd "} {
			if strings.Contains(l, lone) && strings.Contains(l, " ctr=") {
				t.Errorf("a listener no running container publishes was given a container: %s", l)
			}
		}
	}
	// A rootful container's port carries no owner=.
	if strings.Contains(out, "ctr=front owner=") || strings.Contains(out, "ctr=edge owner=") {
		t.Errorf("owner= on a rootful container's port:\n%s", out)
	}
}

// A pod's containers all list the pod's ports: the workload is named, the
// infra container only when it is all there is.
func TestPortOfAPodNamesTheWorkload(t *testing.T) {
	cs := []protocol.ContainerInfo{
		{Runtime: "podman", Scope: "system", Name: "0a1b2c3d4e5f-infra", Image: "localhost/podman-pause:5.0", State: "running", Ports: []string{"0.0.0.0:8443->443/tcp"}},
		{Runtime: "podman", Scope: "system", Name: "api", Image: "i:1", State: "running", Ports: []string{"0.0.0.0:8443->443/tcp"}},
		{Runtime: "podman", Scope: "system", Name: "sidecar", Image: "i:2", State: "running", Ports: []string{"0.0.0.0:8443->443/tcp"}},
		{Runtime: "podman", Scope: "system", Name: "ffff0000aaaa-infra", Image: "localhost/podman-pause:5.0", State: "running", Ports: []string{"0.0.0.0:9443->443/tcp"}},
	}
	ps := []protocol.PortInfo{
		{Proto: "tcp", Addr: "0.0.0.0", Port: 8443, Comm: "conmon", Unit: "pod.service", User: "root"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 9443, Comm: "conmon", Unit: "pod2.service", User: "root"},
	}
	out := strings.Join(linesOf(oneHost(cs, ps), "hv1", "port"), "\n") + "\n"
	censustest.MustContain(t, out, "tcp/8443 conmon addrs=0.0.0.0 unit=pod.service user=root ctr=api,sidecar\n", "tcp/9443 conmon addrs=0.0.0.0 unit=pod2.service user=root ctr=ffff0000aaaa-infra\n")
}

func TestCountLine(t *testing.T) {
	doc := synthDoc(30, true)
	es := doc.Entries()
	// vm-012: i%3, i%4 and i%12 → front + queue + cache + worker.
	if got := linesOf(es, "hv1/vm-012", "count"); len(got) != 1 ||
		got[0] != "hv1/vm-012 count ctr=4 ctr.system=3 ctr.user=1 ctr.k8s=0 port.tcp=5 unit.failed=0 kerr=0 vm=0" {
		t.Errorf("count of a dense guest = %q", got)
	}
	// Zeros are written: vm-001 runs nothing (so none of its containers'
	// restart counts went unread: ctr.restarted=0 too). vm-012's synthetic
	// containers carry no restart count: ctr.restarted is left out above.
	if got := linesOf(es, "hv1/vm-001", "count"); len(got) != 1 ||
		got[0] != "hv1/vm-001 count ctr=0 ctr.system=0 ctr.user=0 ctr.k8s=0 port.tcp=3 unit.failed=0 kerr=0 vm=0 ctr.restarted=0" {
		t.Errorf("count of an empty guest = %q", got)
	}
	// vm-007: a failed unit and kernel errors.
	if got := linesOf(es, "hv1/vm-007", "count"); len(got) != 1 || !strings.Contains(got[0], " unit.failed=1 kerr=4 ") {
		t.Errorf("count of a guest with a failed unit = %q", got)
	}
	// The hypervisor counts its running domains (30 guests; the spare is shut off).
	if got := linesOf(es, "hv1", "count"); len(got) != 1 || !strings.Contains(got[0], " vm=30") {
		t.Errorf("count of a hypervisor = %q", got)
	}
	// THE HONESTY RULE: a machine that was not read has NO count line — a
	// guest whose agent does not answer (vm-009), a target that was lost
	// (hv9). A missing count line is never a zero.
	for _, unread := range []string{"hv1/vm-009", "hv9"} {
		if m := linesOf(es, unread, "machine"); len(m) != 1 || !strings.Contains(m[0], "censused=false") {
			t.Fatalf("%s should be an unread machine: %q", unread, m)
		}
		if got := linesOf(es, unread, "count"); len(got) != 0 {
			t.Errorf("an unread machine was given a count line: %q", got)
		}
	}
	// The count line is the second line of its machine.
	for i, e := range es {
		if e.Kind == "count" && (i == 0 || es[i-1].Kind != "machine" || es[i-1].Path != e.Path) {
			t.Errorf("count line not right after its machine line: %s", e)
		}
	}
	// kerr is written only when --kernel was asked.
	bare := oneHost(nil, nil)
	if got := linesOf(bare, "hv1", "count"); len(got) != 1 || strings.Contains(got[0], "kerr=") {
		t.Errorf("count without --kernel = %q", got)
	}
	// The counts agree with the lines they are computed from, on every machine.
	type tally struct{ ctr, tcp, failed int }
	want := map[string]*tally{}
	seen := map[string]bool{}
	for _, e := range es {
		if want[e.Path] == nil {
			want[e.Path] = &tally{}
		}
		w := want[e.Path]
		switch {
		case e.Kind == "ctr" && e.Field("state") == "running" && e.Field("infra") == "":
			w.ctr++
		case e.Kind == "port" && strings.HasPrefix(e.ID[0], "tcp/") && !seen[e.Path+" "+e.ID[0]]:
			seen[e.Path+" "+e.ID[0]] = true
			w.tcp++
		case e.Kind == "unit" && e.Field("state") == "failed":
			w.failed++
		}
	}
	for _, e := range es {
		if e.Kind != "count" {
			continue
		}
		w := want[e.Path]
		if e.Field("ctr") != strconv.Itoa(w.ctr) || e.Field("port.tcp") != strconv.Itoa(w.tcp) || e.Field("unit.failed") != strconv.Itoa(w.failed) {
			t.Errorf("%s disagrees with its machine's lines (%+v)", e, *w)
		}
	}
}

// In the by-fact view a count field is its own fact, the machines above zero
// are one line, and of two lines that would name the same machines one is
// printed.
func TestCountFacts(t *testing.T) {
	v := FactViewOf(synthDoc(30, false), "")
	var buf bytes.Buffer
	WriteFactView(&buf, v, FactOpts{All: true, FullNames: true})
	out := buf.String()
	out = out[strings.Index(out, "# guests:"):]
	// 60 guests, 2 unread (vm-009, vm-055) → 58 read. ctr: multiples of 3 or 4.
	for _, want := range []string{"29/58 count ctr=0 ", "29/58 count ctr>0 ", "24/58 count ctr=1 ", " 5/58 count ctr=4 ",
		"19/58 count ctr.system>0 ", "15/58 count ctr.user>0 ", " 3/58 count unit.failed=1 ", "58/58 count vm=0\n", "58/58 count ctr.k8s=0\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("by-fact lacks %q:\n%s", want, out)
		}
	}
	censustest.MustNotContain(t, out,
		"count unit.failed>0", // every machine with a failed unit has exactly one: "=1" names them
		"count unit.failed=0", // most machines are at zero: it would repeat that list behind except:
		"count ctr.user=0", "count ctr.system=0",
		"count ctr.system=1",            // a scope's split is "has any", the exact number is ctr's
		"count kerr", "count port.tcp=") // the machine line's kerr states it; a port count is not a fact
	// When most machines are ABOVE zero, the few at zero are the line.
	dense := synthDoc(30, false)
	for _, hv := range dense.Fleet.Machines {
		for i := range hv.VMs {
			if g := hv.VMs[i].Nested; g != nil && i%10 != 0 {
				g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "base", Image: "registry.test/base:1", State: "running"})
			}
		}
	}
	denseOut := byFactText(dense, FactOpts{FullNames: true})
	// (The default text lists no zero — so the machines above
	// zero keep their line, and its except: names the few that are not.)
	censustest.MustContain(t, denseOut, "54/58 count ctr>0   except: hv1/vm-001 hv1/vm-011 hv2/vm-031 hv2/vm-041\n", "# ctr: 54 of 58 machines run containers; 4 none; 2 unread\n")
	censustest.MustNotContain(t, denseOut, "count ctr=0")
	denseAll := byFactText(dense, FactOpts{All: true, FullNames: true})
	censustest.MustContain(t, denseAll, " 4/58 count ctr=0   on: hv1/vm-001 hv1/vm-011 hv2/vm-031 hv2/vm-041\n")
	censustest.MustNotContain(t, denseAll, "count ctr>0")
	// The >0 line is the union of the exact lines above zero.
	positive := findFact(v, "guests", "count ctr>0")
	union := map[string]bool{}
	for _, l := range v.Levels[1].Facts {
		if strings.HasPrefix(l.Fact, "count ctr=") && l.Fact != "count ctr=0" {
			ms := l.On
			if len(ms) == 0 {
				t.Fatalf("an exact count above zero on a majority: %+v", l)
			}
			for _, m := range ms {
				union[m] = true
			}
		}
	}
	if positive == nil || positive.Count != len(union) {
		t.Fatalf("count ctr>0 = %+v, the exact lines name %d machines", positive, len(union))
	}
	// An unread machine is in no count fact.
	for _, l := range v.Levels[1].Facts {
		if !strings.HasPrefix(l.Fact, "count ") {
			continue
		}
		for _, m := range append(append([]string{}, l.On...), l.Except...) {
			if m == "hv1/vm-009" || m == "hv2/vm-055" {
				t.Errorf("an unread machine is counted in %q", l.Fact)
			}
		}
		if l.Of != 58 {
			t.Errorf("%q is out of %d machines, 58 were read", l.Fact, l.Of)
		}
	}
}

// --diff never reports a derived fact: the line it follows from is the
// change. And a census saved without derived facts diffs clean against
// itself rendered by this build.
func TestDiffIgnoresDerivedFacts(t *testing.T) {
	before := synthDoc(12, false)
	after := synthDoc(12, false)
	// One container goes away on vm-003; its published listener with it.
	g := after.Fleet.Machines[0].VMs[2].Nested
	g.Containers = nil
	g.Ports = g.Ports[:len(g.Ports)-1]
	d := DiffFlat(before.Entries(), after.Entries())
	if d.Summary.Removed != 2 || d.Summary.Added != 0 || d.Summary.Changed != 0 {
		var buf bytes.Buffer
		WriteDiffText(&buf, d, DiffTextOpts{})
		t.Fatalf("one container and its listener gone must be two removals, no count line:\n%s", buf.String())
	}
	for _, l := range d.Removed {
		if strings.Contains(l, " count ") {
			t.Errorf("a count line in the diff: %s", l)
		}
	}
	// A flat file saved without derived facts: no count lines, no ctr= on
	// ports.
	var old []FlatEntry
	for _, e := range before.Entries() {
		if e.Kind == "count" {
			continue
		}
		var fs []FlatField
		for _, f := range e.Fields {
			if e.Kind == "port" && (f.K == "ctr" || f.K == "owner") {
				continue
			}
			fs = append(fs, f)
		}
		e.Fields = fs
		old = append(old, e)
	}
	if d := DiffFlat(old, before.Entries()); d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
		var buf bytes.Buffer
		WriteDiffText(&buf, d, DiffTextOpts{})
		t.Errorf("a flat file without derived facts does not diff clean against this build's rendering:\n%s", buf.String())
	}
	// And it gains its derived facts when it is read back on its own.
	derived := withDerived(old)
	if got, want := linesOf(derived, "hv1/vm-012", ""), linesOf(before.Entries(), "hv1/vm-012", ""); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("withDerived over an old flat file:\n got %q\nwant %q", got, want)
	}
	if again := withDerived(derived); len(again) != len(derived) {
		t.Errorf("withDerived is not idempotent: %d → %d lines", len(derived), len(again))
	}
}

// ctr.restarted: what one look shows of a crash loop — containers, any
// state, with a restart count above zero or restarting now. Written only
// where every container's count was read; never a zero for what was not.
func TestCountRestarted(t *testing.T) {
	n := func(i int) *int { return &i }
	cs := []protocol.ContainerInfo{
		{Runtime: "podman", Scope: "system", Name: "loop", Image: "i:1", State: "running", Restarts: n(673), RestartPolicy: "always"},
		{Runtime: "docker", Scope: "system", Name: "backoff", Image: "i:1", State: "restarting", Restarts: n(0), RestartPolicy: "always", ExitCode: n(3)},
		{Runtime: "podman", Scope: "system", Name: "gaveup", Image: "i:1", State: "exited", Restarts: n(2), RestartPolicy: "on-failure", ExitCode: n(7)},
		{Runtime: "podman", Scope: "system", Name: "oneshot", Image: "i:1", State: "exited", Restarts: n(0), RestartPolicy: "no", ExitCode: n(1)},
		{Runtime: "podman", Scope: "system", Name: "ffff0000aaaa-infra", Image: "localhost/podman-pause:5.0", State: "running", Restarts: n(9), RestartPolicy: "no"},
	}
	count := func(cs []protocol.ContainerInfo, srcs ...protocol.SourceInfo) string {
		inv := &protocol.InventoryInfo{Hostname: "hv1", Sources: append([]protocol.SourceInfo{{Area: "units", Status: "ok"}}, srcs...), Containers: cs}
		protocol.BuildVisibility(inv)
		got := linesOf(Doc{Single: inv}.Entries(), "hv1", "count")
		if len(got) != 1 {
			t.Fatalf("count lines = %q", got)
		}
		return got[0]
	}
	if got := count(cs); !strings.HasSuffix(got, " ctr.restarted=3") {
		t.Errorf("count = %q, want 3 (loop, backoff, gaveup; the pod infra is no workload)", got)
	}
	// One container whose count was not read: the number is not known.
	unread := append(append([]protocol.ContainerInfo{}, cs...), protocol.ContainerInfo{Runtime: "podman", Scope: "user", Owner: "ops", Name: "fromstore", Image: "i:1", State: "stopped"})
	if got := count(unread); strings.Contains(got, "ctr.restarted") || !strings.Contains(got, " ctr=") {
		t.Errorf("count = %q: ctr.restarted is left out, ctr= stays", got)
	}
	// A blind line over the facet: the same.
	if got := count(cs, protocol.SourceInfo{Area: protocol.ContainerStateArea, Status: "error", Note: "podman-system: 5 of 5 containers not inspected"}); strings.Contains(got, "ctr.restarted") || !strings.Contains(got, " ctr=") {
		t.Errorf("count = %q", got)
	}
}
