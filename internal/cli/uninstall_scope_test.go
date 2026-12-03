package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// uninstallStandInEnv makes this test binary, started by a test below, a
// stand-in process that only sleeps: what pkill sees of it is the argument
// vector the test gave it, as it would see a daemon's.
const uninstallStandInEnv = "HAUNTTY_TEST_UNINSTALL_STANDIN"

func init() {
	if os.Getenv(uninstallStandInEnv) == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

// standInProc is one stand-in process and the channel closed when it ends.
type standInProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// standIn starts this test binary with the argument vector args (args[0]
// included), sleeping, and ends it when the test does.
func standIn(t *testing.T, args ...string) *standInProc {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &standInProc{
		cmd:  &exec.Cmd{Path: self, Args: args, Env: append(os.Environ(), uninstallStandInEnv+"=1")},
		done: make(chan struct{}),
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

// exited reports whether the stand-in has ended within d.
func (p *standInProc) exited(d time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(d):
		return false
	}
}

// The stop script, run by a real /bin/sh with the real pkill, against a
// binary path in the test's own directory: a process whose command line is
// that binary's daemon invocation ends, and every process whose command line
// merely contains the text, or names another verb or another binary, is left
// running. The pattern names a directory no other process on the machine
// has, so nothing outside this test can match. That the account is the
// scope (pkill -U) needs a second account: the end-to-end suite holds it
// (uninstall/only-this-account).
func TestStopDaemonsScriptMatchesOnlyTheDaemonInvocation(t *testing.T) {
	if _, err := exec.LookPath("pkill"); err != nil {
		t.Skip("no pkill on this machine")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "hauntty")
	daemon := standIn(t, bin, "daemon", "--foreground", "--base-dir", dir)
	bare := standIn(t, bin, "daemon")
	keep := map[string]*standInProc{
		"another verb":            standIn(t, bin, "version"),
		"a longer verb":           standIn(t, bin, "daemons"),
		"another binary":          standIn(t, bin+"-agent", "daemon"),
		"the text as an argument": standIn(t, "/bin/sh", "-c", bin+" daemon"),
		"the text later on":       standIn(t, "stand-in", bin+" daemon --foreground"),
	}
	time.Sleep(200 * time.Millisecond) // every stand-in has exec'd: its arguments are what pkill reads

	script := stopDaemonsScriptFor(bin)
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("the stop script failed: %v: %s", err, out)
	}
	for what, p := range map[string]*standInProc{"the daemon": daemon, "the daemon with no flags": bare} {
		if !p.exited(5 * time.Second) {
			t.Errorf("%s (%q) is still running", what, p.cmd.Args)
		}
	}
	for what, p := range keep {
		if p.exited(0) {
			t.Errorf("%s (%q) was ended", what, p.cmd.Args)
		}
	}
	// Nothing to stop is not a failure.
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Errorf("second run: %v: %s", err, out)
	}
}

// The text in production: the binary connect deploys, the account's user
// ID, anchored. A path that would need quoting in the pattern is a
// programming error and is refused at once.
func TestStopDaemonsScriptText(t *testing.T) {
	if want := `/bin/sh -c 'pkill -U "$(id -u)" -f "^/tmp/hauntty daemon( |\$)" 2>/dev/null; true'`; stopDaemonsScript != want {
		t.Errorf("stopDaemonsScript = %s\nwant %s", stopDaemonsScript, want)
	}
	for _, bad := range []string{"/tmp/haun.tty", "/tmp/a b", "/tmp/x'y", `/tmp/x"y`, "/tmp/x$y"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%q was put in a pattern", bad)
				}
			}()
			stopDaemonsScriptFor(bad)
		}()
	}
}

// The removal script takes the account's staged binaries and a staging
// directory a failed deploy left, with what is in it, and nothing that only
// looks like them: a staged binary of another user ID, and names outside
// both globs, stay.
func TestUninstallScriptRemovesStagedBinariesAndStagingDirectories(t *testing.T) {
	root := t.TempDir()
	home, bin, socks := filepath.Join(root, "home"), filepath.Join(root, "hauntty"), filepath.Join(root, "socks")
	staged, stage := filepath.Join(root, "staged-"), filepath.Join(root, "stage.")
	for _, d := range []string{home, socks, stage + "Ab12Cd"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	uid := uidString()
	mine := []string{staged + uid + "-v0.11.4-0a1b2c3d", staged + uid + "-v0.12.0-5e6f7a8b", stage + "Ab12Cd/hauntty"}
	other := []string{staged + uid + "0-v0.11.4-0a1b2c3d", staged + "x-v0.11.4", filepath.Join(root, "stagedfile")}
	for _, f := range append(append([]string(nil), mine...), other...) {
		if err := os.WriteFile(f, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := uninstallScriptFor(home, bin, socks, staged, stage)
	out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); err != nil || lines[len(lines)-1] != "done" {
		t.Fatalf("err %v, output %q", err, out)
	}
	for _, gone := range append(mine, stage+"Ab12Cd") {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", gone, err)
		}
	}
	for _, kept := range other {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("%s, which is not the account's staged binary, was removed: %v", kept, err)
		}
	}
}

func uidString() string {
	out, err := exec.Command("id", "-u").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}
