package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// What lets the next wave start: every machine before it changed and
// verified, or already so. Nothing else is evidence that the change is good.

// motdSpec changes one file, so that a machine can be unreadable.
const motdSpec = "name motd\nintent a banner\nfile /etc/motd mode=0644 <<END\nauthorised use only\nEND\nnot-shown that anyone reads it\n"

// A canary that could not be read is no canary: nothing follows it.
func TestAnUnreadCanaryStopsTheRollout(t *testing.T) {
	_, fe := ensureFleet(t)
	_, h := planOf(t, "@x-hv1/app-{1,2,3}", "--spec", writeSpec(t, motdSpec))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	fe.boxes["hv1/app-1"].readErrs["/etc/motd"] = errors.New("input/output error")
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if err == nil {
		t.Error("a roll-out whose canary was not read exited 0")
	}
	censustest.MustContain(t, out, "# wave 1 (canary): hv1/app-1\n", "1/3 unread reason=", "2/3 not started reason=\"stopped: the canary hv1/app-1 was not read (--max-fail does not count canaries)\"   on: hv1/app-{2,3}\n")
	for _, m := range []string{"hv1/app-2", "hv1/app-3"} {
		if _, ok := fe.boxes[m].files["/etc/motd"]; ok {
			t.Errorf("%s was changed after a canary nobody could read", m)
		}
	}
}

// A guest that was shut off since the plan is a machine of the roll-out all
// the same: as the canary it stops it.
func TestAnUnreachableCanaryStopsTheRollout(t *testing.T) {
	fl, fe := ensureFleet(t)
	_, h := planOf(t, "@x-hv1/app-{1,2,3}", "--spec", writeSpec(t, motdSpec))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	for i := range fl.hosts[0].guests {
		if g := &fl.hosts[0].guests[i]; g.name == "app-1" {
			g.state = "shut off"
		}
	}
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "# wave 1 (canary): hv1/app-1\n", "2/3 not started")
	if _, ok := fe.boxes["hv1/app-2"].files["/etc/motd"]; ok {
		t.Error("app-2 was changed, and the canary never was")
	}
}

// A canary that changed and could not be verified stops the roll-out, and so
// does an unverified machine in a wave.
func TestAnUnverifiedMachineStopsTheNextWave(t *testing.T) {
	fl, fe := ensureFleet(t)
	seedSched(fe)
	fe.boxes["hv1/app-3"].kv["sched"] = "mq-deadline"
	// The census after the change cannot read app-2.
	spec := []string{"--check", "kv-is sched none", "--apply", "kv-set sched none", "--undo", "kv-set sched mq-deadline",
		"--not-shown", "x", "--verify", "port tcp/22"}
	_, h := planOf(t, append([]string{"@x-hv1/app-{1,2,3}"}, spec...)...)
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	unreadable := func(name, note string) {
		for i := range fl.hosts[0].guests {
			if g := &fl.hosts[0].guests[i]; g.name == name {
				g.note = note
			}
		}
	}
	unreadable("app-2", "its census timed out")
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes", "--wave", "1")
	censustest.MustContain(t, out, "1/3 changed and verified   on: hv1/app-1\n", "1/3 changed, not verified reason=", "1/3 not started")
	if fe.boxes["hv1/app-3"].kv["sched"] != "mq-deadline" {
		t.Error("app-3 was changed after a machine nobody could verify")
	}
	// It may differ from what was found: the undo covers it.
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "2/2 undone   on: hv1/app-{1,2}\n")
	// As the canary it lets nothing start.
	unreadable("app-2", "")
	_, h = planOf(t, append([]string{"@x-hv1/app-{1,2,3}"}, spec...)...)
	unreadable("app-1", "its census timed out")
	out, _, _ = runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "1/3 changed, not verified reason=", "2/3 not started")
}

// --max-fail is for the waves: whatever it says, a canary that is no
// evidence stops the roll-out, and so does an unknown machine anywhere.
func TestMaxFailToleratesNoCanaryAndNoUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		spoil       func(*fakeBox)
		machine     string
		stopped     string
		waves, left string
	}{
		"a canary failed":   {func(b *fakeBox) { b.writeErr = "read-only file system" }, "hv1/app-1", "# stopped: the canary hv1/app-1 failed (--max-fail does not count canaries): no further wave started\n", "# wave 1 (canary): hv1/app-1\n#", "2/3 not started"},
		"a canary not read": {func(b *fakeBox) { b.readErrs[motd] = errors.New("input/output error") }, "hv1/app-1", "# stopped: the canary hv1/app-1 was not read (", "", "2/3 not started"},
		"a canary unknown":  {func(b *fakeBox) { b.hang["write"] = true }, "hv1/app-1", "# stopped: hv1/app-1 is unknown, and what was sent may still be running there (--max-fail does not count it): ", "", "2/3 not started"},
		"a wave's unknown":  {func(b *fakeBox) { b.hang["write"] = true }, "hv1/app-2", "# stopped: hv1/app-2 is unknown, ", "", "1/3 not started"},
		"a wave's failure":  {func(b *fakeBox) { b.writeErr = "read-only file system" }, "hv1/app-2", "", "# wave 3: hv1/app-3\n", "1/3 failed at write"},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			_, h := planOf(t, "@x-hv1/app-{1,2,3}", "--spec", writeSpec(t, motdSpec))
			mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
			c.spoil(fe.boxes[c.machine])
			out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes", "--wave", "1", "--max-fail", "2")
			censustest.MustContain(t, out, c.stopped, c.waves, c.left)
			if c.stopped == "" {
				censustest.MustNotContain(t, out, "# stopped")
			}
		})
	}
}

