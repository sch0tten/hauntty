package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A change proves itself on the list it ran on, and "what changed" is the
// diff against the caller's first look.

// dropPort removes a listener from a guest of the fake fleet: what a change
// that stops a service does.
func dropPort(f *fakeFleet, path string, port int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := f.guest(path)
	var kept []protocol.PortInfo
	for _, p := range g.inv.Ports {
		if p.Port != port {
			kept = append(kept, p)
		}
	}
	g.inv.Ports = kept
}

func TestVerifyProvesOnTheSameList(t *testing.T) {
	f := fleetOne(t)
	f.after = func(f *fakeFleet) { dropPort(f, "hv1/web-1", 80) }
	out := mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/80")
	h := handleIn(t, out)
	out, _, err := runCLI(t, "run", "{{"+h+"}}", "--change", "systemctl disable --now web", "--verify")
	censustest.MustContain(t, out, "# change on 1 machine(s): hv1/web-1\n",
		"# proof: port tcp/80   before → after on 2 machine(s); the command: not run on 1 · rc=0 on 1\n",
		"1/2 port tcp/80 svc80 user=root bind=any → (none)   on: hv1/web-1\n",
		"1/2 not verified reason=\"not run: guest-exec is disabled in the guest\"   on: hv1/web-2\n",
		"# [c1] {{c1}} the machines it changed")
	censustest.MustNotContain(t, out, "unchanged   on:")
	if err == nil {
		t.Error("a change that did not run everywhere exited 0")
	}
	rec, ok := findHandle("c1")
	if !ok || rec.Change == nil || strings.Join(rec.Change.Changed, " ") != "hv1/web-1" || strings.Join(rec.Change.Failed, " ") != "hv1/web-2" {
		t.Errorf("the proof record: %+v", rec.Change)
	}
	// The proof's collections are not saved: the newest census is still the
	// first look, and it is the only one recorded.
	if l, _ := findLastCensus(); l.Taken == "" {
		t.Error("no census saved by the first look")
	}
	if recs := loadFrontRecords(); len(recs) != 1 {
		t.Errorf("a proof's collections were recorded: %d records", len(recs))
	}
}

// A command that failed or timed out, a machine not read for the part the
// query is about, a host among three guests: each is its own line, never
// "unchanged", and the exit codes are on the proof.
func TestVerifyNeverCallsAFailureUnchanged(t *testing.T) {
	f := fleetOne(t)
	g := f.guest("hv1/db-1")
	g.inv.Sources = append(g.inv.Sources, protocol.SourceInfo{Area: "ports", Status: "denied", Note: "ss needs root"})
	g.inv.Ports = nil
	f.rc["hv1/web-1"] = 1
	out, _, _ := runCLI(t, "run", "@x-hv1/{db-1,web-1}", "@x-hv1", "--change", "false", "--verify=port tcp/22")
	censustest.MustContain(t, out, "# proof: port tcp/22   before → after on 3 machine(s); the command: ",
		"rc=1 on 1",
		"not verified reason=\"rc=1\"   on: hv1/web-1\n",
		"not verified reason=\"not read: its ports were not read\"   on: hv1/db-1\n",
		"on: hv1\n")
	censustest.MustNotContain(t, out, "unchanged   on:")
}

// Refused before anything ran: no proof, no handle.
func TestVerifyRefusals(t *testing.T) {
	fleetOne(t)
	for args, want := range map[string]string{
		"@x-hv1/web-[34] --change false --verify=port tcp/22":       "nothing was run",
		"@x-hv1/web-1 --read-only true --verify=port tcp/22":        "--verify proves a change: add --change",
		"@x-hv1/web-1 --change true --verify":                       "--verify needs a query",
		"@x-hv1/web-1 --change true --verify=port tcp/22 --once":    "--once closes the sessions after the first look",
		"@x-hv1/web-1 --change --dry-run true --verify=port tcp/22": "--dry-run runs nothing",
	} {
		a := strings.Fields(args)
		for i, x := range a {
			if x == "--verify=port" {
				a = append(a[:i], append([]string{"--verify=port tcp/22"}, a[i+2:]...)...)
				break
			}
		}
		out, _, err := runCLI(t, append([]string{"run"}, a...)...)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(out, "# proof") || strings.Contains(out, "[c1]") {
			t.Errorf("run %s: %v\n%s", args, err, out)
		}
	}
	// --verify with a space: the query is refused as a target.
	if _, _, err := runCLI(t, "run", "@x-hv1/web-1", "--change", "--verify", "port tcp/22", "true"); err == nil || !strings.Contains(err.Error(), "reads as a query") {
		t.Errorf("--verify with a space: %v", err)
	}
	// Two answers to two questions: say which proves it.
	h1 := handleIn(t, mustCLI(t, "ask", "@x-hv1/web-1", "port tcp/22"))
	h2 := handleIn(t, mustCLI(t, "ask", "@x-hv1/db-1", "port tcp/5432"))
	if _, _, err := runCLI(t, "run", "{{"+h1+"}}", "{{"+h2+"}}", "--change", "true", "--verify"); err == nil || !strings.Contains(err.Error(), "answers to 2 different queries") {
		t.Errorf("two handles, two queries: %v", err)
	}
}

