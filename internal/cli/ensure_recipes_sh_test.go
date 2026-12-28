package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The recipes' shell, run by /bin/sh against a directory that stands for
// the machine: /sys/block, a user's home, and stand-ins for the programs
// that would change the real machine (sysctl, getent, id, chown).

// shRun runs script with /sys/block and the stand-ins under root, and stdin.
func shRun(t *testing.T, root, script, stdin string) (int, string) {
	t.Helper()
	return shRunIn(t, "/bin/sh", root, script, stdin)
}

// eachShell runs a test under /bin/sh and, where the machine has it, dash:
// the sh of Debian guests, stricter than the bash that is sh elsewhere.
func eachShell(t *testing.T, fn func(t *testing.T, shell string)) {
	for _, sh := range []string{"/bin/sh", "/bin/dash"} {
		if _, err := os.Stat(sh); err != nil {
			continue
		}
		t.Run(filepath.Base(sh), func(t *testing.T) { fn(t, sh) })
	}
}

// shRunIn is shRun under a named shell. /etc/systemd/system is the
// machine's too.
func shRunIn(t *testing.T, shell, root, script, stdin string) (int, string) {
	t.Helper()
	script = strings.ReplaceAll(script, "/sys/block", filepath.Join(root, "sys", "block"))
	script = strings.ReplaceAll(script, "/etc/systemd/system", filepath.Join(root, "etc", "systemd", "system"))
	cmd := exec.Command(shell, "-c", script)
	cmd.Env = []string{"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin", "HOME=" + root}
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, string(out)
}

// What a real shell prints for a capture is the command's bytes and the
// mark, and its exit code is the command's own.
func TestACaptureIsMarkedByTheShell(t *testing.T) {
	eachShell(t, func(t *testing.T, sh string) {
		for cmd, want := range map[string]string{
			"true": "", "echo": "\n", "printf a": "a", "echo a": "a\n", "printf 'a\\n\\n'": "a\n\n",
			"cat <<E\nx\nE": "x\n", "echo a # why": "a\n", "echo a; exit 0; echo b": "a\n", "cd /; set -e; printf b": "b",
		} {
			if rc, out := shRunIn(t, sh, t.TempDir(), captureCommand(cmd), ""); rc != 0 || out != want+captureMark {
				t.Errorf("%q: rc=%d %q", cmd, rc, out)
			}
		}
		if rc, _ := shRunIn(t, sh, t.TempDir(), captureCommand("echo a; exit 7"), ""); rc != 7 {
			t.Errorf("a capture that failed: rc=%d", rc)
		}
	})
}

// The owner's ids, as a real shell reads them.
func TestTheOwnerIsReadAsIds(t *testing.T) {
	eachShell(t, func(t *testing.T, sh string) {
		root := t.TempDir()
		shFile(t, filepath.Join(root, "bin", "id"), `#!/bin/sh
case "$*" in
"-u app") echo 1001 ;;
"-u x") echo "id: x: no such user" >&2; exit 1 ;;
-u) echo 1001 ;;
-g) echo 1002 ;;
-G) echo 1002 44 ;;
esac`, 0o755)
		shFile(t, filepath.Join(root, "bin", "getent"), `#!/bin/sh
[ "$2" = web ] && echo "web:x:44:a,b"`, 0o755)
		for owner, want := range map[string]ownerIDs{
			"app":     {uid: 1001, gid: 1002, me: 1001, groups: []uint32{1002, 44}},
			"app:web": {uid: 1001, gid: 44, me: 1001, groups: []uint32{1002, 44}},
		} {
			rc, out := shRunIn(t, sh, root, ownerCommand(owner), "")
			if got, err := parseOwner(strings.Split(out, "\n")); rc != 0 || err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: rc=%d %+v %v", owner, rc, got, err)
			}
		}
		for owner, why := range map[string]string{"x:web": "there is no user x\n", "app:no-such.group": "there is no group no-such.group\n"} {
			if rc, out := shRunIn(t, sh, root, ownerCommand(owner), ""); rc != specCannotApplyRC || out != why {
				t.Errorf("%s: rc=%d %q", owner, rc, out)
			}
		}
	})
	for _, l := range []string{"ids 1 2", "ids 1 -2 0 0", "ids 1 99999999999 0 0", "sorry"} {
		if _, err := parseOwner([]string{l}); err == nil {
			t.Errorf("%q is taken for ids", l)
		}
	}
}

func shFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// sched: the offered list is read from each device; a name the kernel
// does not offer is said, with the name it does, and never translated.
func TestSchedRecipeReadsTheOfferedList(t *testing.T) {
	root := t.TempDir()
	dev := func(d, s string) {
		shFile(t, filepath.Join(root, "sys", "block", d, "queue", "scheduler"), s+"\n", 0o644)
	}
	dev("sda", "[mq-deadline] kyber bfq none")
	dev("vda", "[none] mq-deadline")
	dev("loop0", "[mq-deadline] none") // left alone
	dev("dm-0", "none")                // offers one: left alone
	s, err := schedRecipe("none", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if rc, out := shRun(t, root, s.Check, ""); rc != 1 || !strings.Contains(out, "sda: [mq-deadline] kyber bfq none") || strings.Contains(out, "vda") || strings.Contains(out, "loop0") {
		t.Errorf("check: rc=%d %q", rc, out)
	}
	rc, state := shRun(t, root, s.Capture, "")
	if rc != 0 || state != "sda mq-deadline\nvda none\n" {
		t.Fatalf("capture: rc=%d %q", rc, state)
	}
	if rc, out := shRun(t, root, s.Apply, ""); rc != 0 {
		t.Fatalf("apply: rc=%d %q", rc, out)
	}
	got, _ := os.ReadFile(filepath.Join(root, "sys", "block", "sda", "queue", "scheduler"))
	vda, _ := os.ReadFile(filepath.Join(root, "sys", "block", "vda", "queue", "scheduler"))
	loop, _ := os.ReadFile(filepath.Join(root, "sys", "block", "loop0", "queue", "scheduler"))
	if string(got) != "none\n" || string(vda) != "[none] mq-deadline\n" || string(loop) != "[mq-deadline] none\n" {
		t.Errorf("after apply: sda %q vda %q loop0 %q", got, vda, loop)
	}
	if rc, out := shRun(t, root, s.Undo, state); rc != 0 {
		t.Fatalf("undo: rc=%d %q", rc, out)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "sys", "block", "sda", "queue", "scheduler")); string(got) != "mq-deadline\n" {
		t.Errorf("after undo: sda %q", got)
	}
	// noop on a kernel that offers none: cannot apply, and the reason names it.
	dev("sda", "[mq-deadline] kyber bfq none")
	s, _ = schedRecipe("noop", nil, false)
	if rc, out := shRun(t, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, "no noop on this kernel (current kernels call it none): ask for sched=none") {
		t.Errorf("noop where none is offered: rc=%d %q", rc, out)
	}
	// none on a kernel that offers noop.
	dev("sda", "[cfq] deadline noop")
	s, _ = schedRecipe("none", nil, false)
	if rc, out := shRun(t, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, "older kernels call it noop") {
		t.Errorf("none where noop is offered: rc=%d %q", rc, out)
	}
	// Nothing to change: no device offers a choice that is not taken.
	os.RemoveAll(filepath.Join(root, "sys"))
	dev("vda", "[none] mq-deadline")
	if rc, out := shRun(t, root, s.Check, ""); rc != 0 {
		t.Errorf("already: rc=%d %q", rc, out)
	}
}

// line: the text is what follows the one space after present or absent,
// blanks at either end included, from the recipe and from a spec alike; the
// check looks for that line and the write adds that line.
func TestLineIsWrittenAsGiven(t *testing.T) {
	for _, text := range []string{"plain", "    indented: true", "\ttabbed", "ends in blanks  ", "two  blanks inside", "  # a comment"} {
		r, args, ok := recipeOf("line /etc/app.yaml present " + text)
		if !ok {
			t.Fatal("no recipe")
		}
		rs, err := r.build(args, nil, false)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		fs, err := parseSpec("x.change", []byte(specHeader+"\nname a\nintent b\nline      /etc/app.yaml present "+text+"\r\nnot-shown c\n"), ".")
		if err != nil {
			t.Fatalf("%q in a spec: %v", text, err)
		}
		for from, s := range map[string]*ensureSpec{"recipe": rs, "spec": fs} {
			f := s.Files[0]
			if f.Path != "/etc/app.yaml" || f.State != "present" || f.Line != text {
				t.Errorf("%s: %q read as %+v", from, text, f)
			}
			prev := fileRead{Data: []byte("server:\n" + strings.TrimSpace(text) + "x\n")}
			if fileMatches(f, prev) {
				t.Errorf("%s: %q is said to be in %q", from, text, prev.Data)
			}
			got := wanted(f, prev)
			if string(got) != string(prev.Data)+text+"\n" || !fileMatches(f, fileRead{Data: got}) {
				t.Errorf("%s: %q written as %q", from, text, got)
			}
			// The same text at another indent is another line.
			if other := (fileRead{Data: []byte(" " + text + "\n")}); fileMatches(f, other) {
				t.Errorf("%s: %q is said to be in %q", from, text, other.Data)
			}
		}
	}
	for _, arg := range []string{"line /etc/x present", "line /etc/x present ", "line /etc/x present    ", "line /etc/x", "line", "line /etc/x  present a"} {
		r, args, ok := recipeOf(arg)
		if !ok {
			t.Fatalf("%q is no recipe", arg)
		}
		if s, err := r.build(args, nil, false); err == nil {
			t.Errorf("%q accepted: %+v", arg, s.Files)
		}
		if _, err := parseSpec("x.change", []byte(specHeader+"\nname a\nintent b\n"+arg+"\nnot-shown c\n"), "."); err == nil {
			t.Errorf("%q accepted in a spec", arg)
		}
	}
}

