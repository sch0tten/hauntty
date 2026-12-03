package cli

import (
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The lease holder runs on the daemon's host and reaches the daemon through
// the daemon's own socket in this account's state directory, the same socket
// connect's forward ends at, without needing the well-known name in /tmp.
// A holder that looked only at the well-known name found nothing here and
// gave up after its retries.
func TestLeaseHolderReachesTheDaemonsOwnSocket(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "192.0.2.7 50022 192.0.2.11 22")
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT) })
	sid := testSID(t)
	sock := protocol.DaemonSocketPath(daemon.DefaultBaseDir(), sid)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(sock)) })
	if _, err := os.Lstat(protocol.SocketPath(sid)); !os.IsNotExist(err) {
		t.Fatalf("the well-known name exists (%v): the test would not show which socket was used", err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	leased := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req protocol.Request
		if err := protocol.NewDecoder(conn).Decode(&req); err != nil {
			return
		}
		leased <- req.Op + " " + req.Client
		_ = protocol.NewEncoder(conn).Encode(&protocol.Response{Op: protocol.OpOK})
		time.Sleep(100 * time.Millisecond) // then the daemon goes away
	}()

	returned := make(chan error, 1)
	go func() { returned <- holdLease(sid) }()
	select {
	case got := <-leased:
		if !strings.HasPrefix(got, protocol.OpLease+" ") || !strings.Contains(got, "via 192.0.2.7") {
			t.Errorf("the daemon was asked %q, want a lease naming the ssh client", got)
		}
	case err := <-returned:
		t.Fatalf("the holder returned before it leased: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the holder did not reach the daemon's own socket within 5s")
	}
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("the holder of a lease the daemon ended returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the holder did not return after the daemon closed the connection")
	}
}

// The forwarder's remote command recognises a build that knows the lease
// verb by the verb's own usage line (sshx.leaseScript greps for it), not by an
// exit status: a build without the verb exits 1, as a refusing holder does.
func TestLeaseHelpCarriesTheUsageLineTheForwarderLooksFor(t *testing.T) {
	stdout, _, err := runCLI(t, "lease", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "hauntty lease ") {
		t.Errorf("lease --help does not contain %q:\n%s", "hauntty lease ", stdout)
	}
	root, _, err := runCLI(t, "--help")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(root, "hauntty lease ") {
		t.Errorf("the root help contains %q, so a build without the verb would be taken for one with it", "hauntty lease ")
	}
}
