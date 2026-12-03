package cli

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The view: grouped from three machines, one line per change with --flat,
// and --volatile is --diff's.
func TestDiffViewChoice(t *testing.T) {
	o := withCensusFlags(t)
	o.scope = withScope(t, "", "")
	o.flat, o.byFact, o.summary, o.diff, o.json, o.tree, o.volatile, o.asks, o.fullNames = false, false, false, false, false, false, true, nil, false
	var ce *codedError
	if err := o.validate(nil); !errors.As(err, &ce) || !strings.Contains(err.Error(), "add --diff") {
		t.Errorf("--volatile without --diff: %v", err)
	}
	o.diff = true
	if err := o.validate(nil); err != nil {
		t.Errorf("--diff --volatile: %v", err)
	}
	o.volatile = false
	t.Setenv("HOME", t.TempDir())
	base, err := saveCensus("x-hv1+x-hv2", synthDoc(30, false), censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	after := synthAfter()
	out := censustest.CaptureStdout(t, func() {
		if err := o.printDiff(after, base, "/c/after.flat", "x-hv1+x-hv2", ""); err != nil {
			t.Error(err)
		}
	})
	censustest.MustContain(t, out, "# one line per distinct change: ", "\n9 ~ unit system logship.service => ")
	o.flat = true
	out = censustest.CaptureStdout(t, func() { o.printDiff(after, base, "/c/after.flat", "x-hv1+x-hv2", "") })
	censustest.MustContain(t, out, "~ hv1/vm-005 unit system logship.service ")
	censustest.MustNotContain(t, out, "# one line per distinct change")
	o.flat, o.fullNames = false, true
	out = censustest.CaptureStdout(t, func() { o.printDiff(after, base, "/c/after.flat", "x-hv1+x-hv2", "") })
	censustest.MustContain(t, out, "   on: hv1/vm-005 hv1/vm-015 hv1/vm-025 hv1/vm-030 hv2/vm-035 ")
	// One or two machines: one line per change, as before.
	o.fullNames = false
	one := census.Doc{Single: &protocol.InventoryInfo{Hostname: "hv1", Ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service"}}}}
	p1, err := saveCensus("one", census.Doc{Single: &protocol.InventoryInfo{Hostname: "hv1"}}, censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	out = censustest.CaptureStdout(t, func() { o.printDiff(one, p1, "", "one", "") })
	if !strings.Contains(out, "+ hv1 port tcp/22 sshd addrs=0.0.0.0 unit=ssh.service\n") || strings.Contains(out, "one line per distinct change") {
		t.Errorf("a single machine's diff:\n%s", out)
	}
	// --json carries the groups and the readability beside what it had.
	o.json = true
	out = censustest.CaptureStdout(t, func() { o.printDiff(after, base, "/c/after.flat", "x-hv1+x-hv2", "") })
	var d census.FlatDiff
	if err := json.Unmarshal([]byte(out), &d); err != nil || len(d.Groups) == 0 || len(d.Readability) != 3 || d.Summary.Changed != 9 || len(d.Changed) != 9 {
		t.Errorf("--diff --json: %v\n%.300s", err, out)
	}
	if !reflect.DeepEqual(d.Readability[0], census.DiffReadability{Machine: "hv1/vm-020", Now: "unreadable", Why: `vm state: running → "shut off"`, Facts: 8}) ||
		d.Readability[2].Machine != "hv1/vm-009" || d.Readability[2].Now != "readable" {
		t.Errorf("readability = %+v", d.Readability)
	}
}

// --by-fact is a view over a saved census too: --from gives the same lines
// as the live call that saved it, and the saved census is still complete.
func TestByFactRoundTripFromSavedCensus(t *testing.T) {
	useStateDir(t)
	live := census.Doc{Fleet: qaFleet(12), Reach: "nest+agent+kernel+pkg=openssl"}
	saved, err := saveCensus("x", live, time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	want := factLinesOf(t, census.FactViewOf(live, saved))

	loaded, err := loadCensusDoc(saved)
	if err != nil {
		t.Fatal(err)
	}
	got := factLinesOf(t, census.FactViewOf(loaded, saved))
	if got != want {
		t.Errorf("--from differs from the live view:\n--- live\n%s--- from\n%s", want, got)
	}
	// The saved census is the full record, not the deduplicated view.
	if n := len(loaded.Entries()); n != len(live.Entries()) || n < 100 {
		t.Errorf("saved census has %d entries, live %d", n, len(live.Entries()))
	}
	// --json carries the same facts.
	b, _ := json.Marshal(census.FactViewOf(loaded, saved))
	var back census.FactView
	if err := json.Unmarshal(b, &back); err != nil || back.Lines != census.FactViewOf(loaded, saved).Lines || back.Levels[1].Facts[0].Fact == "" {
		t.Errorf("JSON view: %v %s", err, b[:200])
	}
	for _, key := range []string{`"count":`, `"of":`, `"fact":`, `"on":[`, `"except":[`, `"read":`, `"unread":`, `"levels":[`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("JSON view lacks %s", key)
		}
	}
}

func TestByFactFlagValidation(t *testing.T) {
	o := withCensusFlags(t)
	o.scope = withScope(t, "", "")
	o.flat, o.summary, o.diff, o.json = false, false, false, false
	o.byFact = true
	if err := o.validate(nil); err != nil {
		t.Errorf("--by-fact alone: %v", err)
	}
	o.json = true
	if err := o.validate(nil); err != nil {
		t.Errorf("--by-fact --json: %v", err)
	}
	o.json = false
	for name, set := range map[string]func(){
		"--flat":    func() { o.flat = true },
		"--summary": func() { o.summary = true },
		"--diff":    func() { o.diff = true },
	} {
		o.flat, o.summary, o.diff = false, false, false
		set()
		var ce *codedError
		if err := o.validate(nil); !errors.As(err, &ce) || ce.Code != "usage" {
			t.Errorf("--by-fact with %s: %v", name, err)
		}
	}
}

func TestInventoryEachRejectsHostRefs(t *testing.T) {
	o := withCensusFlags(t)
	// The same resolver as exec/kernel --each: a host ref fails the call.
	_, err := resolveEachRefs([]string{"x-node02", "node03"}, eachCandidates(), recordOf(eachCandidates()), nil)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "host_ref_rejected" {
		t.Fatalf("host ref must be refused: %v", err)
	}
	// And through the verb itself, before anything is censused.
	_, err = o.runInventoryEach([]string{"definitely-not-a-session-" + t.Name()})
	if err != nil {
		t.Fatalf("an unknown ref is a per-target error row, not a call failure: %v", err)
	}
}

func TestInventoryFlagValidation(t *testing.T) {
	o := withCensusFlags(t)
	defer func() {
		o.flat, o.json, o.summary, o.diff, o.each, o.session, o.from, o.self = false, false, false, false, "", "", "", false
	}()
	cases := []struct {
		set  func()
		args []string
		ok   bool
	}{
		{func() { o.flat = true }, nil, true},
		{func() { o.flat, o.json = true, true }, nil, false},
		{func() { o.flat, o.summary = true, true }, nil, false},
		{func() { o.diff, o.json = true, true }, []string{"old.json"}, true},
		{func() {}, []string{"stray"}, false},
		{func() { o.each, o.session = "a", "b" }, nil, false},
		{func() { o.from, o.each = "f.json", "a" }, nil, false},
		{func() { o.from, o.diff = "f.json", true }, nil, false},
		{func() { o.from, o.diff = "f.json", true }, []string{"old.json"}, true},
		{func() { o.self, o.diff = true, true }, nil, false},
	}
	for i, c := range cases {
		o.flat, o.json, o.summary, o.diff, o.each, o.session, o.from, o.self = false, false, false, false, "", "", "", false
		c.set()
		if err := o.validate(c.args); (err == nil) != c.ok {
			t.Errorf("case %d: err = %v, want ok=%v", i, err, c.ok)
		}
	}
}

// Store-sourced (user-chosen) container names, process and
// unit names, a guest's hostname and blind-spot notes reached the terminal
// raw in the text tree and the summary — an escape sequence in a name would
// act on the reader's terminal. Non-printable names are quoted.
func TestTextViewsQuoteNonPrintable(t *testing.T) {
	evil := "pwn\x1b[2J\x1b]0;owned\x07"
	inv := &protocol.InventoryInfo{Hostname: "h\x1b[31m", TakenAt: "t",
		Sources:    []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/podman-user", Status: "denied", Note: "err\x1b[0m"}},
		Containers: []protocol.ContainerInfo{{Runtime: "podman", Scope: "user", Owner: "alice", Name: evil, State: "running", Status: "up"}, {Runtime: "podman", Scope: "user", Name: "plain", State: "running"}},
		Ports:      []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 80, Comm: "x\u202ey", Unit: "a.service"}},
		Units:      []protocol.UnitInfo{{Scope: "system", Unit: "u\x1b.service", State: "running", Desc: "d\x1b"}},
	}
	protocol.BuildVisibility(inv)
	tree := censustest.CaptureStdout(t, func() { printInventory(inv) })
	sum := censustest.CaptureStdout(t, func() { printInvSummary(inv, false) })
	for name, out := range map[string]string{"tree": tree, "summary": sum} {
		if strings.ContainsAny(out, "\x1b\x07\u202e") {
			t.Errorf("%s printed a control/bidi rune raw:\n%q", name, out)
		}
	}
	if !strings.Contains(tree, strconv.Quote(evil)) || !strings.Contains(tree, " plain ") {
		t.Errorf("tree: evil name not quoted, or a plain name quoted:\n%s", tree)
	}
	if termSafe("web app") != "web app" || termSafe("café") != "café" {
		t.Error("printable names (spaces, non-ASCII letters) stay as they are")
	}
}
