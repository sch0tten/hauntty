package cli

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// `hauntty ensure`: plan, rehearse, roll out, prove, undo — on the fake
// fleet, with the machines' state in fakeEnsure.

// The change of these tests, with flags: a value kept in a machine's state.
var kvChange = []string{"--check", "kv-is sched none", "--apply", "kv-set sched none", "--undo", "kv-set sched mq-deadline",
	"--not-shown", "devices added later"}

func seedSched(fe *fakeEnsure) {
	for _, m := range []string{"hv1/app-1", "hv1/app-2", "hv1/db-1"} {
		fe.boxes[m].kv["sched"] = "mq-deadline"
	}
	fe.boxes["hv1/app-3"].kv["sched"] = "none"
}

// planOf plans the change and returns its output and handle.
func planOf(t *testing.T, args ...string) (string, string) {
	t.Helper()
	out, stderr, err := runCLI(t, append([]string{"ensure"}, args...)...)
	if err != nil && exitCodeOf(err) != 3 {
		t.Fatalf("plan: %v\n%s\n%s", err, out, stderr)
	}
	return out, handleIn(t, out)
}

// A plan checks every machine and changes none: its lines say which would
// change (by cohort), which are already there, and which were not read.
func TestEnsurePlanChangesNothing(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	before := map[string]string{}
	for m, b := range fe.boxes {
		before[m] = b.snapshot()
	}
	out, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	censustest.MustContain(t, out,
		"machines=5 read=4 unread=1 — nothing was changed\n",
		"[u1] unread 1, not checked (say so) — the domain is shut off: hv1/web-9\n",
		"# ["+h+"] ensure adhoc-",
		"["+h+".1] 3 would change os=debian-13   on: hv1/app-{1,2} hv1/db-1\n",
		"["+h+".2] 1 already   on: hv1/app-3\n")
	for m, b := range fe.boxes {
		if b.snapshot() != before[m] {
			t.Errorf("the plan changed %s", m)
		}
		for _, s := range fe.steps(m) {
			if s != "check" {
				t.Errorf("the plan ran %q on %s", s, m)
			}
		}
	}
	if got := fe.steps("hv1/web-9"); len(got) != 0 {
		t.Errorf("a shut-off machine was checked: %v", got)
	}
	// The plan is an answer: {{aN}} is what would change, as a target too.
	rec, _ := findHandle(h)
	if rec.Plan == nil || strings.Join(answerMachines(*rec.Answer), " ") != "hv1/app-1 hv1/app-2 hv1/db-1" {
		t.Errorf("the plan's record: %+v", rec.Answer)
	}
}

