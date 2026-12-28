package cli

// The tests of what a machine is said to be after something went wrong there.

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// Recovery: what `hauntty ensure` and `hauntty undo` may say of a machine
// after something went wrong. The rule all of these hold: a machine is
// reported undone only when it was compared with what was found there and is
// the same.

// lyingUndo makes kvChange's undo command exit 0 and restore nothing on one
// machine.
func lyingUndo(fe *fakeEnsure, machine string) {
	fe.cmds["kv-set sched mq-deadline"] = func(b *fakeBox, _ string) (int, []string) {
		if b != fe.boxes[machine] {
			b.kv["sched"] = "mq-deadline"
		}
		return 0, nil
	}
}

// An undo command that exits 0 proves nothing: after the undo of a machine
// that failed, the machine is compared with what was found there.
func TestAnUndoThatRestoresNothingIsNotUndone(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	lyingUndo(fe, "hv1/app-2")
	// The apply does its work on app-2 and then fails.
	fe.cmds["kv-set sched none"] = func(b *fakeBox, _ string) (int, []string) {
		b.kv["sched"] = "none"
		if b == fe.boxes["hv1/app-2"] {
			return 1, []string{"half way"}
		}
		return 0, nil
	}
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	if fe.boxes["hv1/app-2"].kv["sched"] != "none" {
		t.Fatal("the test's own premise: app-2 is still changed")
	}
	censustest.MustContain(t, out, "1/3 failed at apply, undo failed: after the undo the check says already, not that it would change again reason=\"rc=1 half way\"   on: hv1/app-2\n")
	censustest.MustNotContain(t, out, "undone")
}

// The same in a rehearsal that fails on its second pass.
func TestARehearsalsUndoIsCheckedWhereverItFails(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	lyingUndo(fe, "hv1/app-1")
	fe.boxes["hv1/app-1"].fail["again:"] = true
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "# not rehearsed: failed at again", "undo: undo failed: ")
	censustest.MustNotContain(t, out, "undo: undone")
}

// twoFiles is a change of two files and a command, with a captured state.
const twoFiles = "name two\nintent two files and a value\n" +
	"file /etc/a.conf mode=0644 <<END\nnew a\nEND\nfile /etc/b.conf mode=0644 <<END\nnew b\nEND\n" +
	"check kv-is v 1\ncapture kv-get v\napply kv-set v 1\nundo kv-restore v\nnot-shown nothing else\n"

// seedTwo gives a machine the files and the value twoFiles changes.
func seedTwo(b *fakeBox) {
	for _, p := range []string{"/etc/a.conf", "/etc/b.conf"} {
		b.files[p], b.modes[p] = []byte("old "+p+"\n"), 0o644
	}
	b.kv["v"] = "0"
}

// rolledOut plans, rehearses on app-1 and rolls twoFiles out on app-1 and
// app-2, and returns the machines as they were before.
func rolledOut(t *testing.T, fe *fakeEnsure) map[string]string {
	t.Helper()
	before := map[string]string{}
	for _, m := range []string{"hv1/app-1", "hv1/app-2"} {
		seedTwo(fe.boxes[m])
		before[m] = fe.boxes[m].snapshot()
	}
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	return before
}

// Every file is compared before any is restored: one that changed since
// leaves the whole machine as it is, and is named.
func TestUndoOfSeveralFilesIsAllOrNothing(t *testing.T) {
	for _, edited := range []string{"/etc/a.conf", "/etc/b.conf"} {
		t.Run(edited, func(t *testing.T) {
			_, fe := ensureFleet(t)
			before := rolledOut(t, fe)
			fe.boxes["hv1/app-2"].files[edited] = []byte("edited by hand\n")
			left := fe.boxes["hv1/app-2"].snapshot()
			out, _, _ := runCLI(t, "undo", "{{c1}}", "--yes")
			censustest.MustContain(t, out, "1/2 undone   on: hv1/app-1\n",
				"1/2 failed at undo reason=\"not undone: "+edited+" changed since this change wrote it (nothing was touched)\"   on: hv1/app-2\n")
			if ok, diff := sameBytes(left, fe.boxes["hv1/app-2"].snapshot()); !ok {
				t.Errorf("the machine was touched:\n%s", diff)
			}
			if ok, diff := sameBytes(before["hv1/app-1"], fe.boxes["hv1/app-1"].snapshot()); !ok {
				t.Errorf("app-1 is not as it was:\n%s", diff)
			}
		})
	}
}

