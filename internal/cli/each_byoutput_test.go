package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// A fan-out's result, de-duplicated by output, and stdout_text.

func rcp(n int) *int { return &n }

// fanResults is a fan-out over 34 machines: 30 guests that answer the same
// two lines, one that fails, one that says something else, one that prints a
// lot, and one that could not be reached.
func fanResults() ([]eachResult, []eachSkip) {
	var rs []eachResult
	for i := 1; i <= 30; i++ {
		host := "hv1"
		if i > 15 {
			host = "hv2"
		}
		rs = append(rs, eachResult{Target: fmt.Sprintf("%s/vm-%03d", host, i), Via: "guest-agent", RC: rcp(0), StdoutLines: 2, Stdout: []string{"inactive", "disabled"}})
	}
	long := make([]string, 40)
	for i := range long {
		long[i] = fmt.Sprintf("line %02d of the journal", i+1)
	}
	rs = append(rs,
		eachResult{Target: "hv2/vm-031", Via: "guest-agent", RC: rcp(1), StderrLines: 2, Stderr: []string{"Failed to disable unit: Unit logship.service does not exist.", "second line"}},
		eachResult{Target: "hv2/vm-032", Via: "guest-agent", RC: rcp(0), StdoutLines: 2, Stdout: []string{"active", "enabled"}},
		eachResult{Target: "hv1", Via: "session", SID: "aaaa1111", SessionName: "x-hv1", Seq: 7, RC: rcp(0), StdoutLines: 140, Stdout: long, StdoutTruncated: 100,
			StdoutRef: "hauntty read -s x-hv1 --seq 7 --stream stdout"},
		eachResult{Target: "hv2/vm-033", Via: "guest-agent", ErrorCode: "guest_exec_failed", Error: "guest-exec: agent\n  timed out after 30s"},
	)
	return rs, []eachSkip{{"hv1/vm-040", "guest-exec is disabled in the guest"}, {"hv2/vm-041", "no qemu-guest-agent answering"}, {"hv2/vm-042", "no qemu-guest-agent answering"}}
}

func TestGoldenExecByOutput(t *testing.T) {
	results, skipped := fanResults()
	out := buildEachOutput(results, skipped, false)
	var buf bytes.Buffer
	printEachByOutput(&buf, results, out.Groups, skipped)
	text := buf.String()
	dir := filepath.Join("testdata", "exec")
	censustest.GoldenFile(t, filepath.Join(dir, "by-output.txt"), text)
	js, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join(dir, "by-output.json"), string(js)+"\n")

	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if lines[0] != "# hauntty exec by-output v1 targets=34 ok=32 failed=1 unreachable=1 skipped=3" {
		t.Errorf("header: %s", lines[0])
	}
	// What could not be reached comes first and is never an rc; then what
	// failed; then what succeeded, most machines first.
	want := []string{
		` 1/34 unreachable error=guest_exec_failed reason="guest-exec: agent timed out after 30s"   on: hv2/vm-033`,
		` 1/34 rc=1 out="" err="Failed to disable unit: Unit logship.service does not exist."   on: hv2/vm-031`,
		`30/34 rc=0 out="inactive\ndisabled"   on: hv1/vm-{001,002,003,004,005,006,007,008,009,010,011,012,013,014,015} hv2/vm-{016,017,018,019,020,021,022,023,024,025,026,027,028,029,030}`,
		` 1/34 rc=0 out="active\nenabled"   on: hv2/vm-032`,
		` 1/34 rc=0 out="line 01 of the journal\nline 02 of the journal\nline 03 of the journal\nline 04 of the journal\nline 05 of the journal…(+135 lines)" ref="hauntty read -s x-hv1 --seq 7 --stream stdout"   on: hv1`,
		` 1    skipped reason="guest-exec is disabled in the guest"   on: hv1/vm-040`,
		` 2    skipped reason="no qemu-guest-agent answering"   on: hv2/vm-{041,042}`,
		`# output cut at 5 lines / 400 bytes: the same command with --per-machine prints all of it (--json: results[].stdout)`,
		`# 4 machine(s) were not run in (unreachable or skipped, above): the command's effect there is unknown — say so`,
	}
	if !reflect.DeepEqual(lines[1:], want) {
		t.Errorf("by-output:\n got:\n%s\nwant:\n%s", strings.Join(lines[1:], "\n"), strings.Join(want, "\n"))
	}
	// Every machine is on exactly one line, and the counts add up.
	seen := map[string]int{}
	for _, l := range lines[1:] {
		if i := strings.LastIndex(l, "   on: "); i >= 0 && !strings.HasPrefix(l, "#") {
			ms, err := census.ExpandMachines(l[i+len("   on: "):])
			if err != nil {
				t.Errorf("%q: %v", l, err)
			}
			for _, m := range ms {
				seen[m]++
			}
		}
	}
	if len(seen) != len(results)+len(skipped) {
		t.Errorf("%d machines on the lines, %d results + %d skipped", len(seen), len(results), len(skipped))
	}
	for m, n := range seen {
		if n != 1 {
			t.Errorf("%s is on %d lines", m, n)
		}
	}
	// THE HONESTY RULE: a machine with no rc is in no rc group.
	for _, g := range out.Groups {
		for _, m := range g.Machines {
			if m == "hv2/vm-033" && g.RC != nil {
				t.Errorf("an unreachable machine is folded into rc=%d", *g.RC)
			}
		}
		if g.RC == nil && (g.ErrorCode == "" || len(g.Stdout) != 0) {
			t.Errorf("an unreachable group must carry its error and no output: %+v", g)
		}
		if g.Count != len(g.Machines) {
			t.Errorf("group count %d, %d machines", g.Count, len(g.Machines))
		}
	}

	// --json: results unchanged but for stdout_text; groups beside them.
	var back struct {
		Results []map[string]any `json:"results"`
		Groups  []eachGroup      `json:"groups"`
	}
	if err := json.Unmarshal(js, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Results) != 34 || len(back.Groups) != 5 {
		t.Fatalf("%d results, %d groups", len(back.Results), len(back.Groups))
	}
	r0 := back.Results[0]
	if r0["target"] != "hv1/vm-001" || !reflect.DeepEqual(r0["stdout"], []any{"inactive", "disabled"}) || r0["stdout_text"] != "inactive\ndisabled" {
		t.Errorf("results[0] = %v: stdout must stay an ARRAY of lines, stdout_text is the same as one string", r0)
	}
	if _, has := back.Results[30]["stdout_text"]; has {
		t.Errorf("a row with no output carries stdout_text: %v", back.Results[30])
	}
	if g := back.Groups[2]; g.Count != 30 || *g.RC != 0 || g.StdoutText != "inactive\ndisabled" || !reflect.DeepEqual(g.Stdout, []string{"inactive", "disabled"}) || g.Machines[0] != "hv1/vm-001" {
		t.Errorf("groups[2] = %+v", g)
	}
	// --lean keeps stdout_text.
	lean := buildEachOutput(results[:1], nil, true)
	raw, _ := json.Marshal(lean)
	censustest.MustContain(t, string(raw), `"stdout_text":"inactive\ndisabled"`, `"stdout":["inactive","disabled"]`)
}

