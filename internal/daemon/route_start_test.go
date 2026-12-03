package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The socket a daemon serves on is reachable by its account only, and so are
// the directories its records live in, also when the base directory existed
// before with a wider mode. The published name is a link to that socket.
func TestRouteSocketAndStateAreOwnerOnly(t *testing.T) {
	var base string
	h := routeStartWith(t, 0, func(d *Daemon) {
		base = d.BaseDir
		if err := os.Chmod(base, 0o755); err != nil {
			t.Fatal(err)
		}
	})
	for path, want := range map[string]os.FileMode{
		h.sock:               0o600,
		base:                 0o700,
		filepath.Dir(h.sock): 0o700,
	} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s has mode %04o, want %04o", path, got, want)
		}
	}
	if st, err := os.Stat(h.sock); err != nil || st.Mode()&os.ModeSocket == 0 {
		t.Errorf("%s is not a socket (%v)", h.sock, err)
	}
	target, err := os.Readlink(h.link)
	if err != nil || target != h.sock {
		t.Errorf("the published name leads to %q (%v), want %s", target, err, h.sock)
	}
	if h.link != protocol.SocketPath(h.primary) {
		t.Errorf("the published name is %s, want %s", h.link, protocol.SocketPath(h.primary))
	}
}

// A primary name that is not usable stops the start with an error that says
// which flag, and the shell that was already started for it does not outlive
// the refusal.
func TestStartRefusesAnUnusablePrimaryName(t *testing.T) {
	for _, name := range []string{"Bad Name", "deadbeef", "9lives", strings.Repeat("n", 33)} {
		base := t.TempDir()
		d := New(base)
		d.PrimaryName = name
		d.OrphanGrace = 0
		d.exitFn = func() {}
		err := d.Start()
		if err == nil {
			d.Shutdown()
			t.Fatalf("Start accepted the primary name %q", name)
		}
		if !strings.Contains(err.Error(), "--name") {
			t.Errorf("name %q: error %q does not name the flag", name, err)
		}
		socks, _ := filepath.Glob(filepath.Join(base, "*", "hauntty.sock"))
		if len(socks) != 0 {
			t.Errorf("name %q: a socket was created: %v", name, socks)
		}
		pids, _ := filepath.Glob(filepath.Join(base, "*", "hauntty.pid"))
		if len(pids) != 1 {
			t.Fatalf("name %q: %d pid files under %s, want the one of the refused session", name, len(pids), base)
		}
		for _, p := range pids {
			raw, _ := os.ReadFile(p)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid <= 0 {
				t.Fatalf("name %q: %s holds %q, not a pid", name, p, raw)
			}
			deadline := time.Now().Add(5 * time.Second)
			for pid > 0 && pidAlive(pid) {
				if time.Now().After(deadline) {
					t.Fatalf("name %q: the refused daemon left its shell (pid %d) running", name, pid)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
}

// A base directory that an earlier version left readable by the group is
// restricted when it is used again, not only when it is created.
func TestEnsureStateDirRestrictsAnExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("an existing 0755 directory is now %v (%v), want 0700", st.Mode().Perm(), err)
	}
	fresh := filepath.Join(dir, "a", "b")
	if err := EnsureStateDir(fresh); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(fresh); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("a new directory is %v (%v), want 0700", st.Mode().Perm(), err)
	}
	// Something that is not a directory is an error, not a silent success.
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(filepath.Join(file, "sub")); err == nil {
		t.Error("EnsureStateDir below a regular file succeeded")
	}
}
