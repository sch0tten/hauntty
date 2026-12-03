package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A census saved without machine facts still loads — its .flat parses, its
// JSON renders byte-identically — and the first --diff against it after
// upgrading reports only what changed in the ESTATE, not the fields the
// machine facts added to every line.
func TestSavedCensusWithoutMachineFactsStillLoadsAndDiffsClean(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("..", "census", "testdata", "census_flat_v1.golden"))
	if err != nil {
		t.Fatal(err)
	}
	old, err := census.ParseFlat(bytes.NewReader(golden))
	if err != nil {
		t.Fatalf("a .flat without machine facts no longer parses: %v", err)
	}
	if len(old) == 0 || !strings.Contains(string(golden), "reach=nest+agent") {
		t.Fatalf("golden is not the flat file without machine facts")
	}

	// The JSON of the same census (no machine-fact field in it), loaded from
	// disk as --from / --diff load it.
	dir := t.TempDir()
	plain := censustest.FlatFixture()
	census.StampOwnRootless(plain, "ops")
	js, _ := json.Marshal(plain)
	for _, k := range []string{`"os":`, `"vm_match":`, `"user":`, `"enabled":`, `"cur_mib":`, `"guest_parallel":`, `"packages":`, `"kernel":`, `"nested_tier":`} {
		if strings.Contains(string(js), k) {
			t.Fatalf("the fixture without machine facts carries the field %s", k)
		}
	}
	base := filepath.Join(dir, "20261201T100000.000Z")
	if err := os.WriteFile(base+".json", js, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".flat", golden, 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := loadCensusDoc(base + ".flat")
	if err != nil || doc.Single == nil || doc.Reach != "nest+agent" {
		t.Fatalf("load: %+v, %v", doc, err)
	}
	var buf bytes.Buffer
	census.WriteFlat(&buf, doc.FlatHdr("/home/u/.hauntty/census/x/20261201T100000.000Z.flat"), doc.Entries())
	if buf.String() != string(golden) {
		t.Errorf("a census without machine facts renders differently:\n--- got\n%s--- want\n%s", buf.String(), golden)
	}
	// reach= of an unfiltered, facet-less census is what it always was.
	if got := reachWithAsk(census.Reach(true, true, 1, false), censusAsk{}); got != "nest+agent" {
		t.Errorf("reach = %q: baselines without a filter or facets would no longer match", got)
	}

	// The same estate, censused with machine facts: new fields on every
	// machine, port and unit line — and ONE real change (redis stopped).
	now := censustest.FacetFixture()
	census.StampOwnRootless(now, "ops")
	now.VMMatch, now.VMsFiltered, now.Kernel, now.Packages = nil, 0, nil, nil
	now.Units = now.Units[:2]
	now.Containers[0].State = "exited"
	baseline, _, err := loadBaseline(base + ".flat")
	if err != nil {
		t.Fatal(err)
	}
	d := census.DiffFlat(baseline, (census.Doc{Single: now}).Entries())
	if d.Summary.Added != 0 || d.Summary.Removed != 0 || d.Summary.Changed != 1 {
		var buf bytes.Buffer
		census.WriteDiffText(&buf, d, census.DiffTextOpts{})
		t.Fatalf("the first diff after upgrading must show only the estate's change:\n%s", buf.String())
	}
	if c := d.Changed[0]; c.From["state"] != "running" || c.To["state"] != "exited" || len(c.From) != 1 {
		t.Errorf("change = %+v", c)
	}
	if !strings.Contains(d.Note, "saved without machine facts on 2 machine(s)") {
		t.Errorf("the diff must say what it did not compare: %q", d.Note)
	}
	// Between two censuses with machine facts those fields ARE compared.
	later := censustest.FacetFixture()
	census.StampOwnRootless(later, "ops")
	later.Ports[0].User = "nobody"
	later.Units[0].Enabled = "disabled"
	first := censustest.FacetFixture()
	census.StampOwnRootless(first, "ops")
	d = census.DiffFlat((census.Doc{Single: first}).Entries(), (census.Doc{Single: later}).Entries())
	if d.Summary.Changed != 2 || d.Note != "" {
		t.Errorf("machine facts on both sides: %+v", d.Summary)
	}
}

