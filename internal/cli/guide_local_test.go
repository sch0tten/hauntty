package cli

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeLocalGuide puts an addendum of the given mode in a fresh state
// directory and returns its path.
func writeLocalGuide(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	dir := useStateDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, guideLocalName)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile's mode goes through the umask
		t.Fatal(err)
	}
	return path
}

// The acceptance rule on real files: what is appended, what is ignored, and
// that an ignored file is named on stderr with its reason while the guide
// itself is returned untouched.
func TestLocalGuideAcceptanceRule(t *testing.T) {
	const guide = "# the embedded guide\n"
	const rules = "- report problems to ops\n"
	cases := []struct {
		name  string
		setup func(t *testing.T) string // returns the addendum's path
		want  string                    // "" = ignored
		why   string                    // what stderr must say when ignored; "" = stderr empty
	}{
		{name: "no state directory entry at all",
			setup: func(t *testing.T) string { return filepath.Join(useStateDir(t), guideLocalName) }},
		{name: "accepted: private regular file",
			setup: func(t *testing.T) string { return writeLocalGuide(t, rules, 0o600) }, want: rules},
		{name: "accepted: readable by everyone, writable by the owner only",
			setup: func(t *testing.T) string { return writeLocalGuide(t, rules, 0o644) }, want: rules},
		{name: "accepted: a last line without a newline gets one",
			setup: func(t *testing.T) string { return writeLocalGuide(t, "- one rule", 0o600) }, want: "- one rule\n"},
		{name: "accepted: exactly 16 KiB",
			setup: func(t *testing.T) string { return writeLocalGuide(t, strings.Repeat("x", guideLocalMax-1)+"\n", 0o600) },
			want:  strings.Repeat("x", guideLocalMax-1) + "\n"},
		{name: "ignored: one byte over 16 KiB, not cut",
			setup: func(t *testing.T) string { return writeLocalGuide(t, strings.Repeat("x", guideLocalMax)+"\n", 0o600) },
			why:   "it is 16385 bytes; the limit is 16384"},
		{name: "ignored: group can write",
			setup: func(t *testing.T) string { return writeLocalGuide(t, rules, 0o660) },
			why:   "it is writable by group or others (mode 0660); run: chmod go-w guide.local.md"},
		{name: "ignored: others can write",
			setup: func(t *testing.T) string { return writeLocalGuide(t, rules, 0o606) },
			why:   "it is writable by group or others (mode 0606)"},
		{name: "ignored: a symlink, even to a file that would be accepted",
			setup: func(t *testing.T) string {
				real := writeLocalGuide(t, rules, 0o600)
				moved := filepath.Join(filepath.Dir(real), "elsewhere.md")
				if err := os.Rename(real, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, real); err != nil {
					t.Fatal(err)
				}
				return real
			},
			why: "it is a symbolic link; the addendum must be a regular file"},
		{name: "ignored: a directory",
			setup: func(t *testing.T) string {
				path := filepath.Join(useStateDir(t), guideLocalName)
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
				return path
			},
			why: "it is a directory; the addendum must be a regular file"},
		{name: "ignored: a FIFO, without waiting for a writer",
			setup: func(t *testing.T) string {
				dir := useStateDir(t)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, guideLocalName)
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Skipf("mkfifo: %v", err)
				}
				return path
			},
			why: "it is not a regular file"},
		{name: "silent: an empty file adds nothing, not even the heading",
			setup: func(t *testing.T) string { return writeLocalGuide(t, " \n\n", 0o600) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := c.setup(t)
			var warn bytes.Buffer
			done := make(chan string, 1)
			go func() { done <- withLocalGuide(guide, &warn) }()
			var got string
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("reading the addendum blocked")
			}
			if c.want == "" {
				if got != guide {
					t.Errorf("an addendum that is not accepted changed the guide:\n%q", got)
				}
			} else {
				want := guide + localGuideHeading(path) + c.want
				if got != want {
					t.Errorf("guide with addendum:\n got %q\nwant %q", got, want)
				}
				if !strings.Contains(got, "# Site-local addendum (not part of hauntty)") || !strings.Contains(got, "From "+path+" on this machine") {
					t.Errorf("the heading does not say where the text came from:\n%s", got)
				}
			}
			switch {
			case c.why == "" && warn.Len() != 0:
				t.Errorf("nothing was ignored, yet stderr says: %q", warn.String())
			case c.why != "":
				line := "hauntty guide: ignoring " + path + ": "
				if !strings.HasPrefix(warn.String(), line) || !strings.Contains(warn.String(), c.why) || strings.Count(warn.String(), "\n") != 1 {
					t.Errorf("stderr = %q, want one line %q naming %q", warn.String(), line, c.why)
				}
			}
		})
	}
}

