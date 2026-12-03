package cli

import (
	"net"
	"os"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// scriptedDaemon listens on a session's well-known socket and answers what the
// test tells it to: the far end of a forward, as a host the operator does
// not control would be. Every request it reads is recorded.
type scriptedDaemon struct {
	SID  string
	Sock string

	// handle answers one request on c. Returning false leaves the request to
	// the default: `list` is answered with Sessions, anything else with an
	// "unknown op" error, which is what a daemon that predates the op says.
	handle func(req *protocol.Request, c *scriptedConn) bool
	// Sessions is what `list` reports; nil means one primary session that
	// carries the daemon's SID.
	Sessions []protocol.SessionInfo
	// Version is the daemon_version of the `list` answer.
	Version string
	// Unbound marks a daemon the operator created nothing through: runCLI
	// then leaves the client's record without its sessions, as it is for a
	// daemon that merely reports them.
	Unbound bool

	ln    net.Listener
	mu    sync.Mutex
	reqs  []protocol.Request
	conns []net.Conn
}

// scriptedConn is one client connection as the fake daemon sees it.
type scriptedConn struct {
	net.Conn
	enc *protocol.Encoder
}

// send writes one well-formed frame.
func (c *scriptedConn) send(resp *protocol.Response) { _ = c.enc.Encode(resp) }

// raw writes bytes as they are: a frame no real daemon would produce.
func (c *scriptedConn) raw(s string) { _, _ = c.Write([]byte(s)) }

// startScriptedDaemon serves handle at the well-known socket of a new session
// ID, inside the test run's private socket directory.
func startScriptedDaemon(t *testing.T, handle func(req *protocol.Request, c *scriptedConn) bool) *scriptedDaemon {
	t.Helper()
	sid := testSID(t)
	d := &scriptedDaemon{SID: sid, Sock: protocol.SocketPath(sid), handle: handle}
	ln, err := net.Listen("unix", d.Sock)
	if err != nil {
		t.Fatal(err)
	}
	d.ln = ln
	scripted.Lock()
	scripted.live = append(scripted.live, d)
	scripted.Unlock()
	t.Cleanup(d.stop)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			d.conns = append(d.conns, conn)
			d.mu.Unlock()
			go d.serve(conn)
		}
	}()
	return d
}

func (d *scriptedDaemon) serve(conn net.Conn) {
	defer conn.Close()
	dec := protocol.NewDecoder(conn)
	c := &scriptedConn{Conn: conn, enc: protocol.NewEncoder(conn)}
	for {
		var req protocol.Request
		if err := dec.Decode(&req); err != nil {
			return
		}
		d.mu.Lock()
		d.reqs = append(d.reqs, req)
		handle := d.handle
		d.mu.Unlock()
		if handle != nil && handle(&req, c) {
			continue
		}
		if req.Op == protocol.OpList {
			c.send(d.listResponse())
			continue
		}
		c.send(&protocol.Response{Op: protocol.OpError, Error: "unknown op: " + req.Op})
	}
}

// listResponse is the daemon's `list` answer.
func (d *scriptedDaemon) listResponse() *protocol.Response {
	d.mu.Lock()
	defer d.mu.Unlock()
	sessions := d.Sessions
	if sessions == nil {
		sessions = []protocol.SessionInfo{{SID: d.SID, Name: "main", Host: "node01", User: "ops", Primary: true, Alive: true, CWD: "/home/ops"}}
	}
	return &protocol.Response{Op: protocol.OpSessions, Sessions: sessions, DaemonVersion: d.Version}
}

// stop closes the listener and every connection, and removes the socket.
func (d *scriptedDaemon) stop() {
	scripted.Lock()
	for i, x := range scripted.live {
		if x == d {
			scripted.live = append(scripted.live[:i], scripted.live[i+1:]...)
			break
		}
	}
	scripted.Unlock()
	d.ln.Close()
	d.mu.Lock()
	for _, c := range d.conns {
		c.Close()
	}
	d.mu.Unlock()
	os.Remove(d.Sock)
}

// requests returns the requests of one op, in the order they arrived.
func (d *scriptedDaemon) requests(op string) []protocol.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []protocol.Request
	for _, r := range d.reqs {
		if r.Op == op {
			out = append(out, r)
		}
	}
	return out
}

// scripted holds the scripted daemons that are serving right now.
var scripted struct {
	sync.Mutex
	live []*scriptedDaemon
}

// bindScriptedDaemons writes into the client's record what an operator who
// had created every session of every scripted daemon would have there: each
// session's ID and name bound to that daemon's socket, and the target
// `connect <user>@<host>` would have recorded for the host the daemon
// reports. A ref resolves only through the record (bindings.go), so
// without this a command line could address a scripted daemon by its socket
// ID alone. runCLI calls it before every command line. A daemon marked
// Unbound is left out: it only reports its sessions.
func bindScriptedDaemons(t *testing.T) {
	t.Helper()
	scripted.Lock()
	live := append([]*scriptedDaemon(nil), scripted.live...)
	scripted.Unlock()
	for _, d := range live {
		if d.Unbound {
			continue
		}
		sessions := d.listResponse().Sessions
		err := updateState(func(st *clientState) bool {
			e := st.daemon(d.SID)
			for _, s := range sessions {
				if s.Primary && plainTargetWord(s.Host) && plainTargetWord(s.User) && e.Target == "" {
					e.Target = s.User + "@" + s.Host
				}
			}
			for _, s := range sessions {
				if st.bindSID(d.SID, s.SID) == nil {
					st.bindName(d.SID, s.Name, namedByOperator)
				}
			}
			return true
		})
		if err != nil {
			t.Fatalf("bind scripted daemon %s: %v", d.SID, err)
		}
	}
}

// plainTargetWord says whether a reported host or user could have been
// typed as part of an ssh target. A hostile test daemon reports anything;
// bindScriptedDaemons records no target for it.
func plainTargetWord(w string) bool {
	if w == "" {
		return false
	}
	for _, c := range w {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
