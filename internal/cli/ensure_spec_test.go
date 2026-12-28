package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a spec needs a command for, on a machine that runs none: every part
// of its apply and of its undo.
func TestSpecNeedsCommands(t *testing.T) {
	file := func(f ensureFile) *ensureSpec { return &ensureSpec{Files: []ensureFile{f}} }
	whole := ensureFile{Path: "/etc/motd", Content: []byte("x\n")}
	withMode, withOwner := whole, whole
	withMode.Mode, withOwner.Owner = 0o600, "root"
	key := &ensureKey{User: "ops", Key: "k"}
	for name, tc := range map[string]struct {
		s            *ensureSpec
		native, need bool
	}{
		"a file's bytes":                {file(whole), false, false},
		"a file's mode":                 {file(withMode), false, true},
		"a file's owner":                {file(withOwner), false, true},
		"an apply":                      {&ensureSpec{Check: "true", Apply: "true"}, false, true},
		"an undo alone":                 {&ensureSpec{Files: []ensureFile{whole}, Undo: "true"}, false, true},
		"a persist check":               {&ensureSpec{Files: []ensureFile{whole}, Persist: []string{"file /etc/motd"}}, false, true},
		"a key, the agent's calls":      {&ensureSpec{SSHKey: key, Check: "true", Apply: "true", Undo: "true"}, true, false},
		"a key, the shell":              {&ensureSpec{SSHKey: key, Check: "true", Apply: "true", Undo: "true"}, false, true},
		"a key and a mode, the agent's": {&ensureSpec{SSHKey: key, Files: []ensureFile{withMode}}, true, true},
	} {
		if got := tc.s.needsCommands(tc.native); got != tc.need {
			t.Errorf("%s: needsCommands(%v) = %v", name, tc.native, got)
		}
	}
	// The removal of a file the change creates is known once it was read.
	line := func(state string) ensureFile { return ensureFile{Path: "/etc/motd", State: state, Line: "a"} }
	absent, there := map[string]fileRead{"/etc/motd": {Absent: true}}, map[string]fileRead{"/etc/motd": {Data: []byte("b\n")}}
	for _, tc := range []struct {
		f       ensureFile
		reads   map[string]fileRead
		creates string
	}{
		{whole, absent, "/etc/motd"}, {whole, there, ""},
		{line("present"), absent, "/etc/motd"}, {line("present"), there, ""},
		{line("absent"), absent, ""}, {line("absent"), there, ""},
	} {
		if got := file(tc.f).creates(tc.reads); got != tc.creates {
			t.Errorf("%s %q on %+v: creates %q, want %q", tc.f.Path, tc.f.State, tc.reads, got, tc.creates)
		}
	}
}

