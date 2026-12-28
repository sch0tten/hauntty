package cli

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// A machine that is undone and was unknown once: every later undo compares it
// again, and only --again takes it back again.

// touchedSince fails when a step after the first n changed the machine.
func touchedSince(t *testing.T, fe *fakeEnsure, m string, n int) {
	t.Helper()
	for _, s := range fe.steps(m)[n:] {
		if strings.HasPrefix(s, "write") || strings.HasPrefix(s, "undo") {
			t.Errorf("%s was touched: %s", m, s)
		}
	}
}

// The same change, made again on purpose on a machine that was unknown and
// then undone, looks as the late command would: only an undo that is asked to
// take it back again does so.
func TestAnUndoneMachineIsTakenBackAgainOnlyWhenAsked(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	const m = "hv1/app-1"
	b := fe.boxes[m]
	b.hang["apply"] = true
	runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	id := filepath.Base(rolloutRecord(t))
	b.hang["apply"], b.late = false, nil // it never lands
	mustCLI(t, "undo", id, "--yes")

	_, h = planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	left := b.snapshot()
	n := len(fe.steps(m))

	line := differsAgain + " — hauntty undo " + id + " --again --yes takes it back"
	out := mustCLI(t, "undo", id)
	censustest.MustContain(t, out, "# undone, and once unknown: ", "# "+line+" reason=", "nothing was changed", "nothing would be restored on any machine\n")
	censustest.MustNotContain(t, out, "would restore /etc", "would be overwritten")
	out, _, err := runCLI(t, "undo", id, "--yes")
	if exitCodeOf(err) != 3 {
		t.Errorf("exit %d, want 3", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/1 "+line+" reason=", "   on: "+m+"\n")
	censustest.MustNotContain(t, out, "1/1 undone", "failed at", "still to be taken back")
	touchedSince(t, fe, m, n)
	if ok, diff := sameBytes(left, b.snapshot()); !ok {
		t.Errorf("a later change was reverted:\n%s", diff)
	}

	censustest.MustContain(t, mustCLI(t, "undo", id, "--again"), "would be taken back again", "an edit made since cannot be detected and would be overwritten: "+m+"\n", "would restore /etc/a.conf")
	touchedSince(t, fe, m, n)
	censustest.MustContain(t, mustCLI(t, "undo", id, "--again", "--yes"), "1/1 "+undoneAgain+unseenEdit+"   on: "+m+"\n")
	if ok, diff := sameBytes(before[m], b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
	// As found: --again has nothing to take back either.
	n = len(fe.steps(m))
	censustest.MustContain(t, mustCLI(t, "undo", id, "--again", "--yes"), "1/1 already as it was found: nothing to do   on: "+m+"\n")
	touchedSince(t, fe, m, n)
}

// A machine that only differs stops nothing: the ones still to be undone are,
// with no --max-fail. One that --again refuses to touch stays undone: a plain
// undo does not take it back afterwards either.
func TestAMachineThatDiffersAfterAnUndoStopsNothing(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	b1, b2 := fe.boxes["hv1/app-1"], fe.boxes["hv1/app-2"]
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	// The undo of app-1 is unknown and then holds; that of app-2 fails.
	b1.hang["undo"], b2.fail["undo"] = true, true
	runCLI(t, "undo", "{{c1}}", "--yes", "--max-fail", "2")
	b1.hang["undo"] = false
	fe.settle("hv1/app-1")
	runCLI(t, "undo", "{{c1}}", "--yes", "--max-fail", "2")
	if st := recordedMachines(t, rolloutRecord(t)); st["hv1/app-1"] != "undone" || st["hv1/app-2"] != "changed" {
		t.Fatalf("the test's own premise: %v", st)
	}
	b2.fail["undo"] = false
	b1.files["/etc/a.conf"] = []byte("edited by hand\n")
	left := b1.snapshot()
	out, _, err := runCLI(t, "undo", "{{c1}}", "--yes")
	if exitCodeOf(err) != 3 {
		t.Errorf("exit %d, want 3", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/2 "+differsAgain, "1/2 undone", "on: hv1/app-2\n")
	censustest.MustNotContain(t, out, "stopped", "not started")
	if ok, diff := sameBytes(before["hv1/app-2"], b2.snapshot()); !ok {
		t.Errorf("app-2 is not as it was:\n%s", diff)
	}
	// The edit is neither what was found nor what the change left.
	out, _, err = runCLI(t, "undo", "{{c1}}", "--again", "--yes")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d, want 1", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "not undone: /etc/a.conf changed since this change wrote it (nothing was touched)")
	if st := recordedMachines(t, rolloutRecord(t)); st["hv1/app-1"] != "undone" {
		t.Errorf("the record of a machine that was not touched: %v", st)
	}
	if ok, diff := sameBytes(left, b1.snapshot()); !ok {
		t.Errorf("app-1 was touched:\n%s", diff)
	}
}

// The plan reads such a machine too, and says of one it could not read that
// it is unread.
func TestAnUndosPlanSaysWhatItCouldNotRead(t *testing.T) {
	_, fe := ensureFleet(t)
	h, _ := twoFilesPlan(t, fe)
	b := fe.boxes["hv1/app-1"]
	b.hang["apply"] = true
	runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	b.hang["apply"] = false
	mustCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}"), "# already as it was found: nothing to do: hv1/app-1\n")
	b.readErrs["/etc/a.conf"] = errors.New("input/output error")
	out, _, err := runCLI(t, "undo", "{{c1}}")
	if exitCodeOf(err) != 3 {
		t.Errorf("exit %d, want 3", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "# unread reason=", "input/output error", ": hv1/app-1\n")
}
