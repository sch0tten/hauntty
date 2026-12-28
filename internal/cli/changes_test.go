package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The change record: on disk before a machine is touched, one file per
// machine, and all an undo needs.

// codeOf is a refusal's code ("" = it has none).
func codeOf(err error) string {
	if ce, ok := codedOf(err); ok {
		return ce.Code
	}
	return ""
}

// recordDirs is the change records on disk, oldest first.
func recordDirs(t *testing.T) []string {
	t.Helper()
	ds, err := filepath.Glob(filepath.Join(stateDirOf(t), "changes", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// rolloutRecord is the one record of a roll-out (not a rehearsal's).
func rolloutRecord(t *testing.T) string {
	t.Helper()
	found := ""
	for _, d := range recordDirs(t) {
		raw, err := os.ReadFile(filepath.Join(d, "change.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"kind":"roll-out"`) {
			if found != "" {
				t.Fatalf("two roll-outs are recorded: %s, %s", found, d)
			}
			found = d
		}
	}
	if found == "" {
		t.Fatal("no roll-out is recorded")
	}
	return found
}

// recordedMachines is the machines of a record and their status.
func recordedMachines(t *testing.T, dir string) map[string]string {
	t.Helper()
	fs, _ := filepath.Glob(filepath.Join(dir, "m-*.json"))
	out := map[string]string{}
	for _, f := range fs {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var u struct{ Machine, Status string }
		if err := json.Unmarshal(raw, &u); err != nil {
			t.Fatal(err)
		}
		out[u.Machine] = u.Status
	}
	return out
}

// dirBytes is every file of a directory; putBack writes them as they were:
// what a client that died at that moment left.
func dirBytes(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	out := map[string][]byte{}
	for _, f := range fs {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = raw
	}
	return out
}

func putBack(t *testing.T, was map[string][]byte) {
	t.Helper()
	for f, raw := range was {
		if err := os.WriteFile(f, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// twoFilesPlan plans twoFiles on app-1 and app-2 and rehearses it on app-1.
func twoFilesPlan(t *testing.T, fe *fakeEnsure) (string, map[string]string) {
	t.Helper()
	before := map[string]string{}
	for _, m := range []string{"hv1/app-1", "hv1/app-2"} {
		seedTwo(fe.boxes[m])
		before[m] = fe.boxes[m].snapshot()
	}
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	return h, before
}

// At every step that touches a machine, the record on disk is enough to take
// the change back, whatever the client did next: here the record of that
// moment is what is left, as after a kill, and the machine went on to the end.
func TestAClientThatDiesLeavesARecordAnUndoCanUse(t *testing.T) {
	for _, step := range []string{"write /etc/a.conf", "write /etc/b.conf", "apply", "check after"} {
		t.Run(strings.ReplaceAll(step, "/", "_"), func(t *testing.T) {
			_, fe := ensureFleet(t)
			h, before := twoFilesPlan(t, fe)
			var dir string
			var was map[string][]byte
			var stopped *fakeBox
			fe.before = func(m, s string) {
				if m == "hv1/app-2" && s == step && was == nil {
					dir = rolloutRecord(t)
					was = dirBytes(t, dir)
					stopped = fe.boxes[m].clone()
				}
			}
			mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
			fe.before = nil
			if was == nil {
				t.Fatalf("%q never ran on app-2: %v", step, fe.steps("hv1/app-2"))
			}
			putBack(t, was)
			// The machine is as the last step sent before the kill left it.
			*fe.boxes["hv1/app-2"] = *stopped
			if st := recordedMachines(t, dir); st["hv1/app-1"] != "changed" || st["hv1/app-2"] != "touching" {
				t.Errorf("the record at %q: %v", step, st)
			}
			out := mustCLI(t, "undo", filepath.Base(dir), "--yes")
			if strings.HasPrefix(step, "write") {
				censustest.MustContain(t, out, "2/2 undone   on: hv1/app-{1,2}\n") // the state was not touched yet
			} else {
				censustest.MustContain(t, out, "1/2 undone   on: hv1/app-1\n", "1/2 undone"+unseenEdit+"   on: hv1/app-2\n")
			}
			for m, b := range before {
				if ok, diff := sameBytes(b, fe.boxes[m].snapshot()); !ok {
					t.Errorf("%s is not as it was:\n%s", m, diff)
				}
			}
		})
	}
}

// The record is private, says where it is before the first machine is
// touched, and is named in the proof.
func TestTheRecordIsPrivateAndAnnounced(t *testing.T) {
	_, fe := ensureFleet(t)
	h, _ := twoFilesPlan(t, fe)
	out, stderr, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	dir := rolloutRecord(t)
	id := filepath.Base(dir)
	censustest.MustContain(t, stderr, "hauntty: change "+id+": ", dir, "hauntty undo "+id)
	censustest.MustContain(t, out, "# change "+id+": its undo data is in "+dir)
	for _, d := range []string{filepath.Dir(dir), dir} {
		if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, st.Mode(), err)
		}
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if st, err := e.Info(); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", e.Name(), st.Mode(), err)
		}
	}
	if st := recordedMachines(t, dir); len(st) != 2 || st["hv1/app-1"] != "changed" || st["hv1/app-2"] != "changed" {
		t.Errorf("the record's machines: %v", st)
	}
}

// A machine whose undo data cannot be kept is not touched.
func TestAMachineIsNotTouchedWithoutItsRecord(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	var locked string
	fe.before = func(m, s string) {
		if m == "hv1/app-2" && s == "capture" {
			locked = rolloutRecord(t)
			if err := os.Chmod(locked, 0o500); err != nil {
				t.Error(err)
			}
		}
	}
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if locked != "" {
		_ = os.Chmod(locked, 0o700)
	}
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/2 changed and verified   on: hv1/app-1\n", "1/2 failed at record reason=\"its undo data could not be kept", "nothing was touched")
	if ok, diff := sameBytes(before["hv1/app-2"], fe.boxes["hv1/app-2"].snapshot()); !ok {
		t.Errorf("app-2 was touched:\n%s", diff)
	}
}

// And with no place for a record at all, nothing starts.
func TestNoRolloutWithoutAPlaceForItsRecord(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	dir := filepath.Join(stateDirOf(t), "changes")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	_, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if codeOf(err) != "state_unwritable" || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("a roll-out with no record: %v", err)
	}
	for m, b := range before {
		if fe.boxes[m].snapshot() != b {
			t.Errorf("%s was changed", m)
		}
	}
}

// Any session of the account undoes, by the proof's name or the change's id,
// and nothing about the handles stops it.
func TestUndoDoesNotDependOnTheHandles(t *testing.T) {
	handles := func(t *testing.T) string { return handleStorePath() }
	for name, c := range map[string]struct {
		byID  bool
		spoil func(t *testing.T)
	}{
		"another caller":                 {false, func(t *testing.T) { t.Setenv("HAUNTTY_CALLER", "agent-two") }},
		"another caller, by id":          {true, func(t *testing.T) { t.Setenv("HAUNTTY_CALLER", "agent-two") }},
		"the handles are gone":           {false, func(t *testing.T) { _ = os.WriteFile(handles(t), nil, 0o600) }},
		"the handles are not a store":    {false, func(t *testing.T) { _ = os.WriteFile(handles(t), []byte("{no"), 0o600) }},
		"by id, handles are not a store": {true, func(t *testing.T) { _ = os.WriteFile(handles(t), []byte("{no"), 0o600) }},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			before := rolledOut(t, fe)
			target := "{{c1}}"
			if c.byID {
				target = filepath.Base(rolloutRecord(t))
			}
			c.spoil(t)
			out := mustCLI(t, "undo", target)
			censustest.MustContain(t, out, "nothing was changed", "on 2 machine(s): hv1/app-{1,2}")
			mustCLI(t, "undo", target, "--yes")
			for m, b := range before {
				if ok, diff := sameBytes(b, fe.boxes[m].snapshot()); !ok {
					t.Errorf("%s:\n%s", m, diff)
				}
			}
		})
	}
}