// reach= carries the filter and the facets, so --diff only compares like
// with like.
func TestReachNamesFilterAndFacets(t *testing.T) {
	useStateDir(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	scopedAsk := censusAsk{Scope: guestScope{Globs: []string{"qa-*"}}, Kernel: true, Pkgs: []string{"openssl"}, Units: []string{"metrics-agent.service"}}
	scoped := reachWithAsk("nest+agent", scopedAsk)
	if scoped != "nest+agent+match=qa-*+kernel+pkg=openssl+unit=metrics-agent.service" {
		t.Fatalf("reach = %q", scoped)
	}
	if strings.ContainsAny(scoped, " \t") {
		t.Fatal("reach must be one header token")
	}
	pScoped, err := saveCensus("x", census.Doc{Single: censustest.FacetFixture(), Reach: scoped}, t0)
	if err != nil {
		t.Fatal(err)
	}
	saveCensus("x", census.Doc{Single: censustest.FlatFixture(), Reach: "nest+agent"}, t0.Add(time.Minute)) // newer, unscoped
	if got := flatHeaderField(pScoped, "reach"); got != scoped {
		t.Errorf("saved header reach = %q", got)
	}
	if got, _ := latestCensus("x", scoped); got != strings.TrimSuffix(pScoped, ".flat")+".json" {
		t.Errorf("a scoped --diff must pick the scoped baseline, got %s", got)
	}
	// A different filter is a different reach: no baseline, the other named.
	other := reachWithAsk("nest+agent", censusAsk{Scope: guestScope{Globs: []string{"web-*"}}})
	if got, alt := latestCensus("x", other); got != "" || alt == "" {
		t.Errorf("different filter: got %q, other %q", got, alt)
	}
	// The saved JSON carries what the header states.
	doc, err := loadCensusDoc(pScoped)
	if err != nil || doc.Single.VMsFiltered != 7 || doc.Single.GuestParallel != 32 || doc.Reach != scoped {
		t.Errorf("reloaded: %+v %v", doc.Reach, err)
	}
}

func TestCensusLabel(t *testing.T) {
	for in, want := range map[string]string{
		"X-node03+X-node02": "x-node02+x-node03",
		"../etc":            "-etc",
		"..":                "census",
		"a b/c":             "a-b-c",
		"dev.client_1":      "dev.client_1",
		"":                  "census",
		"Übung":             "-bung",
		"aaaa1111+bbbb22":   "aaaa1111+bbbb22",
	} {
		refs := strings.Split(in, "+")
		if got := censusLabel(refs); got != want {
			t.Errorf("censusLabel(%q) = %q, want %q", in, got, want)
		}
	}
	if censusLabel([]string{"b", "a"}) != censusLabel([]string{"a", "b"}) {
		t.Error("the label must not depend on ref order")
	}
}

func TestSaveCensusPrunesAndIsPrivate(t *testing.T) {
	state := useStateDir(t)
	doc := census.Doc{Single: censustest.FlatFixture()}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var last string
	for i := 0; i < censusKeep+3; i++ {
		p, err := saveCensus("x-node03", doc, t0.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		last = p
	}
	dir := filepath.Join(state, "census", "x-node03")
	if filepath.Dir(last) != dir || !strings.HasSuffix(last, ".flat") {
		t.Errorf("saved at %s, want under %s", last, dir)
	}
	// A file that is not a census is never pruned.
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	if _, err := saveCensus("x-node03", doc, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := len(savedCensuses(dir)); got != censusKeep {
		t.Errorf("kept %d censuses, want %d", got, censusKeep)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Error("pruning removed a file that is not a census")
	}
	if all := savedCensuses(dir); !strings.HasSuffix(all[0], "T100004.000Z") {
		t.Errorf("oldest kept = %s, want the 5th saved", all[0])
	}
	for _, p := range []string{dir, filepath.Dir(dir)} {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v, want 0700", p, fi.Mode().Perm())
		}
	}
	latest, _ := latestCensus("x-node03", "")
	if !strings.HasSuffix(latest, "T110000.000Z.json") {
		t.Fatalf("latest = %s", latest)
	}
	if fi, _ := os.Stat(latest); fi.Mode().Perm() != 0o600 {
		t.Errorf("census file mode %v, want 0600", fi.Mode().Perm())
	}
	flat, _ := os.ReadFile(strings.TrimSuffix(latest, ".json") + ".flat")
	if first, _, _ := strings.Cut(string(flat), "\n"); !strings.Contains(first, "saved="+strings.TrimSuffix(latest, ".json")+".flat") {
		t.Errorf("flat header does not name its own path: %s", first)
	}
	// Both baseline forms load to the same lines.
	fromJSON, taken, err := loadBaseline(latest)
	if err != nil || taken != "2026-12-01T10:00:00Z" {
		t.Fatalf("load json baseline: %v %q", err, taken)
	}
	os.Remove(latest) // a .flat alone is still a baseline
	fromFlat, taken2, err := loadBaseline(strings.TrimSuffix(latest, ".json") + ".flat")
	if err != nil || taken2 != taken {
		t.Fatalf("load flat baseline: %v %q", err, taken2)
	}
	if d := census.DiffFlat(fromJSON, fromFlat); d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 {
		t.Errorf("json and flat baselines differ: %+v", d)
	}
}

func TestLoadCensusDocBothShapes(t *testing.T) {
	dir := t.TempDir()
	single := filepath.Join(dir, "one.json")
	js, _ := marshalNoEscape(censustest.FlatFixture())
	os.WriteFile(single, js, 0o600)
	doc, err := loadCensusDoc(single)
	if err != nil || doc.Single == nil || doc.Single.Hostname != "node03" {
		t.Fatalf("single: %+v %v", doc, err)
	}
	fleet := &census.Fleet{TakenAt: "2026-12-01T10:00:00Z", Machines: []*protocol.InventoryInfo{censustest.FlatFixture()},
		Errors: []census.FleetError{{Target: "node02", ErrorCode: "session_unreachable", Error: "gone"}}}
	fleet.Summary = census.SummarizeFleet(fleet, 2)
	if s := fleet.Summary; s.Censused != 1 || s.Failed != 1 || s.Complete || s.Machines != 4 {
		t.Errorf("fleet summary = %+v", s)
	}
	multi := filepath.Join(dir, "fleet.json")
	js, _ = marshalNoEscape(fleet)
	os.WriteFile(multi, js, 0o600)
	doc, err = loadCensusDoc(multi)
	if err != nil || doc.Fleet == nil || len(doc.Fleet.Machines) != 1 {
		t.Fatalf("fleet: %+v %v", doc, err)
	}
	es := doc.Entries()
	last := es[len(es)-1]
	if last.Path != "node02" || last.Kind != "blind" || !strings.Contains(last.Note, "session_unreachable") {
		t.Errorf("a failed target must end the view as a blind line: %s", last)
	}
	sum := census.SummaryOfFleet(doc.Fleet)
	if sum.Complete || sum.Machines[len(sum.Machines)-1].Machine != "node02" {
		t.Errorf("fleet --summary must carry the failed target: %+v", sum)
	}
}

func TestDiffBaselineMatchesReach(t *testing.T) {
	useStateDir(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	deep := census.Doc{Fleet: &census.Fleet{TakenAt: "t", Machines: []*protocol.InventoryInfo{censustest.FlatFixture()}}, Reach: census.Reach(true, true, 1, false)}
	shallow := census.Doc{Single: censustest.FlatFixture(), Reach: census.Reach(false, false, 1, false)}
	pDeep, _ := saveCensus("x", deep, t0)
	saveCensus("x", shallow, t0.Add(time.Minute)) // newer, but a host-only look

	if deep.Reach != "nest+agent" || shallow.Reach != "host" || census.Reach(false, true, 2, true) != "agent:2+nosudo" {
		t.Fatalf("reach names: %q %q", deep.Reach, shallow.Reach)
	}
	got, _ := latestCensus("x", "nest+agent")
	if got != strings.TrimSuffix(pDeep, ".flat")+".json" {
		t.Errorf("a deep --diff must skip the newer shallow census: got %s", got)
	}
	got, other := latestCensus("x", "nest")
	if got != "" || !strings.HasSuffix(other, "T100100.000Z.json") {
		t.Errorf("no match must name the newest other: %q %q", got, other)
	}
	doc, err := loadCensusDoc(other)
	if err != nil || doc.Reach != "host" {
		t.Errorf("a loaded census carries its reach from the .flat header: %+v %v", doc.Reach, err)
	}
	if flatHeaderField(strings.TrimSuffix(pDeep, ".flat")+".flat", "reach") != "nest+agent" {
		t.Error("the header must carry reach=")
	}
}
