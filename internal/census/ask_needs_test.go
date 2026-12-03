package census

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A machine is "not read" for a question only when a fact the question
// needs was not read on it. A blind line over a facet of a part (the OS of
// its containers, the packages inside them) does not hide the part's own
// lines (the containers), and a blind line over a part hides every facet
// read through it.

// needsDoc is synthDoc(12) with four kinds of partial reads:
//
//	vm-004, vm-012  containers/os detected: the containers are listed, their OS was not read
//	vm-003          packages/containers unsupported: the containers' packages were not looked up
//	vm-001          containers/podman-system denied: the container list itself was not read
func needsDoc(t *testing.T) Doc {
	t.Helper()
	doc := synthDoc(12, false)
	hv1 := doc.Fleet.Machines[0]
	guest := func(n int) *protocol.InventoryInfo {
		g := hv1.VMs[n-1].Nested
		if g == nil {
			t.Fatalf("vm-%03d is not read in the fixture", n)
		}
		return g
	}
	for _, n := range []int{4, 12} {
		g := guest(n)
		g.Sources = append(g.Sources, protocol.SourceInfo{Area: "containers/os", Source: "procfs", Status: "detected",
			Note: "no process found in the cgroup of 1 running container(s), so their OS and packages were not read"})
	}
	g3 := guest(3)
	g3.Sources = append(g3.Sources, protocol.SourceInfo{Area: "packages/containers", Source: "procfs", Status: "unsupported",
		Note: "1 container(s) whose package database is not plain text (rpm)"})
	g1 := guest(1)
	g1.Containers = nil
	g1.Sources = append(g1.Sources, protocol.SourceInfo{Area: "containers/podman-system", Source: "api", Status: "denied", Note: "permission denied"})
	for _, n := range []int{1, 3, 4, 12} {
		protocol.BuildVisibility(guest(n))
	}
	protocol.BuildVisibility(hv1)
	return doc
}

// notReadText is an answer's not-read parts, area:machines, sorted by area.
func notReadText(a AskAnswer) string {
	var out []string
	for _, n := range a.NotRead {
		out = append(out, n.Area+":"+strings.Join(n.Machines, ","))
	}
	return strings.Join(out, " ")
}

func TestAskNotReadOnlyForWhatTheQuestionNeeds(t *testing.T) {
	doc := needsDoc(t)
	es := doc.Entries()
	for _, e := range es {
		if e.Path == "hv1/vm-012" && e.Kind == "count" && e.Field("ctr") != "4" {
			t.Errorf("vm-012 runs 4 listed containers whose OS was not read; its count line is %s", e)
		}
	}
	for query, want := range map[string]string{
		// The container rows are read: only the denied list is unknown.
		"count ctr>=3":       "containers:hv1/vm-001",
		"not ctr front":      "containers:hv1/vm-001",
		"ctr state!=running": "containers:hv1/vm-001",
		"ctr by image":       "containers:hv1/vm-001",
		// A question about the containers' OS needs it, and the list it is
		// read through.
		"ctr os=*":   "containers:hv1/vm-001 containers/os:hv1/vm-004,hv1/vm-012",
		"ctr by pkg": "containers:hv1/vm-001",
		// The machine's own packages are read everywhere; the packages
		// inside its containers are not, where their OS or their package
		// database could not be read, or the containers were not listed.
		"pkg zlib1g ctr=":   "",
		"pkg zlib1g ctr=*":  "packages/containers:hv1/vm-001,hv1/vm-003,hv1/vm-004,hv1/vm-012",
		"pkg zlib1g mgr=nx": "packages/containers:hv1/vm-001,hv1/vm-003,hv1/vm-004,hv1/vm-012",
	} {
		a := answerOf(t, doc, query)
		if got := notReadText(a); got != want {
			t.Errorf("%s: not read = %q, want %q", query, got, want)
		}
	}
	a := answerOf(t, doc, "count ctr>=3")
	if !contains(matchedOf(a), "hv1/vm-012") {
		t.Errorf("count ctr>=3 leaves out vm-012, which lists 4 running containers: %v", matchedOf(a))
	}
	if a := answerOf(t, doc, "not ctr front"); !contains(a.Answers[0].Machines, "hv1/vm-004") {
		t.Errorf("not ctr front: vm-004 lists its containers and none is front, yet it is not in %v", a.Answers[0].Machines)
	}

	// The digest's level totals count only the denied list as not read.
	fv := FactViewOf(doc, "")
	var text strings.Builder
	WriteFactView(&text, fv, FactOpts{})
	censustest.MustContain(t, text.String(), " not_read=containers:1\n", "1 not read (containers)")
	// The class table puts vm-012's containers in a class, not in (not read).
	cv, err := BuildClassView(es, ClassOpts{Level: "guests"})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range cv.Kinds["ctr"] {
		if contains(d.Values, classNotRead) && contains(d.machines, "hv1/vm-012") {
			t.Error("the class table says vm-012's containers were not read")
		}
	}
}

// A diff compares the container lines of a machine whose containers' OS
// became unreadable: a container that went away is removed, and only the
// OS fields that are no longer read are left out of the comparison.
func TestDiffComparesContainersWhoseOSWasNotRead(t *testing.T) {
	before := synthDoc(12, false)
	g := before.Fleet.Machines[0].VMs[11].Nested // vm-012
	for i := range g.Containers {
		g.Containers[i].OS = &protocol.ContainerOS{ID: "alpine", VersionID: "3.20", Pkg: "apk"}
	}
	old := before.Entries()

	after := synthDoc(12, false)
	g = after.Fleet.Machines[0].VMs[11].Nested
	g.Containers = g.Containers[:len(g.Containers)-1] // worker went away
	g.Sources = append(g.Sources, protocol.SourceInfo{Area: "containers/os", Source: "procfs", Status: "detected", Note: "no process found"})
	protocol.BuildVisibility(g)
	protocol.BuildVisibility(after.Fleet.Machines[0])

	d := DiffFlat(old, after.Entries())
	removed := strings.Join(d.Removed, "\n")
	if !strings.Contains(removed, "hv1/vm-012 ctr docker/system worker") {
		t.Errorf("the container that went away is not removed: removed %q, readability %+v", removed, d.Readability)
	}
	for _, c := range d.Changed {
		if _, ok := c.From["os"]; ok {
			t.Errorf("an OS that was not read now is a change: %+v", c)
		}
	}
}