// When numbering started again, one name can be two changes: the undo says
// which, and picks neither.
func TestAnAmbiguousNameIsRefusedWithTheIDs(t *testing.T) {
	_, fe := ensureFleet(t)
	rolledOut(t, fe)
	first := filepath.Base(rolloutRecord(t))
	mustCLI(t, "undo", "{{c1}}", "--yes")
	_ = os.WriteFile(handleStorePath(), nil, 0o600)
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, twoFiles))
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	// The handles say which change is [c1] now.
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}"), "on 2 machine(s)")
	// Without them nothing does.
	_ = os.WriteFile(handleStorePath(), nil, 0o600)
	_, _, err := runCLI(t, "undo", "{{c1}}", "--yes")
	if codeOf(err) != "usage" || !strings.Contains(err.Error(), first) {
		t.Errorf("two changes named c1: %v", err)
	}
}

// Undo covers what may differ from what was found, not only what was
// verified, and the machines it put back are not undone twice.
func TestUndoCoversAMachineWhoseOwnUndoFailed(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	b := fe.boxes["hv1/app-2"]
	b.fail["check"] = false
	fe.before = func(m, s string) {
		if m == "hv1/app-2" && s == "apply" {
			b.fail["apply"], b.fail["undo"] = true, true
		}
	}
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "failed at apply, undo failed at ")
	if st := recordedMachines(t, rolloutRecord(t)); st["hv1/app-2"] != "failed" {
		t.Errorf("the record: %v", st)
	}
	fe.before = nil
	b.fail["apply"], b.fail["undo"] = false, false
	out = mustCLI(t, "undo", "{{c1}}")
	censustest.MustContain(t, out, "on 2 machine(s): hv1/app-{1,2}", "failed: hv1/app-2")
	out = mustCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, out, "1/2 undone   on: hv1/app-1\n", "1/2 undone"+unseenEdit+"   on: hv1/app-2\n")
	for m, s := range before {
		if ok, diff := sameBytes(s, fe.boxes[m].snapshot()); !ok {
			t.Errorf("%s:\n%s", m, diff)
		}
	}
	if _, _, err := runCLI(t, "undo", "{{c1}}", "--yes"); codeOf(err) != "no_targets" {
		t.Errorf("a second undo: %v", err)
	}
}

