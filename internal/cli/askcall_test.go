package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// One call to ask answers every question it can, and reports each one it
// cannot where its answer would be, under the handle it would have had.

func TestAskAnswersTheValidQuestionsOfACall(t *testing.T) {
	f := fleetOne(t)
	out, _, err := runCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22", "port tcp/22 usr=root", "unit state=failed")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 2 {
		t.Errorf("a call with a question not answered: %v, want exit status 2", err)
	}
	censustest.MustContain(t, out,
		"# [a1] port tcp/22   ",
		"# [a2] port tcp/22 usr=root\nerror: \"usr\" is not a key of a port line (in \"usr=root\") — not answered\n",
		"  valid: port process name addrs unit vm user ctr owner bind origin\n",
		"  run instead: hauntty ask '@x-hv1/db-1' '@x-hv1/web-1' 'port tcp/22 user=root'\n",
		"  every kind and its keys: hauntty ask --keys\n",
		"# [a3] unit state=failed   ",
		"# answered 2 of 3 questions; not answered: [a2] (exit status 2)\n")

	// A bad question collects nothing that the valid ones do not need.
	n := len(f.censuses)
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "--max-age", "1ns", "unit state=failed")
	out, _, _ = runCLI(t, "ask", "@x-hv1/{db-1,web-1}", "--max-age", "1ns", "unit state=failed", "ctr by owner", "pkg open*", "port tcp/22 usr=root")
	if len(f.censuses) != n+2 || f.censuses[n+1] != f.censuses[n] {
		t.Errorf("the collections: %q, want the second to be the first again", f.censuses[n:])
	}
	censustest.MustContain(t, out, "# [a6] ctr by owner\nerror: ", "# [a7] pkg open*\nerror: a census reads packages by exact name",
		"# answered 1 of 4 questions; not answered: [a6] [a7] [a8] (exit status 2)\n")

	// Every question bad: refused as before, before anything is collected.
	n = len(f.censuses)
	_, _, err = runCLI(t, "ask", "@x-hv1/{db-1,web-1}", "--max-age", "1ns", "port tcp/22 usr=root", "cron daily")
	if !errors.As(err, &ee) || ee.Code != 2 || !strings.Contains(err.Error(), `"usr" is not a key of a port line`) || len(f.censuses) != n {
		t.Errorf("every question bad: %v, %d collection(s)", err, len(f.censuses)-n)
	}

	// --json: the error, what is valid and the query to try, per question.
	out, _, _ = runCLI(t, "ask", "@x-hv1/{db-1,web-1}", "--json", "port tcp/22", "port tcp/22 usr=root")
	var res struct {
		Asks []map[string]any `json:"asks"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Asks) != 2 {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	if a := res.Asks[1]; a["error"] == nil || a["try"] != "port tcp/22 user=root" || !strings.Contains(a["valid"].(string), "user") || a["handle"] == nil {
		t.Errorf("--json, the question not answered: %v", a)
	}
	if a := res.Asks[0]; a["error"] != nil || len(a["answers"].([]any)) != 1 {
		t.Errorf("--json, the question answered: %v", a)
	}
	var whole census.AskResult
	_ = json.Unmarshal([]byte(out), &whole)
	censustest.ValidateJSON(t, mustSchema(t, "ask"), whole, "ask --json with a question not answered")

	// A question whose kind is misspelt, before a valid one, is a question,
	// not a target.
	out, _, _ = runCLI(t, "ask", "@x-hv1/web-1", "prot x=1", "port tcp/22")
	censustest.MustContain(t, out, "\nerror: \"prot\" is not a kind of the census", "] port tcp/22   ")
}

// inventory --ask shares the code: a question the saved census cannot
// answer as written is reported in place, the others are answered.
func TestInventoryAskAnswersTheValidQuestions(t *testing.T) {
	o := withCensusFlags(t)
	o.scope = withScope(t, "", "")
	o.flat, o.byFact, o.summary, o.diff, o.json, o.tree, o.fullNames, o.all, o.each, o.session, o.level = false, false, false, false, false, false, false, false, "", "", ""
	t.Setenv("HOME", t.TempDir())
	flat, err := saveCensus("x-hv1+x-hv2", synthDoc(30, false), censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	o.asks, o.from = []string{"count ctr>=3", "ctr by owner", "health flags=mem-low"}, flat
	var runErr error
	out := censustest.CaptureStdout(t, func() {
		if runErr = o.validate(nil); runErr == nil {
			runErr = o.run(nil)
		}
	})
	var ee *ExitError
	if !errors.As(runErr, &ee) || ee.Code != 2 {
		t.Errorf("exit = %v, want exit status 2", runErr)
	}
	censustest.MustContain(t, out, " 5/58 count ctr=4   on: ",
		"# [a2] ctr by owner\nerror: \"owner\" is not a key of a ctr line",
		"# [a3] health flags=mem-low\nerror: health lines: a census has them only when it is taken with --health",
		"# answered 1 of 3 questions; not answered: [a2] [a3] (exit status 2)\n")
}

// A change of yours is a target, as an answer is: {{c1}} the machines it
// changed, {{c1.failed}}, {{c1.unchanged}}, {{c1.u}} its other lists, under
// the same age rule; a form that is not a list of machines is refused with
// the forms that are.
func TestAChangeIsATarget(t *testing.T) {
	f := fleetOne(t)
	f.after = func(f *fakeFleet) { dropPort(f, "hv1/web-1", 80) }
	h := handleIn(t, mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/80"))
	_, _, _ = runCLI(t, "run", "{{"+h+"}}", "--change", "systemctl disable --now web", "--verify")
	if rec, ok := findHandle("c1"); !ok || rec.Change == nil {
		t.Fatal("no proof [c1]")
	}
	out := mustCLI(t, "run", "{{c1}}", "--change", "--dry-run", "true")
	censustest.MustContain(t, out, "targets=1 unreachable=0", "on: hv1/web-1\n")
	out, _, _ = runCLI(t, "run", "{{c1.failed}}", "--read-only", "--dry-run", "true")
	censustest.MustContain(t, out, "targets=1 unreachable=1", "hv1/web-2")
	out = mustCLI(t, "ask", "{{c1}}", "port tcp/80")
	censustest.MustContain(t, out, "] port tcp/80   ")
	// A bare --verify proves the proof's query again.
	out, _, _ = runCLI(t, "run", "{{c1}}", "--change", "true", "--verify")
	censustest.MustContain(t, out, "# proof: port tcp/80   before → after on 1 machine(s)")

	for tok, want := range map[string]string{
		"{{c1.proof}}":     "{{c1.failed}}",
		"{{c1.count}}":     "{{c1.unchanged}}",
		"{{c1.unchanged}}": "names no machine",
		"{{c9}}":           "no such handle",
	} {
		_, _, err := runCLI(t, "run", tok, "--read-only", "--dry-run", "true")
		if err == nil || !strings.Contains(err.Error()+hintOf(err), want) {
			t.Errorf("%s: %v (%s), want %q", tok, err, hintOf(err), want)
		}
	}
	// Too old to choose machines, as an answer would be.
	_ = updateHandles(func(hs *handleStore) bool {
		for i := range hs.Records {
			hs.Records[i].Taken = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		}
		return true
	})
	_, _, err := runCLI(t, "run", "{{c1}}", "--read-only", "--dry-run", "true")
	if ce, ok := codedOf(err); !ok || ce.Code != "census_stale" {
		t.Errorf("stale change: %#v", err)
	}
}

// The card: every kind and its keys, about 1 KiB (census.CardBudget), with no target and
// nothing contacted; the guide prints the same text.
func TestAskKeysCard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	out := mustCLI(t, "ask", "--keys")
	if len(out) > census.CardBudget {
		t.Errorf("the card is %d bytes, the budget %d:\n%s", len(out), census.CardBudget, out)
	}
	for _, k := range census.AskKinds() {
		if !strings.Contains(out, "\n"+k+" ") && !strings.Contains(out, "\n"+k+": ") {
			t.Errorf("the card does not name %s:\n%s", k, out)
		}
	}
	if g := mustCLI(t, "guide", "--keys"); g != out {
		t.Errorf("guide --keys:\n%s\nask --keys:\n%s", g, out)
	}
	// The card has no JSON form: --json beside it is refused with a usage
	// error, never silently ignored.
	if _, _, err := runCLI(t, "ask", "--keys", "--json"); err == nil || !strings.Contains(err.Error(), "--keys has no JSON form") {
		t.Errorf("ask --keys --json: %v", err)
	}
	// In the agent profile too it is the card alone: no step, no offer.
	withAgentOut(t)
	if got := mustCLI(t, "ask", "--keys"); got != out {
		t.Errorf("ask --keys in the agent profile:\n%s", got)
	}
}