func TestByOutputCutsAndQuotes(t *testing.T) {
	text, cut := byOutputText(eachGroup{Stdout: []string{"a", "b", "c", "d", "e"}, StdoutLines: 5})
	if text != "a\nb\nc\nd\ne" || cut {
		t.Errorf("five lines are not cut: %q %v", text, cut)
	}
	text, cut = byOutputText(eachGroup{Stdout: []string{"a", "b", "c", "d", "e", "f"}, StdoutLines: 6})
	if text != "a\nb\nc\nd\ne…(+1 lines)" || !cut {
		t.Errorf("six lines: %q %v", text, cut)
	}
	text, cut = byOutputText(eachGroup{Stdout: []string{strings.Repeat("é", 300)}, StdoutLines: 1})
	if !cut || !strings.HasSuffix(text, "…(cut)") || len(text) > byOutputMaxBytes+len("…(cut)") || !strings.HasPrefix(text, "éé") || strings.ContainsRune(text, '�') {
		t.Errorf("a long line is cut on a rune: %d bytes, %v", len(text), cut)
	}
	// Not everything was inlined (--max-lines): the count says so.
	text, cut = byOutputText(eachGroup{Stdout: nil, StdoutLines: 900})
	if text != "…(+900 lines)" || !cut {
		t.Errorf("nothing inlined: %q", text)
	}
	// Same output, different stderr: two groups. Same everything: one.
	rs := []eachResult{
		{Target: "hv1/vm-001", RC: rcp(0), StdoutLines: 1, Stdout: []string{"ok"}},
		{Target: "hv1/vm-002", RC: rcp(0), StdoutLines: 1, Stdout: []string{"ok"}, StderrLines: 1, Stderr: []string{"warning: deprecated"}},
		{Target: "hv1/vm-003", RC: rcp(0), StdoutLines: 1, Stdout: []string{"ok"}},
		{Target: "hv1/vm-004", RC: rcp(143), StdoutLines: 1, Stdout: []string{"ok"}, TimedOut: true},
		{Target: "hv1/vm-005", RC: rcp(3), StdoutLines: 1, Stdout: []string{"ok"}},
	}
	gs := groupEachResults(rs)
	if len(gs) != 4 || gs[len(gs)-1].Count+gs[len(gs)-2].Count != 3 {
		t.Fatalf("groups = %+v", gs)
	}
	var buf bytes.Buffer
	printEachByOutput(&buf, rs, gs, nil)
	censustest.MustContain(t, buf.String(), "# hauntty exec by-output v1 targets=5 ok=3 failed=2 unreachable=0\n", "2/5 rc=0 out=ok   on: hv1/vm-{001,003}\n",
		"1/5 rc=0 out=ok err=\"warning: deprecated\"   on: hv1/vm-002\n", "1/5 rc=143 timeout=1 out=ok   on: hv1/vm-004\n", "1/5 rc=3 out=ok   on: hv1/vm-005\n")
	censustest.MustNotContain(t, buf.String(), "NOT run in", "output cut")
	// The view is the default from three machines; fewer keep the blocks.
	if byOutputMin != 3 {
		t.Errorf("byOutputMin = %d", byOutputMin)
	}
	if execCmd.Flags().Lookup("per-machine") == nil {
		t.Error("exec has no --per-machine")
	}
}
