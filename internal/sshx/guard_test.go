package sshx

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runAsLoginShell runs a remote command line the way sshd would: handed to a
// shell as one string. HOME is a scratch directory.
func runAsLoginShell(t *testing.T, home, line string) (stdout, stderr string, rc int) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Env = append(os.Environ(), "HOME="+home)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		rc = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String()), strings.TrimSpace(errb.String()), rc
}

// privateDir is a scratch directory only this account can write. The guard
// refuses a binary whose directory its group can write and that is not
// sticky, and t.TempDir's own directory follows the umask (002 on systems
// with a private group per user).
func privateDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// rootOwnedExecutable returns a regular file owned by root, standing in for
// "a file another account put there".
func rootOwnedExecutable(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: nothing here belongs to another account")
	}
	p, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGuardRunsOnlyThisAccountsRegularFile(t *testing.T) {
	dir := privateDir(t)
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "hauntty")
	writeScript(t, bin, `echo "ran:$1"; touch `+marker)

	out, _, rc := runAsLoginShell(t, dir, guardedSh(bin, "__ht hello 2>&1"))
	if rc != 0 || out != "ran:hello" {
		t.Fatalf("own regular file: out=%q rc=%d", out, rc)
	}
	os.Remove(marker)

	refused := func(name, path string) {
		t.Helper()
		out, errOut, rc := runAsLoginShell(t, dir, guardedSh(path, "__ht hello"))
		if rc != 126 || out != "" || !strings.Contains(errOut, "was not run") {
			t.Errorf("%s: out=%q stderr=%q rc=%d, want a refusal with rc 126", name, out, errOut, rc)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: the file was executed", name)
			os.Remove(marker)
		}
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	refused("a symlink, even to our own file", link)

	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	refused("a directory", sub)

	refused("a file owned by another account", rootOwnedExecutable(t))

	// A missing binary is refused by the check itself (127), not left for
	// the exec to find missing: a name that is absent when it is checked
	// could be created by another account before the exec, and would run.
	_, errOut, rc := runAsLoginShell(t, dir, guardedSh(filepath.Join(dir, "absent"), "__ht version"))
	if rc != 127 || !strings.Contains(errOut, "does not exist on this host") {
		t.Errorf("missing binary: stderr=%q rc=%d, want the guard's 127", errOut, rc)
	}
	// The check alone says so too: nothing is run after a check that did
	// not see the file.
	if _, _, rc := runAsLoginShell(t, dir, guardedSh(filepath.Join(dir, "absent"), "__ht_ok")); rc != 127 {
		t.Errorf("__ht_ok passed for a path that does not exist (rc %d)", rc)
	}
}

// A file of this account's own that its group or others can write is
// refused: a sticky /tmp keeps others from replacing a file, not from
// writing into it. So is a file in a directory where others can rename it.
func TestGuardRefusesWhatOthersCanChange(t *testing.T) {
	dir := privateDir(t)
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "hauntty")
	writeScript(t, bin, `touch `+marker+`; echo ran`)

	refused := func(name, path, why string) {
		t.Helper()
		out, errOut, rc := runAsLoginShell(t, dir, guardedSh(path, "__ht version"))
		if rc != 126 || out != "" || !strings.Contains(errOut, why) {
			t.Errorf("%s: out=%q stderr=%q rc=%d, want a refusal (126) saying %q", name, out, errOut, rc, why)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: the file was executed", name)
			os.Remove(marker)
		}
	}
	for _, mode := range []os.FileMode{0o775, 0o757, 0o777} {
		if err := os.Chmod(bin, mode); err != nil {
			t.Fatal(err)
		}
		refused(fmt.Sprintf("an own file of mode %o", mode), bin, "can be written by its group or by others")
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	// A directory others can write to and that is not sticky: anyone could
	// rename the checked file away and put another in its place.
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	inOpen := filepath.Join(open, "hauntty")
	writeScript(t, inOpen, `touch `+marker+`; echo ran`)
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	refused("a file in a world-writable directory that is not sticky", inOpen, "is not sticky")

	// The same directory with the sticky bit, which is what /tmp is: only
	// the file's owner (or the directory's) can rename or remove it.
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if out, errOut, rc := runAsLoginShell(t, dir, guardedSh(inOpen, "__ht version")); rc != 0 || out != "ran" {
		t.Errorf("an own 0755 file in a sticky directory: out=%q stderr=%q rc=%d, want it run", out, errOut, rc)
	}
	os.Remove(marker)
	if err := os.Chmod(open, 0o700); err != nil {
		t.Fatal(err)
	}

}

func TestGuardedInstall(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "stage", "hauntty")
	if err := os.Mkdir(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "hauntty")
	writeScript(t, dest, "echo old")
	writeScript(t, staged, "echo new")
	if err := os.Chmod(staged, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, errOut, rc := runAsLoginShell(t, dir, "/bin/sh -c '"+guardedInstall(staged, dest)+"'"); rc != 0 {
		t.Fatalf("install over our own file: rc=%d stderr=%q", rc, errOut)
	}
	if out, _, _ := runAsLoginShell(t, dir, dest); out != "new" {
		t.Errorf("the new binary is not in place: %q", out)
	}
	// Executable, and writable by its owner alone (the daemon refuses to
	// ship a binary that group or others can write).
	if fi, err := os.Stat(dest); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("installed mode: %v %v", fi.Mode(), err)
	}

	// A destination that belongs to someone else is refused, with a reason.
	foreign := rootOwnedExecutable(t)
	writeScript(t, staged, "echo new")
	_, errOut, rc := runAsLoginShell(t, dir, "/bin/sh -c '"+guardedInstall(staged, foreign)+"'")
	if rc != 126 || !strings.Contains(errOut, "belongs to another account") {
		t.Errorf("install over a foreign file: rc=%d stderr=%q", rc, errOut)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Errorf("the staged file was consumed by a refused install: %v", err)
	}
}

// A guarded script travels inside one pair of single quotes. Text with a
// single quote in it would end the quoting and run as a second command on
// the host, so building such a line is refused outright.
func TestGuardedShRefusesTextWithASingleQuote(t *testing.T) {
	for _, c := range []struct{ binary, script string }{
		{"/tmp/hauntty", "__ht kill 0badc0de'; id; '"},
		{"/tmp/haunt'ty", "__ht version"},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("guardedSh(%q, %q) built a command line", c.binary, c.script)
				}
			}()
			guardedSh(c.binary, c.script)
		}()
	}
}
