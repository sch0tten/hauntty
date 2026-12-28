package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a change may do to a file besides its bytes: nothing. Its owner, its
// group and its mode are kept, a symlink is not written over, and a machine
// is as it was found only when all of them are.

const motd = "/etc/motd"

// motdKept is motdSpec with no mode: an existing file keeps its own.
const motdKept = "name motd\nintent a banner\nfile /etc/motd <<END\nauthorised use only\nEND\nnot-shown that anyone reads it\n"

// owned puts a file with an owner and a mode on a machine.
func owned(b *fakeBox, path, data, owner string, mode uint32) {
	b.files[path], b.owners[path], b.modes[path] = []byte(data), owner, mode
}

// A file of a service's account in a guest, where the writer is root: the
// change, its rehearsal and its undo all leave whose it is and its mode.
func TestAWriteKeepsOwnerGroupAndMode(t *testing.T) {
	for name, mode := range map[string]uint32{"0600": 0o600, "0000": 0, "2640": 0o2640} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			b := fe.boxes["hv1/app-1"]
			owned(b, motd, "welcome\n", "app:web", mode)
			before := b.snapshot()
			_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, motdKept))
			mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			if ok, diff := sameBytes(before, b.snapshot()); !ok {
				t.Fatalf("the rehearsal said left as found:\n%s", diff)
			}
			out := mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
			if b.owner(motd) != "app:web" || b.modes[motd] != mode || !strings.HasPrefix(string(b.files[motd]), "authorised") {
				t.Errorf("after the change: %s %o %q", b.owner(motd), b.modes[motd], b.files[motd])
			}
			// The proof says whose it is though the change spec does not.
			censustest.MustContain(t, out, "uid=", "gid=", "mode=")
			censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone")
			if ok, diff := sameBytes(before, b.snapshot()); !ok {
				t.Errorf("the undo said undone:\n%s", diff)
			}
		})
	}
}

// On a host the account often cannot give a file back to its owner: the
// plan says so, and nothing is written.
func TestAHostFileTheAccountCannotKeepIsCannot(t *testing.T) {
	for name, c := range map[string]struct {
		owner string
		mode  uint32
		want  string
	}{
		"another account's":         {"root:root", 0o666, "it belongs to root"},
		"a group it is not in":      {"ops:adm", 0o664, "its group is adm"},
		"its own":                   {"ops:ops", 0o640, ""},
		"its own, a group it is in": {"ops:web", 0o640, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			b := fe.boxes["hv1"]
			b.account, b.groups = "ops", []string{"web"}
			owned(b, motd, "welcome\n", c.owner, c.mode)
			before := b.snapshot()
			out, h := planOf(t, "@x-hv1", "--spec", writeSpec(t, motdKept))
			if c.want != "" {
				censustest.MustContain(t, out, "1 cannot apply reason=", motd, c.want)
			} else {
				mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			}
			if ok, diff := sameBytes(before, b.snapshot()); !ok {
				t.Errorf("not as it was:\n%s", diff)
			}
		})
	}
}

// A path that is a symlink is not replaced and not written through, also
// when it leads nowhere: that one reads as an absent file, and an undo that
// took it for one would remove the link and call the machine undone.
func TestASymlinkIsCannotAndNamesItsTarget(t *testing.T) {
	for name, there := range map[string]bool{"to a file": true, "dangling": false} {
		for _, spec := range []string{motdKept, "name motd\nintent a line\nline /etc/motd present hello\nnot-shown x\n"} {
			t.Run(name, func(t *testing.T) {
				_, fe := ensureFleet(t)
				for _, m := range []string{"hv1/app-1", "hv1"} {
					b := fe.boxes[m]
					b.links[motd] = "/run/motd.dynamic"
					if there {
						b.files["/run/motd.dynamic"] = []byte("welcome\n")
					}
					before := b.snapshot()
					out, _ := planOf(t, "@x-"+m, "--spec", writeSpec(t, spec))
					censustest.MustContain(t, out, "1 cannot apply reason=", "symlink", "/run/motd.dynamic")
					if ok, diff := sameBytes(before, b.snapshot()); !ok {
						t.Errorf("not as it was:\n%s", diff)
					}
				}
			})
		}
	}
}