// The census query of verify is part of what is rehearsed: one that never
// names the machine, or cannot read it, shows there and not in the roll-out.
func TestTheVerifyQueryIsRehearsed(t *testing.T) {
	for name, c := range map[string]struct{ query, note, why string }{
		"named":     {"port tcp/22", "", ""},
		"not named": {"port tcp/8443", "", "failed at verify reason=\"the census does not answer port tcp/8443 for it\"; undo: undone"},
		"not read":  {"port tcp/22", "its census timed out", "failed at verify reason=\"verify port tcp/22: not read: "},
	} {
		t.Run(name, func(t *testing.T) {
			fl, fe := ensureFleet(t)
			seedSched(fe)
			_, h := planOf(t, "@x-hv1/app-1", "--check", "kv-is sched none", "--apply", "kv-set sched none", "--undo", "kv-set sched mq-deadline",
				"--not-shown", "x", "--verify", c.query)
			fl.hosts[0].guests[0].note = c.note
			before := fe.boxes["hv1/app-1"].snapshot()
			out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			if c.why == "" {
				censustest.MustContain(t, out, "\nverify "+c.query+": rc=0\n", "# rehearsed: ")
			} else {
				if exitCodeOf(err) != 1 {
					t.Errorf("exit %d", exitCodeOf(err))
				}
				censustest.MustContain(t, out, "# not rehearsed: ", c.why)
			}
			if ok, diff := sameBytes(before, fe.boxes["hv1/app-1"].snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// A check that says "would change" also after the apply cannot vouch for the
// undo: with no captured state to compare, the machine is not called undone.
func TestACheckThatNeverPassesProvesNoUndo(t *testing.T) {
	for _, failAt := range []string{"check after", "reload"} {
		fe := withFakeEnsure(t, "m")
		b := fe.boxes["m"]
		b.kv["v"] = "0"
		// A check that never passes, whatever the machine's state.
		b.fail["check"] = true
		b.fail[failAt] = true
		s := &ensureSpec{Name: "p", Intent: "p", NotShown: "p", Check: "kv-is v 1", Apply: "kv-set v 1", Reload: "true", Undo: "true"}
		p, step, _ := newConverger(s, time.Second).rehearse(&ensureMachine{Path: "m"})
		if step != failAt || b.kv["v"] != "1" {
			t.Fatalf("failed at %q with v=%s: the case is not the one meant", step, b.kv["v"])
		}
		if !strings.HasPrefix(p.Undo, notShown) {
			t.Errorf("failed at %s: undo %q, and v is still 1", failAt, p.Undo)
		}
	}
}

// Every cohort's canary goes alone, before the first wave of any.
func TestEveryCohortsCanaryGoesAloneFirst(t *testing.T) {
	fl, fe := ensureFleet(t)
	for i := range fl.hosts[0].guests {
		if g := &fl.hosts[0].guests[i]; g.name == "app-3" || g.name == "db-1" {
			g.inv.OS = &protocol.OSInfo{ID: "ubuntu", VersionID: "26.04"}
		}
	}
	_, h := planOf(t, "@x-hv1/{app-1,app-2,app-3,db-1}", "--spec", writeSpec(t, motdSpec))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/db-1")
	fe.boxes["hv1/db-1"].writeErr = "read-only file system"
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "# wave 1 (canary): hv1/app-1\n# wave 2 (canary): hv1/db-1\n# stopped: the canary hv1/db-1 failed ", "2/4 not started")
	fe.boxes["hv1/db-1"].writeErr = ""
	out = mustCLI(t, "ensure", "{{"+h+"}}", "--yes", "--json")
	var ro struct {
		Canaries []string
		Waves    [][]string
	}
	if err := json.Unmarshal([]byte(out), &ro); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ro.Canaries, " ") != "hv1/app-1 hv1/db-1" || len(ro.Waves) != 3 || strings.Join(ro.Waves[2], " ") != "hv1/app-2 hv1/app-3" {
		t.Errorf("canaries %v, waves %v", ro.Canaries, ro.Waves)
	}
}

// A hypervisor and its guests with the same OS are not one cohort: a file
// goes there another way, and a rehearsal in a guest says nothing of a host.
func TestAHostIsACohortOfItsOwn(t *testing.T) {
	_, _ = ensureFleet(t)
	out, h := planOf(t, "@x-hv1", "@x-hv1/app-1", "--spec", writeSpec(t, motdSpec))
	censustest.MustContain(t, out, "1 would change os=debian-13   on: hv1/app-1\n", " kind=host   on: hv1\n")
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	if _, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes"); codeOf(err) != "not_rehearsed" {
		t.Errorf("a host went out on a guest's rehearsal: %v", err)
	}
}
