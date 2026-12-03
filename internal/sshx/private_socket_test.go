package sshx

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// A session ID with no socket of this account's own daemon on the host is
// refused before anything is forwarded: it may be another account's daemon,
// or a name someone planted in /tmp after this account's daemon exited.
// `connect --sid` and the re-forward of a dead forward both come here. No
// forwarder is started and the local name is not touched.
func TestForwardRefusesAnIDWithoutASocketOfThisAccount(t *testing.T) {
	for _, c := range []struct {
		name, answer, want string
	}{
		{"no socket of this account", "HAUNTTY_PRIVATE=none\n", "is not there"},
		{"a state directory others can write", "HAUNTTY_PRIVATE=open\n", "can be written by its group or by others"},
		{"no answer", "", "no answer"},
		{"a path that is not that session's socket", "HAUNTTY_PRIVATE=/tmp/hauntty-e2e0cafe.sock\n", "not an absolute, clean path to that session's socket"},
		{"a path ssh would split", "HAUNTTY_PRIVATE=/home/ops:x/.hauntty/e2e0cafe/hauntty.sock\n", "would not take literally"},
	} {
		t.Run(c.name, func(t *testing.T) {
			const sid = "e2e0cafe"
			h := newStubHost(t)
			h.on("ssh", "HAUNTTY_PRIVATE", stubReply{Stdout: c.answer})
			h.on("ssh", "boot.out", stubReply{})
			h.on("ssh", "__ht lease", stubReply{Forward: fwdServe})
			local := protocol.SocketPath(sid)
			if err := os.WriteFile(local, []byte("someone else's forward"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Remove(local) })

			res, err := Forward(h.name, sid)
			if err == nil || res != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Forward = %+v, %v; want a refusal saying %q", res, err, c.want)
			}
			for _, call := range h.remote() {
				if strings.Contains(call, "__ht lease") {
					t.Errorf("a forwarder was started for a refused ID: %s", call)
				}
			}
			if len(h.forwarders()) != 0 {
				t.Errorf("forwarders were left: %v", h.forwarders())
			}
			if b, err := os.ReadFile(local); err != nil || string(b) != "someone else's forward" {
				t.Errorf("the local name was touched: %q, %v", b, err)
			}
			if c.answer == "HAUNTTY_PRIVATE=none\n" && !errors.Is(err, ErrNotOwnSocket) {
				t.Errorf("the refusal does not wrap ErrNotOwnSocket: %v", err)
			}
		})
	}
}

