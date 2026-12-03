package daemon

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

func newTestDaemon(t *testing.T, grace time.Duration) (*Daemon, *int) {
	t.Helper()
	d := New(t.TempDir())
	d.OrphanGrace = grace
	exits := 0
	d.exitFn = func() { exits++ }
	return d, &exits
}

func addFake(d *Daemon, sid string, primary bool) {
	d.controller.AddSession(&Session{SID: sid, Created: time.Now()})
	if primary {
		d.primarySID = sid
		d.controller.PrimarySID = sid
	}
}

// With no lease ever held, sessions are reaped once the grace has elapsed
// since start — not before — and the daemon exits when none is left.
func TestReapAfterGrace(t *testing.T) {
	d, exits := newTestDaemon(t, time.Minute)
	t0 := time.Now()
	d.leasesInit(t0)
	addFake(d, "aaaaaaaa", true)
	addFake(d, "bbbbbbbb", false)

	if d.reapTick(t0.Add(30 * time.Second)); d.controller.SessionCount() != 2 {
		t.Fatalf("reaped before grace elapsed")
	}
	if exited := d.reapTick(t0.Add(61 * time.Second)); !exited {
		t.Fatalf("expected exit after reaping everything")
	}
	if d.controller.SessionCount() != 0 || *exits != 1 {
		t.Fatalf("sessions=%d exits=%d, want 0/1", d.controller.SessionCount(), *exits)
	}
}

// A held lease stops the clock entirely; dropping it starts a fresh grace.
func TestLeaseHoldsAndDropRestartsGrace(t *testing.T) {
	d, exits := newTestDaemon(t, time.Minute)
	t0 := time.Now()
	d.leasesInit(t0)
	addFake(d, "aaaaaaaa", true)

	c1, c2 := net.Pipe()
	defer c2.Close()
	d.addLease(c1, "test")
	if d.reapTick(t0.Add(time.Hour)); d.controller.SessionCount() != 1 {
		t.Fatalf("reaped while a lease was held")
	}
	held, idle := d.leaseState()
	if held != 1 || !idle.IsZero() {
		t.Fatalf("leaseState = %d, %v; want 1, zero", held, idle)
	}

	d.dropLease(c1) // orphanedSince = now
	drop := time.Now()
	if d.reapTick(drop.Add(30 * time.Second)); d.controller.SessionCount() != 1 {
		t.Fatalf("reaped before a full grace after the drop")
	}
	if !d.reapTick(drop.Add(61*time.Second)) || *exits != 1 {
		t.Fatalf("expected reap + exit one grace after the drop")
	}
}

// Client activity without a lease (older client, connect --sid to an older
// daemon) keeps the daemon alive just the same.
func TestActivityResetsGrace(t *testing.T) {
	d, _ := newTestDaemon(t, time.Minute)
	t0 := time.Now()
	d.leasesInit(t0)
	addFake(d, "aaaaaaaa", true)

	time.Sleep(10 * time.Millisecond)
	d.touch()
	touched := time.Now()
	if d.reapTick(touched.Add(59 * time.Second)); d.controller.SessionCount() != 1 {
		t.Fatalf("reaped within the grace after client activity")
	}
	if !d.reapTick(touched.Add(61 * time.Second)) {
		t.Fatalf("expected reap one grace after the last activity")
	}
}

// A session with a foreground command still being monitored is left for a
// later tick; the daemon only exits once every session is gone.
func TestRunningCommandDefersReap(t *testing.T) {
	d, exits := newTestDaemon(t, time.Minute)
	t0 := time.Now()
	d.leasesInit(t0)
	addFake(d, "aaaaaaaa", true)
	addFake(d, "bbbbbbbb", false)
	d.controller.mu.Lock()
	d.controller.commands[commandKey{sid: "bbbbbbbb", seq: 1}] = &commandHandle{Seq: 1, Cancel: func() {}}
	d.controller.mu.Unlock()

	if exited := d.reapTick(t0.Add(2 * time.Minute)); exited || *exits != 0 {
		t.Fatalf("exited while a command was still running")
	}
	if _, ok := d.controller.GetSession("bbbbbbbb"); !ok {
		t.Fatalf("running session was reaped")
	}
	if _, ok := d.controller.GetSession("aaaaaaaa"); ok {
		t.Fatalf("idle primary should have been reaped")
	}

	d.controller.mu.Lock()
	delete(d.controller.commands, commandKey{sid: "bbbbbbbb", seq: 1})
	d.controller.mu.Unlock()
	if !d.reapTick(t0.Add(3*time.Minute)) || *exits != 1 {
		t.Fatalf("expected reap + exit once the command ended")
	}
}

// Grace 0 = the pre-ADR-0004 behaviour: nothing is ever reaped.
func TestGraceZeroDisables(t *testing.T) {
	d, exits := newTestDaemon(t, 0)
	d.leasesInit(time.Now())
	addFake(d, "aaaaaaaa", true)
	if d.reapTick(time.Now().Add(240 * time.Hour)); d.controller.SessionCount() != 1 || *exits != 0 {
		t.Fatalf("reaped with grace disabled")
	}
}

// Shutdown must remove the daemon's socket and its well-known link before the
// listener close lets the process exit. A removal after the close races the
// exit and loses, which leaves a dangling symlink at every daemon stop.
func TestShutdownRemovesSocketAndSymlink(t *testing.T) {
	base := testenv.ShortDir(t)
	d := New(base)
	d.primarySID = "e2e0cafe"
	dir := filepath.Join(base, d.primarySID)
	os.MkdirAll(dir, 0750)
	sockPath := filepath.Join(dir, "hauntty.sock")
	ln, lerr := net.Listen("unix", sockPath)
	if lerr != nil {
		t.Fatal(lerr)
	}
	d.listener = ln
	link := protocol.SocketPath(d.primarySID)
	os.Remove(link)
	if err := os.Symlink(sockPath, link); err != nil {
		t.Skipf("cannot create %s: %v", link, err)
	}
	defer os.Remove(link)

	d.Shutdown()
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("symlink %s still present after Shutdown (err=%v)", link, err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket %s still present after Shutdown (err=%v)", sockPath, err)
	}
	d.Shutdown() // idempotent
}