// plan → rehearse → roll out → proof → undo, with the files, the cohort and
// the deadlines of the worked example: the syslog drop-in.
func TestEnsureSyslogWorkedExample(t *testing.T) {
	withAgentOut(t)
	_, fe := ensureFleet(t)
	conf := "/etc/rsyslog.d/90-hauntty-remote.conf"
	for _, m := range []string{"hv1/app-1", "hv1/app-2", "hv1/app-3", "hv1/db-1"} {
		fe.boxes[m].kv["rsyslog.enabled"] = "yes"
	}
	// app-3 has an old drop-in of the same name: its bytes come back on undo.
	fe.boxes["hv1/app-3"].files[conf] = []byte("*.* @192.0.2.9:514\n")
	fe.boxes["hv1/app-3"].modes[conf] = 0o640
	// The daemon's own syntax check, the restart, the functional test.
	fe.cmds["rsyslogd -N1"] = func(b *fakeBox, _ string) (int, []string) {
		if strings.Contains(string(b.files[conf]), "BROKEN") {
			return 1, []string{"rsyslogd: error during parsing file " + conf}
		}
		return 0, []string{"rsyslogd: End of config validation run. Bye."}
	}
	fe.cmds["systemctl restart rsyslog"] = func(b *fakeBox, _ string) (int, []string) {
		b.reloads++
		b.kv["rsyslog.loaded"] = sha256Hex(b.files[conf])
		return 0, nil
	}
	fe.cmds["systemctl is-active --quiet rsyslog"] = func(*fakeBox, string) (int, []string) { return 0, nil }
	fe.cmds["logger -t hauntty-ensure 'syslog-remote: verify'"] = func(*fakeBox, string) (int, []string) { return 0, nil }
	fe.cmds["systemctl is-enabled --quiet -- 'rsyslog'"] = func(b *fakeBox, _ string) (int, []string) {
		if b.kv["rsyslog.enabled"] == "yes" {
			return 0, nil
		}
		return 1, nil
	}
	spec := filepath.Join("testdata", "ensure", "syslog-remote.change")
	before := map[string]string{}
	for m, b := range fe.boxes {
		before[m] = b.snapshot()
	}

	// 1. The plan: db-1 has no rsyslog, so it is not for this change.
	out, h := planOf(t, "@x-hv1/*", "--spec", spec)
	censustest.MustContain(t, out,
		"["+h+".1] 3 would change os=debian-13 for=\"pkg rsyslog version=8.2302.0-1 mgr=dpkg\"   on: hv1/app-{1,2,3}\n",
		"not for this change reason=",
		"on: hv1/db-1\n",
		"[u1] unread 1, not checked (say so) — the domain is shut off: hv1/web-9\n")

	// 2. The roll-out is refused until the cohort is rehearsed.
	seen := len(fe.log)
	_, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if ce, ok := codedOf(err); !ok || ce.Code != "not_rehearsed" || !strings.Contains(ce.Hint, "--rehearse=hv1/app-1") {
		t.Fatalf("an unrehearsed roll-out: %v", err)
	}
	if len(fe.log) != seen || len(fe.touched()) != 3 { // the plan's checks only, on the three it is for
		t.Errorf("a refused roll-out reached a machine: %v", fe.log)
	}

	// 3. The rehearsal, on the canary: validate before reload, the second
	// pass says already, the undo puts the machine back as it was.
	out = mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	censustest.MustContain(t, out, "rehearsal syslog-remote", "on hv1/app-1", "# rehearsed: changed, already on a second pass, undone, left as found")
	// The files are the check: no check command runs, each read is one.
	steps := strings.Join(fe.steps("hv1/app-1"), ",")
	r := "read " + conf
	look := r + ",check owner " + conf // the plan's check, and the rehearsal's first
	if want := look + "," + look + ",write " + conf + ",validate,reload,verify,persist," + r + "," + r + "," + r + "," + r + ",undo remove,undo validate,undo reload," + r; steps != want {
		t.Errorf("the rehearsal's steps:\n%s\nwant within it:\n%s", steps, want)
	}
	if b := fe.boxes["hv1/app-1"]; withoutLoaded(b) != before["hv1/app-1"] {
		t.Errorf("the canary was not left as found:\n%s\nwas:\n%s", b.snapshot(), before["hv1/app-1"])
	}

	// 4. The roll-out: the canary first, then a wave; a proof per machine.
	out = mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out,
		"# wave 1 (canary): hv1/app-1\n# wave 2: hv1/app-{2,3}\n",
		"rehearsed on hv1/app-1@",
		"3/3 changed and verified   on: hv1/app-{1,2,3}\n",
		"detail: "+conf+" absent→sha256:",
		"validate rc=0 · reload rc=0   on: hv1/app-{1,2}\n",
		"detail: "+conf+" sha256:",
		"not shown: that 192.0.2.4 receives the messages",
		"uid=0 gid=0 mode=0644", // the owner the change spec sets, as read back
		"of a file, its bytes, owner, group and mode are compared, and nothing else",
		"hauntty undo '{{c1}}' takes it back")
	if !strings.HasPrefix(nextHint, "hauntty changed '@x-hv1/*'   (every census difference since your first look") {
		t.Errorf("the step after a roll-out: %q", nextHint)
	}
	for _, m := range []string{"hv1/app-1", "hv1/app-2", "hv1/app-3"} {
		if got := string(fe.boxes[m].files[conf]); !strings.Contains(got, "*.* @@192.0.2.4:514") {
			t.Errorf("%s holds %q", m, got)
		}
	}
	if fe.boxes["hv1/db-1"].snapshot() != before["hv1/db-1"] {
		t.Error("a machine the plan said is not for this change was changed")
	}
	rec, _ := findHandle("c1")
	if rec.Change == nil || rec.Change.Converge == nil || len(rec.Change.Converge.Machines) != 3 || len(rec.Change.Converge.Rehearsed) != 1 {
		t.Fatalf("the proof's record: %+v", rec.Change)
	}
	for _, p := range rec.Change.Converge.Machines {
		if p.Started == "" || p.Ended == "" || len(p.Files) != 1 || p.Files[0].After != sha256Hex(fe.boxes[p.Machine].files[conf]) {
			t.Errorf("the proof of %s: %+v", p.Machine, p)
		}
	}
	if b := fe.boxes["hv1/app-2"]; b.reloads != 1 || b.kv["rsyslog.loaded"] != sha256Hex(b.files[conf]) {
		t.Errorf("app-2 was reloaded %d times (the rehearsal ran on app-1 only), and loaded %s", b.reloads, b.kv["rsyslog.loaded"])
	}

	// 5. The proof in a report, by reference.
	dir := t.TempDir()
	tpl, report := filepath.Join(dir, "r.tpl"), filepath.Join(dir, "r.md")
	_ = os.WriteFile(tpl, []byte("changed: {{c1}}\n{{c1.proof}}\n"), 0o644)
	mustCLI(t, "fill", tpl, "-o", report)
	got, _ := os.ReadFile(report)
	censustest.MustContain(t, string(got), "changed: app-1, app-2, app-3", "3/3 changed and verified", "not shown: that 192.0.2.4")

	// 6. Undo: a plan first; then the files' previous bytes, validate
	// before reload, and the check that it would change again.
	out = mustCLI(t, "undo", "{{c1}}")
	censustest.MustContain(t, out, "nothing was changed", "would restore "+conf, "then validate (rsyslogd -N1) before reload (systemctl restart rsyslog)")
	out = mustCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, out, "3/3 undone   on: hv1/app-{1,2,3}\n", "undo validate rc=0 · undo reload rc=0")
	for _, m := range []string{"hv1/app-1", "hv1/app-2", "hv1/app-3"} {
		b := fe.boxes[m]
		if withoutLoaded(b) != before[m] {
			t.Errorf("%s after the undo:\n%s\nwas:\n%s", m, b.snapshot(), before[m])
		}
	}
}

