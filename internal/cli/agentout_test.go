package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// What the agent profile prints: lines under contract,
// a bounded output with its cut line, one line for an error.

// withAgentOut turns the agent profile's default outputs on for one test.
func withAgentOut(t *testing.T) {
	t.Helper()
	withProfile(t, profileAgent)
	saved := []any{agentOut, cutUnit, cutRemedy, nextHint}
	t.Cleanup(func() {
		agentOut, cutUnit, cutRemedy, nextHint = saved[0].(bool), saved[1].(string), saved[2].(string), saved[3].(string)
	})
	agentOut, cutUnit, cutRemedy, nextHint = true, "lines", "", ""
	// A home of its own, in which the guide was just read: nothing is
	// offered, and nothing is written into the real one.
	t.Setenv("HOME", t.TempDir())
	noteGuideRead()
}

// The agent profile's line outputs, byte for byte.
func TestGoldenAgentProfileLines(t *testing.T) {
	withAgentOut(t)
	var b bytes.Buffer
	p := func(what, line string) { fmt.Fprintf(&b, "## %s\n%s\n", what, line) }
	p("exec, one target", agentExecHeader(0, 3, 0, false, nil, "/srv/app", ""))
	p("exec, failed with stderr", agentExecHeader(2, 0, 4, false, nil, "/root", ""))
	p("exec, timed out, a background job, output over the budget",
		agentExecHeader(143, 90000, 1, true, []int{4242, 4243}, "/var/log dir", "hauntty read -s x-hv1 --seq 7 --stream stdout"))
	p("connect / spawn", agentSessionLine("x-hv1", "aaaa1111", "ops@hv1", "started")+"\n"+agentSessionLine("x-hv2", "bbbb2222", "hv2", "reused")+"\n"+agentSessionLine("build", "cccc3333", "", "spawned"))
	p("kill", agentKillLine("build", "cccc3333", "ops@hv1", false, 2)+"\n"+agentKillLine("x-hv1", "aaaa1111", "ops@hv1", true, 2))
	rc := 0
	p("wait", agentWaitLine("done", &rc, true, 12, 0, "", "", nil, "")+"\n"+
		agentWaitLine("matched", nil, false, 0, 0, "job.log", "DONE|FAILED", []string{"2026-12-01 job DONE in 41s"}, "")+"\n"+
		agentWaitLine("timeout", nil, false, 0, 0, "", "", nil, "pid 4242 still running"))
	last := 7
	p("wait --until", agentUntilLine(untilResult{Target: "hv1", Met: true, Attempts: 3, ElapsedMS: 2140})+"\n"+
		agentUntilLine(untilResult{Target: "hv1/vm-004", Attempts: 60, ElapsedMS: 60012, LastRC: &last, LastOutput: []string{"curl: (7) Failed to connect"}})+"\n"+
		agentUntilLine(untilResult{Target: "hv2/vm-031", ErrorCode: "guest_exec_failed", Error: "agent\n timed out"}))
	for _, err := range []error{
		&codedError{Code: "session_busy", Msg: "session x-hv1 is running seq 4 (for 12s)", Hint: "hauntty wait -s x-hv1 --seq 4; or re-run with --queue"},
		&sessionError{Code: "session_not_found", Msg: "session x-hv9: not found in any active daemon", Hint: "hauntty connect hv9 --name x"},
		&ExitError{Code: 2, Err: &census.AskError{Query: "prot tcp/22", Problem: `"prot" is not a kind of the census`, Valid: "machine count vm ctr port unit pkg kerr blind", Try: "port tcp/22"}},
		&codedError{Code: "target_not_runnable", Msg: "nothing was run: 1 of the 2 machines named cannot be run on —\n  hv1/vm-007: the domain is shut off, not running\n  the other 1 can be run on — run it again with: --on 'hv1/vm-001'"},
		errors.New("provide a command, or --script <file> (--script - reads stdin)"),
	} {
		p("error", ErrorLine(err))
	}
	// A fan-out of TWO is already by output for an agent.
	two := []eachResult{{Target: "hv1", RC: rcp(0), StdoutLines: 1, Stdout: []string{"6.12.9-amd64"}}, {Target: "hv2", RC: rcp(0), StdoutLines: 1, Stdout: []string{"6.12.9-amd64"}}}
	var fan bytes.Buffer
	printEachByOutput(&fan, two, groupEachResults(two), nil)
	p("fan-out, two targets", strings.TrimRight(fan.String(), "\n"))
	censustest.GoldenFile(t, filepath.Join("testdata", "agent", "lines.txt"), b.String())

	if byOutputFrom() != 2 {
		t.Errorf("agent: by-output from %d targets, want 2", byOutputFrom())
	}
	out := b.String()
	censustest.MustContain(t, out, "rc=0 lines=3 cwd=/srv/app\n", `rc=143 lines=90000 stderr=1 timeout=1 bg=4242,4243 cwd="/var/log dir" ref="hauntty read -s x-hv1 --seq 7 --stream stdout"`,
		"HAUNTTY_NAME=x-hv1 HAUNTTY_SID=aaaa1111 host=ops@hv1 status=started\n", "killed=x-hv1 sid=aaaa1111 host=ops@hv1 kind=primary daemon=stopped others_ended=2\n",
		"state=done rc=0 lines=12 stderr=0\n", "target=hv1 met=true attempts=3 elapsed=2.1s\n",
		"error: session_busy: session x-hv1 is running seq 4 (for 12s) — next: hauntty wait -s x-hv1 --seq 4; or re-run with --queue\n",
		`error: ask_invalid: --ask 'prot tcp/22': "prot" is not a kind of the census (valid: machine count vm ctr port unit pkg kerr blind) — next: --ask 'port tcp/22'`+"\n",
		"not running the other 1 can be run on — next: --on 'hv1/vm-001'\n", "error: failed: provide a command, or --script <file> (--script - reads stdin)\n",
		"2/2 rc=0 out=6.12.9-amd64   on: hv{1,2}\n")
	// Every error is ONE line.
	for _, block := range strings.Split(out, "## error\n")[1:] {
		line, rest, _ := strings.Cut(block, "\n")
		if !strings.HasPrefix(line, "error: ") || rest != "" && !strings.HasPrefix(rest, "## ") {
			t.Errorf("an error is more than one line: %q", block)
		}
	}
	// The other profiles print an error's own text, and by-output from three.
	withProfile(t, profileScript)
	agentOut = false
	if got := ErrorLine(&codedError{Code: "session_busy", Msg: "busy", Hint: "wait"}); got != "busy" {
		t.Errorf("script: ErrorLine = %q", got)
	}
	if byOutputFrom() != 3 {
		t.Errorf("script: by-output from %d targets, want 3", byOutputFrom())
	}
}

