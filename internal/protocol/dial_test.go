package protocol

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/sch0tten/hauntty/internal/testenv"
)

func listen(t *testing.T, path string) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
}

func TestDialDaemonChecksWhatItDials(t *testing.T) {
	dir := testenv.ShortDir(t)

	sock := filepath.Join(dir, "own.sock")
	listen(t, sock)
	if c, err := DialDaemon(sock); err != nil {
		t.Errorf("own socket refused: %v", err)
	} else {
		c.Close()
	}

	// The daemon publishes its socket as a symlink.
	link := filepath.Join(dir, "link.sock")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	if c, err := DialDaemonTimeout(link, 0); err != nil {
		t.Errorf("own symlink to own socket refused: %v", err)
	} else {
		c.Close()
	}

	// Something that is not a socket is never dialed.
	file := filepath.Join(dir, "file.sock")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DialDaemon(file); !errors.Is(err, ErrForeignSocket) {
		t.Errorf("regular file: err = %v, want ErrForeignSocket", err)
	}
	fileLink := filepath.Join(dir, "filelink.sock")
	if err := os.Symlink(file, fileLink); err != nil {
		t.Fatal(err)
	}
	if _, err := DialDaemon(fileLink); !errors.Is(err, ErrForeignSocket) {
		t.Errorf("symlink to a regular file: err = %v, want ErrForeignSocket", err)
	}

	// A missing path and a dangling symlink are the dial's to report.
	if _, err := DialDaemon(filepath.Join(dir, "missing.sock")); err == nil || errors.Is(err, ErrForeignSocket) {
		t.Errorf("missing path: err = %v, want the dial error", err)
	}
	dangling := filepath.Join(dir, "dangling.sock")
	if err := os.Symlink(filepath.Join(dir, "gone.sock"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := DialDaemon(dangling); err == nil || errors.Is(err, ErrForeignSocket) {
		t.Errorf("dangling symlink: err = %v, want the dial error", err)
	}
}

// A name owned by another account is refused. Root owns /var/run/... style
// sockets on every supported system; the test uses the first one it finds
// and is skipped when run as root or when none exists.
func TestDialDaemonRefusesAnotherUsersSocket(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: every socket here is root's own")
	}
	var foreign string
	for _, pat := range []string{"/var/run/*.sock", "/var/run/*/*.sock", "/run/*.sock", "/run/*/*.sock", "/var/run/*", "/run/*/*"} {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			fi, err := os.Lstat(m)
			if err != nil || fi.Mode()&os.ModeSocket == 0 {
				continue
			}
			if uid, ok := ownerOf(fi); ok && uid != uint32(os.Geteuid()) {
				foreign = m
				break
			}
		}
		if foreign != "" {
			break
		}
	}
	if foreign == "" {
		t.Skip("no socket owned by another account found on this system")
	}
	if _, err := DialDaemon(foreign); !errors.Is(err, ErrForeignSocket) {
		t.Errorf("DialDaemon(%s) = %v, want ErrForeignSocket", foreign, err)
	}

	// A symlink of ours that leads to someone else's socket is refused too.
	link := filepath.Join(testenv.ShortDir(t), "l.sock")
	if err := os.Symlink(foreign, link); err != nil {
		t.Fatal(err)
	}
	if _, err := DialDaemon(link); !errors.Is(err, ErrForeignSocket) {
		t.Errorf("own symlink to %s: err = %v, want ErrForeignSocket", foreign, err)
	}
}

// The question put to the kernel is answered with the account that listens:
// for a socket this test listens on, its own.
func TestPeerUIDIsTheListenersAccount(t *testing.T) {
	sock := filepath.Join(testenv.ShortDir(t), "own.sock")
	listen(t, sock)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	uid, err := peerUID(c.(*net.UnixConn))
	if err != nil {
		t.Fatalf("peerUID: %v", err)
	}
	if want := uint32(os.Geteuid()); uid != want {
		t.Errorf("peerUID = %d, want %d", uid, want)
	}
}

// The name check cannot cover a name that is created between it and the
// connect. Whatever passed it, a connection whose other end belongs to
// another account is closed before the caller gets it, so nothing is sent.
func TestDialRefusesAPeerOfAnotherAccount(t *testing.T) {
	sock := filepath.Join(testenv.ShortDir(t), "raced.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -1
			return
		}
		defer c.Close()
		n, _ := c.Read(make([]byte, 64)) // returns 0 at the client's close
		got <- n
	}()

	me := uint32(os.Geteuid())
	other := func(*net.UnixConn) (uint32, error) { return me + 1, nil }
	conn, err := dialer{uid: me, peerUID: other}.dial(sock, 0)
	if !errors.Is(err, ErrForeignSocket) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("a listener of another account: err = %v, want ErrForeignSocket", err)
	}
	if conn != nil {
		t.Error("a refused dial returned a connection")
	}
	if n := <-got; n != 0 {
		t.Errorf("the foreign listener read %d bytes, want the connection closed with none", n)
	}

	// The same listener, asked about truthfully, is this account's own.
	listen(t, sock+".2")
	if c, err := (dialer{uid: me, peerUID: peerUID}).dial(sock+".2", 0); err != nil {
		t.Errorf("own listener refused: %v", err)
	} else {
		c.Close()
	}
}

// A peer whose account cannot be read is not given the benefit of the doubt.
func TestDialRefusesAPeerItCannotIdentify(t *testing.T) {
	sock := filepath.Join(testenv.ShortDir(t), "own.sock")
	listen(t, sock)
	unknown := func(*net.UnixConn) (uint32, error) { return 0, errors.New("no answer") }
	conn, err := dialer{uid: uint32(os.Geteuid()), peerUID: unknown}.dial(sock, 0)
	if !errors.Is(err, ErrForeignSocket) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("err = %v, want ErrForeignSocket", err)
	}
}
