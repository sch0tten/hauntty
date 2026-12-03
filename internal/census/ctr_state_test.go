package census

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The containers/state facet as a reader asks it: crash-looping versus
// exited, which container holds an address, what is published on every
// address, and a restart count that grew between two looks.

func ip(i int) *int { return &i }

// stateHost is a hypervisor whose guests run what an audit asks about:
//
//	vm-001  a cache published on every address, a database on loopback
//	vm-002  podman restarting a container without backoff (a large count,
//	        seen running), a one-shot that failed, one never started
//	vm-003  docker backing off (restarting, exit 3), a database
//	        published on every IPv6 address only, one on two networks
//	vm-004  rootless rows read from a store on disk: no state facet
func stateHost(loop int) *protocol.InventoryInfo {
	guest := func(name string, cs ...protocol.ContainerInfo) protocol.VMInfo {
		return protocol.VMInfo{Name: name, State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}, NestedVia: "guest-agent",
			Nested: &protocol.InventoryInfo{Hostname: name, Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
				Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/podman-system", Status: "ok"}}, Containers: cs}}
	}
	nets := func(pairs ...string) []protocol.ContainerNet {
		var out []protocol.ContainerNet
		for i := 0; i+1 < len(pairs); i += 2 {
			out = append(out, protocol.ContainerNet{Name: pairs[i], IP: pairs[i+1]})
		}
		return out
	}
	inv := &protocol.InventoryInfo{Hostname: "hv1", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"}, Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	inv.VMs = []protocol.VMInfo{
		guest("vm-001",
			protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "cache", Image: "docker.io/library/redis:7", State: "running",
				Ports: []string{"0.0.0.0:6379->6379/tcp"}, Restarts: ip(0), RestartPolicy: "always", Networks: nets("podman", "192.0.2.14")},
			protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "db", Image: "docker.io/library/postgres:16", State: "running",
				Ports: []string{"127.0.0.1:5432->5432/tcp"}, Restarts: ip(0), RestartPolicy: "unless-stopped", Networks: nets("podman", "198.51.100.10")}),
		guest("vm-002",
			protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "crashy", Image: "example/worker:1", State: "running",
				Restarts: ip(loop), RestartPolicy: "always", Networks: nets("podman", "198.51.100.11")},
			protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "oneshot", Image: "example/job:1", State: "exited",
				Restarts: ip(0), RestartPolicy: "no", ExitCode: ip(1), Networks: nets("podman", "")},
			protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "neverstarted", Image: "example/job:1", State: "created",
				Restarts: ip(0), RestartPolicy: "no", Networks: nets("podman", "")}),
		guest("vm-003",
			protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "backoff", Image: "example/worker:1", State: "restarting",
				Restarts: ip(20), RestartPolicy: "always", ExitCode: ip(3), Networks: nets("bridge", "")},
			protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "mongo", Image: "docker.io/library/mongo:7", State: "running",
				Ports: []string{":::27017->27017/tcp"}, Restarts: ip(0), RestartPolicy: "always", Networks: nets("bridge", "198.51.100.12")},
			protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "gaveup", Image: "example/worker:1", State: "exited",
				Restarts: ip(2), RestartPolicy: "on-failure", ExitCode: ip(7), Networks: nets("bridge", "")},
			protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "multi", Image: "example/api:1", State: "running",
				Restarts: ip(0), RestartPolicy: "no", Networks: nets("backnet", "198.51.100.13", "frontnet", "192.0.2.19")}),
		guest("vm-004",
			protocol.ContainerInfo{Runtime: "podman", Scope: "user", Owner: "ops", Name: "fromstore", Image: "docker.io/library/redis:7", State: "stopped"}),
	}
	protocol.BuildVisibility(inv)
	return inv
}

func stateDoc(loop int) Doc { return Doc{Single: stateHost(loop), Reach: "nest+agent"} }

// answerFacts is each answer line's fact and machines, one string per line.
func answerFacts(a AskAnswer) []string {
	var out []string
	for _, l := range a.Answers {
		out = append(out, l.Fact+"   on: "+strings.Join(l.Machines, " "))
	}
	return out
}

