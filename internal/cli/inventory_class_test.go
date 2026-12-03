package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

func TestRangesRoundTrip(t *testing.T) {
	for in, want := range map[string]string{
		"hv1/vm-004 hv1/vm-005 hv1/vm-006 hv1/vm-007 hv1/vm-012":            "hv1/vm-{004-007,012}",
		"hv1/vm-004 hv1/vm-005 hv1/vm-009":                                  "hv1/vm-{004,005,009}",
		"hv1/vm-9 hv1/vm-10 hv1/vm-11 hv1/vm-12":                            "hv1/vm-{9,10-12}", // a range never crosses a width
		"hv1/vm-1 hv1/vm-2 hv1/vm-3 hv2/vm-1":                               "hv1/vm-{1-3} hv2/vm-1",
		"hv1/web-a hv1/web-b hv1/3-5":                                       "hv1/{web-a,web-b} hv1/3-5",
		"hv1/vm-001 hv1/vm-002 hv1/vm-003 hv1/vm-005 hv1/vm-006 hv1/vm-007": "hv1/vm-{001-003,005-007}",
	} {
		paths := strings.Fields(in)
		got := census.RangedList(paths, false)
		if got != want {
			t.Errorf("rangedList(%s) = %s, want %s", in, got, want)
		}
		back, err := census.ExpandMachines(got)
		if err != nil || !reflect.DeepEqual(back, paths) {
			t.Errorf("%s expands to %v (%v), want %v", got, back, err, paths)
		}
	}
	// The range form is accepted wherever folded names are: --on, --vm-match.
	if got, err := expandVMMatch("vm-{004-006,012}"); err != nil || strings.Join(got, " ") != "vm-004 vm-005 vm-006 vm-012" {
		t.Errorf("--vm-match vm-{004-006,012} = %v (%v)", got, err)
	}
	if got, _ := census.ExpandMachines("hv1/vm-{08-11}"); strings.Join(got, " ") != "hv1/vm-08 hv1/vm-09 hv1/vm-10 hv1/vm-11" {
		t.Errorf("--on hv1/vm-{08-11} = %v", got)
	}
	// Not ranges: different widths, descending, not numbers.
	for _, lit := range []string{"hv1/x-{9-10}", "hv1/x-{5-3}", "hv1/x-{a-c}"} {
		if got, _ := census.ExpandMachines(lit); len(got) != 1 {
			t.Errorf("%s was read as a range: %v", lit, got)
		}
	}
}

func TestClassTableFlags(t *testing.T) {
	flat, _ := fillCensus(t)
	out := mustCLI(t, "inventory", "--from", flat, "--by-class")
	censustest.MustContain(t, out, "# hauntty census by-class v1 ", "\n[r1] ", " saved="+flat+"\n")
	one := mustCLI(t, "inventory", "--from", flat, "--by-class", "--kinds", "port", "--values", "port", "--per-machine")
	censustest.MustContain(t, one, " kinds=port values=port:port rows=per-machine ", "\nhv1/vm-001 P")
	js := mustCLI(t, "inventory", "--from", flat, "--by-class", "--json")
	var v census.ClassView
	if err := json.Unmarshal([]byte(js), &v); err != nil || len(v.Rows) == 0 || v.Kinds["port"][0].Code != "P0" || len(v.Unread) != 2 {
		t.Errorf("--by-class --json: %v\n%.300s", err, js)
	}
	if s := mustCLI(t, "inventory", "--schema", "by-class"); !strings.Contains(s, "by-class-v1.schema.json") {
		t.Errorf("--schema by-class:\n%.200s", s)
	}
	for args, want := range map[string]string{
		"--kinds port":                         "add --by-class",
		"--by-class --flat":                    "--by-class is a view of its own",
		"--by-class --kinds socket":            "the class table has the kinds port, ctr,",
		"--by-class --values name":             "ctr, unit all have it — say which: --values ctr:name",
		"--by-class --values port:pid":         "not a projection of a kind shown — port: port/process | port | port/process/user",
		"--by-class --kinds ctr --values port": "no kind shown has that projection — ctr: name | image",
	} {
		_, _, err := runCLI(t, append([]string{"inventory", "--from", flat}, strings.Fields(args)...)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("inventory %s: %v, want %q", args, err, want)
		}
	}
}

// The size of the table next to the by-fact digest, for the synthetic
// 400-guest fleet (logged; the bound is that the table is the smaller one
// while holding every machine's whole picture).
func TestClassTableSizeNextToTheDigest(t *testing.T) {
	doc := synthDoc(200, true)
	table, v := classText(t, doc, census.ClassOpts{Handles: true})
	digest := byFactText(doc, census.FactOpts{})
	ports, _ := classText(t, doc, census.ClassOpts{Kinds: []string{"port"}})
	per, _ := classText(t, doc, census.ClassOpts{PerMachine: true})
	t.Logf("400 guests: by-class %d lines / %d bytes (%d rows; ports only %d bytes; per-machine %d bytes); by-fact digest %d lines / %d bytes",
		strings.Count(table, "\n"), len(table), len(v.Rows), len(ports), len(per), strings.Count(digest, "\n"), len(digest))
	if len(table) > outputBudgetDefault {
		t.Errorf("the class table of 400 guests is %d bytes: over one tool result", len(table))
	}
}

// The class table composes with an agreement: the values it allows are not
// classes, and the header says how many lines were left out, by which file.
func TestClassTableUnderAnAgreement(t *testing.T) {
	flat, _ := fillCensus(t)
	file := filepath.Join(t.TempDir(), "fleet")
	_ = os.WriteFile(file, []byte("allow port tcp/22\nallow port tcp/53\n"), 0o600)
	out := mustCLI(t, "inventory", "--from", flat, "--by-class", "--kinds", "port", "--agree", file)
	hdr, body, _ := strings.Cut(out, "\n")
	if !strings.Contains(hdr, " allowed=") || !strings.Contains(hdr, " agreement=fleet") {
		t.Errorf("header: %s", hdr)
	}
	if strings.Contains(body, "22/sshd") || strings.Contains(body, "53/systemd-resolve") {
		t.Errorf("an allowed value is still a class:\n%s", body)
	}
}

// A class table's row labels are a display device of one output: no
// table, grouped or per machine, records them for a later call.
func TestClassTableRowsAreNotKept(t *testing.T) {
	flat, _ := fillCensus(t)
	out := mustCLI(t, "inventory", "--from", flat, "--by-class")
	censustest.MustContain(t, out, "[r1]")
	tpl := filepath.Join(t.TempDir(), "t.md")
	_ = os.WriteFile(tpl, []byte("{{r1}}\n"), 0o644)
	if _, _, err := runCLI(t, "fill", "--check", tpl); err == nil || !strings.Contains(err.Error(), "not a reference") {
		t.Errorf("{{r1}} resolved: %v", err)
	}
	if _, err := parseTargets([]string{"[r1]"}, myAnswer(time.Hour)); err == nil {
		t.Error("[r1] is a target")
	}
}