// One that became a symlink after the plan is found by the roll-out, and one
// that became a symlink after the change by the undo.
func TestAPathThatBecameASymlinkIsLeftAlone(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-2"]
	_, h := planOf(t, "@x-hv1/app-{1,2}", "--spec", writeSpec(t, motdKept))
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse=hv1/app-1")
	b.links[motd] = "/srv/nowhere"
	out, _, _ := runCLI(t, "ensure", "{{"+h+"}}", "--yes")
	censustest.MustContain(t, out, "1/2 cannot apply reason=", "/srv/nowhere")
	if b.links[motd] == "" {
		t.Error("the link was replaced")
	}
	a := fe.boxes["hv1/app-1"]
	a.files["/srv/motd"] = a.files[motd]
	a.drop(motd)
	a.links[motd] = "/srv/motd" // the same bytes, by another way
	out, _, _ = runCLI(t, "undo", "{{c1}}", "--yes")
	censustest.MustContain(t, out, "not undone: "+motd+" changed since this change wrote it (nothing was touched)")
	if a.links[motd] == "" {
		t.Error("the undo removed a link the change did not make")
	}
}

// Changed since is any of them: whose it is and its mode as well as its
// bytes.
func TestAnOwnerOrAModeChangedSinceStopsTheUndo(t *testing.T) {
	for name, edit := range map[string]func(*fakeBox){
		"the owner": func(b *fakeBox) { b.owners[motd] = "web:app" },
		"the group": func(b *fakeBox) { b.owners[motd] = "app:web" },
		"the mode":  func(b *fakeBox) { b.modes[motd] = 0o644 },
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			b := fe.boxes["hv1/app-1"]
			owned(b, motd, "welcome\n", "app:app", 0o600)
			_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, motdKept))
			mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
			mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
			edit(b)
			left := b.snapshot()
			out, _, _ := runCLI(t, "undo", "{{c1}}", "--yes")
			censustest.MustContain(t, out, "not undone: "+motd+" changed since")
			if ok, diff := sameBytes(left, b.snapshot()); !ok {
				t.Errorf("touched:\n%s", diff)
			}
		})
	}
}

// An owner the change spec asks for is part of the state wanted: right bytes
// with another owner is not already so, and the undo gives the file back.
func TestAWrongOwnerIsNotAlready(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	owned(b, motd, "authorised use only\n", "app:web", 0o4750)
	before := b.snapshot()
	spec := strings.Replace(motdKept, "/etc/motd", "/etc/motd owner=root", 1)
	out, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec))
	censustest.MustContain(t, out, "1 would change")
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	// Only the user was asked for: the group and the mode stay.
	if b.owner(motd) != "root:web" || b.modes[motd] != 0o4750 {
		t.Errorf("%s %o", b.owner(motd), b.modes[motd])
	}
	// A step that fails after the write is undone all the same.
	mustCLI(t, "undo", "{{c1}}", "--yes")
	_, h = planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec+"validate true\n"))
	b.fail["validate"] = true
	out, _, _ = runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	censustest.MustContain(t, out, "failed at validate")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
}

// The owner and the mode a spec names are the new file's before it has its
// name: at no step is the content there under the old owner, and nothing is
// done to a path afterwards, where a link could have been put.
func TestTheWantedOwnerTravelsWithTheWrite(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	owned(b, motd, "welcome\n", "app:web", 0o640)
	before := b.snapshot()
	spec := strings.Replace(motdKept, "/etc/motd", "/etc/motd mode=0600 owner=root:adm", 1)
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec+"validate true\nreload true\n"))
	fe.before = func(m, step string) {
		if strings.HasPrefix(string(b.files[motd]), "authorised") && (b.owner(motd) != "root:adm" || b.modes[motd] != 0o600) {
			t.Errorf("at %q the new content is %s %04o", step, b.owner(motd), b.modes[motd])
		}
	}
	mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	mustCLI(t, "ensure", "{{"+h+"}}", "--yes")
	mustCLI(t, "undo", "{{c1}}", "--yes")
	if ok, diff := sameBytes(before, b.snapshot()); !ok {
		t.Errorf("not as it was:\n%s", diff)
	}
	for _, l := range fe.cmdlines {
		if strings.Contains(l, "chown") || strings.Contains(l, "chmod") {
			t.Errorf("a path is touched after its rename: %s", l)
		}
	}
}