// The probe, run by /bin/sh the way a host runs it, against a home
// directory made here: it reports the physical path of the daemon's own
// socket, and nothing for what is not a socket of this account in
// directories only this account can write.
func TestPrivateSocketProbeOnARealShell(t *testing.T) {
	const sid = "0a1b2c3d"
	home := testenv.ShortDir(t)
	dir := filepath.Join(home, ".hauntty", sid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	probe := func() string {
		t.Helper()
		cmd := strings.ReplaceAll(privateSocketProbe, "@SID@", sid)
		// What sshd hands the login shell: the whole line, as one string.
		out, errOut, rc := runAsLoginShell(t, home, cmd)
		if rc != 0 || errOut != "" {
			t.Fatalf("probe: rc %d, stderr %q", rc, errOut)
		}
		return out
	}

	if got := probe(); got != "HAUNTTY_PRIVATE=none" {
		t.Errorf("no socket: %q", got)
	}

	sock := filepath.Join(dir, protocol.DaemonSocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := "HAUNTTY_PRIVATE=" + filepath.Join(physical, protocol.DaemonSocketName)
	if got := probe(); got != want {
		t.Errorf("the daemon's socket: %q, want %q", got, want)
	}
	if err := checkPrivateSocketPath(strings.TrimPrefix(want, "HAUNTTY_PRIVATE="), sid); err != nil {
		t.Errorf("the probe's own answer is not accepted: %v", err)
	}

	// Either directory writable by others: the socket proves nothing.
	for _, d := range []string{filepath.Join(home, ".hauntty"), dir} {
		if err := os.Chmod(d, 0o770); err != nil {
			t.Fatal(err)
		}
		if got := probe(); got != "HAUNTTY_PRIVATE=open" {
			t.Errorf("%s group-writable: %q", d, got)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// A symlink in place of the socket, even to a socket of this account.
	other := filepath.Join(home, "elsewhere.sock")
	ln2, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	ln.Close()
	_ = os.Remove(sock) // net.Listen's own socket file; the test made it
	if err := os.Symlink(other, sock); err != nil {
		t.Fatal(err)
	}
	if got := probe(); got != "HAUNTTY_PRIVATE=none" {
		t.Errorf("a symlink at the socket's name: %q", got)
	}
}

func TestCheckPrivateSocketPath(t *testing.T) {
	const sid = "0a1b2c3d"
	for _, ok := range []string{
		"/home/ops/.hauntty/0a1b2c3d/hauntty.sock",
		"/var/lib/svc-account+x/@state/.hauntty/0a1b2c3d/hauntty.sock",
		"/0a1b2c3d/hauntty.sock",
	} {
		if err := checkPrivateSocketPath(ok, sid); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"",
		"home/ops/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/ops/.hauntty/0badc0de/hauntty.sock",
		"/home/ops//.hauntty/0a1b2c3d/hauntty.sock",
		"/home/ops/../root/.hauntty/0a1b2c3d/hauntty.sock",
		"/tmp/hauntty-0a1b2c3d.sock",
		"/home/ops x/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/ops:x/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/%h/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/$USER/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/ops\n/.hauntty/0a1b2c3d/hauntty.sock",
		"/home/ops/.hauntty/0a1b2c3d/hauntty.sock/",
	} {
		if err := checkPrivateSocketPath(bad, sid); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The forwarder's remote command: the lease holder of a binary that knows
// the verb, with no fallback; the heartbeat loop only for a binary that
// does not know the verb at all; nothing when the guard refuses.
func TestLeaseScriptFallsBackOnlyForABinaryWithoutTheVerb(t *testing.T) {
	dir := privateDir(t)
	run := func(binBody string) (string, int) {
		t.Helper()
		bin := filepath.Join(dir, "hauntty")
		writeScript(t, bin, binBody)
		// The loop is cut short: the heartbeat is replaced by one marker line.
		script := strings.Replace(leaseScript("0a1b2c3d"), "while echo; do sleep 20; done", "echo FALLBACK", 1)
		out, _, rc := runAsLoginShell(t, dir, guardedSh(bin, script))
		return out, rc
	}

	// A binary that knows the verb and whose holder refuses (no daemon of
	// this account, or another account's socket): the command fails, so the
	// forward ends. Before, the fallback loop kept it up.
	knows := `case "$1 $2" in "lease --help") echo "Usage:"; echo "  hauntty lease <sid> [flags]"; exit 0;; "lease 0a1b2c3d") echo "lease: refused" >&2; exit 1;; esac; exit 2`
	if out, rc := run(knows); rc == 0 || strings.Contains(out, "FALLBACK") {
		t.Errorf("a refused lease was covered by the fallback: out=%q rc=%d", out, rc)
	}

	// The same binary whose holder ran: its status is the command's.
	holds := `case "$1 $2" in "lease --help") echo "  hauntty lease <sid> [flags]"; exit 0;; "lease 0a1b2c3d") echo HELD; exit 0;; esac; exit 2`
	if out, rc := run(holds); rc != 0 || out != "HELD" {
		t.Errorf("lease holder: out=%q rc=%d", out, rc)
	}

	// A build without the verb answers both "lease --help" and "lease <sid>"
	// with "unknown command" and exit 1. Only this one gets the fallback.
	old := `case "$1" in lease) echo "unknown command \"lease\" for \"hauntty\"" >&2; exit 1;; esac; exit 2`
	if out, rc := run(old); rc != 0 || out != "FALLBACK" {
		t.Errorf("a binary without the verb: out=%q rc=%d, want the fallback", out, rc)
	}

	// The guard refused the binary: no fallback either.
	bin := filepath.Join(dir, "hauntty")
	if err := os.Chmod(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(leaseScript("0a1b2c3d"), "while echo; do sleep 20; done", "echo FALLBACK", 1)
	if out, _, rc := runAsLoginShell(t, dir, guardedSh(bin, script)); rc != 126 || strings.Contains(out, "FALLBACK") {
		t.Errorf("a refused binary: out=%q rc=%d, want 126 and no fallback", out, rc)
	}
}