// A machine that is gone does not keep the others changed.
func TestUndoGoesOnWithoutAMachineThatIsGone(t *testing.T) {
	fl, fe := ensureFleet(t)
	before := rolledOut(t, fe)
	h := fl.hosts[0]
	kept := h.guests[:0:0]
	for _, g := range h.guests {
		if g.name != "app-1" {
			kept = append(kept, g)
		}
	}
	h.guests = kept
	out, _, err := runCLI(t, "undo", "{{c1}}", "--yes")
	if exitCodeOf(err) != 3 {
		t.Errorf("exit %d: %v", exitCodeOf(err), err)
	}
	censustest.MustContain(t, out, "1/2 undone   on: hv1/app-2\n", "1/2 unread reason=")
	if ok, diff := sameBytes(before["hv1/app-2"], fe.boxes["hv1/app-2"].snapshot()); !ok {
		t.Errorf("app-2:\n%s", diff)
	}
}

// A record someone else could have written is not carried out, and one that
// another call works on is left to it.
func TestUndoRefusesARecordItCannotTrust(t *testing.T) {
	_, fe := ensureFleet(t)
	rolledOut(t, fe)
	left := fe.boxes["hv1/app-1"].snapshot()
	dir := rolloutRecord(t)
	id := filepath.Base(dir)
	f := filepath.Join(dir, "change.json")
	_ = os.Chmod(f, 0o666)
	if _, _, err := runCLI(t, "undo", id, "--yes"); codeOf(err) != "undo_missing" || !strings.Contains(err.Error(), "written by others") {
		t.Errorf("a record others can write: %v", err)
	}
	_ = os.Chmod(f, 0o600)
	unlock, err := tryLock(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "undo", id, "--yes"); codeOf(err) != "change_in_progress" {
		t.Errorf("a change in progress: %v", err)
	}
	unlock()
	if _, _, err := runCLI(t, "undo", "20260101-000000-abcdef", "--yes"); codeOf(err) != "undo_missing" {
		t.Errorf("no such change: %v", err)
	}
	if fe.boxes["hv1/app-1"].snapshot() != left {
		t.Error("a refused undo touched a machine")
	}
	mustCLI(t, "undo", id, "--yes")
}

// signalled puts the test in the place of the signals: send returns once the
// call has acted on the signal.
func signalled(t *testing.T) (send func(os.Signal)) {
	t.Helper()
	ch := make(chan os.Signal)
	saved := ensureSignals
	t.Cleanup(func() { ensureSignals = saved })
	ensureSignals = func() (<-chan os.Signal, func()) { return ch, func() {} }
	return func(s os.Signal) {
		ch <- s
		ch <- nil // taken only after s was dealt with
	}
}

// A signal stops the roll-out before the next machine: the one in progress
// goes on to its end, the proof and the record say which were changed, and
// the undo takes them back.
func TestASignalStopsBeforeTheNextMachine(t *testing.T) {
	_, fe := ensureFleet(t)
	h, before := twoFilesPlan(t, fe)
	send := signalled(t)
	fe.before = func(m, s string) {
		if m == "hv1/app-1" && s == "apply" {
			send(syscall.SIGTERM)
		}
	}
	out, stderr, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	fe.before = nil
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, stderr, "terminated: no further machine is started")
	censustest.MustContain(t, out, "1/2 changed and verified   on: hv1/app-1\n", "1/2 not started reason=\"interrupted (terminated)\"   on: hv1/app-2\n")
	if ok, diff := sameBytes(before["hv1/app-2"], fe.boxes["hv1/app-2"].snapshot()); !ok {
		t.Errorf("app-2 was changed:\n%s", diff)
	}
	if st := recordedMachines(t, rolloutRecord(t)); len(st) != 1 || st["hv1/app-1"] != "changed" {
		t.Errorf("the record: %v", st)
	}
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone   on: hv1/app-1\n")
	if ok, diff := sameBytes(before["hv1/app-1"], fe.boxes["hv1/app-1"].snapshot()); !ok {
		t.Errorf("app-1:\n%s", diff)
	}
}

// A second signal leaves at once and says what is changed or in progress.
func TestASecondSignalLeavesAndSaysWhatIsChanged(t *testing.T) {
	_, fe := ensureFleet(t)
	h, _ := twoFilesPlan(t, fe)
	send := signalled(t)
	code := -1
	saved := ensureLeave
	t.Cleanup(func() { ensureLeave = saved })
	ensureLeave = func(c int) { code = c }
	fe.before = func(m, s string) {
		if m == "hv1/app-1" && s == "apply" {
			send(syscall.SIGINT)
			send(syscall.SIGINT)
		}
	}
	_, stderr, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if code != 130 {
		t.Errorf("left with %d", code)
	}
	censustest.MustContain(t, stderr, "left. changed, or in progress: hv1/app-1 — hauntty undo "+filepath.Base(rolloutRecord(t)))
}
