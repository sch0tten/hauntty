package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// Notes that teach: a rule of the brief broken where the tool can see it is
// said once, in one line on stderr, with the remedy, and nothing is refused.

func TestANoteNamesTheRuleWhereItIsBroken(t *testing.T) {
	withAgentOut(t)
	f := fleetOne(t)
	noteCount := func(stderr, note string) int { return strings.Count(stderr, "hauntty: note: "+note) }

	// The first look: nothing to say.
	out, stderr, err := runCLI(t, "ask", "@x-hv1/*", "port tcp/80")
	if err != nil || strings.Contains(stderr, "note:") {
		t.Fatalf("first ask: %v\n%s", err, stderr)
	}
	h := handleIn(t, out)

	// Asked again moments later and answered from the census: nothing.
	if _, stderr, _ = runCLI(t, "ask", "@x-hv1/*", "not port tcp/22"); strings.Contains(stderr, "note:") {
		t.Errorf("an ask answered from the saved census got a note:\n%s", stderr)
	}
	// Asked again moments later about something the first did not collect:
	// the question could have been in the first call.
	_, stderr, _ = runCLI(t, "ask", "@x-hv1/*", "pkg curl")
	if noteCount(stderr, "your ask on these targets collected ") != 1 || !strings.Contains(stderr, "put every question in one hauntty ask") {
		t.Errorf("a second collection of the same targets: no single note\n%s", stderr)
	}

	// --max-age 0 asks for a fresh collection on purpose: no note.
	if _, stderr, _ = runCLI(t, "ask", "@x-hv1/*", "--max-age", "0", "port tcp/5432"); strings.Contains(stderr, "note:") {
		t.Errorf("ask --max-age 0 got a note:\n%s", stderr)
	}

	// A change, then the same targets asked again: the census before the
	// change cannot answer, so collecting again is no lost question.
	f.after = nil
	mustCLI(t, "run", "@x-hv1/db-1", "--change", "--verify=port tcp/5432", "true")
	if _, stderr, _ = runCLI(t, "ask", "@x-hv1/*", "pkg zlib1g"); strings.Contains(stderr, "your ask on these targets") {
		t.Errorf("an ask after a change of yours got the ask-again note:\n%s", stderr)
	}

	// A change to typed machines that an answer of yours names, without a
	// proof: two notes, each once, and the change still runs.
	out, stderr, err = runCLI(t, "run", "@x-hv1/web-{1,2}", "--change", "systemctl disable --now web")
	if noteCount(stderr, "these 2 machine(s) are your answer ["+h+"]: target '{{"+h+"}}'") != 1 {
		t.Errorf("typed machines of an answer: no single note naming [%s]\n%s", h, stderr)
	}
	if noteCount(stderr, "this change has no proof: add --verify") != 1 {
		t.Errorf("a change without --verify: no single note\n%s", stderr)
	}
	censustest.MustContain(t, out, "# change on 1 machine(s): hv1/web-1")
	if !strings.Contains(f.ranIn(), "hv1/web-1") {
		t.Errorf("a note refused the change: ran in %q (%v)", f.ranIn(), err)
	}
	// By its handle, with --verify: nothing to say.
	if _, stderr, _ = runCLI(t, "run", "{{"+h+"}}", "--change", "systemctl disable --now web", "--verify"); strings.Contains(stderr, "note:") {
		t.Errorf("a change by handle with --verify got a note:\n%s", stderr)
	}
	// Typed machines no answer names: only the proof is missing.
	_, stderr, _ = runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--change", "true")
	if strings.Contains(stderr, "are your answer") || noteCount(stderr, "this change has no proof") != 1 {
		t.Errorf("typed machines that no answer names:\n%s", stderr)
	}

	// A loop over items inside guests, slow there: one note. The same loop
	// fast, or a slow command without a loop: none.
	loop := "for c in $(podman ps -q); do podman inspect $c; done"
	_, stderr, _ = runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", loop)
	if strings.Contains(stderr, "note:") {
		t.Errorf("a fast loop got a note:\n%s", stderr)
	}
	f.durMS["hv1/web-1"] = 4200
	if _, stderr, _ = runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", "podman inspect $(podman ps -q)"); strings.Contains(stderr, "note:") {
		t.Errorf("a slow command with no loop got a note:\n%s", stderr)
	}
	_, stderr, _ = runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", loop)
	if noteCount(stderr, "the command loops over items inside each guest (slowest guest 4.2s): one call per kind") != 1 {
		t.Errorf("a slow loop in guests: no single note\n%s", stderr)
	}
	// The same from a script file.
	script := filepath.Join(t.TempDir(), "probe.sh")
	_ = os.WriteFile(script, []byte("#!/bin/sh\nsystemctl list-units --no-legend | while read u rest; do systemctl show \"$u\"; done\n"), 0o644)
	_, stderr, _ = runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", "--script", script)
	if noteCount(stderr, "the command loops over items inside each guest") != 1 {
		t.Errorf("a slow loop in a guest script: no single note\n%s", stderr)
	}

	// --json: stdout stays the one document, the note is on stderr.
	stdout, stderr, _ := runCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", "--json", loop)
	if strings.Contains(stdout, "note:") || noteCount(stderr, "the command loops over items") != 1 {
		t.Errorf("--json: the note is not on stderr alone\nstdout: %s\nstderr: %s", stdout, stderr)
	}
}

// The script profile is exactly the classic behaviour: no note.
func TestNoNoteInTheScriptProfile(t *testing.T) {
	withProfile(t, profileScript)
	t.Setenv("HOME", t.TempDir())
	fleetOne(t)
	out, _, _ := runCLI(t, "ask", "@x-hv1/*", "port tcp/80")
	h := handleIn(t, out)
	_, stderr, _ := runCLI(t, "run", "@x-hv1/web-{1,2}", "--change", "true")
	if strings.Contains(stderr, "note:") {
		t.Errorf("the script profile printed a note (answer %s):\n%s", h, stderr)
	}
}