// The budget: nothing over it reaches stdout; the cut is at a line boundary
// and its last line says how to get the rest without re-running anything.
func TestOutputBudgetCut(t *testing.T) {
	withAgentOut(t)
	var data bytes.Buffer
	data.WriteString("rc=0 lines=5000\n")
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&data, "line %04d of a long journal\n", i)
	}
	cutUnit, cutRemedy = "lines", "hauntty read -s x-hv1 --seq 7 --stream stdout"
	var out bytes.Buffer
	writeAgentOutput(&out, data.Bytes(), "next: hauntty wait -s x-hv1 --seq 8\n", outputBudgetDefault)
	if out.Len() > outputBudgetDefault {
		t.Fatalf("%d bytes on stdout (budget %d)", out.Len(), outputBudgetDefault)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	shown := len(lines) - 2 // the cut line and the next line
	if lines[len(lines)-1] != "next: hauntty wait -s x-hv1 --seq 8" ||
		lines[len(lines)-2] != fmt.Sprintf("# cut: %d more lines — hauntty read -s x-hv1 --seq 7 --stream stdout", 5001-shown) {
		t.Errorf("the last lines:\n%s\n%s", lines[len(lines)-2], lines[len(lines)-1])
	}
	// Cut at a line boundary: every line shown is whole, in order.
	for i, l := range lines[1:shown] {
		if l != fmt.Sprintf("line %04d of a long journal", i+1) {
			t.Fatalf("line %d was cut or reordered: %q", i+1, l)
		}
	}
	// Under the budget: untouched, then the next line.
	out.Reset()
	writeAgentOutput(&out, []byte("rc=0 lines=1\nhello\n"), "next: x\n", outputBudgetDefault)
	if out.String() != "rc=0 lines=1\nhello\nnext: x\n" {
		t.Errorf("under the budget: %q", out.String())
	}
	// 0 = unbounded; a digest counts facts and names --ask.
	out.Reset()
	writeAgentOutput(&out, data.Bytes(), "", 0)
	if out.Len() != data.Len() {
		t.Errorf("budget 0 must not cut: %d of %d bytes", out.Len(), data.Len())
	}
	cutUnit, cutRemedy = "facts", "add --ask '<query>' for what you need"
	out.Reset()
	writeAgentOutput(&out, data.Bytes(), "", 2000)
	if !strings.Contains(out.String(), " more facts — add --ask '<query>' for what you need\n") || out.Len() > 2000 {
		t.Errorf("a digest's cut line (%d bytes): %s", out.Len(), out.String()[out.Len()-120:])
	}
	// The environment sets the budget.
	t.Setenv("HAUNTTY_OUTPUT_BUDGET", "4096")
	if outputBudget() != 4096 {
		t.Errorf("HAUNTTY_OUTPUT_BUDGET=4096 → %d", outputBudget())
	}
	t.Setenv("HAUNTTY_OUTPUT_BUDGET", "0")
	if outputBudget() != 0 {
		t.Error("HAUNTTY_OUTPUT_BUDGET=0 is unbounded")
	}
	t.Setenv("HAUNTTY_OUTPUT_BUDGET", "lots")
	if outputBudget() != outputBudgetDefault {
		t.Error("a budget that is no number falls back to the default")
	}
}