// sysctl: the check compares the value as the kernel prints it (blanks
// folded), the capture is what an undo puts back.
func TestSysctlRecipeShell(t *testing.T) {
	root := t.TempDir()
	// A sysctl that keeps values in files: -n KEY prints, -q -w KEY=V sets.
	shFile(t, filepath.Join(root, "bin", "sysctl"), `#!/bin/sh
d="$HOME/kv"; mkdir -p "$d"
case "$1" in
-n) [ -f "$d/$2" ] || { echo "sysctl: cannot stat /proc/sys/$2: No such file or directory" >&2; exit 255; }; cat "$d/$2";;
-q) kv=$3; printf '%s\n' "${kv#*=}" > "$d/${kv%%=*}";;
esac`, 0o755)
	shFile(t, filepath.Join(root, "kv", "net.ipv4.ip_local_port_range"), "32768\t60999\n", 0o644)
	s, err := sysctlRecipe("net.ipv4.ip_local_port_range=32768 60999", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if rc, out := shRun(t, root, s.Check, ""); rc != 0 {
		t.Errorf("a tab-separated value that is the same: rc=%d %q", rc, out)
	}
	s, _ = sysctlRecipe("vm.swappiness=10", nil, false)
	if rc, out := shRun(t, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, "no parameter vm.swappiness") {
		t.Errorf("a parameter the kernel does not have: rc=%d %q", rc, out)
	}
	shFile(t, filepath.Join(root, "kv", "vm.swappiness"), "60\n", 0o644)
	_, state := shRun(t, root, s.Capture, "")
	shRun(t, root, s.Apply, "")
	if rc, _ := shRun(t, root, s.Check, ""); rc != 0 {
		t.Error("the check does not pass after the apply")
	}
	shRun(t, root, s.Undo, state)
	if got, _ := os.ReadFile(filepath.Join(root, "kv", "vm.swappiness")); string(got) != "60\n" {
		t.Errorf("after undo: %q", got)
	}
}

// A sched undo puts back every device it can, says which it could not, and
// is never a success with nothing to go by.
func TestSchedRecipeUndoIsWhole(t *testing.T) {
	eachShell(t, func(t *testing.T, shell string) {
		root := t.TempDir()
		sched := func(d string) string { return filepath.Join(root, "sys", "block", d, "queue", "scheduler") }
		for _, d := range []string{"cciss!c0d0", "sda", "sdb"} {
			shFile(t, sched(d), "[mq-deadline] none\n", 0o644)
		}
		s, err := schedRecipe("none", nil, false)
		if err != nil {
			t.Fatal(err)
		}
		_, state := shRunIn(t, shell, root, s.Capture, "")
		if rc, out := shRunIn(t, shell, root, s.Apply, ""); rc != 0 {
			t.Fatalf("apply: rc=%d %q", rc, out)
		}
		// sda is gone since: the two others are still put back.
		if err := os.Rename(filepath.Join(root, "sys", "block", "sda"), filepath.Join(root, "sys", "gone")); err != nil {
			t.Fatal(err)
		}
		rc, out := shRunIn(t, shell, root, s.Undo, state)
		if rc == 0 || !strings.Contains(out, "sda") {
			t.Errorf("undo with a device gone: rc=%d %q", rc, out)
		}
		for _, d := range []string{"cciss!c0d0", "sdb"} {
			if got, _ := os.ReadFile(sched(d)); string(got) != "mq-deadline\n" {
				t.Errorf("%s after the undo: %q", d, got)
			}
		}
		for _, bad := range []string{"", "\n", "sdb\n", "../../sdb none\n", "sdb none;x\n"} {
			if rc, _ := shRunIn(t, shell, root, s.Undo, bad); rc == 0 {
				t.Errorf("an undo with the state %q exited 0", bad)
			}
		}
	})
}

// A sysctl undo exits 0 only when the parameter has the captured value; a
// name that is not one parameter with one value cannot be changed.
func TestSysctlRecipeUndoIsChecked(t *testing.T) {
	eachShell(t, func(t *testing.T, shell string) {
		root := t.TempDir()
		// vm.floor is never below 5; vm.dir prints two parameters.
		shFile(t, filepath.Join(root, "bin", "sysctl"), `#!/bin/sh
d="$HOME/kv"
case "$1" in
-n) cat "$d/$2";;
-q) k=${3%%=*}; v=${3#*=}; [ "$k" != vm.floor ] || [ "$v" -ge 5 ] || v=5; printf '%s\n' "$v" > "$d/$k";;
esac`, 0o755)
		kv := func(k string) string { return filepath.Join(root, "kv", k) }
		shFile(t, kv("vm.dir"), "1\n2\n", 0o644)
		s, err := sysctlRecipe("vm.dir=3", nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, "more than one") {
			t.Errorf("a name with two values: rc=%d %q", rc, out)
		}
		for _, before := range []string{"60\n", "4096\t87380\t6291456\n", "|/usr/lib/core %P \\n\n", "\n"} {
			shFile(t, kv("vm.x"), before, 0o644)
			s, _ = sysctlRecipe("vm.x=10", nil, false)
			_, state := shRunIn(t, shell, root, s.Capture, "")
			if rc, out := shRunIn(t, shell, root, s.Apply, ""); rc != 0 {
				t.Fatalf("apply: rc=%d %q", rc, out)
			}
			if rc, out := shRunIn(t, shell, root, s.Undo, state); rc != 0 {
				t.Errorf("undo to %q: rc=%d %q", before, rc, out)
			}
			if got, _ := os.ReadFile(kv("vm.x")); string(got) != before {
				t.Errorf("after the undo %q, was %q", got, before)
			}
			if rc, _ := shRunIn(t, shell, root, s.Undo, ""); rc == 0 {
				t.Error("an undo with no captured state exited 0")
			}
			if got, _ := os.ReadFile(kv("vm.x")); string(got) != before {
				t.Errorf("an undo with no captured state wrote %q", got)
			}
		}
		// The kernel takes the write and keeps another value.
		shFile(t, kv("vm.floor"), "1\n", 0o644)
		s, _ = sysctlRecipe("vm.floor=10", nil, false)
		_, state := shRunIn(t, shell, root, s.Capture, "")
		shRunIn(t, shell, root, s.Apply, "")
		if rc, out := shRunIn(t, shell, root, s.Undo, state); rc == 0 || !strings.Contains(out, "is 5") {
			t.Errorf("a value the kernel did not take back: rc=%d %q", rc, out)
		}
	})
}

// unitMachine is a machine with a systemctl that keeps its state the way
// systemd does, in /etc/systemd/system: a mask is a link to /dev/null, an
// enabled unit a link in a target's .wants, which a mask leaves there.
// units names each unit file and what kind it is.
func unitMachine(t *testing.T, units map[string]string) (root string, etc func() string) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "etc", "systemd", "system")
	if err := os.MkdirAll(filepath.Join(dir, "multi-user.target.wants"), 0o755); err != nil {
		t.Fatal(err)
	}
	for n, kind := range units {
		shFile(t, filepath.Join(root, "units", n), kind, 0o644)
	}
	shFile(t, filepath.Join(root, "bin", "systemctl"), `#!/bin/sh
e="$HOME/etc/systemd/system"; verb=$1; n=$2
case $n in *.service|*.timer) ;; *) n=$n.service;; esac
w="$e/multi-user.target.wants/$n"; f="$HOME/units/$n"
masked() { [ "$(readlink "$e/$n")" = /dev/null ]; }
case $verb in
is-enabled)
	if masked; then echo masked; exit 1; fi
	if [ ! -e "$f" ]; then
		[ -e "$HOME/old-systemd" ] || { echo not-found; exit 4; }
		echo "Failed to get unit file state for $n: No such file or directory" >&2; exit 1
	fi
	k=$(cat "$f"); [ "$k" = install ] || { echo "$k"; [ "$k" = static ]; exit; }
	[ -e "$HOME/sysv" ] && echo "$n is not a native service, redirecting to systemd-sysv-install." >&2
	if [ -h "$w" ]; then echo enabled; exit 0; fi
	echo disabled; exit 1;;
unmask) masked && rm "$e/$n"; exit 0;;
mask) masked || ln -s /dev/null "$e/$n";;
enable)
	if masked; then echo "Failed to enable unit: Unit file $e/$n is masked." >&2; exit 1; fi
	[ -e "$f" ] || { echo "Failed to enable unit: Unit file $n does not exist." >&2; exit 1; }
	[ "$(cat "$f")" = install ] || { echo "The unit files have no installation config" >&2; exit 0; }
	[ -h "$w" ] || ln -s "/usr/lib/systemd/system/$n" "$w";;
disable)
	[ -e "$f" ] || { echo "Failed to disable unit: Unit file $n does not exist." >&2; exit 1; }
	[ -h "$w" ] && rm "$w"; exit 0;;
*) echo "Unknown command verb $verb." >&2; exit 1;;
esac`, 0o755)
	return root, func() string {
		var out []string
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				to, _ := os.Readlink(p)
				out = append(out, strings.TrimPrefix(p, dir)+" -> "+to)
			}
			return err
		})
		return strings.Join(out, "\n")
	}
}