// An owner that is not there, or that the account may not give, is "cannot"
// in the plan: nothing was written yet.
func TestAnOwnerThatCannotBeGivenIsCannot(t *testing.T) {
	for name, c := range map[string]struct{ m, owner, why string }{
		"no such user":     {"hv1/app-1", "nobody", "there is no user nobody"},
		"another's":        {"hv1", "web", "this account (uid 1) cannot give a file to another (uid 2)"},
		"not in the group": {"hv1", "app:adm", "this account (uid 1) is not in the group (gid 4)"},
		"in the group":     {"hv1", "app:web", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, fe := ensureFleet(t)
			fe.boxes["hv1"].account, fe.boxes["hv1"].groups = "app", []string{"web"}
			out, _ := planOf(t, "@x-"+c.m, "--spec", writeSpec(t, strings.Replace(motdKept, "/etc/motd", "/etc/motd owner="+c.owner, 1)))
			if c.why == "" {
				censustest.MustContain(t, out, "1 would change")
				return
			}
			censustest.MustContain(t, out, "1 cannot apply reason=\""+motd+" cannot have the owner "+c.owner+": "+c.why)
		})
	}
}

// A daemon that cannot say what is at the path itself (it is older, or no
// command runs in the guest): a file that is as wanted is so, and nothing is
// written, because nothing could show that it was put back.
func TestAPathNobodyLookedAtIsNotWritten(t *testing.T) {
	_, fe := ensureFleet(t)
	for m, data := range map[string]string{"hv1/app-1": "authorised use only\n", "hv1/app-2": "welcome\n"} {
		fe.boxes[m].noLook = true
		owned(fe.boxes[m], motd, data, "app:app", 0o600)
	}
	// app-3's link leads nowhere, and reads as an absent file there.
	fe.boxes["hv1/app-3"].noLook = true
	fe.boxes["hv1/app-3"].links[motd] = "/srv/nowhere"
	out, _ := planOf(t, "@x-hv1/app-{1,2,3}", "--spec", writeSpec(t, motdKept))
	censustest.MustContain(t, out, "1 already   on: hv1/app-1\n", "2 cannot apply reason=", "older than this client", "on: hv1/app-{2,3}\n")
	// A mode or an owner that was asked for and not read is not "already".
	out, _ = planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, strings.Replace(motdKept, "/etc/motd", "/etc/motd mode=0600", 1)))
	censustest.MustContain(t, out, "1 cannot apply reason=")
	// Nor is an apply sent beside a file whose undo could not be compared.
	out, _ = planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, motdKept+"check kv-is v 1\napply kv-set v 1\nundo kv-set v 0\n"))
	censustest.MustContain(t, out, "1 cannot apply reason=")
}

// Over the wire: a daemon that does not know no_follow answers as to any
// pull, with a mode and no attributes. That is "not looked at", so the file
// is not written there; one that knows it says what is at the path.
func TestAnOlderDaemonsAnswerIsNotTheFilesAttributes(t *testing.T) {
	data := []byte("welcome\n")
	attrs := &protocol.FileAttrs{UID: 1000, GID: 4, Mode: 0o640, Owner: "ops:adm"}
	for name, c := range map[string]struct {
		file protocol.FileInfo
		want string // of check's verdict
		why  string
	}{
		"older":     {protocol.FileInfo{Mode: 0o644}, "cannot", "older than this client"},
		"not kept":  {protocol.FileInfo{Mode: 0o640, Attrs: attrs, NoKeep: "it belongs to ops"}, "cannot", "it belongs to ops"},
		"symlink":   {protocol.FileInfo{Link: "/srv/motd"}, "cannot", "/srv/motd"},
		"absent":    {protocol.FileInfo{Absent: true}, "change", ""},
		"looked at": {protocol.FileInfo{Mode: 0o640, Attrs: attrs}, "change", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var asked, pushed protocol.Request
			d := startScriptedDaemon(t, func(req *protocol.Request, conn *scriptedConn) bool {
				fi := c.file
				switch req.Op {
				case protocol.OpPull:
					asked = *req
					resp := &protocol.Response{Op: protocol.OpOK, File: &fi}
					if fi.Link == "" && !fi.Absent {
						resp.Data, fi.SHA256 = data, sha256Hex(data)
					}
					conn.send(resp)
				case protocol.OpPush:
					pushed = *req
					conn.send(&protocol.Response{Op: protocol.OpOK, File: &protocol.FileInfo{SHA256: sha256Hex(req.Data)}})
				default:
					return false
				}
				return true
			})
			m := &ensureMachine{Path: "node01", host: &rHost{label: "node01", t: eachTarget{Sock: d.Sock, Info: protocol.SessionInfo{SID: d.SID}}}}
			conv := newConverger(&ensureSpec{Name: "p", Intent: "p", NotShown: "p", Files: []ensureFile{{Path: motd, Content: []byte("x\n")}}}, time.Second)
			conv.reach = realEnsureIO{}
			var p machineProof
			st := conv.check(m, &p, "check")
			if st.verdict != c.want || !strings.Contains(st.why, c.why) || !asked.NoFollow {
				t.Errorf("%s: %s, no_follow asked for: %v", st.verdict, st.why, asked.NoFollow)
			}
			if name != "looked at" {
				return
			}
			if err := conv.reach.write(m, motd, []byte("x\n"), 0o640, st.reads[motd].state().give(), time.Second); err != nil {
				t.Fatal(err)
			}
			if a := pushed.Attrs; !pushed.NoFollow || a == nil || a.UID != 1000 || a.GID != 4 || a.Mode != 0o640 {
				t.Errorf("the push: no_follow %v, attrs %+v", pushed.NoFollow, a)
			}
		})
	}
}