// End to end through the capture: a command that prints too much is bounded
// on the real stdout; an explicit format flag, a document or another profile
// is not captured at all.
func TestAgentOutputIsCapturedAndBounded(t *testing.T) {
	withAgentOut(t)
	t.Setenv("HAUNTTY_OUTPUT_BUDGET", "1000")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	savedOut := os.Stdout
	os.Stdout = w
	beginOutput([]string{"exec", "-s", "x", "journalctl"})
	if !agentOut || outPipe == nil {
		t.Fatal("an agent's exec is not captured")
	}
	for i := 0; i < 400; i++ {
		fmt.Println("a line of output that is long enough to matter")
	}
	cutRemedy, nextHint = "hauntty read -s x --seq 1 --stream stdout", "hauntty guide"
	endOutput(nil)
	w.Close()
	os.Stdout = savedOut
	got, _ := io.ReadAll(r)
	if len(got) > 1000 || !strings.HasSuffix(string(got), " more lines — hauntty read -s x --seq 1 --stream stdout\nnext: hauntty guide\n") {
		t.Errorf("%d bytes reached stdout:\n…%s", len(got), got[max(0, len(got)-160):])
	}
	// --no-hints: no next line, through the capture itself.
	r2, w2, _ := os.Pipe()
	os.Stdout = w2
	beginOutput([]string{"exec", "-s", "x", "true"})
	fmt.Println("x")
	nextHint = "hauntty guide"
	endOutput(noHintsCmd())
	w2.Close()
	os.Stdout = savedOut
	if got, _ := io.ReadAll(r2); string(got) != "x\n" {
		t.Errorf("--no-hints: %q", got)
	}
	for args, want := range map[string]bool{
		"exec -s x true":                        true,
		"inventory --each a,b --guests --ask q": true,
		"exec -s x --json true":                 false, // an explicit format always wins
		"exec -s x --raw true":                  false,
		"inventory --each a,b --flat":           false,
		"inventory --contract":                  false,
		"exec --each a,b --per-machine true":    false,
		"exec -s x -- grep --json file":         true, // the command's own arguments are not hauntty's flags
		"guide":                                 false,
		"guide --contract":                      false,
		"exec --help":                           false,
		"--profile agent list":                  true,
		"version":                               false,
	} {
		beginOutput(strings.Fields(args))
		got := agentOut
		if outPipe != nil {
			outPipe.Close()
			<-outDone
			os.Stdout, outPipe, outDone = outReal, nil, nil
		}
		if got != want {
			t.Errorf("%q: agent outputs = %v, want %v", args, got, want)
		}
	}
	// Another profile: nothing is captured, whatever the flags.
	withProfile(t, profileScript)
	beginOutput([]string{"exec", "-s", "x", "true"})
	if agentOut || outPipe != nil {
		t.Error("the script profile's output is captured")
	}
	endOutput(nil)
}