func notRead(a AskAnswer) map[string][]string {
	m := map[string][]string{}
	for _, n := range a.NotRead {
		m[n.Area] = n.Machines
	}
	return m
}

func TestCtrStateQueries(t *testing.T) {
	doc := stateDoc(673)
	res, text := askOne(t, doc, "guests",
		"ctr restarts>0",
		"ctr restart=always by name",
		"ctr state!=running exit!=0",
		"count ctr.restarted>0",
		"ctr ip=192.0.2.14",
		"ctr exit>0",
	)
	t.Log("\n" + text)
	a := res.Asks
	// Every question about the state facet names the machine whose rows
	// carry none of it (read from a store): never "none" there.
	for i, q := range a {
		if q.Error != "" {
			t.Fatalf("%s: %s", q.Query, q.Error)
		}
		if got := notRead(q)[protocol.ContainerStateArea]; !reflect.DeepEqual(got, []string{"hv1/vm-004"}) {
			t.Errorf("[a%d] %s: not read (containers/state) = %v", i+1, q.Query, got)
		}
	}
	if got := matchedOf(a[0]); !reflect.DeepEqual(got, []string{"hv1/vm-002", "hv1/vm-003"}) {
		t.Errorf("ctr restarts>0 = %v", got)
	}
	by := map[string][]string{}
	for _, l := range a[1].Answers {
		name, _, _ := strings.Cut(strings.TrimPrefix(l.Fact, "ctr name="), " ")
		by[name] = l.Machines
	}
	if !reflect.DeepEqual(by, map[string][]string{"backoff": {"hv1/vm-003"}, "cache": {"hv1/vm-001"}, "crashy": {"hv1/vm-002"}, "mongo": {"hv1/vm-003"}}) {
		t.Errorf("ctr restart=always by name = %v", answerFacts(a[1]))
	}
	// Not running and failed: the one-shot, the backoff, the one that gave
	// up — not the one that never ran (it has no exit status: a number
	// compared with != needs one), and not the rows read from a store
	// (their machine is named as not read).
	failed := strings.Join(answerFacts(a[2]), "\n")
	if got := matchedOf(a[2]); !reflect.DeepEqual(got, []string{"hv1/vm-002", "hv1/vm-003"}) ||
		!strings.Contains(failed, " oneshot ") || !strings.Contains(failed, " backoff ") || !strings.Contains(failed, " gaveup ") ||
		strings.Contains(failed, "neverstarted") || strings.Contains(failed, "fromstore") {
		t.Errorf("ctr state!=running exit!=0 = %v:\n%s", got, failed)
	}
	if got := matchedOf(a[3]); !reflect.DeepEqual(got, []string{"hv1/vm-002", "hv1/vm-003"}) {
		t.Errorf("count ctr.restarted>0 = %v", got)
	}
	if got := matchedOf(a[4]); !reflect.DeepEqual(got, []string{"hv1/vm-001"}) {
		t.Errorf("ctr ip=192.0.2.14 = %v", got)
	}
	exitFacts := strings.Join(answerFacts(a[5]), "\n")
	for _, want := range []string{"oneshot", "backoff", "gaveup"} {
		if !strings.Contains(exitFacts, " "+want+" ") {
			t.Errorf("ctr exit>0 lacks %s:\n%s", want, exitFacts)
		}
	}
	if strings.Contains(exitFacts, "neverstarted") {
		t.Errorf("a container that never ran has no exit status:\n%s", exitFacts)
	}
	// The count line: written where every row's count was read.
	es := doc.Entries()
	for m, want := range map[string]string{"hv1/vm-001": "ctr.restarted=0", "hv1/vm-002": "ctr.restarted=1", "hv1/vm-003": "ctr.restarted=2", "hv1/vm-004": ""} {
		got := linesOf(es, m, "count")
		if len(got) != 1 || want != "" && !strings.HasSuffix(got[0], " "+want) || want == "" && strings.Contains(got[0], "ctr.restarted") {
			t.Errorf("%s count = %q, want %q", m, got, want)
		}
	}
}