// A command's state someone changed since is treated as an edited file.
func TestUndoLeavesAStateChangedSince(t *testing.T) {
	_, fe := ensureFleet(t)
	rolledOut(t, fe)
	fe.boxes["hv1/app-2"].kv["v"] = "7"
	left := fe.boxes["hv1/app-2"].snapshot()
	out, _, _ := runCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, out, "1/2 undone   on: hv1/app-1\n",
		"not undone: the captured state changed since this change (nothing was touched)")
	if ok, diff := sameBytes(left, fe.boxes["hv1/app-2"].snapshot()); !ok {
		t.Errorf("the machine was touched:\n%s", diff)
	}
}

// The wave's census comes after the state after the change was captured: a
// client that dies in it leaves a record the undo compares with, and an edit
// made since is not overwritten.
func TestAClientThatDiesInTheWavesCensusLeavesTheStateAfter(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	seedTwo(b)
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, twoFiles+"verify port tcp/22\n"))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	var was map[string][]byte
	var dir string
	inner := frontCensusFn
	t.Cleanup(func() { frontCensusFn = inner })
	frontCensusFn = func(o *inventoryOptions, refs []string) (*census.Fleet, error) {
		dir = rolloutRecord(t)
		was = dirBytes(t, dir)
		return inner(o, refs)
	}
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	frontCensusFn = inner
	putBack(t, was)
	b.kv["v"] = "7" // somebody's edit since
	left := b.snapshot()
	out, _, _ := runCLI(t, "undo", filepath.Base(dir), "--yes")
	censustest.MustContain(t, out, "not undone: the captured state changed since this change (nothing was touched)")
	if ok, diff := sameBytes(left, b.snapshot()); !ok {
		t.Errorf("the undo overwrote an edit:\n%s", diff)
	}
}

// Between the change and the end of its verify census somebody may edit the
// state: the undo of the same run sees it, and leaves the machine alone.
func TestAnEditDuringTheVerifyCensusIsNotOverwritten(t *testing.T) {
	for _, mode := range []string{"--rehearse", "--yes"} {
		t.Run(mode, func(t *testing.T) {
			fl, fe := ensureFleet(t)
			b := fe.boxes["hv1/app-1"]
			seedTwo(b)
			_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, twoFiles+"verify port tcp/22\n"))
			if mode == "--yes" {
				mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			}
			inner := frontCensusFn
			t.Cleanup(func() { frontCensusFn = inner })
			left := ""
			frontCensusFn = func(o *inventoryOptions, refs []string) (*census.Fleet, error) {
				b.kv["v"] = "7" // somebody's edit
				left = b.snapshot()
				for i := range fl.hosts[0].guests {
					if g := &fl.hosts[0].guests[i]; g.name == "app-1" {
						g.inv = guestInv("app-1", 8080) // and the census does not name it
					}
				}
				return inner(o, refs)
			}
			out, _, err := runCLI(t, "ensure", "{{"+h+"}}", mode)
			frontCensusFn = inner
			if exitCodeOf(err) != 1 {
				t.Errorf("exit %d", exitCodeOf(err))
			}
			censustest.MustContain(t, out, "failed at verify", "not undone: the captured state changed since this change (nothing was touched)")
			if ok, diff := sameBytes(left, b.snapshot()); !ok {
				t.Errorf("the undo overwrote an edit:\n%s", diff)
			}
		})
	}
}