// A write that says it went through and lost the owner is found by the check
// after it, and an undo that loses it is not "undone".
func TestAWriteThatLosesTheOwnerIsNotVerified(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	owned(b, motd, "welcome\n", "app:web", 0o600)
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, motdKept))
	b.losesOwner = true
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if exitCodeOf(err) != 1 {
		t.Errorf("exit %d", exitCodeOf(err))
	}
	censustest.MustContain(t, out, "failed at check after reason=\"/etc/motd has uid=0 gid=0 mode=0600, not uid=1 gid=2 mode=0600\"", "undo: not undone: ")
	censustest.MustNotContain(t, out, "undo: undone")
}

// A line that is to be absent from a file that is not there: nothing to do,
// whoever is to own the file.
func TestALineAbsentFromAnAbsentFileNeedsNothing(t *testing.T) {
	_, fe := ensureFleet(t)
	fe.boxes["hv1/app-1"].kv["v"] = "0"
	s := &ensureSpec{Name: "p", Intent: "p", NotShown: "p", Check: "kv-is v 1", Capture: "kv-get v", Apply: "kv-set v 1", Undo: "kv-restore v",
		Files: []ensureFile{{Path: motd, State: "absent", Line: "x", Owner: "app"}}}
	p, _ := newConverger(s, 0).converge(&ensureMachine{Path: "hv1/app-1", guest: "app-1"}, false)
	if p.Outcome != "changed" {
		t.Errorf("%s at %s: %s", p.Outcome, p.FailedAt, p.Why)
	}
}

// An apply that did half its work and failed, an undo that does nothing, and
// a check that says "would change" whatever the machine is like: nothing
// shows that the machine is as before, and it is not called undone.
func TestAFailedApplyNothingCanJudgeIsNotUndone(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	args := []string{"--check", "probe", "--apply", "kv-set v 1", "--undo", "true", "--not-shown", "x"}
	fe.cmds["probe"] = func(b *fakeBox, _ string) (int, []string) { return 1, nil }
	fe.cmds["kv-set v 1"] = func(b *fakeBox, _ string) (int, []string) {
		b.kv["v"] = "1"
		return 1, []string{"half way"}
	}
	_, h := planOf(t, append([]string{"@x-hv1/app-1"}, args...)...)
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if exitCodeOf(err) != 1 || b.kv["v"] != "1" {
		t.Fatalf("exit %d, %v", exitCodeOf(err), b.kv)
	}
	censustest.MustContain(t, out, "undo: not shown to be as before", "may not be as it was found: hauntty undo ")
	censustest.MustNotContain(t, out, "undo: undone")
}

// Files put back make the check of the whole say "would change" while the
// check command still passes: the apply is still in.
func TestFilesPutBackDoNotVouchForTheApply(t *testing.T) {
	_, fe := ensureFleet(t)
	b := fe.boxes["hv1/app-1"]
	b.kv["v"] = "0"
	spec := motdKept + "check kv-is v 1\napply kv-set v 1\nundo true\n"
	_, h := planOf(t, "@x-hv1/app-1", "--spec", writeSpec(t, spec))
	out, _, err := runCLI(t, "ensure", "{{"+h+"}}", "--rehearse")
	if exitCodeOf(err) != 1 || b.kv["v"] != "1" {
		t.Errorf("exit %d, %v", exitCodeOf(err), b.kv)
	}
	censustest.MustContain(t, out, "undo: not shown to be as before")
}

// Both verbs say what they are.
func TestEnsureAndUndoAreMarkedExperimental(t *testing.T) {
	for _, c := range []struct{ name, short, long string }{
		{"ensure", ensureCmd.Short, ensureCmd.Long}, {"undo", undoCmd.Short, undoCmd.Long},
	} {
		if !strings.Contains(c.short, "(experimental)") || !strings.Contains(c.long, "Experimental: ") {
			t.Errorf("%s: %q", c.name, c.short)
		}
	}
}