// The one change that works where guest-exec is disabled: a key, through the
// agent's own ssh calls, from the plan to the undo. A guest of which the
// census has not even the OS stays unread: its cohort is not known.
func TestAKeyGoesToAGuestWithoutGuestExec(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	newFakeFleet(t, &fakeHost{name: "hv1", guests: []fakeGuest{
		{name: "app-1", agent: "agent-info", inv: guestInv("app-1", 22)},
		{name: "app-2", agent: "agent-info"},
	}})
	fe := withFakeEnsure(t, "hv1/app-1", "hv1/app-2")
	b := fe.boxes["hv1/app-1"]
	b.native, fe.boxes["hv1/app-2"].native = true, true
	key := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(key, []byte(shKeyA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, h := planOf(t, "@x-hv1/*", "ssh-key ops", "--stdin-file", key)
	censustest.MustContain(t, out, "1 would change os=debian-13 via=agent-ssh   on: hv1/app-1\n", "[u1] unread 1, not checked (say so) — guest-exec is disabled in the guest: hv1/app-2\n")
	censustest.MustContain(t, mustCLI(t, "ensure", "{{"+h+"}}", "--rehearse"), "# rehearsed")
	censustest.MustContain(t, mustCLI(t, "ensure", "{{"+h+"}}", "--yes"), "1/1 changed and verified   on: hv1/app-1\n")
	if len(b.keys) != 1 {
		t.Errorf("keys after the roll-out: %v", b.keys)
	}
	censustest.MustContain(t, mustCLI(t, "undo", "{{c1}}", "--yes"), "1/1 undone   on: hv1/app-1\n")
	if len(b.keys) != 0 {
		t.Errorf("keys after the undo: %v", b.keys)
	}
}

// An apply that nothing can show the undo of is refused where it is written.
func TestAnApplyNeedsACheckOrACapture(t *testing.T) {
	base := specHeader + "\nname a\nintent b\nfile /etc/x <<END\nx\nEND\napply true\nundo true\nnot-shown c\n"
	_, err := parseSpec("x.change", []byte(base), ".")
	if codeOf(err) != "spec_invalid" || !strings.Contains(err.Error(), "x.change:7: ") || !strings.Contains(err.Error(), "a check command or a capture") {
		t.Errorf("neither: %v", err)
	}
	for _, more := range []string{"check true\n", "capture true\n"} {
		if _, err := parseSpec("x.change", []byte(base+more), "."); err != nil {
			t.Errorf("with %q: %v", more, err)
		}
	}
}

// A timeout is what a step gets: whole seconds, one at least, and never
// silently another one.
func TestATimeoutIsWholeSeconds(t *testing.T) {
	base := specHeader + "\nname a\nintent b\ncheck true\napply true\nundo true\nnot-shown c\ntimeout "
	for _, d := range []string{"500ms", "1500ms", "0s", "-5s"} {
		if _, err := parseSpec("x.change", []byte(base+d+"\n"), "."); codeOf(err) != "spec_invalid" || !strings.Contains(err.Error(), "x.change:8: ") {
			t.Errorf("timeout %s: %v", d, err)
		}
		for _, args := range [][]string{{"ensure", "@x-hv1/app-1", "sched=none", "-t", d}, {"undo", "{{c1}}", "-t", d}} {
			_, fe := ensureFleet(t)
			if _, _, err := runCLI(t, args...); codeOf(err) != "usage" || !strings.Contains(err.Error(), "whole number of seconds") || len(fe.log) != 0 {
				t.Errorf("%v: %v", args, err)
			}
		}
	}
	if s, err := parseSpec("x.change", []byte(base+"1m30s\n"), "."); err != nil || s.TimeoutS != 90 {
		t.Errorf("1m30s: %+v %v", s, err)
	}
}

// A guest whose agent runs no command: a change that needs one there, to
// apply or to undo, is "cannot apply" in the plan with its reason, and only
// what can be taken back is offered.
func TestEnsurePlanWithGuestExecDisabled(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	newFakeFleet(t, &fakeHost{name: "hv1", guests: []fakeGuest{
		{name: "app-1", agent: "agent-info", inv: guestInv("app-1", 22)},
		{name: "app-2", agent: "agent-info", inv: guestInv("app-2", 22)},
	}})
	fe := withFakeEnsure(t, "hv1/app-1", "hv1/app-2")
	fe.boxes["hv1/app-1"].files["/etc/motd"] = []byte("welcome\n")
	fe.boxes["hv1/app-1"].noLook, fe.boxes["hv1/app-2"].noLook = true, true // the look is a command
	spec := func(attrs, more string) string {
		return writeSpec(t, "name motd\nintent a banner\nfile /etc/motd"+attrs+" <<END\nauthorised use only\nEND\n"+more+"not-shown that anyone reads it\n")
	}
	plan := func(args ...string) string {
		t.Helper()
		out, _, _ := runCLI(t, append([]string{"ensure", "@x-hv1/*"}, args...)...)
		return out
	}

	// app-1's file: whose it is, its mode and whether it is a symlink cannot
	// be read there, so nothing could show that it was put back. app-2 has no
	// such file: its undo is an rm.
	out := plan("--spec", spec("", ""))
	censustest.MustContain(t, out, "1 cannot apply reason=\"/etc/motd cannot be rewritten and put back as it is: ", "guest-exec is disabled in the guest)\"   on: hv1/app-1\n", "/etc/motd is absent, and removing it again (undo) needs guest-exec, which is disabled in the guest", "on: hv1/app-2\n")

	out = plan("--spec", spec(" mode=0600", ""))
	censustest.MustContain(t, out, "2 cannot apply", "the mode of /etc/motd needs guest-exec")
	censustest.MustNotContain(t, out, "would change")

	out = plan("--spec", spec("", "validate true\n"))
	censustest.MustContain(t, out, "2 cannot apply", "validate needs guest-exec")

	key := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(key, []byte(shKeyA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = plan("ssh-key ops", "--stdin-file", key)
	censustest.MustContain(t, out, "2 cannot apply", "the agent's ssh calls are not enabled")

	// The census says nothing of what a for query asks there: not read.
	out = plan("--spec", spec("", "for pkg rsyslog\n"))
	censustest.MustContain(t, out, "[u1] unread 2, not checked (say so) — for pkg rsyslog: ")
	// The agent refuses its file calls too: no file can be changed there.
	fe.boxes["hv1/app-1"].readErrs["/etc/motd"] = &codedError{Code: protocol.ErrGuestAgentUnavailable, Msg: "guest app-1: agent answers but guest-exec and guest-file-* are both disabled in this image"}
	out = plan("line /etc/motd present hello")
	censustest.MustContain(t, out, "1 cannot apply reason=\"read /etc/motd: guest app-1: agent answers but ")

	for _, m := range []string{"hv1/app-1", "hv1/app-2"} {
		if slices.ContainsFunc(fe.steps(m), func(s string) bool { return !strings.HasPrefix(s, "read ") }) {
			t.Errorf("%s: a plan ran more than reads: %v", m, fe.steps(m))
		}
	}
}