// changed: a full census of the targets now, diffed with the caller's
// first full census of exactly those targets — the same diff as --diff.
func TestChangedIsTheDiffAgainstTheBaseline(t *testing.T) {
	f := fleetOne(t)
	if _, _, err := runCLI(t, "changed", "@x-hv1/{db-1,web-1}"); err == nil || !strings.Contains(err.Error(), "no baseline of yours") || !strings.Contains(hintOf(err), "hauntty ask '@x-hv1/db-1' '@x-hv1/web-1' '<query>'") {
		t.Errorf("changed with no baseline: %v (%s)", err, hintOf(err))
	}
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22")
	out := mustCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	censustest.MustContain(t, out, "0 added, 0 removed, 0 changed")
	dropPort(f, "hv1/web-1", 80)
	out = mustCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	censustest.MustContain(t, out, "- hv1/web-1 port tcp/80", "0 added, 1 removed")
	censustest.MustNotContain(t, out, "by you", "other:", "[d1]")
	// A host: its own lines and its domains, never its guests' placeholders.
	mustCLI(t, "ask", "@x-hv1", "port tcp/*")
	out = mustCLI(t, "changed", "@x-hv1")
	censustest.MustContain(t, out, "0 added, 0 removed, 0 changed")
	if got := mustCLI(t, "baseline", "@x-hv1"); !strings.HasPrefix(got, "targets=@x-hv1 taken=") {
		t.Errorf("baseline: %q", got)
	}
}

// fill with targets answers its {{ask: …}} about the list, and prints the
// collection's header and unread lines once.
func TestFillWithTargets(t *testing.T) {
	fleetOne(t)
	if got := templateQueries("{{ask: port tcp/22}} {{a1}} {{ask.count: not port tcp/22}} {{ask: port tcp/22}}"); strings.Join(got, "|") != "port tcp/22|not port tcp/22" {
		t.Errorf("template queries %v", got)
	}
	dir := t.TempDir()
	tpl := filepath.Join(dir, "t.md")
	_ = os.WriteFile(tpl, []byte("no ssh on {{ask.count: not port tcp/22}}: {{ask: not port tcp/22}}; not read: {{ask.u: not port tcp/22}}\n"), 0o644)
	out := mustCLI(t, "fill", "@x-hv1/*", tpl, "-o", filepath.Join(dir, "r.md"))
	if !strings.HasPrefix(out, "# hauntty census ask v1 ") || !strings.Contains(out, "filled 3 references") || !strings.Contains(out, "unread: 2") {
		t.Errorf("fill with targets printed:\n%s", out)
	}
	report, _ := os.ReadFile(filepath.Join(dir, "r.md"))
	if string(report) != "no ssh on 1: db-1; not read: web-3, web-4\n" {
		t.Errorf("report: %q", report)
	}
	// To stdout: the report alone on stdout, the header on stderr.
	stdout, stderr, err := runCLI(t, "fill", "@x-hv1/*", tpl)
	if err != nil || !strings.HasPrefix(stdout, "no ssh on 1") || !strings.Contains(stderr, "# hauntty census ask v1 ") {
		t.Errorf("fill to stdout: %v\n%s\n--\n%s", err, stdout, stderr)
	}
	_ = os.WriteFile(tpl, []byte("{{a1}}\n"), 0o644)
	if _, _, err := runCLI(t, "fill", "@x-hv1/*", tpl); err == nil || !strings.Contains(err.Error(), "has none") {
		t.Errorf("a template with no question, with targets: %v", err)
	}
}