// The roll-out stops on the first failure; a machine that fails at a step
// is undone (its files back, its undo run, validate before reload), and the
// summary groups the machines by outcome.
func TestEnsureRolloutStopsAndUndoes(t *testing.T) {
	fl, fe := ensureFleet(t)
	_ = fl
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	fe.boxes["hv1/app-2"].fail["apply"] = true
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes", "--wave", "1")
	if exitCodeOf(err) != 1 {
		t.Fatalf("a failed roll-out exited %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out,
		"# wave 1 (canary): hv1/app-1\n# wave 2: hv1/app-2\n# stopped after 1 failure(s) (--max-fail 0): no further wave started\n",
		"1/3 changed and verified   on: hv1/app-1\n",
		// kvChange has no capture: its check was never seen to pass there.
		"1/3 failed at apply, not shown to be as before: ", " reason=\"rc=1 apply: failed by the test\"   on: hv1/app-2\n",
		"1/3 not started reason=\"stopped after 1 failure(s) (--max-fail 0)\"   on: hv1/db-1\n")
	if fe.boxes["hv1/app-2"].kv["sched"] != "mq-deadline" || len(fe.steps("hv1/db-1")) != 1 {
		t.Errorf("app-2 %v, db-1 steps %v", fe.boxes["hv1/app-2"].kv, fe.steps("hv1/db-1"))
	}
	rec, _ := findHandle("c1")
	if strings.Join(rec.Change.Changed, " ") != "hv1/app-1" || strings.Join(rec.Change.Failed, " ") != "hv1/app-2 hv1/db-1" {
		t.Errorf("changed %v failed %v", rec.Change.Changed, rec.Change.Failed)
	}
	// --max-fail 1 does not count the canary, which is app-2 now that app-1 is
	// already so (what it does count: TestMaxFailToleratesNoCanaryAndNoUnknown).
	_, h2 := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	out, _, _ = runCLI(t, "ensure", "{{"+h2+"}}", "--yes", "--wave", "1", "--max-fail", "1")
	censustest.MustContain(t, out, "# stopped: the canary hv1/app-2 failed ", "1/2 not started", "1/2 failed at apply, not shown to be as before: ")
}

// A step past its deadline on a host was stopped there and failed: nothing
// after it ran, and the machine was undone.
func TestEnsureStepPastItsDeadline(t *testing.T) {
	_, fe := ensureFleet(t)
	spec := writeSpec(t, "name late\nintent a reload that hangs\ncheck kv-is x 1\ncapture kv-get x\napply kv-set x 1\nundo kv-restore x\n"+
		"validate true\nreload true\nverify true\nnot-shown nothing else\n")
	_, h := planOf(t, "@x-hv1", "--spec", spec)
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	rehearsed := len(fe.steps("hv1"))
	fe.boxes["hv1"].hang["validate"] = true
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "failed at validate, undone reason=\"past its deadline (stopped there; nothing after it ran)\"   on: hv1\n")
	if got := strings.Join(fe.steps("hv1")[rehearsed:], ","); strings.Contains(strings.ReplaceAll(got, "undo reload", ""), "reload") || strings.Contains(got, "verify") {
		t.Errorf("steps after the deadline ran: %s", got)
	}
	if v := fe.boxes["hv1"].kv["x"]; v != "" {
		t.Errorf("not undone: %v", fe.boxes["hv1"].kv)
	}
}

// withoutLoaded is a machine's snapshot without what a restart leaves: the
// one thing an undo cannot take back is that the daemon was restarted (it
// was, again, with the previous configuration).
func withoutLoaded(b *fakeBox) string {
	saved := b.kv["rsyslog.loaded"]
	delete(b.kv, "rsyslog.loaded")
	s := b.snapshot()
	if saved != "" {
		b.kv["rsyslog.loaded"] = saved
	}
	return s
}