// Caches and databases published on any address: one call, one question
// per image family; bind= reads the host address of every published port,
// IPv6 included, the way a port line's bind reads its listener's.
func TestCachesAndDatabasesPublishedOnAnyAddress(t *testing.T) {
	res, text := askOne(t, stateDoc(673), "guests",
		"ctr image=*redis* bind=any",
		"ctr image=*postgres* bind=any",
		"ctr image=*mongo* bind=any",
		"ctr image=*postgres* bind=*",
	)
	t.Log("\n" + text)
	want := [][]string{{"hv1/vm-001"}, {}, {"hv1/vm-003"}, {"hv1/vm-001"}}
	for i, a := range res.Asks {
		if got := append([]string{}, matchedOf(a)...); !reflect.DeepEqual(got, want[i]) {
			t.Errorf("%s = %v, want %v", a.Query, got, want[i])
		}
	}
	// bind is a question's key: never written on a flat line.
	for _, e := range stateDoc(673).Entries() {
		if e.Kind == "ctr" && e.Field("bind") != "" {
			t.Errorf("a ctr line carries bind=: %s", e)
		}
	}
	for ports, want := range map[string]string{
		"0.0.0.0:6379->6379/tcp":                           "any",
		":::27017->27017/tcp":                              "any",
		"[::]:6379->6379/tcp,0.0.0.0:6379->6379/tcp":       "any",
		"127.0.0.1:5432->5432/tcp":                         "lo",
		"198.51.100.7:8080->80/tcp,127.0.0.1:9090->90/tcp": "addr,lo",
		"8080->80/tcp":                                     "any",
		"80/tcp":                                           "",
		"":                                                 "",
	} {
		if got := publishedBind(ports); got != want {
			t.Errorf("publishedBind(%q) = %q, want %q", ports, got, want)
		}
	}
}

// Two looks: a count that grew is one changed line per container; the
// same count is no line; an address that moved is drift (--volatile).
func TestChangedShowsARestartCountThatGrew(t *testing.T) {
	before, after := stateHost(673), stateHost(802)
	after.VMs[2].Nested.Containers[0].Restarts = ip(24)                // backoff: 20 → 24
	after.VMs[0].Nested.Containers[0].Networks[0].IP = "198.51.100.99" // cache got another address
	d := DiffFlat(Doc{Single: before}.Entries(), Doc{Single: after}.Entries())
	flat, _ := diffTexts(d)
	t.Log("\n" + flat)
	var changed []string
	for _, l := range strings.Split(flat, "\n") {
		if strings.HasPrefix(l, "~ ") {
			changed = append(changed, l)
		}
	}
	if len(changed) != 2 || !strings.HasPrefix(changed[0], "~ hv1/vm-002 ctr podman/system crashy ") || !strings.HasSuffix(changed[0], " => restarts: 673 → 802") ||
		!strings.HasPrefix(changed[1], "~ hv1/vm-003 ctr docker/system backoff ") || !strings.HasSuffix(changed[1], " => restarts: 20 → 24") {
		t.Errorf("changed lines = %q", changed)
	}
	censustest.MustContain(t, flat, "# 1 change(s) of fields that move by themselves are not shown (ctr ip)")
	if d.Summary.Changed != 2 || d.Summary.VolatileSkipped != 1 {
		t.Errorf("summary = %+v (two counts grew; the moved address is drift)", d.Summary)
	}
	// A baseline without the facet (a census older than it, a store read):
	// its first appearance is not a change of every container.
	old := stateHost(673)
	for i := range old.VMs {
		for j := range old.VMs[i].Nested.Containers {
			c := &old.VMs[i].Nested.Containers[j]
			c.Restarts, c.RestartPolicy, c.ExitCode, c.Networks = nil, "", nil, nil
		}
	}
	if d := DiffFlat(Doc{Single: old}.Entries(), Doc{Single: stateHost(673)}.Entries()); d.Summary.Changed != 0 {
		t.Errorf("the facet's first appearance reported as %d change(s): %+v", d.Summary.Changed, d.Changed)
	}
}
