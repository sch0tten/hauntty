package cli

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The lease holder is the remote command of connect's ssh forwarder
// (ADR-0004): it holds one connection to the daemon for as long as the ssh
// link lives. It blocks, takes signals and writes to its own stdout, so the
// tests run it as a process of its own, against a scripted daemon here.

// TestHelperLeaseHolder is not a test: re-executed by startLeaseHolder, it
// is `hauntty lease <sid>`.
func TestHelperLeaseHolder(t *testing.T) {
	sid := os.Getenv("HAUNTTY_TEST_LEASE_SID")
	if sid == "" {
		t.Skip("helper process for the lease holder tests")
	}
	// A test that waits on the holder's own intervals shortens them here,
	// in the holder process, instead of waiting out the real ones.
	for env, v := range map[string]*time.Duration{"HAUNTTY_TEST_LEASE_HEARTBEAT": &leaseHeartbeat, "HAUNTTY_TEST_LEASE_DIAL": &leaseDialWindow} {
		if d, err := time.ParseDuration(os.Getenv(env)); err == nil {
			*v = d
		}
	}
	if err := holdLease(sid); err != nil {
		fmt.Fprintln(os.Stderr, "ERR", err)
		os.Exit(3)
	}
	os.Exit(0)
}

// leaseHolder is a running `hauntty lease <sid>`.
type leaseHolder struct {
	cmd    *exec.Cmd
	stdout *os.File // the read end of its stdout: what sshd holds
	exited chan struct{}
	mu     sync.Mutex
	stderr bytes.Buffer
	err    error
}

func startLeaseHolder(t *testing.T, sid string, env ...string) *leaseHolder {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	h := &leaseHolder{stdout: r, exited: make(chan struct{})}
	h.cmd = exec.Command(os.Args[0], "-test.run=^TestHelperLeaseHolder$")
	h.cmd.Env = append(append(os.Environ(), "HAUNTTY_TEST_LEASE_SID="+sid, "SSH_CONNECTION=192.0.2.7 50022 192.0.2.11 22"), env...)
	h.cmd.Stdout = w
	h.cmd.Stderr = lockedWriter{&h.mu, &h.stderr}
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	go func() { h.err = h.cmd.Wait(); close(h.exited) }()
	t.Cleanup(func() {
		_ = h.cmd.Process.Kill()
		<-h.exited
		r.Close()
	})
	return h
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (h *leaseHolder) stderrText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stderr.String()
}

// waitExit reports whether the holder ended within d.
func (h *leaseHolder) waitExit(d time.Duration) bool {
	select {
	case <-h.exited:
		return true
	case <-time.After(d):
		return false
	}
}

// eventually polls cond for up to d.
func eventually(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// The holder asks for a lease, names who holds it, and lives exactly as
// long as the daemon keeps the connection: when the daemon goes away the
// holder returns, which ends the ssh forwarder it is the command of.
//
// This one runs in the test process (it needs no signal and no stdout of
// its own); the handlers holdLease installs are removed afterwards.
func TestLeaseHolderLivesAsLongAsTheDaemonConnection(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "192.0.2.7 50022 192.0.2.11 22")
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT) })
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpLease {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpOK})
		return true // and the connection stays open: that is the lease
	})
	returned := make(chan error, 1)
	go func() { returned <- holdLease(d.SID) }()
	if !eventually(10*time.Second, func() bool { return len(d.requests(protocol.OpLease)) == 1 }) {
		t.Fatal("no lease request reached the daemon")
	}
	if label := d.requests(protocol.OpLease)[0].Client; !strings.Contains(label, "@") || !strings.HasSuffix(label, " via 192.0.2.7") {
		t.Errorf("the lease is held as %q, want user@host via the ssh client's address", label)
	}
	select {
	case err := <-returned:
		t.Fatalf("the holder returned while the daemon still held its connection: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	d.stop() // the daemon goes away
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("the holder ended with %v, want a clean return", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the holder outlived the daemon: its ssh forwarder would keep forwarding to nothing")
	}
}

// A daemon that predates leases answers "unknown op". The forward is still
// wanted, so the holder stays, says once that it holds no lease, and ends
// when it is signalled.
func TestLeaseHolderDegradesAgainstADaemonWithoutLeases(t *testing.T) {
	t.Parallel()
	d := startScriptedDaemon(t, nil)
	h := startLeaseHolder(t, d.SID)
	want := "lease: daemon declined (unknown op: lease); holding the forward without a lease"
	if !eventually(10*time.Second, func() bool { return strings.Contains(h.stderrText(), want) }) {
		t.Fatalf("stderr = %q, want %q", h.stderrText(), want)
	}
	if h.waitExit(500 * time.Millisecond) {
		t.Fatalf("the holder gave up the forward of a daemon that has no leases: %v", h.err)
	}
	d.stop() // it holds no connection, so the daemon going away is not its signal
	if h.waitExit(300 * time.Millisecond) {
		t.Errorf("a holder without a lease ended with the daemon: %v", h.err)
	}
	if err := h.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !h.waitExit(10 * time.Second) {
		t.Fatal("the holder ignored SIGTERM")
	}
	if h.err != nil {
		t.Errorf("after SIGTERM the holder ended with %v, want a clean exit", h.err)
	}
}

// With no daemon at the socket the holder exits non-zero. That ends the ssh
// forwarder, so connect's round trip fails instead of leaving a forward to
// nothing.
func TestLeaseHolderFailsWhenThereIsNoDaemon(t *testing.T) {
	t.Parallel()
	sid := testSID(t)
	h := startLeaseHolder(t, sid, "HAUNTTY_TEST_LEASE_DIAL=1s")
	if !h.waitExit(30 * time.Second) {
		t.Fatal("the holder is still waiting for a daemon that is not there")
	}
	if h.err == nil || !strings.Contains(h.stderrText(), "lease: no daemon of this account for "+sid) || !strings.Contains(h.stderrText(), protocol.SocketPath(sid)) {
		t.Errorf("exit = %v, stderr = %q", h.err, h.stderrText())
	}
}

// The heartbeat is what turns a dead ssh link into a dropped lease: once
// sshd has closed the channel, the next write to stdout fails and the
// holder ends, although the daemon is alive and nobody signalled it.
func TestLeaseHolderEndsWhenItsStdoutIsGone(t *testing.T) {
	t.Parallel()
	const heartbeat = 2 * time.Second // the holder's, shortened from 20 s
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpLease {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpOK})
		return true
	})
	h := startLeaseHolder(t, d.SID, "HAUNTTY_TEST_LEASE_HEARTBEAT="+heartbeat.String())
	if !eventually(10*time.Second, func() bool { return len(d.requests(protocol.OpLease)) == 1 }) {
		t.Fatalf("no lease request; stderr: %s", h.stderrText())
	}
	// The holder starts its heartbeat once the daemon has the request, so
	// its first write, the earliest moment it can notice, comes a heartbeat
	// after that: never sooner than half of one after this line, which
	// runs at most one poll (20 ms) after the request arrived.
	leased := time.Now()
	h.stdout.Close() // sshd closed the channel
	if !h.waitExit(heartbeat + 15*time.Second) {
		t.Fatal("the holder kept the lease of a link whose other end is gone")
	}
	if lived := time.Since(leased); lived < heartbeat/2 {
		t.Fatalf("the holder ended %v after the lease, before its first heartbeat (%v): %v", lived, heartbeat, h.err)
	}
}