// The digest and the answers state their size in the header, in the agent
// profile only — the script profile's header is what it was.
func TestAgentHeadersStateTheirSize(t *testing.T) {
	doc := synthDoc(30, false)
	render := func() string {
		var b bytes.Buffer
		printSized(&b, func(w io.Writer) { census.WriteFactView(w, census.FactViewOf(doc, ""), census.FactOpts{}) })
		return b.String()
	}
	plain := render()
	withAgentOut(t)
	sized := render()
	first, rest, _ := strings.Cut(sized, "\n")
	want := fmt.Sprintf(" lines=%d bytes=%d", strings.Count(sized, "\n"), len(sized))
	if !strings.HasSuffix(first, want) {
		t.Errorf("the header must end in%s:\n%s", want, first)
	}
	if strings.TrimSuffix(first, want)+"\n"+rest != plain {
		t.Error("stating the size changed something else")
	}
	if err := census.ValidateCommentLine(first); err != nil {
		t.Errorf("the sized header is not a line of the contract: %v", err)
	}
	res, err := census.RunAsks([]*census.AskQuery{mustAsk(t, "count ctr>=3")}, doc, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	printSized(&b, func(w io.Writer) { census.WriteAsks(w, res, census.FactOpts{}) })
	first, _, _ = strings.Cut(b.String(), "\n")
	if !strings.HasSuffix(first, fmt.Sprintf(" asks=1 lines=%d bytes=%d", strings.Count(b.String(), "\n"), b.Len())) || census.ValidateCommentLine(first) != nil {
		t.Errorf("the ask header: %s", first)
	}
}

// An agent harness captures a command's stdout and stderr into the SAME
// regular file on every call. Every agent-profile output is then written
// once, bounded — never a summary and the output again.
func TestOutputIntoTheFileStderrSharesIsWrittenOnce(t *testing.T) {
	withAgentOut(t)
	doc := synthDoc(200, false)
	var full bytes.Buffer
	printSized(&full, func(w io.Writer) {
		census.WriteFactView(w, census.FactViewOf(doc, "/c/x.flat"), census.FactOpts{All: true})
	})
	big := full.Bytes()
	for name, data := range map[string][]byte{"short": []byte("HAUNTTY_NAME=x-hv1 HAUNTTY_SID=0123abcd host=hv1 status=reused\n"), "long": big} {
		f, err := os.Create(filepath.Join(t.TempDir(), "captured"))
		if err != nil {
			t.Fatal(err)
		}
		savedOut, savedErr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = f, f
		beginOutput([]string{"inventory", "--each", "a,b", "--guests"})
		os.Stdout.Write(data)
		nextHint = "hauntty inventory --ask '<query>'"
		endOutput(nil)
		os.Stdout, os.Stderr = savedOut, savedErr
		f.Close()
		got, _ := os.ReadFile(f.Name())
		first, _, _ := strings.Cut(string(data), "\n")
		if n := strings.Count(string(got), first+"\n"); n != 1 {
			t.Errorf("%s: the first line is in the file %d times:\n%.300s", name, n, got)
		}
		if len(got) > outputBudgetDefault || strings.Contains(string(got), "redirect") {
			t.Errorf("%s: %d bytes in the file (budget %d)", name, len(got), outputBudgetDefault)
		}
		if !strings.HasSuffix(string(got), "next: hauntty inventory --ask '<query>'\n") {
			t.Errorf("%s: the file does not end with the next step:\n…%s", name, got[max(0, len(got)-120):])
		}
	}
}

// Every output of the flow names the next step, with this run's
// sessions; one line; --no-hints and the other profiles have none.
func TestNextStepLines(t *testing.T) {
	o := withCensusFlags(t)
	next := func(asked []string, diff bool) string {
		o.asks, o.diff = asked, diff
		return censusNext(o)
	}
	withAgentOut(t)
	t.Setenv("HOME", t.TempDir())
	if got := connectNext([]string{"X-hv1", "X-hv2"}); !strings.HasPrefix(got, "hauntty inventory --each X-hv1,X-hv2 --ask '<query>' [--ask '<query>' …]") || strings.Contains(got, "--guests") {
		t.Errorf("after connect: %s", got)
	}
	if got := next(nil, false); !strings.HasPrefix(got, "hauntty inventory --ask '<query>'") {
		t.Errorf("after a digest: %s", got)
	}
	// After answers: a change on the machines of the first, through the
	// sessions that took the census — and none from a census read offline,
	// at another level, or with an agreement's lines left out.
	if got := next([]string{"unit x.service state=active", "count ctr>=3"}, false); got != "" {
		t.Errorf("after answers from a census read offline: %s", got)
	}
	savedEach, savedLevel := o.each, o.level
	o.each = "X-hv1,X-hv2"
	if got := next([]string{"unit x.service state=active", "count ctr>=3"}, false); !strings.HasPrefix(got, `hauntty exec --each X-hv1,X-hv2 --on-ask 'unit x.service state=active' --dry-run "<command>"`) {
		t.Errorf("after answers: %s", got)
	}
	o.level = "hosts"
	if got := next([]string{"count ctr>=3"}, false); got != "" {
		t.Errorf("after answers at --level hosts, which --on-ask cannot carry: %s", got)
	}
	o.each, o.level = savedEach, savedLevel
	if got := next([]string{"count ctr>=3"}, true); !strings.HasPrefix(got, "write the answer from the lines above") || !strings.Contains(got, "unread") {
		t.Errorf("after a diff: %s", got)
	}
	// After a change: the census that was taken, again, with --diff — only
	// when there is one of these sessions to compare with.
	if got := fanoutNext([]string{"X-hv1", "X-hv2"}, guestScopeFlags{}, noFan()); got != "" {
		t.Errorf("after a fan-out, no census saved: %s", got)
	}
	doc := synthDoc(4, false)
	flat, err := saveCensus("x-hv1+x-hv2", doc, censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	rememberLastCensus(flat, "x-hv1+x-hv2", []string{"X-hv1", "X-hv2"}, doc, true)
	if got := fanoutNext([]string{"X-hv1", "X-hv2"}, guestScopeFlags{}, noFan()); !strings.HasPrefix(got, "hauntty inventory --each X-hv1,X-hv2 --guests --kernel --pkg zlib1g --unit logship.service --diff") {
		t.Errorf("after a fan-out: %s", got)
	}
	// Every such line is ONE line, and the commands in them parse.
	for _, h := range []string{connectNext([]string{"a"}), next(nil, false), next([]string{"x"}, false), next(nil, true), fanoutNext([]string{"a", "b"}, guestScopeFlags{}, noFan())} {
		if strings.Contains(h, "\n") {
			t.Errorf("a next step of more than one line: %q", h)
		}
	}
	for flag, c := range map[string]*cobraCmd{"on-ask": execCmd, "ask": inventoryCmd, "diff": inventoryCmd, "each": inventoryCmd, "guests": inventoryCmd, "dry-run": execCmd} {
		if c.Flags().Lookup(flag) == nil {
			t.Errorf("a next step names --%s, which %s does not have", flag, c.Name())
		}
	}
	// A census call sets its note and its next step; the script profile sets neither.
	run := func() {
		*o = *withCensusFlags(t)
		o.asks, o.queries, o.each, o.session, o.from, o.maxAge, o.diff, o.json, o.flat, o.byFact, o.summary, o.tree = []string{"count ctr>=3"}, nil, "", "", "", 0, false, false, false, false, false, false
		censustest.CaptureStdout(t, func() {
			if err := o.validate(nil); err == nil {
				o.run(nil)
			}
		})
	}
	nextHint = ""
	run()
	if nextHint != "" {
		t.Errorf("a census read offline names a change through sessions it does not know: next=%q", nextHint)
	}
	withProfile(t, profileScript)
	agentOut, nextHint = false, ""
	run()
	if nextHint != "" {
		t.Errorf("the script profile names a next step: %q", nextHint)
	}
}

// noHintsCmd is a command line that gave --no-hints, as endOutput reads it.
func noHintsCmd() *cobra.Command {
	c := &cobra.Command{}
	c.Flags().Bool("no-hints", true, "")
	return c
}

// The agent profile bounds --per-machine and --flat too, with the cut line;
// --json is never cut.
func TestTheBudgetBoundsExplicitTextShapes(t *testing.T) {
	withProfile(t, profileAgent)
	for _, c := range []struct {
		args   []string
		bounds bool
	}{
		{[]string{"inventory", "--flat"}, true},
		{[]string{"exec", "--each", "a,b", "--per-machine", "true"}, true},
		{[]string{"exec", "--each", "a,b", "--json", "true"}, false},
		{[]string{"inventory", "--flat", "--json"}, false},
	} {
		saved := os.Stdout
		beginOutput(c.args)
		captured := outPipe != nil
		if captured {
			outPipe.Close()
			<-outDone
			os.Stdout = saved
			outPipe, outDone = nil, nil
		}
		if captured != c.bounds || agentOut {
			t.Errorf("%v: bounded=%v agentOut=%v", c.args, captured, agentOut)
		}
	}
	agentOut = false
}

// A next step or a remedy carries the scope of the call that printed it: a
// census narrowed to some guests is never followed by one of every guest.
func TestNextStepsKeepTheScope(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	f := census.FacetsOfReach("nest+agent+match=web-*,db-0?+kernel+pkg=openssl")
	if f.Match != "web-*,db-0?" || !f.Kernel || len(f.Pkgs) != 1 {
		t.Fatalf("reach read as %+v", f)
	}
	if got := f.Flags(""); !strings.Contains(got, "--vm-match 'web-*,db-0?'") || !strings.Contains(got, "--kernel") {
		t.Errorf("the census flags of a scoped census: %s", got)
	}
	// The refusal of a facet that census did not collect.
	q, _ := census.ParseAsk("pkg curl")
	if err := census.AskFacetError(q, f, false); err == nil || !strings.Contains(err.Error(), "--vm-match 'web-*,db-0?'") {
		t.Errorf("the remedy for a facet not collected dropped the scope: %v", err)
	}
	// After a scoped fan-out: its own --vm-match, or the guests --on named.
	t.Setenv("HOME", t.TempDir())
	// A census of these sessions, of the same guests, to compare with.
	scoped := synthDoc(2, false)
	scoped.Reach = "nest+agent+match=web-*"
	sflat, err := saveCensus("x-hv1+x-hv2", scoped, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rememberLastCensus(sflat, "x-hv1+x-hv2", []string{"x-hv1", "x-hv2"}, scoped, true)
	sf = withScope(t, "web-*", "")
	ff = withFan(t, "", "", "", true, false)
	if got := fanoutNext([]string{"x-hv1", "x-hv2"}, sf, ff); !strings.Contains(got, "--vm-match 'web-*'") {
		t.Errorf("after exec --vm-match web-*: %s", got)
	}
	sf = withScope(t, "", "")
	ff = withFan(t, "hv1/vm-{008,024} hv2/vm-031", "", "", false, false)
	// Guests chosen by --on are machines of their own hosts: pooled into
	// one --vm-match they would widen on every host, so no step is offered.
	if got := fanoutNext([]string{"x-hv1", "x-hv2"}, sf, ff); got != "" {
		t.Errorf("after exec --on guests: %s", got)
	}
	ff = withFan(t, "hv1", "", "", false, false)
	scoped.Reach = "nest+agent"
	sflat, _ = saveCensus("x-hv1+x-hv2", scoped, time.Now().Add(time.Second))
	rememberLastCensus(sflat, "x-hv1+x-hv2", []string{"x-hv1", "x-hv2"}, scoped, true)
	if got := fanoutNext([]string{"x-hv1", "x-hv2"}, sf, ff); strings.Contains(got, "--guests") || !strings.Contains(got, "--diff") {
		t.Errorf("after exec --on a host: %s", got)
	}
}