// The second apply of a rehearsal may move the state: what was captured
// before it is not what its undo compares with.
func TestARehearsalsSecondApplyMayMoveTheState(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	seedTwo(b)
	before := b.snapshot()
	fe.cmds["state"] = func(b *fakeBox, _ string) (int, []string) { return 0, []string{b.kv["v"] + b.kv["n"]} }
	fe.cmds["bump"] = func(b *fakeBox, _ string) (int, []string) {
		b.kv["v"], b.kv["n"] = "1", b.kv["n"]+"+"
		return 0, nil
	}
	fe.cmds["back"] = func(b *fakeBox, stdin string) (int, []string) {
		b.kv["v"] = strings.TrimSuffix(stdin, "\n")
		delete(b.kv, "n")
		return 0, nil
	}
	spec := strings.NewReplacer("capture kv-get v", "capture state", "apply kv-set v 1", "apply bump", "undo kv-restore v", "undo back").Replace(twoFiles)
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec))
	censustest.MustContain(t, mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse"), "# rehearsed: ")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// unseenEdit is what a result line adds where nothing could be compared.
const unseenEdit = "; the state the change left was not recorded, so it was not compared before restoring, and an edit made since would have been overwritten"

// Where the state the change left was never recorded, an edit since cannot
// be seen: the undo goes on, and both the plan and the result line say so.
func TestAnUndoThatCannotCompareSaysSo(t *testing.T) {
	for _, step := range []string{"apply", "undo"} {
		t.Run(step, func(t *testing.T) {
			_, fe := ensureFleet(t)
			h, before := twoFilesPlan(t, fe)
			b := fe.boxes["hv1/app-2"]
			fe.before = func(m, s string) {
				if m == "hv1/app-2" && s == "apply" {
					b.fail["apply"], b.fail["undo"] = true, true
				}
			}
			if step == "undo" { // the change held, and an undo of it failed at its command
				fe.before = nil
				mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
				b.fail["undo"] = true
				out, _, _ := runCLI(t, "undo", "{{c1}}", "--yes")
				censustest.MustContain(t, out, "undo failed at undo")
				censustest.MustNotContain(t, out, "was not recorded")
			} else {
				runCLI(t, "ensure", "{{"+h+"}}", "--yes")
				fe.before = nil
			}
			b.fail = map[string]bool{}
			censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}"),
				"# the state the change left was not recorded, so an edit made since cannot be detected and would be overwritten: hv1/app-2\n")
			out := mustCLI(t, "undo", "{{c1}}", "--yes")
			censustest.MustContain(t, out, " undone"+unseenEdit+"   on: hv1/app-2\n")
			if ok, diff := sameBytes(before["hv1/app-2"], b.snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// reloadSpec has a file its validation refuses when it says BROKEN, and a
// reload that is counted.
const reloadSpec = "name svc\nintent a setting\nfile /etc/svc.conf mode=0644 <<END\nnew\nEND\nvalidate svc -t\nreload svc-reload\nnot-shown nothing else\n"

func withSvc(fe *fakeEnsure) {
	fe.cmds["svc -t"] = func(b *fakeBox, _ string) (int, []string) {
		if string(b.files["/etc/svc.conf"]) == "new\n" && b.kv["strict"] != "" {
			return 1, []string{"syntax error"}
		}
		return 0, nil
	}
	fe.cmds["svc-reload"] = func(b *fakeBox, _ string) (int, []string) {
		b.reloads++
		return map[bool]int{true: 1, false: 0}[b.kv["stuck"] != "" && string(b.files["/etc/svc.conf"]) == "new\n"], nil
	}
}

// In the run that made the change, a service it neither applied anything to
// nor reloaded has not read the change, and the undo does not reload it. One
// whose reload was sent is reloaded, also when that failed.
func TestAnUndoInTheSameRunSkipsAReloadNobodyNeeds(t *testing.T) {
	for name, c := range map[string]struct {
		kv      string
		reloads int
		line    string
	}{
		"stopped at validate": {"strict", 0, "undo reload: not needed: the change did not reload\n"},
		"the reload failed":   {"stuck", 2, "undo reload: rc=0\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			withSvc(fe)
			b := fe.boxes["hv1/app-1"]
			b.kv[c.kv] = "yes"
			before := b.snapshot()
			_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, reloadSpec))
			out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			censustest.MustContain(t, out, "undo validate: rc=0\n", c.line, "undo: undone")
			if b.reloads != c.reloads {
				t.Errorf("reloaded %d times, want %d", b.reloads, c.reloads)
			}
			if ok, diff := sameBytes(before, b.snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// An apply may itself have started the service: once it was sent, the undo
// reloads, also where the change's own reload never was.
func TestAnUndoReloadsAfterAnApplyThatWasSent(t *testing.T) {
	_, fe := ensureFleet(t)
	withSvc(fe)
	b := fe.boxes["hv1/app-1"]
	b.kv["strict"], b.kv["v"] = "yes", "0"
	before := b.snapshot()
	spec := reloadSpec + "check kv-is v 1\ncapture kv-get v\napply kv-set v 1\nundo kv-restore v\n"
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec))
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	censustest.MustContain(t, out, "failed at validate", "undo validate: rc=0\nundo reload: rc=0\n", "undo: undone")
	if b.reloads != 1 {
		t.Errorf("reloaded %d times, want 1", b.reloads)
	}
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// An undo from the record of a client that died always reloads: whatever the
// record says of the change's own reload, the service may have been started
// again since, with the change in.
func TestALaterUndoAlwaysReloads(t *testing.T) {
	for name, c := range map[string]struct {
		at      string
		older   bool
		reloads int
	}{"at validate": {"validate", false, 1}, "at the reload": {"reload", false, 1}, "an older record": {"validate", true, 1}} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			withSvc(fe)
			b := fe.boxes["hv1/app-1"]
			_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, reloadSpec))
			mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			var was map[string][]byte
			var dir string
			var stopped *fakeBox
			fe.before = func(_, s string) {
				if s == c.at {
					dir = rolloutRecord(t)
					was, stopped = dirBytes(t, dir), b.clone()
				}
			}
			mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
			fe.before = nil
			if c.older {
				for f, raw := range was {
					was[f] = regexp.MustCompile(`,"reload":"not-started"`).ReplaceAll(raw, nil)
				}
			}
			putBack(t, was)
			*b = *stopped
			b.reloads = 0
			censustest.MustContain(t, mustCLI(t, "undo", filepath.Base(dir), "--yes"), "1/1 undone")
			if b.reloads != c.reloads {
				t.Errorf("reloaded %d times, want %d", b.reloads, c.reloads)
			}
		})
	}
}

// A write that failed is not a write: the proof does not say the file has
// the new bytes, and an undo command does not run for an apply that never
// did.
func TestAFailedWriteIsNotRecordedAndAnApplyThatNeverRanIsNotUndone(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-2"]
	seedTwo(b)
	seedTwo(fe.boxes["hv1/app-1"])
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	before := b.snapshot()
	b.writeErrs["/etc/b.conf"] = "no space left on device"
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "failed at write /etc/b.conf, undone reason=\"no space left on device\"   on: hv1/app-2\n")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("app-2 is not as it was:\n%s", diff)
	}
	if steps := fe.steps("hv1/app-2"); containsString(steps, "undo") {
		t.Errorf("the undo command ran, and the apply never did: %v", steps)
	}
	rec, _ := findHandle("c1")
	for _, p := range rec.Change.Converge.Machines {
		for _, f := range p.Files {
			if p.Machine == "hv1/app-2" && f.Path == "/etc/b.conf" && f.After == sha256Hex([]byte("new b\n")) {
				t.Errorf("the proof says %s was written: %+v", f.Path, p.Files)
			}
		}
	}
	if !strings.Contains(out, "hv1/app-1") {
		t.Error("the canary is not in the proof")
	}
}
