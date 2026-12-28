package daemon

import (
	"log"
	"net"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Leases tie a daemon's sessions to the client transport that reaches them
// (ADR-0004). Nothing else does: every request is its own short unix-socket
// connection, so without a lease the daemon never learns that the ssh tunnel
// died, and sessions that nobody can reach any more stay alive and count
// against the session limit until the host reboots.
//
// The forwarder holds the lease: `hauntty connect` starts ssh with
// `hauntty lease <sid>` as its remote command, that process opens ONE
// connection to this daemon and keeps it open. When the TCP link dies, sshd
// closes the process's stdout, its heartbeat write fails, it exits, the
// connection drops, and the daemon is orphaned. OrphanGrace later — unless a
// client comes back or a session is still being driven — every session is
// reaped and the daemon exits.

// DefaultOrphanGrace is how long a daemon keeps sessions after its last lease
// dropped (and its last client activity). Long enough to survive a client
// restart or a tunnel re-establish, short enough that a dead link does not
// leave shells behind.
const DefaultOrphanGrace = 5 * time.Minute

// defaultReaperTick is how often the orphan state is evaluated
// (Daemon.reaperTick).
const defaultReaperTick = 5 * time.Second

type leaseRegistry struct {
	mu            sync.Mutex
	holders       map[net.Conn]string
	orphanedSince time.Time       // zero while at least one lease is held
	lastActivity  time.Time       // last request from any client that counts as activity (serve.go, route)
	deferred      map[string]bool // sessions whose reap was deferred (logged once)
	// changes counts every lease taken or dropped and every activity. The
	// reaper compares it before and after it takes the admission lock: a
	// different count means a client came back after the reap was decided.
	changes uint64
}

// leasesInit empties the lease registry and starts the orphan clock at now.
// Start calls it once the socket is published and before the first connection
// is accepted, so no lease or activity can be lost to it; New calls it so that
// a daemon that is never started has a registry too.
func (d *Daemon) leasesInit(now time.Time) {
	d.leases.mu.Lock()
	defer d.leases.mu.Unlock()
	d.leases.holders = map[net.Conn]string{}
	d.leases.deferred = map[string]bool{}
	// A daemon starts orphaned: connect attaches the lease right after start,
	// and a bootstrap that never gets that far must not leave a daemon behind.
	d.leases.orphanedSince = now
	d.leases.lastActivity = now
}

func (d *Daemon) addLease(conn net.Conn, client string) int {
	d.leases.mu.Lock()
	defer d.leases.mu.Unlock()
	d.leases.holders[conn] = client
	d.leases.changes++
	if !d.leases.orphanedSince.IsZero() {
		log.Printf("lease: held by %q (%d lease(s)); daemon no longer orphaned", client, len(d.leases.holders))
	} else {
		log.Printf("lease: held by %q (%d lease(s))", client, len(d.leases.holders))
	}
	d.leases.orphanedSince = time.Time{}
	return len(d.leases.holders)
}

func (d *Daemon) dropLease(conn net.Conn) {
	d.leases.mu.Lock()
	defer d.leases.mu.Unlock()
	client := d.leases.holders[conn]
	delete(d.leases.holders, conn)
	d.leases.changes++
	if len(d.leases.holders) == 0 {
		d.leases.orphanedSince = time.Now()
		log.Printf("lease: dropped by %q — no client lease held; sessions will be reaped after %s of inactivity unless a client reconnects", client, d.OrphanGrace)
		return
	}
	log.Printf("lease: dropped by %q (%d lease(s) remain)", client, len(d.leases.holders))
}

// touch records a request that counts as activity. Activity from a client whose
// forwarder holds no lease (an older client, or `connect --sid` against a
// daemon that predates leases) still keeps the daemon alive this way.
func (d *Daemon) touch() {
	d.leases.mu.Lock()
	d.leases.lastActivity = time.Now()
	d.leases.changes++
	d.leases.mu.Unlock()
}

// leaseState reports the lease count and the effective idle start: the later
// of "last lease dropped" and "last client activity". Zero when leased.
func (d *Daemon) leaseState() (held int, idleSince time.Time) {
	held, idleSince, _ = d.leaseSnapshot()
	return held, idleSince
}

// leaseSnapshot is leaseState with the change count it was read at.
func (d *Daemon) leaseSnapshot() (held int, idleSince time.Time, changes uint64) {
	d.leases.mu.Lock()
	defer d.leases.mu.Unlock()
	changes = d.leases.changes
	held = len(d.leases.holders)
	if held > 0 || d.leases.orphanedSince.IsZero() {
		return held, time.Time{}, changes
	}
	idleSince = d.leases.orphanedSince
	if d.leases.lastActivity.After(idleSince) {
		idleSince = d.leases.lastActivity
	}
	return held, idleSince, changes
}

// handleLease registers the connection as a lease holder, acknowledges once,
// then holds the lease until the peer closes. The connection is finished
// after that.
func (d *Daemon) handleLease(p *peer, req *protocol.Request) (more bool) {
	client := req.Client
	if client == "" {
		client = "unknown client"
	}
	n := d.addLease(p.conn, client)
	p.enc.Encode(&protocol.Response{Op: protocol.OpOK, Leases: n, OrphanGraceS: int(d.OrphanGrace / time.Second)})
	p.untilGone()
	d.dropLease(p.conn)
	return false
}

// reaperLoop evaluates the orphan state every reaperTick. Started only when
// OrphanGrace > 0.
func (d *Daemon) reaperLoop() {
	t := time.NewTicker(d.reaperTick)
	defer t.Stop()
	for now := range t.C {
		if exited := d.reapTick(now); exited {
			return
		}
	}
}

// reapTick is one evaluation, separated from the loop so tests can drive it
// with a clock. It reaps when the daemon has had no lease and no client
// activity for OrphanGrace. A session still running a foreground command is
// left for a later tick (the command is bounded by its own -t deadline), so a
// build that outlives a dropped tunnel finishes before its shell goes. When
// the last session is gone the daemon exits through exitFn.
//
// The decision is made on a snapshot, without a lock, because nearly every
// tick decides to do nothing. It is carried out under the admission lock
// that every request takes to count as activity and to resolve its session
// (serve.go, admit), and only if no lease, drop or activity was recorded
// since the snapshot: a request that arrived in between calls the reap off,
// and one that arrives later waits and then finds its session gone.
func (d *Daemon) reapTick(now time.Time) (exited bool) {
	if d.OrphanGrace <= 0 {
		return false
	}
	held, idleSince, seen := d.leaseSnapshot()
	if held > 0 || idleSince.IsZero() || now.Sub(idleSince) < d.OrphanGrace {
		return false
	}
	if d.reapDecided != nil {
		d.reapDecided()
	}

	d.admission.Lock()
	if _, _, changes := d.leaseSnapshot(); changes != seen {
		d.admission.Unlock()
		return false
	}
	var reaped []*Session
	for _, info := range d.controller.ListSessions() {
		if d.controller.HasRunning(info.SID) {
			d.leases.mu.Lock()
			first := !d.leases.deferred[info.SID]
			d.leases.deferred[info.SID] = true
			d.leases.mu.Unlock()
			if first {
				log.Printf("reaper: session %s (%s) orphaned %s but still running a command — waiting for it", info.SID, info.Name, now.Sub(idleSince).Round(time.Second))
			}
			continue
		}
		if sess, err := d.controller.detachSession(info.SID); err == nil {
			reaped = append(reaped, sess)
		}
	}
	last := d.controller.SessionCount() == 0
	if last {
		// A spawn admitted after this point must not hand out a session of a
		// daemon that is about to stop.
		d.lifecycle.Lock()
		d.stopping = true
		d.lifecycle.Unlock()
	}
	d.admission.Unlock()

	for _, sess := range reaped {
		if err := sess.Kill(); err != nil {
			log.Printf("reaper: session %s (%s): %v", sess.SID, sess.Name, err)
		}
		log.Printf("reaper: reaped session %s (%s): no client lease and no activity for %s", sess.SID, sess.Name, now.Sub(idleSince).Round(time.Second))
	}
	if last {
		log.Printf("reaper: no sessions left; daemon exiting")
		d.exitFn()
		return true
	}
	return false
}
