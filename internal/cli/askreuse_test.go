package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// An ask on part of the targets of a fresh census of this caller is
// answered from that census: nothing is collected, the header names the
// census it used, and the machines outside the part are nowhere in the
// answer.
func TestAnAskOnPartOfAFreshCensusIsAnsweredFromIt(t *testing.T) {
	withAgentOut(t)
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/80")
	n := len(f.censuses)
	for _, c := range []struct{ targets, query string }{
		{"@x-hv1/{db-1,web-1}", "not port tcp/22"},
		{"@x-hv1/web-1", "port tcp/80"},
		{"@x-hv1/web-*", "port tcp/80"},
		{"@x-hv1/{web-1,web-2}", "ctr by image"},
	} {
		out, stderr, err := runCLI(t, "ask", c.targets, c.query)
		if err != nil && !strings.Contains(err.Error(), "exit") {
			t.Fatalf("ask %s %q: %v\n%s", c.targets, c.query, err, stderr)
		}
		if len(f.censuses) != n || !strings.Contains(out, " source=saved") || !strings.Contains(out, " from=@x-hv1/*") {
			t.Errorf("ask %s %q was not answered from the census of @x-hv1/* (censuses %d→%d):\n%s", c.targets, c.query, n, len(f.censuses), out)
		}
		if strings.Contains(stderr, "note:") {
			t.Errorf("ask %s %q: a note for an answer from a saved census:\n%s", c.targets, c.query, stderr)
		}
		// Only the machines asked about, in the lines, the counts and the
		// unread block.
		named := regexp.MustCompile(`hv1/[a-z]+-[0-9{][^ \n]*`).FindAllString(out, -1)
		for _, m := range named {
			for _, other := range []string{"db-1", "web-1", "web-2", "web-3", "web-4"} {
				if strings.Contains(m, other) && !inTargets(c.targets, other) {
					t.Errorf("ask %s %q names %s, which is not a target:\n%s", c.targets, c.query, other, out)
				}
			}
		}
	}
	// fill answers a part the same way, and its header says so too.
	tpl := filepath.Join(t.TempDir(), "t.md")
	if err := os.WriteFile(tpl, []byte("80 on: {{ask: port tcp/80}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runCLI(t, "fill", "@x-hv1/web-1", tpl)
	if err != nil || len(f.censuses) != n || !strings.Contains(stderr, " from=@x-hv1/*") || stdout != "80 on: web-1\n" {
		t.Errorf("fill on part of the census (censuses %d→%d, %v):\nstdout %s\nstderr %s", n, len(f.censuses), err, stdout, stderr)
	}
	// The exact targets again: no from= (it is their own census).
	out := mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	if !strings.Contains(out, " source=saved") || strings.Contains(out, " from=") {
		t.Errorf("the same targets again:\n%s", out)
	}
	// A guest that census did not list, a host it did not reach, a facet it
	// did not collect: collected.
	for _, args := range [][]string{{"@x-hv1", "port tcp/16509"}, {"@x-hv1/web-1", "pkg curl"}} {
		before := len(f.censuses)
		out := mustCLI(t, append([]string{"ask"}, args...)...)
		if len(f.censuses) != before+1 || !strings.Contains(out, " source=collected") {
			t.Errorf("ask %v answered from a census that does not hold it:\n%s", args, out)
		}
	}
	// An answer from another census is no baseline of the part: changed
	// says so, and its hint takes one.
	_, _, err = runCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	if err == nil || !strings.Contains(hintOf(err), "hauntty ask '@x-hv1/db-1' '@x-hv1/web-1' '<query>' --max-age 0") {
		t.Fatalf("changed on part of a census: %v (%s)", err, hintOf(err))
	}
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22", "--max-age", "0")
	censustest.MustContain(t, mustCLI(t, "changed", "@x-hv1/{db-1,web-1}"), "0 added, 0 removed, 0 changed")
	// Too old, or touched by a change of the caller's since: collected.
	mustCLI(t, "run", "@x-hv1/db-1", "--change", "true")
	before := len(f.censuses)
	if out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80"); len(f.censuses) != before+1 || strings.Contains(out, "source=saved") {
		t.Errorf("answered from a census a change has made stale:\n%s", out)
	}
	before = len(f.censuses)
	if out := mustCLI(t, "ask", "@x-hv1/web-1", "--max-age", "1ns", "port tcp/80"); len(f.censuses) != before+1 {
		t.Errorf("answered from a census older than --max-age:\n%s", out)
	}
}

// ageRecords makes every saved census of the caller older by d.
func ageRecords(t *testing.T, d time.Duration) {
	t.Helper()
	if err := updateFrontRecords(func(all []frontRecord) []frontRecord {
		for i := range all {
			if taken, err := time.Parse(time.RFC3339, all[i].Taken); err == nil {
				all[i].Taken = taken.Add(-d).UTC().Format(time.RFC3339)
			}
		}
		return all
	}); err != nil {
		t.Fatal(err)
	}
}

func inTargets(targets, guest string) bool {
	switch targets {
	case "@x-hv1/web-*":
		return strings.HasPrefix(guest, "web-")
	}
	return strings.Contains(targets, guest)
}

// The ask-again note is for a question that the caller's previous ask on
// the same targets could have carried: never after a changed, which takes
// no question, nor after an ask on other targets.
func TestTheAskAgainNoteIsOnlyForTheSameAsk(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	note := "your ask on these targets collected "
	// A changed takes the census; an ask then collects a facet it lacks.
	// The baseline's ask is long past.
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22")
	ageRecords(t, time.Hour)
	mustCLI(t, "changed", "@x-hv1/{db-1,web-1}")
	if _, stderr, _ := runCLI(t, "ask", "@x-hv1/{db-1,web-1}", "pkg curl"); strings.Contains(stderr, note) {
		t.Errorf("the ask-again note after a changed:\n%s", stderr)
	}
	// An ask on all the guests, then one on two of them that needs a facet
	// the first did not collect: other targets, no note.
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/80")
	if _, stderr, _ := runCLI(t, "ask", "@x-hv1/{web-1,web-2}", "kerr"); strings.Contains(stderr, note) {
		t.Errorf("the ask-again note after an ask on other targets:\n%s", stderr)
	}
	// The same targets asked again about what the first ask did not
	// collect: the note, once, naming the ask.
	_, stderr, _ := runCLI(t, "ask", "@x-hv1/*", "pkg zlib1g")
	censustest.MustContain(t, stderr, note, "put every question in one hauntty ask")
}

// The next step after an answer is a command on its machines only where
// one could run: never after an answer that names no machine as printed (a
// blind answer whose machines were not read at all), nor after a blind or a
// vm answer, whose machines are not ones a command runs in.
func TestAskNextIsOnlyACommandThatCanRun(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	for _, q := range []string{"blind", "vm state!=running", "vm by state"} {
		nextHint = ""
		out := mustCLI(t, "ask", "@x-hv1/*", q)
		if nextHint != "" {
			t.Errorf("ask %q: next: %q after\n%s", q, nextHint, out)
		}
	}
	nextHint = ""
	out := mustCLI(t, "ask", "@x-hv1/*", "blind", "not port tcp/22")
	h := handleIn(t, out[strings.Index(out, "# [a")+1:])
	if want := "hauntty run '{{" + h + "}}' --read-only"; !strings.HasPrefix(nextHint, want) {
		t.Errorf("next after a blind answer and one that names machines: %q, want %q\n%s", nextHint, want, out)
	}
}