func writeSpec(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.change")
	if err := os.WriteFile(p, []byte(specHeader+"\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Every refusal of ensure and undo, each before anything is changed.
func TestEnsureRefusals(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	ask := handleIn(t, mustCLI(t, "ask", "@x-hv1/app-1", "port tcp/22"))
	noUndo := []string{"--check", "kv-is a 1", "--apply", "kv-set a 1", "--not-shown", "x"}
	_, hNoUndo := planOf(t, append([]string{"@x-hv1/app-1"}, noUndo...)...)
	_, hNoNote := planOf(t, "@x-hv1/app-1", "--check", "kv-is a 1", "--apply", "kv-set a 1", "--undo", "kv-set a 0")
	key := filepath.Join(t.TempDir(), "id.pub")
	_ = os.WriteFile(key, []byte("-----BEGIN OPENSSH "+"PRIVATE"+" KEY-----\nabc\n"), 0o600)
	notKey := filepath.Join(t.TempDir(), "notkey")
	_ = os.WriteFile(notKey, []byte("hello\n"), 0o600)
	spec := filepath.Join("testdata", "ensure", "syslog-remote.change")
	fe.log = nil
	for _, c := range []struct {
		args []string
		code string
		want string
	}{
		{[]string{"ensure", "@x-hv1/app-1"}, "usage", "no change"},
		{[]string{"ensure", "--check", "true", "--apply", "true"}, "usage", "no target"},
		{[]string{"ensure", "@x-hv1/app-1", "--check", "true"}, "usage", "at least --check '<command>' and --apply"},
		{[]string{"ensure", "@x-hv1/app-1", "--spec", spec, "sched=none"}, "usage", "one of them"},
		{[]string{"ensure", "@x-hv1/app-1", "--spec", spec, "--persist"}, "usage", "--persist belongs to a recipe"},
		{[]string{"ensure", "@x-hv1/app-1", "--spec", spec, "--stdin-file", key}, "usage", "--stdin-file feeds the ssh-key recipe"},
		{[]string{"ensure", "@x-hv1/app-1", "--spec", spec, "--not-shown", "x"}, "usage", "--not-shown is for a change made with the flags"},
		{[]string{"ensure", "sched=none", "@x-hv1/app-1"}, "usage", "one recipe (quoted) as the last argument"},
		{[]string{"ensure", "@x-hv1/app-1", "sched=none", "--max-fail", "2"}, "usage", "--max-fail and --wave shape a roll-out"},
		{[]string{"ensure", "{{" + h + "}}", "--yes", "--max-fail", "-1"}, "usage", "0 or more"},
		{[]string{"ensure", "{{" + h + "}}", "--yes", "--rehearse"}, "usage", "rehearse first, then roll out"},
		{[]string{"ensure", "@x-hv1/app-1", "--yes"}, "usage", "no machine typed by hand"},
		{[]string{"ensure", "{{" + h + "}}", "@x-hv1/app-2", "--yes"}, "usage", "no machine typed by hand"},
		{[]string{"ensure", "{{" + ask + "}}", "--yes"}, "usage", "is an answer, not a plan of hauntty ensure"},
		{[]string{"ensure", "{{" + h + ".9}}", "--yes"}, "usage", "has no line 9"},
		{[]string{"ensure", "{{" + h + ".2}}", "--yes"}, "no_targets", "names no machine the plan said would change"},
		{[]string{"ensure", "{{" + h + "}}", "--yes", "--check", "kv-is sched none", "--apply", "kv-set sched kyber"}, "spec_mismatch", "is not the one"},
		{[]string{"ensure", "{{" + hNoUndo + "}}", "--rehearse"}, "no_undo", "no undo"},
		{[]string{"ensure", "{{" + hNoNote + "}}", "--rehearse"}, "usage", "ALWAYS STATE WHAT THE PROOF DOES NOT SHOW"},
		{[]string{"ensure", "{{" + h + "}}", "--rehearse=hv1/app-3"}, "usage", "not a machine the plan [" + h + "] said would change"},
		{[]string{"ensure", "{{" + h + "}}", "--yes"}, "not_rehearsed", "a change is shipped only to a cohort it was rehearsed on"},
		{[]string{"ensure", "@x-hv1/app-1", "sched=No"}, "usage", "is not a scheduler name"},
		{[]string{"ensure", "@x-hv1/app-1", "sysctl vm.swappiness"}, "usage", "is not <key>=<value>"},
		{[]string{"ensure", "@x-hv1/app-1", "sysctl vm.swappiness=1;reboot"}, "usage", "letters, digits"},
		{[]string{"ensure", "@x-hv1/app-1", "unit chronyd.service running"}, "usage", "enabled, disabled or masked"},
		{[]string{"ensure", "@x-hv1/app-1", "unit chronyd.service enabled", "--persist"}, "usage", "kept across reboots already"},
		{[]string{"ensure", "@x-hv1/app-1", "line etc/hosts present x"}, "usage", "a path is absolute"},
		{[]string{"ensure", "@x-hv1/app-1", "line /etc/hosts maybe x"}, "usage", "present|absent"},
		{[]string{"ensure", "@x-hv1/app-1", "ssh-key ops"}, "usage", "the key comes from --stdin-file"},
		{[]string{"ensure", "@x-hv1/app-1", "ssh-key ops", "--stdin-file", key}, "usage", "PRIVATE key"},
		{[]string{"ensure", "@x-hv1/app-1", "ssh-key ops", "--stdin-file", notKey}, "usage", "not one public key line"},
		{[]string{"ensure", "@x-hv1/app-1", "ssh-key Root", "--stdin-file", notKey}, "usage", "is not a user name"},
		{[]string{"ensure", "@x-hv1/app-1", "sched=none", "--stdin-file", notKey}, "usage", "takes none"},
		{[]string{"undo", "{{" + ask + "}}"}, "usage", "undo takes a proof of hauntty ensure"},
		{[]string{"undo", "{{c99}}"}, "usage", "no such handle"},
	} {
		out, _, err := runCLI(t, c.args...)
		ce, ok := codedOf(err)
		if !ok || ce.Code != c.code || !strings.Contains(ce.Msg+" "+ce.Hint, c.want) {
			t.Errorf("hauntty %s: %v, want %s %q\n%s", strings.Join(c.args, " "), err, c.code, c.want, out)
		}
	}
	if len(fe.log) != 0 {
		t.Errorf("a refused call reached a machine: %v", fe.log)
	}
}

// A plan is the caller's, and it is acted on while it is fresh.
func TestEnsurePlanIsTheCallersAndFresh(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	// Another caller: refused by name.
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	if _, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse"); err == nil || !strings.Contains(err.Error(), "made by another caller") {
		t.Errorf("another caller's plan: %v", err)
	}
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	// Older than an answer used as a target may be: refused, plan again.
	_ = updateHandles(func(hs *handleStore) bool {
		for i := range hs.Records {
			if hs.Records[i].Handle == h {
				hs.Records[i].Taken = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			}
		}
		return true
	})
	if _, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse"); err == nil || !strings.Contains(err.Error(), "older than") {
		t.Errorf("a stale plan: %v", err)
	}
	// The change spec it names is gone: refused, plan again.
	_, h2 := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	dir, _ := ensureDir()
	files, _ := filepath.Glob(filepath.Join(dir, "spec-*.json"))
	for _, f := range files {
		os.Remove(f)
	}
	if _, _, err := runCLI(t, "ensure", "{{"+h2+"}}", "--rehearse"); err == nil || !strings.Contains(err.Error(), "plan again") {
		t.Errorf("a plan whose spec is gone: %v", err)
	}
	if steps := fe.steps("hv1/app-1"); slices.Contains(steps, "apply") {
		t.Errorf("a refused rehearsal applied: %v", steps)
	}
}

// A rehearsal that fails is not recorded: the roll-out stays refused. The
// machine is undone either way.
func TestEnsureFailedRehearsalBlocksTheRollout(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	_, h := planOf(t, append([]string{"@x-hv1/*"}, kvChange...)...)
	// An apply that is not idempotent: the second run breaks it.
	runs := 0
	fe.cmds["kv-set sched none"] = func(b *fakeBox, _ string) (int, []string) {
		runs++
		b.kv["sched"] = map[bool]string{true: "none", false: "none none"}[runs == 1]
		return 0, nil
	}
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if exitCodeOf(err) != 1 {
		t.Fatalf("a failed rehearsal exited %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "# not rehearsed: failed at again", "the apply is not idempotent", "undo: undone")
	if fe.boxes["hv1/app-1"].kv["sched"] != "mq-deadline" {
		t.Errorf("the canary was not undone: %v", fe.boxes["hv1/app-1"].kv)
	}
	if _, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes"); err == nil || !strings.Contains(err.Error(), "no standing rehearsal") {
		t.Errorf("a roll-out after a failed rehearsal: %v", err)
	}
}

// Undo from the record: a machine whose file changed since the change is
// reported and not touched.
func TestUndoLeavesAFileChangedSince(t *testing.T) {
	_, fe := ensureFleet(t)
	spec := writeSpec(t, "name motd\nintent a banner\nfile /etc/motd mode=0644 <<END\nauthorised use only\nEND\nnot-shown that anyone reads it\n")
	fe.boxes["hv1/app-1"].files["/etc/motd"] = []byte("welcome\n")
	fe.boxes["hv1/app-1"].modes["/etc/motd"] = 0o644
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", spec)
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	fe.boxes["hv1/app-2"].files["/etc/motd"] = []byte("edited by hand\n")
	out, _, err := runCLI(t, "undo", "{{c1}}", "--yes", "--max-fail", "5")
	if exitCodeOf(err) != 1 {
		t.Errorf("an undo that left a machine exited %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "1/2 undone   on: hv1/app-1\n", "1/2 failed at undo reason=\"not undone: /etc/motd changed since this change wrote it (nothing was touched)\"   on: hv1/app-2\n")
	if string(fe.boxes["hv1/app-1"].files["/etc/motd"]) != "welcome\n" || string(fe.boxes["hv1/app-2"].files["/etc/motd"]) != "edited by hand\n" {
		t.Errorf("after the undo: %q %q", fe.boxes["hv1/app-1"].files["/etc/motd"], fe.boxes["hv1/app-2"].files["/etc/motd"])
	}
	if _, ok := fe.boxes["hv1/app-2"].files["/etc/motd"]; !ok {
		t.Error("a file changed since was removed")
	}
	// An undo is itself a proof, and not undone again.
	if _, _, err := runCLI(t, "undo", "{{c2}}"); err == nil || !strings.Contains(err.Error(), "is itself an undo") {
		t.Errorf("undo of an undo: %v", err)
	}
}

// The ssh-key recipe: the guest agent's own calls where the guest has
// them, the shell elsewhere; the route is part of the cohort.
func TestEnsureSSHKeyRoutes(t *testing.T) {
	_, fe := ensureFleet(t)
	fe.boxes["hv1/app-1"].native = true
	key := filepath.Join(t.TempDir(), "id.pub")
	_ = os.WriteFile(key, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example\n"), 0o644)
	sk, _ := sshKeyRecipe("ops", []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example"), false)
	fe.cmds[sk.Check] = func(b *fakeBox, _ string) (int, []string) { return 1, nil }
	out, h := planOf(t, "@x-hv1/app-{1,2}", "ssh-key ops", "--stdin-file", key)
	censustest.MustContain(t, out, "1 would change os=debian-13 via=agent-ssh   on: hv1/app-1\n", "1 would change os=debian-13 via=shell   on: hv1/app-2\n")
	censustest.MustNotContain(t, out, "AAAAC3")
	out = mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	censustest.MustContain(t, out, "apply agent-ssh add", "undo agent-ssh remove", "# rehearsed")
	if len(fe.boxes["hv1/app-1"].keys) != 0 {
		t.Errorf("the rehearsal left keys: %v", fe.boxes["hv1/app-1"].keys)
	}
	// The shell cohort has no rehearsal: refused, with the command.
	_, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	if ce, ok := codedOf(err); !ok || ce.Code != "not_rehearsed" || !strings.Contains(ce.Msg, "via=shell") || !strings.Contains(ce.Hint, "--rehearse=hv1/app-2") {
		t.Errorf("one cohort rehearsed of two: %v", err)
	}
	// Its own line rolls out.
	out = mustCLI(t, "ensure", "{{"+h+".1}}", "--yes")
	censustest.MustContain(t, out, "1/1 changed and verified   on: hv1/app-1\n", "via=agent-ssh")
	if len(fe.boxes["hv1/app-1"].keys) != 1 {
		t.Errorf("keys after the roll-out: %v", fe.boxes["hv1/app-1"].keys)
	}
}

// The card is generated from the table, names every recipe, contacts
// nothing and stays under 1 KiB.
func TestEnsureRecipeCard(t *testing.T) {
	out := mustCLI(t, "ensure", "--recipes")
	if len(out) > 1024 {
		t.Errorf("the card is %d bytes; at most 1024", len(out))
	}
	for _, r := range recipes {
		if !strings.Contains(out, r.form+": ") {
			t.Errorf("the card does not name %s", r.form)
		}
		if _, _, ok := recipeOf(strings.Fields(strings.ReplaceAll(r.form, "=", "= "))[0] + " x"); !ok && r.name != "sched" {
			t.Errorf("%s does not start a recipe", r.name)
		}
	}
	censustest.MustContain(t, out, "none on current kernels, noop on older ones")
}

// Every recipe is a spec, through the one path: it validates, and what it
// checks, captures and undoes is said.
func TestEnsureRecipesAreSpecs(t *testing.T) {
	key := []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example")
	for arg, want := range map[string]string{
		"sched=none":                             "sched-none",
		"sysctl vm.swappiness=10":                "sysctl-vm.swappiness",
		"unit chronyd.service enabled":           "unit-chronyd.service-enabled",
		"line /etc/hosts present 192.0.2.4 logs": "line-hosts-present",
		"ssh-key ops":                            "ssh-key-ops",
	} {
		r, args, ok := recipeOf(arg)
		if !ok {
			t.Fatalf("%q is no recipe", arg)
		}
		var k []byte
		if r.name == "ssh-key" {
			k = key
		}
		s, err := r.build(args, k, false)
		if err != nil || s.Name != want || s.NotShown == "" || !s.undoKnown() || s.rehearsable() != nil {
			t.Errorf("%s: %+v %v", arg, s, err)
		}
	}
	s, _ := schedRecipe("none", nil, true)
	if len(s.Files) != 1 || !strings.Contains(string(s.Files[0].Content), `ATTR{queue/scheduler}="none"`) || s.persistCommand() == "" {
		t.Errorf("sched --persist: %+v", s.Files)
	}
	s, _ = sysctlRecipe("net.ipv4.ip_local_port_range=32768   60999", nil, true)
	if string(s.Files[0].Content) != "# written by hauntty ensure\nnet.ipv4.ip_local_port_range = 32768 60999\n" {
		t.Errorf("sysctl --persist: %q", s.Files[0].Content)
	}
}

// The change spec format: strict, with a line number, before anything connects.
func TestEnsureSpecFormat(t *testing.T) {
	s, err := readSpecFile(filepath.Join("testdata", "ensure", "syslog-remote.change"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "syslog-remote" || len(s.Files) != 1 || s.Files[0].Mode != 0o644 || s.Files[0].Owner != "root:root" ||
		string(s.Files[0].Content) != "# written by hauntty ensure syslog-remote: every message to the log server\n*.* @@192.0.2.4:514\n" ||
		s.Validate != "rsyslogd -N1" || len(s.Persist) != 2 || s.timeout() != time.Minute || s.For != "pkg rsyslog version=*" {
		t.Errorf("the worked example read as %+v", s)
	}
	if s.persistCommand() != "test -f '/etc/rsyslog.d/90-hauntty-remote.conf' && systemctl is-enabled --quiet -- 'rsyslog'" {
		t.Errorf("persist: %q", s.persistCommand())
	}
	q, _ := parseSpec("q", []byte(specHeader+"\nname a\nintent b\ncheck true\napply true\nundo true\nverify unit rsyslog.service state=active\nnot-shown c\n"), ".")
	if q == nil || q.VerifyQuery != "unit rsyslog.service state=active" || q.Verify != "" {
		t.Errorf("a verify that is a query: %+v", q)
	}
	base := "name a\nintent b\ncheck true\napply true\nundo true\nnot-shown c\n"
	for body, want := range map[string]string{
		"":                                      "empty",
		"hauntty change 2\n":                    "not \"hauntty change 1\"",
		specHeader + "\n" + base + "relaod x\n": "x.change:8: unknown key \"relaod\"",
		specHeader + "\n" + base + "name z\n":   "name is stated twice (first on line 2)",
		specHeader + "\n" + base + "file /etc/x <<END\nabc\n":                      "the block <<END is not closed",
		specHeader + "\n" + base + "reload systemctl reload x\n":                   "ALWAYS VALIDATE BEFORE RELOAD",
		specHeader + "\n" + base + "file etc/x <<END\nx\nEND\n":                    "a path is absolute",
		specHeader + "\n" + base + "file /etc/../x <<END\nx\nEND\n":                "a path is clean",
		specHeader + "\n" + base + "file /etc/x mode=999 <<END\nx\nEND\n":          "not an octal mode",
		specHeader + "\n" + base + "file /etc/x\n":                                 "has no content",
		specHeader + "\n" + base + "for prot tcp/22\n":                             "is not a census query",
		specHeader + "\n" + base + "persist reboot\n":                              "persist is `file <path>`",
		specHeader + "\n" + base + "timeout soon\n":                                "is not a duration",
		specHeader + "\n" + base + "timeout 2h\n":                                  "at most 30m",
		specHeader + "\nname a\nintent b\nnot-shown c\n":                           "nothing changes",
		specHeader + "\nname a\nintent b\napply true\nnot-shown c\n":               "nothing is checked",
		specHeader + "\nname A_b\nintent b\ncheck true\napply true\nnot-shown c\n": "lower-case letters",
		specHeader + "\nname a\nintent b\ncheck true\napply true\n":                "ALWAYS STATE WHAT THE PROOF DOES NOT SHOW",
		specHeader + "\n" + base + "line /etc/x present a\nline /etc/x absent b\n": "written twice",
	} {
		p := filepath.Join(t.TempDir(), "x.change")
		_ = os.WriteFile(p, []byte(body), 0o644)
		_, err := readSpecFile(p)
		if ce, ok := codedOf(err); !ok || ce.Code != "spec_invalid" || !strings.Contains(ce.Msg, want) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
}

// The property a rehearsal promises: whatever the change spec and wherever it
// fails, the machine is left byte-identical — its files, their owners and
// modes, and its state — unless the undo itself is what failed, or a command may still
// be running, which it says; and "undone" is still true when every command
// it sent has ended.
func TestEnsureRehearsalLeavesTheMachineByteIdentical(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	t.Setenv("HOME", t.TempDir())
	rng := rand.New(rand.NewSource(11))
	words := []string{"capture", "write", "apply", "owner", "validate", "reload", "verify", "persist", "check", "again:", ""}
	for i := 0; i < 400; i++ {
		fe := withFakeEnsure(t, "m")
		b := fe.boxes["m"]
		s := &ensureSpec{Name: "p", Intent: "p", NotShown: "p"}
		// State the change touches, and the files it writes.
		if rng.Intn(2) == 0 {
			s.Check, s.Capture, s.Apply, s.Undo = "kv-is v 1", "kv-get v", "kv-set v 1", "kv-restore v"
			if rng.Intn(2) == 0 {
				b.kv["v"] = fmt.Sprint(rng.Intn(5) + 2)
			}
		}
		for j, n := 0, rng.Intn(3); j < n; j++ {
			p := fmt.Sprintf("/etc/f%d", j)
			f := ensureFile{Path: p}
			switch rng.Intn(3) {
			case 0:
				f.Content, f.Mode = randBytes(rng), []uint32{0, 0o600, 0o644}[rng.Intn(3)]
			case 1:
				f.State, f.Line = "present", "line-"+fmt.Sprint(rng.Intn(3))
			default:
				f.State, f.Line = "absent", "line-"+fmt.Sprint(rng.Intn(3))
			}
			if rng.Intn(4) == 0 {
				f.Owner = "root"
			}
			s.Files = append(s.Files, f)
			if rng.Intn(2) == 0 {
				prev := randBytes(rng)
				if rng.Intn(2) == 0 {
					prev = append(prev, "\nline-1\nline-2"...)
				}
				b.files[p], b.modes[p] = prev, []uint32{0, 0o600, 0o640, 0o644, 0o2755}[rng.Intn(5)]
				b.owners[p] = []string{"root:root", "app:web", "root:adm"}[rng.Intn(3)]
			}
		}
		if len(s.Files) == 0 && s.Apply == "" {
			s.Check, s.Apply, s.Undo = "kv-is w 1", "kv-set w 1", "kv-set w 0"
			b.kv["w"] = "0"
		}
		if rng.Intn(2) == 0 {
			s.Validate, s.Reload = "true", "kv-set reloaded yes"
			b.kv["reloaded"] = "no"
			s.Reload = "true"
		}
		if rng.Intn(3) == 0 {
			s.Verify = "true"
		}
		if rng.Intn(3) == 0 && len(s.Files) > 0 && s.Files[0].whole() {
			s.Persist = []string{"file " + s.Files[0].Path}
		}
		if err := s.validate("p"); err != nil {
			t.Fatalf("case %d: the generated spec is not valid: %v", i, err)
		}
		// One undo command in five exits 0 and restores nothing.
		lies := s.Undo != "" && rng.Intn(5) == 0
		if lies {
			s.Undo = "true"
		}
		fail := words[rng.Intn(len(words))]
		switch {
		case fail == "write":
			if rng.Intn(2) == 0 {
				b.writeErr = "disk full"
			}
		case fail != "":
			b.fail[fail] = true
		}
		// A guest or a host; one in five has a step that outlives its deadline.
		m := &ensureMachine{Path: "m"}
		if rng.Intn(2) == 0 {
			m.guest = "m"
		}
		late := ""
		if rng.Intn(5) == 0 {
			late = []string{"capture", "write", "apply", "owner", "validate", "reload", "verify", "check", "again:", "undo"}[rng.Intn(10)]
			b.hang[late] = true
		}
		before := b.snapshot()
		conv := newConverger(s, time.Second)
		p, step, why := conv.rehearse(m)
		ok, diff := sameBytes(before, b.snapshot())
		// What it says holds also once every command it sent has ended.
		fe.settle("m")
		if same, late := sameBytes(before, b.snapshot()); p.Undo == undone && !same {
			t.Fatalf("case %d (spec %s): reported undone, and it is not once its commands ended:\n%s\nsteps: %v", i, specJSON(s), late, fe.steps("m"))
		}
		if !ok && !strings.HasPrefix(p.Undo, "undo failed") && !strings.HasPrefix(p.Undo, notShown) && p.Outcome != "unknown" {
			t.Fatalf("case %d (fail %q, spec %s): the rehearsal (failed at %q: %s; undo %q) left the machine changed:\n%s\nsteps: %v",
				i, fail, specJSON(s), step, why, p.Undo, diff, fe.steps("m"))
		}
		if !ok && step == "" {
			t.Fatalf("case %d: a rehearsal that left the machine changed held:\n%s", i, diff)
		}
		if fail == "" && !lies && late == "" && b.writeErr == "" && step != "" && !strings.Contains(why, "already in the wanted state") {
			t.Fatalf("case %d: a rehearsal with nothing made to fail failed at %s: %s (%s)", i, step, why, specJSON(s))
		}
	}
}

func randBytes(rng *rand.Rand) []byte {
	b := make([]byte, rng.Intn(40))
	for i := range b {
		b[i] = "abc\n xyz"[rng.Intn(8)]
	}
	return b
}

func specJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// --json is one object per call, and it is what the schema says.
func TestEnsureJSONMatchesItsSchema(t *testing.T) {
	_, fe := ensureFleet(t)
	seedSched(fe)
	text, err := schemaText("ensure")
	if err != nil {
		t.Fatal(err)
	}
	schema := censustest.ParseSchema(t, text)
	decode := func(args ...string) any {
		t.Helper()
		out, _, _ := runCLI(t, args...)
		var v any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("hauntty %s --json is not one JSON object: %v\n%s", strings.Join(args, " "), err, out)
		}
		censustest.ValidateJSON(t, schema, v, strings.Join(args, " "))
		return v
	}
	plan := decode(append([]string{"ensure", "@x-hv1/*", "--json"}, kvChange...)...).(map[string]any)
	h, _ := plan["handle"].(string)
	if h == "" || len(plan["lines"].([]any)) != 2 {
		t.Fatalf("the plan: %v", plan)
	}
	if r := decode("ensure", "{{"+h+"}}", "--rehearse", "--json").(map[string]any); r["held"] != true {
		t.Errorf("the rehearsal: %v", r)
	}
	ro := decode("ensure", "{{"+h+"}}", "--yes", "--json").(map[string]any)
	if ro["handle"] != "c1" || len(ro["machines"].([]any)) != 3 {
		t.Errorf("the roll-out: %v", ro)
	}
	decode("undo", "{{c1}}", "--yes", "--json")
	if out := mustCLI(t, "ensure", "--schema"); out != text {
		t.Error("ensure --schema is not the schema")
	}
}