// unit: from every state to every state and back, the links under
// /etc/systemd/system included: a unit enabled and then masked is still
// enabled under its mask, and is-enabled does not say so.
func TestUnitRecipeShell(t *testing.T) {
	const name = "chronyd.service"
	sysctls := map[string][]string{
		"enabled": {"enable"}, "disabled": nil, "masked": {"mask"}, "enabled, then masked": {"enable", "mask"},
	}
	eachShell(t, func(t *testing.T, shell string) {
		for from, verbs := range sysctls {
			for _, want := range []string{"enabled", "disabled", "masked"} {
				for _, arg := range []string{name, "chronyd"} {
					t.Run(from+" to "+want+" as "+arg, func(t *testing.T) {
						root, etc := unitMachine(t, map[string]string{name: "install"})
						shFile(t, filepath.Join(root, "sysv"), "", 0o644) // a note on stderr is not the state
						for _, v := range verbs {
							if rc, out := shRunIn(t, shell, root, "systemctl "+v+" "+name, ""); rc != 0 {
								t.Fatal(out)
							}
						}
						before := etc()
						s, err := unitRecipe(arg+" "+want, nil, false)
						if err != nil {
							t.Fatal(err)
						}
						rc, out := shRunIn(t, shell, root, s.Check, "")
						if already := from == want || from == "enabled, then masked" && want == "masked"; already {
							if rc != 0 {
								t.Errorf("check when already so: rc=%d %q", rc, out)
							}
							return
						}
						if rc != 1 {
							t.Fatalf("check before: rc=%d %q", rc, out)
						}
						rc, state := shRunIn(t, shell, root, s.Capture, "")
						if rc != 0 {
							t.Fatalf("capture: rc=%d %q", rc, state)
						}
						for range 2 {
							if rc, out := shRunIn(t, shell, root, s.Apply, ""); rc != 0 {
								t.Fatalf("apply: rc=%d %q", rc, out)
							}
							if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != 0 {
								t.Errorf("check after: rc=%d %q", rc, out)
							}
						}
						if rc, out := shRunIn(t, shell, root, s.Undo, state); rc != 0 {
							t.Errorf("undo: rc=%d %q", rc, out)
						}
						if after := etc(); after != before {
							t.Errorf("after the undo:\n%s\nbefore:\n%s", after, before)
						}
						if _, again := shRunIn(t, shell, root, s.Capture, ""); again != state {
							t.Errorf("capture after the undo %q, before %q", again, state)
						}
					})
				}
			}
		}
	})
}