// Ready to paste: {{a1.md}} is the count, the machines (folded above 12) and
// the not-checked line; an answer by value is a table.
func TestMarkdownForms(t *testing.T) {
	flat, _ := fillCensus(t)
	mustCLI(t, "inventory", "--from", flat, "--ask", "not port tcp/22", "--ask", "ctr by image")
	tpl := filepath.Join(t.TempDir(), "t.md")
	_ = os.WriteFile(tpl, []byte("{{a1.md}}\n\n{{a2.md}}\n"), 0o644)
	out := mustCLI(t, "fill", "--names", "full", tpl)
	censustest.GoldenFile(t, filepath.Join("testdata", "fill", "md-forms.md"), out)
	censustest.MustContain(t, out, "**2 of 58**: `hv1/vm-008, hv2/vm-046`", "Not checked (not read, so not known to be clean): **2**", "| fact | machines | of | which |\n|---|---:|---:|---|\n| `ctr image=")
}

// `changed` names every machine of the targets it could not compare, in
// text and in --json: never a bare "0 added, 0 removed, 0 changed".
func TestChangedNamesTheMachinesItDidNotCompare(t *testing.T) {
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/22")
	out, _, _ := runCLI(t, "changed", "@x-hv1/web-*")
	censustest.MustContain(t, out, "not compared: 2   hv1/web-{3,4}",
		`not compared reason="no qemu-guest-agent answering": 1   hv1/web-4`,
		`not compared reason="the domain is shut off": 1   hv1/web-3`,
		"-- 0 added, 0 removed, 0 changed, 2 machine(s) not compared\n")
	out, _, _ = runCLI(t, "changed", "--json", "@x-hv1/web-*")
	var d census.FlatDiff
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if d.Summary.NotCompared != 2 || len(d.NotCompared) != 2 || d.NotCompared[0].Machines[0] != "hv1/web-4" {
		t.Errorf("--json not_compared: %+v %+v", d.NotCompared, d.Summary)
	}
}

// The baseline is never pruned, and a baseline that is gone is said, never
// replaced by the next census.
func TestTheBaselineIsNeverPruned(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	first := baselineOf("@x-hv1/db-1 @x-hv1/web-1")
	if first == nil {
		t.Fatal("no baseline")
	}
	f.guest("hv1/web-1").inv = guestInv("web-1", 22) // port 80 stops
	var out string
	for i := 0; i < censusKeep+2; i++ {
		out, _, _ = runCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	}
	if !fileExists(first.JSON) {
		t.Fatalf("the baseline file was pruned")
	}
	censustest.MustContain(t, out, "port tcp/80")
	// Removed by hand: refused, with the way to a new one.
	if err := os.Remove(first.JSON); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	if err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("a missing baseline: err=%v", err)
	}
	if ce, ok := codedOf(err); !ok || ce.Code != "baseline_missing" || !strings.Contains(ce.Hint, "hauntty ask '@x-hv1/db-1' '@x-hv1/web-1'") {
		t.Errorf("refusal: %#v", err)
	}
	// The next ask takes the new baseline.
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	if b := baselineOf("@x-hv1/db-1 @x-hv1/web-1"); b == nil || b.JSON == first.JSON || !fileExists(b.JSON) {
		t.Errorf("no new baseline: %+v", b)
	}
}

// After a verified change the next step fills the report about the same
// targets (collected after the change), never from the census before it.
func TestTheNextStepAfterAProofKeepsTheTargets(t *testing.T) {
	withAgentOut(t)
	f := fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	h := handleIn(t, out)
	f.after = func(f *fakeFleet) { f.guest("hv1/web-1").inv = guestInv("web-1", 22) }
	nextHint = ""
	_, _, _ = runCLI(t, "run", "{{"+h+"}}", "--change", "systemctl stop nginx", "--verify")
	if !strings.HasPrefix(nextHint, "hauntty fill '@x-hv1/web-1' <template> -o <report>") {
		t.Errorf("next: %q", nextHint)
	}
	tpl := filepath.Join(t.TempDir(), "r.tpl")
	_ = os.WriteFile(tpl, []byte("80 on: {{ask: port tcp/80}} ({{ask.count: port tcp/80}})\n"), 0o644)
	rep := filepath.Join(t.TempDir(), "r.md")
	mustCLI(t, "fill", "@x-hv1/web-1", tpl, "-o", rep)
	got, _ := os.ReadFile(rep)
	if !strings.Contains(string(got), "(0)") {
		t.Errorf("the report after the change: %s", got)
	}
}

