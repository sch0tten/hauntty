package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// uninstall runs two commands on the host through ssh and then cleans up
// locally. These tests hold the two command lines to exactly what the help
// text promises (the second one removes files), and the order of events to
// "local state is touched only after the host confirmed".

const uninstallHost = "ops@node01.invalid"

func TestUninstallSendsExactlyTheDocumentedCommands(t *testing.T) {
	useStateDir(t)
	ssh := installFakeSSH(t)
	ssh.reply(2, "done\n", 0)

	// Local state: a socket whose daemon is gone after the uninstall, and
	// one of another host that still answers.
	deadSID := testSID(t)
	dead := protocol.SocketPath(deadSID)
	if err := os.WriteFile(dead, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(dead) })
	other := startScriptedDaemon(t, nil)

	stdout, _, err := runCLI(t, "uninstall", uninstallHost)
	if err != nil {
		t.Fatal(err)
	}
	// The removal names five things and nothing else: the state directory,
	// the binary, the socket links, the account's staged binaries and a
	// staging directory a failed deploy left. Not a parent of any of them,
	// and in /tmp only what belongs to the account.
	// Both go through sshx, as every other remote step does: batch mode,
	// a connect timeout, the target after "--".
	opts := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", uninstallHost}
	want := [][]string{
		append(opts, `/bin/sh -c 'pkill -U "$(id -u)" -f "^/tmp/hauntty daemon( |\$)" 2>/dev/null; true'`),
		append(append([]string(nil), opts...), "/bin/sh -c 'exec 2>&1; rm -rf ~/.hauntty || exit 1; "+
			"for f in /tmp/hauntty "+protocol.DefaultSocketDir+"/hauntty-*.sock /tmp/hauntty-staged-$(id -u)-* /tmp/hauntty-stage.*; do "+
			`if [ -e "$f" ] || [ -L "$f" ]; then set -- $(ls -ldn "$f"); if [ "$3" = "$(id -u)" ]; then rm -rf "$f" || exit 1; fi; fi; `+
			"done; echo done'"),
	}
	calls := ssh.calls()
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("ssh was run as\n%q\nwant\n%q", calls, want)
	}
	if !strings.HasSuffix(stdout, "hauntty removed from "+uninstallHost+"\n") {
		t.Errorf("stdout = %q", stdout)
	}
	if _, err := os.Lstat(dead); !os.IsNotExist(err) {
		t.Errorf("the local socket of the removed daemon is still there: %v", err)
	}
	if _, err := os.Lstat(other.Sock); err != nil {
		t.Errorf("the socket of another host's live daemon was removed: %v", err)
	}
}

// The host did not confirm the removal: that is an error that carries what
// the host said, the command does not claim success, and the local sockets
// are left alone (the daemons behind them may well be running).
func TestUninstallThatTheHostDidNotConfirm(t *testing.T) {
	useStateDir(t)
	ssh := installFakeSSH(t)
	ssh.reply(2, "rm: cannot remove '/tmp/hauntty': Operation not permitted\n", 1)
	sid := testSID(t)
	sock := protocol.SocketPath(sid)
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(sock) })

	stdout, _, err := runCLI(t, "uninstall", uninstallHost)
	if err == nil || !strings.Contains(err.Error(), "cleanup may have failed on "+uninstallHost) || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Errorf("err = %v", err)
	}
	if strings.Contains(stdout, "hauntty removed from") {
		t.Errorf("success was reported: %q", stdout)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Errorf("local sockets were cleaned although the host did not confirm: %v", err)
	}
}

// The host argument becomes an argument of ssh. One that ssh would read as
// an option is refused before ssh runs at all.
func TestUninstallRefusesAHostThatIsAnSSHOption(t *testing.T) {
	useStateDir(t)
	ssh := installFakeSSH(t)
	ssh.reply(1, "done\n", 0) // what a careless implementation would take for success
	ssh.reply(2, "done\n", 0)
	for _, host := range []string{"-oProxyCommand=touch /tmp/x", "-F/dev/null", ""} {
		stdout, _, err := runCLI(t, "uninstall", "--", host)
		if err == nil || strings.Contains(stdout, "hauntty removed from") {
			t.Errorf("host %q: err=%v stdout=%q", host, err, stdout)
		}
	}
	if calls := ssh.calls(); len(calls) != 0 {
		t.Errorf("ssh was run for a host it would read as an option: %q", calls)
	}
}

func TestUninstallNeedsExactlyOneHost(t *testing.T) {
	ssh := installFakeSSH(t)
	if _, _, err := runCLI(t, "uninstall"); err == nil {
		t.Error("uninstall with no host was accepted")
	}
	if _, _, err := runCLI(t, "uninstall", "node01.invalid", "node02.invalid"); err == nil {
		t.Error("uninstall with two hosts was accepted")
	}
	if calls := ssh.calls(); len(calls) != 0 {
		t.Errorf("ssh was run: %q", calls)
	}
}

// The removal script, run by a real /bin/sh on paths of the test's own:
// the state directory, the binary and every socket name of the glob go,
// whether a name is a file or a link that leads nowhere; a name outside the
// glob stays; and "done" is the last line. A name of another account (left
// alone) needs a second account, so the end-to-end suite holds that
// (trust/remote-binary-guard, uninstall/only-this-account). The staged
// binaries and staging directories are in uninstall_scope_test.go.
func TestUninstallScriptRemovesOnlyItsOwnNamesOnARealShell(t *testing.T) {
	root := t.TempDir()
	home, bin, socks := filepath.Join(root, "home"), filepath.Join(root, "hauntty"), filepath.Join(root, "socks")
	for _, d := range []string{filepath.Join(home, ".hauntty", "11aa22bb"), socks} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(home, ".hauntty", "11aa22bb", "session.log"), bin, filepath.Join(socks, "hauntty-11aa22bb.sock"), filepath.Join(socks, "keep.sock")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(socks, "hauntty-22bb33cc.sock")); err != nil {
		t.Fatal(err)
	}
	script := uninstallScriptFor(home, bin, socks, filepath.Join(root, "staged-"), filepath.Join(root, "stage."))
	out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); err != nil || lines[len(lines)-1] != "done" {
		t.Fatalf("err %v, output %q", err, out)
	}
	for _, gone := range []string{filepath.Join(home, ".hauntty"), bin, filepath.Join(socks, "hauntty-11aa22bb.sock"), filepath.Join(socks, "hauntty-22bb33cc.sock")} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", gone, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(socks, "keep.sock")); err != nil {
		t.Errorf("a name outside the glob was removed: %v", err)
	}
	// Nothing to remove is not a failure.
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "done" {
		t.Errorf("second run: err %v, output %q", err, out)
	}
}