// The owner rule cannot be set up as a file without root, so it is checked
// twice: on a real file that belongs to another account (root's, when the
// test does not run as root), read through the same function, and as the
// pure decision over a file's metadata for every case.
func TestLocalGuideMustBelongToTheCaller(t *testing.T) {
	if os.Geteuid() != 0 {
		for _, foreign := range []string{"/etc/hosts", "/etc/passwd"} {
			li, err := os.Lstat(foreign)
			if err != nil || !li.Mode().IsRegular() || li.Mode().Perm()&0o022 != 0 || li.Size() > guideLocalMax {
				continue
			}
			if st, ok := li.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
				continue
			}
			text, err := readLocalGuide(foreign)
			if err == nil || text != "" || !strings.Contains(err.Error(), "it is owned by uid 0, not by you") {
				t.Errorf("readLocalGuide(%s) = %q, %v: a file of another account was accepted", foreign, text, err)
			}
		}
	}

	mine := writeLocalGuide(t, "- a rule\n", 0o600)
	fi, err := os.Lstat(mine)
	if err != nil {
		t.Fatal(err)
	}
	me := uint32(os.Geteuid())
	if err := checkLocalGuide(fi, me); err != nil {
		t.Errorf("the caller's own private file was refused: %v", err)
	}
	if err := checkLocalGuide(fi, me+1); err == nil || !strings.Contains(err.Error(), "not by you") {
		t.Errorf("a file owned by uid %d was accepted for uid %d: %v", me, me+1, err)
	}
	for mode, ok := range map[fs.FileMode]bool{0o600: true, 0o644: true, 0o400: true, 0o755: true,
		0o620: false, 0o602: false, 0o666: false, 0o777: false} {
		if err := os.Chmod(mine, mode); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(mine)
		if err != nil {
			t.Fatal(err)
		}
		if got := checkLocalGuide(fi, me) == nil; got != ok {
			t.Errorf("mode %04o accepted=%v, want %v", mode, got, ok)
		}
	}
}

// The lstat gives the plain reasons; the rule that holds is the one checked
// on the open descriptor. Reading straight through it, as if the name had
// been replaced after the lstat, must refuse a symlink (without following
// it), a FIFO (without waiting for a writer) and a file of the wrong mode.
func TestLocalGuideIsCheckedOnTheOpenDescriptor(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "accepted.md")
	if err := os.WriteFile(target, []byte("- a rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, err := openLocalGuide(target); err != nil || text != "- a rule\n" {
		t.Fatalf("an acceptable file was not read: %q, %v", text, err)
	}

	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if text, err := openLocalGuide(link); err == nil || text != "" || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a symlink to an acceptable file was followed: %q, %v", text, err)
	}

	fifo := filepath.Join(dir, "fifo.md")
	if err := syscall.Mkfifo(fifo, 0o600); err == nil {
		type result struct {
			text string
			err  error
		}
		done := make(chan result, 1)
		go func() {
			text, err := openLocalGuide(fifo)
			done <- result{text, err}
		}()
		select {
		case r := <-done:
			if r.err == nil || r.text != "" || !strings.Contains(r.err.Error(), "not a regular file") {
				t.Errorf("a FIFO was read as an addendum: %q, %v", r.text, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Error("opening a FIFO blocked: a reader with no writer waits forever")
		}
	}

	loose := filepath.Join(dir, "loose.md")
	if err := os.WriteFile(loose, []byte("- a rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o622); err != nil {
		t.Fatal(err)
	}
	if text, err := openLocalGuide(loose); err == nil || text != "" {
		t.Errorf("a file others can write was read: %q, %v", text, err)
	}
}

// All three forms of the command append the addendum, and without the file
// stdout is the embedded guide, byte for byte, with nothing on stderr.
func TestGuideCommandAppendsTheAddendum(t *testing.T) {
	savedFull := FullGuide
	FullGuide = "# hauntty for agents\n\nthe full guide\n"
	t.Cleanup(func() { FullGuide = savedFull })
	forms := []struct {
		args  []string
		guide func() string
	}{
		{[]string{"guide"}, func() string { return renderGuide(false) }},
		{[]string{"guide", "--contract"}, func() string { return renderGuide(true) }},
		{[]string{"guide", "--full"}, func() string { return FullGuide }},
	}
	for _, f := range forms {
		t.Run(strings.Join(f.args, " "), func(t *testing.T) {
			useStateDir(t) // empty: no addendum
			stdout, stderr, err := runCLI(t, f.args...)
			if err != nil || stdout != f.guide() || stderr != "" {
				t.Fatalf("without an addendum the output must be the embedded guide alone: err=%v stderr=%q, %d bytes of stdout, want %d",
					err, stderr, len(stdout), len(f.guide()))
			}

			path := writeLocalGuide(t, "- never touch db01\n", 0o600)
			stdout, stderr, err = runCLI(t, f.args...)
			if err != nil || stderr != "" {
				t.Fatalf("err=%v stderr=%q", err, stderr)
			}
			if want := f.guide() + localGuideHeading(path) + "- never touch db01\n"; stdout != want {
				t.Errorf("stdout is not the guide followed by the addendum under its heading:\n%q", strings.TrimPrefix(stdout, f.guide()))
			}

			// Not accepted: the guide is still printed, whole, and stderr says why.
			if err := os.Chmod(path, 0o666); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err = runCLI(t, f.args...)
			if err != nil || stdout != f.guide() {
				t.Errorf("an addendum that is not accepted must leave the guide as it is: err=%v, %d bytes, want %d", err, len(stdout), len(f.guide()))
			}
			if !strings.HasPrefix(stderr, "hauntty guide: ignoring "+path+": it is writable by group or others (mode 0666)") {
				t.Errorf("stderr does not say why the addendum was ignored: %q", stderr)
			}
		})
	}
}

// The byte budget of the brief is about what the build embeds: a site's
// addendum is the site's to keep short, and never counts against it or
// changes what renderGuide returns. The budget itself is TestBriefGuideBudget's.
func TestBriefBudgetIsOfTheEmbeddedBrief(t *testing.T) {
	before := renderGuide(false)
	writeLocalGuide(t, strings.Repeat("- a site rule\n", 500), 0o600)
	if after := renderGuide(false); after != before {
		t.Error("renderGuide changed with a local addendum present: the budget test would measure the site's file")
	}
}