// A unit that does not exist, or whose state an undo could not put back, is
// "cannot apply" with its reason, on old and new systemd alike.
func TestUnitRecipeSaysWhatItCannotDo(t *testing.T) {
	eachShell(t, func(t *testing.T, shell string) {
		root, _ := unitMachine(t, map[string]string{
			"dbus.service": "static", "linked.service": "linked", "runtime.service": "enabled-runtime", "alias.service": "alias",
		})
		check := func(arg string) (int, string) {
			t.Helper()
			s, err := unitRecipe(arg, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			return shRunIn(t, shell, root, s.Check, "")
		}
		for _, old := range []bool{false, true} {
			if old {
				shFile(t, filepath.Join(root, "old-systemd"), "", 0o644)
			}
			for _, want := range []string{"enabled", "disabled", "masked"} {
				if rc, out := check("nosuch.service " + want); rc != specCannotApplyRC || !strings.Contains(out, "no unit nosuch.service") {
					t.Errorf("a unit that does not exist, %s (old systemd %v): rc=%d %q", want, old, rc, out)
				}
			}
		}
		for _, arg := range []string{"dbus.service enabled", "dbus.service disabled", "linked.service enabled", "linked.service masked", "runtime.service disabled", "alias.service disabled"} {
			if rc, out := check(arg); rc != specCannotApplyRC || !strings.Contains(out, " is ") {
				t.Errorf("%s: rc=%d %q", arg, rc, out)
			}
		}
		// A static unit can be masked, and unmasked again.
		s, _ := unitRecipe("dbus.service masked", nil, false)
		if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != 1 {
			t.Errorf("a static unit to mask: rc=%d %q", rc, out)
		}
		_, state := shRunIn(t, shell, root, s.Capture, "")
		shRunIn(t, shell, root, s.Apply, "")
		if rc, out := shRunIn(t, shell, root, s.Undo, state); rc != 0 {
			t.Errorf("undo of a masked static unit: rc=%d %q", rc, out)
		}
		if _, again := shRunIn(t, shell, root, s.Capture, ""); again != state {
			t.Errorf("capture after the undo %q, before %q", again, state)
		}
		// No captured state is no undo.
		for _, bad := range []string{"", "\n", "nonsense\n"} {
			if rc, _ := shRunIn(t, shell, root, s.Undo, bad); rc == 0 {
				t.Errorf("an undo with the state %q exited 0", bad)
			}
		}
	})
}

// Every name a recipe accepts makes a spec: a template instance, a user or
// a unit with an underscore, a name longer than a spec's. The check runs
// against the stand-in systemctl, which has none of these units: the
// systemd of the machine the test runs on is never asked.
func TestRecipeNamesMakeSpecs(t *testing.T) {
	long := strings.Repeat("a", 100)
	root, _ := unitMachine(t, nil)
	for _, arg := range []string{"getty@tty1.service", "my_app.service", `dev-disk-by\x2duuid.swap`, `ends\`, long + ".service"} {
		if s, err := unitRecipe(arg+" enabled", nil, false); err != nil {
			t.Errorf("unit %s: %v", arg, err)
		} else if rc, out := shRun(t, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, arg) {
			t.Errorf("unit %s on a machine that has no such unit: rc=%d %q", arg, rc, out)
		}
	}
	if _, err := sshKeyRecipe("app_user", []byte(shKeyA), false); err != nil {
		t.Errorf("a user with an underscore: %v", err)
	}
}

// ssh-key, the shell form: the key added once, the undo leaves the home as
// it was found (no .ssh it created, no authorized_keys it created), and the
// capture says so.
func TestSSHKeyRecipeShell(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "ops")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	shFile(t, filepath.Join(root, "bin", "getent"), `#!/bin/sh
[ "$2" = ops ] && echo "ops:x:1000:1000::`+home+`:/bin/sh"`, 0o755)
	shFile(t, filepath.Join(root, "bin", "id"), "#!/bin/sh\necho ops", 0o755)
	shFile(t, filepath.Join(root, "bin", "chown"), "#!/bin/sh\nexit 0", 0o755)
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example"
	s, err := sshKeyRecipe("ops", []byte(key+"\n"), false)
	if err != nil {
		t.Fatal(err)
	}
	if rc, _ := shRun(t, root, s.Check, ""); rc != 1 {
		t.Errorf("check before: rc=%d", rc)
	}
	_, state := shRun(t, root, s.Capture, "")
	if state != "dir=no\nfile=no\n" {
		t.Fatalf("capture: %q", state)
	}
	shRun(t, root, s.Apply, "")
	shRun(t, root, s.Apply, "") // twice: the check is what keeps it once in a roll-out
	if rc, _ := shRun(t, root, s.Check, ""); rc != 0 {
		t.Error("check after: the key is not there")
	}
	if st, err := os.Stat(filepath.Join(home, ".ssh")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf(".ssh: %v %v", st, err)
	}
	shRun(t, root, s.Undo, state)
	if _, err := os.Stat(filepath.Join(home, ".ssh")); !os.IsNotExist(err) {
		t.Errorf("the undo left %s/.ssh (%v)", home, err)
	}
	// A file that was there keeps its other keys, byte for byte.
	other := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB deploy@infra.example\n"
	shFile(t, filepath.Join(home, ".ssh", "authorized_keys"), other, 0o600)
	_, state = shRun(t, root, s.Capture, "")
	shRun(t, root, s.Apply, "")
	shRun(t, root, s.Undo, state)
	if got, _ := os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys")); string(got) != other {
		t.Errorf("after undo: %q", got)
	}
	if _, after := shRun(t, root, s.Capture, ""); after != state {
		t.Errorf("capture after undo %q, before %q", after, state)
	}
	if rc, out := shRun(t, root, strings.ReplaceAll(s.Check, "'ops'", "'nobody'"), ""); rc != specCannotApplyRC || !strings.Contains(out, "no user") {
		t.Errorf("an unknown user: rc=%d %q", rc, out)
	}
}

const (
	shKeyA = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example"
	shKeyB = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB deploy@infra.example"
	shKeyC = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC backup@infra.example"
)

// sshHome is a machine with one user, ops, and the ssh-key change for it.
func sshHome(t *testing.T) (root, ssh, keys string, s *ensureSpec) {
	t.Helper()
	root = t.TempDir()
	home := filepath.Join(root, "home", "ops")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	shFile(t, filepath.Join(root, "bin", "getent"), `#!/bin/sh
[ "$2" = ops ] && echo "ops:x:1000:1000::`+home+`:/bin/sh"`, 0o755)
	shFile(t, filepath.Join(root, "bin", "id"), "#!/bin/sh\necho ops", 0o755)
	shFile(t, filepath.Join(root, "bin", "chown"), "#!/bin/sh\nexit 0", 0o755)
	s, err := sshKeyRecipe("ops", []byte(shKeyA+"\n"), false)
	if err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(home, ".ssh"), filepath.Join(home, ".ssh", "authorized_keys"), s
}

// ssh-key, the shell form: whatever authorized_keys held, the key goes on a
// line of its own, every key that was there stays a line, and the undo
// leaves the file, its mode and ~/.ssh as they were found.
func TestSSHKeyRecipeShellIsByteExact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		noDir   bool
		noFile  bool
		body    string
		mode    os.FileMode
		already bool // the key is there: nothing to do
	}{
		{name: "no .ssh", noDir: true, noFile: true},
		{name: "no file", noFile: true},
		{name: "empty file", mode: 0o600},
		{name: "one key", body: shKeyB + "\n", mode: 0o600},
		{name: "no final newline", body: shKeyB, mode: 0o640},
		{name: "two keys, no final newline", body: "# ours\n" + shKeyB + "\n\n" + shKeyC, mode: 0o644},
		{name: "blank lines at the end", body: shKeyB + "\n\n\n", mode: 0o600},
		{name: "only a newline", body: "\n", mode: 0o600},
		{name: "CRLF", body: shKeyB + "\r\n" + shKeyC + "\r\n", mode: 0o600},
		{name: "CRLF, no final newline", body: shKeyB + "\r\n" + shKeyC, mode: 0o600},
		{name: "bytes outside ASCII", body: "# clé \x81\x88\xff %s \\n $HOME `id` *\n" + shKeyB, mode: 0o600},
		{name: "the key is there", body: shKeyB + "\n" + shKeyA + "\n", mode: 0o600, already: true},
		{name: "the key is there, no final newline", body: shKeyB + "\n" + shKeyA, mode: 0o600, already: true},
		{name: "the key is there twice", body: shKeyA + "\n" + shKeyB + "\n" + shKeyA + "\n", mode: 0o600, already: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachShell(t, func(t *testing.T, shell string) {
				root, ssh, keys, s := sshHome(t)
				if !tc.noDir {
					if err := os.MkdirAll(ssh, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if !tc.noFile {
					shFile(t, keys, tc.body, tc.mode)
				}
				asFound := func(when string) {
					t.Helper()
					if _, err := os.Stat(ssh); os.IsNotExist(err) != tc.noDir {
						t.Errorf("%s: .ssh: %v", when, err)
					}
					got, err := os.ReadFile(keys)
					if tc.noFile {
						if !os.IsNotExist(err) {
							t.Errorf("%s: authorized_keys was absent and holds %q (%v)", when, got, err)
						}
						return
					}
					if err != nil || string(got) != tc.body {
						t.Errorf("%s: %q, was %q (%v)", when, got, tc.body, err)
					}
					if st, err := os.Stat(keys); err != nil || st.Mode().Perm() != tc.mode {
						t.Errorf("%s: mode %v, was %v (%v)", when, st.Mode(), tc.mode, err)
					}
				}
				want := map[bool]int{true: 0, false: 1}[tc.already]
				if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != want {
					t.Errorf("check before: rc=%d %q, want %d", rc, out, want)
				}
				rc, state := shRunIn(t, shell, root, s.Capture, "")
				if rc != 0 || strings.Contains(state, "AAAA") {
					t.Fatalf("capture: rc=%d %q", rc, state)
				}
				asFound("after the capture")
				for range 2 { // twice: idempotent
					if rc, out := shRunIn(t, shell, root, s.Apply, ""); rc != 0 {
						t.Fatalf("apply: rc=%d %q", rc, out)
					}
				}
				got, _ := os.ReadFile(keys)
				if !tc.already {
					lines := strings.Split(string(got), "\n")
					n := 0
					for _, l := range lines {
						if l == shKeyA {
							n++
						}
					}
					if n != 1 {
						t.Errorf("the key is on %d lines of its own, want 1: %q", n, got)
					}
					for _, l := range strings.Split(tc.body, "\n") {
						if !slices.Contains(lines, l) {
							t.Errorf("the line %q is gone: %q", l, got)
						}
					}
				}
				if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != 0 {
					t.Errorf("check after: rc=%d %q", rc, out)
				}
				for range 2 { // an undo asked for again finds nothing to do
					if rc, out := shRunIn(t, shell, root, s.Undo, state); rc != 0 {
						t.Fatalf("undo: rc=%d %q", rc, out)
					}
					asFound("after the undo")
				}
				if _, after := shRunIn(t, shell, root, s.Capture, ""); after != state {
					t.Errorf("capture after undo %q, before %q", after, state)
				}
			})
		})
	}
}

// The undo of the shell form fails, and touches nothing, when what it finds
// is not what the change left: an exit code of 0 is a file restored.
func TestSSHKeyRecipeShellUndoRefusesWhatChanged(t *testing.T) {
	eachShell(t, func(t *testing.T, shell string) {
		for name, tc := range map[string]struct {
			before string // "" = no file
			edit   func(t *testing.T, ssh, keys string)
		}{
			"a key added since": {shKeyB + "\n", func(t *testing.T, _, keys string) {
				got, _ := os.ReadFile(keys)
				shFile(t, keys, string(got)+shKeyC+"\n", 0o600)
			}},
			"a key added to a file the change made": {"", func(t *testing.T, _, keys string) {
				got, _ := os.ReadFile(keys)
				shFile(t, keys, string(got)+shKeyC+"\n", 0o600)
			}},
			"an old key removed since": {shKeyB + "\n" + shKeyC + "\n", func(t *testing.T, _, keys string) {
				shFile(t, keys, shKeyB+"\n"+shKeyA+"\n", 0o600)
			}},
			"the mode changed since": {shKeyB + "\n", func(t *testing.T, _, keys string) {
				if err := os.Chmod(keys, 0o640); err != nil {
					t.Fatal(err)
				}
			}},
			"another file in the .ssh the change made": {"", func(t *testing.T, ssh, _ string) {
				shFile(t, filepath.Join(ssh, "config"), "Host *\n", 0o600)
			}},
		} {
			t.Run(name, func(t *testing.T) {
				root, ssh, keys, s := sshHome(t)
				if tc.before != "" {
					shFile(t, keys, tc.before, 0o600)
				}
				_, state := shRunIn(t, shell, root, s.Capture, "")
				if rc, out := shRunIn(t, shell, root, s.Apply, ""); rc != 0 {
					t.Fatalf("apply: rc=%d %q", rc, out)
				}
				tc.edit(t, ssh, keys)
				edited, _ := os.ReadFile(keys)
				rc, out := shRunIn(t, shell, root, s.Undo, state)
				if rc == 0 || strings.TrimSpace(out) == "" {
					t.Errorf("undo: rc=%d %q, want a failure with its reason", rc, out)
				}
				if name == "another file in the .ssh the change made" {
					return // its authorized_keys is taken back; .ssh stays
				}
				if got, _ := os.ReadFile(keys); string(got) != string(edited) {
					t.Errorf("the undo changed an edited file: %q, was %q", got, edited)
				}
			})
		}
		// No captured state is no undo, never a success.
		root, _, keys, s := sshHome(t)
		shFile(t, keys, shKeyB+"\n"+shKeyA+"\n", 0o600)
		if rc, _ := shRunIn(t, shell, root, s.Undo, ""); rc == 0 {
			t.Error("an undo with no captured state exited 0")
		}
		if got, _ := os.ReadFile(keys); string(got) != shKeyB+"\n"+shKeyA+"\n" {
			t.Errorf("an undo with no captured state changed the file: %q", got)
		}
	})
}

// A key file the account cannot read is "cannot", with the reason: not a
// file with no key in it.
func TestSSHKeyRecipeShellSaysWhatItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	eachShell(t, func(t *testing.T, shell string) {
		root, ssh, keys, s := sshHome(t)
		shFile(t, keys, shKeyB+"\n", 0o600)
		for _, p := range []string{keys, ssh} {
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
			rc, out := shRunIn(t, shell, root, s.Check, "")
			_ = os.Chmod(p, 0o700)
			if rc != specCannotApplyRC || !strings.Contains(out, "cannot read") {
				t.Errorf("%s unreadable: rc=%d %q", filepath.Base(p), rc, out)
			}
		}
	})
}

// A symlink is not written through: root in a guest would write where the
// user points it. The reason names the target.
func TestSSHKeyRecipeShellRefusesASymlink(t *testing.T) {
	eachShell(t, func(t *testing.T, shell string) {
		root, ssh, keys, s := sshHome(t)
		target := filepath.Join(root, "elsewhere")
		shFile(t, target, shKeyB+"\n", 0o600)
		if err := os.MkdirAll(ssh, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, keys); err != nil {
			t.Fatal(err)
		}
		if rc, out := shRunIn(t, shell, root, s.Check, ""); rc != specCannotApplyRC || !strings.Contains(out, target) {
			t.Errorf("check: rc=%d %q, want %d and the target", rc, out, specCannotApplyRC)
		}
		if rc, _ := shRunIn(t, shell, root, s.Apply, ""); rc == 0 {
			t.Error("the apply wrote through a symlink")
		}
		if got, _ := os.ReadFile(target); string(got) != shKeyB+"\n" {
			t.Errorf("the target: %q", got)
		}
	})
}
