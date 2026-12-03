package daemon

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// startRefused runs Start on a fresh daemon that is expected to refuse, and
// returns its error and what it printed on stdout. A Start that begins to
// serve instead is shut down and reported.
func startRefused(t *testing.T) (d *Daemon, stdout string, err error) {
	t.Helper()
	d = New(testenv.ShortDir(t))
	d.OrphanGrace = 0
	d.exitFn = func() {}

	r, w, perr := os.Pipe()
	if perr != nil {
		t.Fatal(perr)
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan error, 1)
	go func() { done <- d.Start() }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		d.Shutdown()
		err = <-done
		t.Error("Start went on to serve; it had to refuse")
	}
	os.Stdout = saved
	w.Close()
	out, _ := io.ReadAll(r)
	r.Close()
	return d, string(out), err
}

// assertNotServing checks everything "did not start" has to mean: nothing
// answers on the socket, neither the socket nor its well-known name is left
// behind, the session's shell is gone, and the lines connect waits for
// (HAUNTTY_SID=…) were never printed, so no client is told a daemon runs.
func assertNotServing(t *testing.T, d *Daemon, stdout string) {
	t.Helper()
	sid := d.primarySID
	if sid == "" {
		t.Fatal("no session was created: the failure under test comes after that")
	}
	sock := filepath.Join(d.BaseDir, sid, "hauntty.sock")
	if c, err := net.DialTimeout("unix", sock, time.Second); err == nil {
		c.Close()
		t.Errorf("the daemon accepts connections on %s", sock)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket file is still there (lstat: %v)", err)
	}
	if _, err := os.Lstat(protocol.SocketPath(sid)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the well-known name %s exists (lstat: %v)", protocol.SocketPath(sid), err)
	}
	if sess, ok := d.controller.GetSession(sid); ok && sess.IsAlive() {
		t.Error("the session's shell is still running")
	}
	if strings.Contains(stdout, "HAUNTTY_") {
		t.Errorf("a daemon that does not serve announced itself:\n%s", stdout)
	}
}

// Anyone who can connect to the socket runs commands as the daemon's
// account. If the socket cannot be restricted to its owner the daemon must
// not serve on it: a dropped error here is a daemon serving on a socket with
// whatever mode the umask gave it.
func TestDaemonDoesNotServeOnASocketItCouldNotRestrict(t *testing.T) {
	saved := restrictSocket
	t.Cleanup(func() { restrictSocket = saved })
	var asked string
	restrictSocket = func(path string) error {
		asked = path
		return errors.New("operation not permitted")
	}

	d, stdout, err := startRefused(t)
	if err == nil || !strings.Contains(err.Error(), "restrict socket") || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("Start returned %v, want the chmod failure", err)
	}
	if want := filepath.Join(d.BaseDir, d.primarySID, "hauntty.sock"); asked != want {
		t.Errorf("restricted %q, the socket is %q", asked, want)
	}
	assertNotServing(t, d, stdout)
}

// The well-known link is the only name a client knows the socket by. A
// daemon that could not create it must not print HAUNTTY_SOCK=<that name>
// and serve where nobody can find it.
func TestDaemonDoesNotAnnounceASocketItCouldNotPublish(t *testing.T) {
	saved := publishSocket
	t.Cleanup(func() { publishSocket = saved })
	publishSocket = func(target, link string) error { return errors.New("file exists") }

	d, stdout, err := startRefused(t)
	if err == nil || !strings.Contains(err.Error(), "publish socket") || !strings.Contains(err.Error(), protocol.SocketPath(d.primarySID)) {
		t.Fatalf("Start returned %v, want the symlink failure naming the link", err)
	}
	assertNotServing(t, d, stdout)
}

// The two steps as they really run: the socket a serving daemon listens on
// is its owner's alone whatever the umask, and the well-known name leads to
// it.
func TestServingDaemonSocketIsOwnerOnlyAndPublished(t *testing.T) {
	d := New(testenv.ShortDir(t))
	d.OrphanGrace = 0
	d.exitFn = func() {}
	done := make(chan error, 1)
	go func() { done <- d.Start() }()
	t.Cleanup(func() {
		d.Shutdown()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Start did not return after Shutdown")
		}
	})

	var link string
	deadline := time.Now().Add(30 * time.Second)
	for {
		if links, _ := filepath.Glob(filepath.Join(protocol.SocketDir, "hauntty-*.sock")); len(links) > 0 {
			for _, l := range links {
				if target, err := os.Readlink(l); err == nil && strings.HasPrefix(target, d.BaseDir+string(filepath.Separator)) {
					link = l
				}
			}
		}
		if link != "" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Start returned before serving: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon never published its socket")
		}
		time.Sleep(20 * time.Millisecond)
	}
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0o600 {
		t.Errorf("the socket's mode is %v, want a socket with 0600", st.Mode())
	}
	c, err := protocol.DialDaemonTimeout(link, 2*time.Second)
	if err != nil {
		t.Fatalf("dial through the well-known name: %v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if resp, err := protocol.SendRequest(c, &protocol.Request{Op: protocol.OpList}); err != nil || resp.Op != protocol.OpSessions {
		t.Fatalf("list through the well-known name: %+v, %v", resp, err)
	}
}