// A host named whole among three or more of its guests is on the proof's
// list as itself (the proof reads every level of the list).
func TestVerifyKeepsTheHostAmongItsGuests(t *testing.T) {
	fleetOne(t)
	ft, err := parseTargets([]string{"@x-hv1", "@x-hv1/{db-1,web-1,web-2}"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fo := &frontOptions{}
	rs, err := fo.frontResolve(ft)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := census.ParseAsk("port tcp/16509")
	ms, err := fo.proofCollect(rs, q)
	if err != nil {
		t.Fatal(err)
	}
	if ms.state["hv1"] == "" || ms.unread["hv1"] != "" {
		t.Errorf("the host among its guests: state=%q unread=%q", ms.state["hv1"], ms.unread["hv1"])
	}
	if ms.state["hv1/db-1"] != "(none)" {
		t.Errorf("db-1: %q", ms.state["hv1/db-1"])
	}
}

// A machine `changed` did not compare — read at neither look — contributes
// no +/-/~ line and no count, whatever its unread reason did between the
// looks: the reason is said on its not-compared line only. A machine read at
// the baseline and unreadable now keeps its own line.
func TestChangedNeverDiffsAMachineItDidNotCompare(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	f := newFakeFleet(t, &fakeHost{name: "hv1", guests: []fakeGuest{
		{name: "vm-001", inv: guestInv("vm-001", 22)},
		{name: "vm-005", inv: guestInv("vm-005", 22)},
		{name: "vm-017", agent: "noexec", note: "agent answers but guest-exec and guest-file-* are both disabled in this image"},
		{name: "vm-018", note: "the guest binary failed: exit status 1"},
	}})
	mustCLI(t, "ask", "@x-hv1/vm-*", "port tcp/22")
	f.guest("hv1/vm-017").note = "agent answers but guest-info failed: guest agent command timed out"
	f.guest("hv1/vm-018").note = "the guest binary failed: exit status 2"
	f.guest("hv1/vm-005").note = "agent not answering" // read at the baseline, unreadable now

	out := mustCLI(t, "changed", "@x-hv1/vm-*")
	for _, l := range strings.Split(out, "\n") {
		if (strings.Contains(l, "vm-017") || strings.Contains(l, "vm-018")) && !strings.Contains(l, "not compared") {
			t.Errorf("a line about a machine that was not compared:\n%s\n--\n%s", l, out)
		}
	}
	censustest.MustContain(t, out, "not compared: 2   hv1/vm-{017,018}",
		`  not compared reason="guest-exec is disabled in the guest": 1   hv1/vm-017`+"\n",
		`  not compared reason="the guest binary failed: exit status 2" (was: "the guest binary failed: exit status 1"): 1   hv1/vm-018`+"\n",
		"1 - unreadable now (contents not censused — agent not answering): ", "   on: hv1/vm-005\n",
		"-- 0 added, 0 removed, 0 changed, 2 machine(s) not compared, 1 machine(s) unreadable now")
	censustest.MustNotContain(t, out, " blind ")

	out = mustCLI(t, "changed", "--json", "@x-hv1/vm-*")
	var d census.FlatDiff
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, l := range append(append([]string{}, d.Added...), d.Removed...) {
		if strings.Contains(l, "vm-017") || strings.Contains(l, "vm-018") {
			t.Errorf("--json lists a change of a machine not compared: %s", l)
		}
	}
	for _, c := range d.Changed {
		if strings.Contains(c.Key, "vm-017") || strings.Contains(c.Key, "vm-018") {
			t.Errorf("--json lists a change of a machine not compared: %s", c.Key)
		}
	}
	for _, g := range d.Groups {
		for _, m := range g.Machines {
			if m == "hv1/vm-017" || m == "hv1/vm-018" {
				t.Errorf("--json groups a change on a machine not compared: %+v", g)
			}
		}
	}
	if d.Summary.Added+d.Summary.Removed+d.Summary.Changed != 0 || d.Summary.NotCompared != 2 || d.Summary.Unreadable != 1 {
		t.Errorf("--json summary %+v", d.Summary)
	}
	if len(d.NotCompared) != 2 || d.NotCompared[1].Was != "the guest binary failed: exit status 1" || d.NotCompared[0].Was != "" {
		t.Errorf("--json not_compared %+v", d.NotCompared)
	}
}
