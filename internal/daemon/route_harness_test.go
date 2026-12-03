package daemon

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// The routing tests drive a daemon the way a client does: Daemon.Start in
// this process, its real unix socket in the run's private root, and requests
// written to that socket as frames. Nothing is called on the daemon directly
// except to read state the wire does not carry.
//
// A daemon stops by Shutdown, which returns its Start; nothing in the
// package exits the process, so stopping one here (killing its primary
// session included) ends that daemon and not the test binary. That the
// process of a real daemon then exits 0 is tested with a daemon in a helper
// process (route_exit_test.go).

// routeHost is one daemon started for a test.
type routeHost struct {
	d       *Daemon
	sock    string // the daemon's own socket, <base>/<sid>/hauntty.sock
	link    string // its well-known name, protocol.SocketPath(sid)
	primary string // the primary session's SID
	name    string // and its name
}

// routeStart starts a daemon with the given orphan grace and waits until it
// answers. The daemon is shut down, and Start must have returned, before the
// test ends.
func routeStart(t *testing.T, grace time.Duration) *routeHost {
	t.Helper()
	return routeStartWith(t, grace, nil)
}

// routeStartWith is routeStart with a hook that runs on the daemon before it
// starts: the only moment its fields may be set without racing its loops.
func routeStartWith(t *testing.T, grace time.Duration, setup func(*Daemon)) *routeHost {
	t.Helper()
	base := testenv.ShortDir(t)
	d := New(base)
	d.OrphanGrace = grace
	if setup != nil {
		setup(d)
	}

	started := make(chan error, 1)
	go func() { started <- d.Start() }()

	h := &routeHost{d: d}
	deadline := time.Now().Add(30 * time.Second)
	for h.sock == "" {
		select {
		case err := <-started:
			t.Fatalf("the daemon did not start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not publish a socket within 30s")
		}
		socks, _ := filepath.Glob(filepath.Join(base, "*", "hauntty.sock"))
		for _, s := range socks {
			sid := filepath.Base(filepath.Dir(s))
			link := protocol.SocketPath(sid)
			// Through the published name, with the owner check a client makes.
			conn, err := protocol.DialDaemonTimeout(link, time.Second)
			if err != nil {
				continue
			}
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
			conn.Close()
			if err == nil && resp.Op == protocol.OpSessions && len(resp.Sessions) == 1 {
				h.sock, h.link, h.primary, h.name = s, link, sid, resp.Sessions[0].Name
			}
		}
		if h.sock == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	t.Cleanup(func() {
		d.Shutdown()
		select {
		case err := <-started:
			if err != nil {
				t.Errorf("Start returned %v after Shutdown, want nil", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Start did not return within 10s of Shutdown")
		}
	})
	return h
}

// routeClient is one connection to the daemon.
type routeClient struct {
	t    *testing.T
	conn net.Conn
	enc  *protocol.Encoder
	dec  *protocol.Decoder
}

// dial opens a connection through the daemon's published name.
func (h *routeHost) dial(t *testing.T) *routeClient {
	t.Helper()
	conn, err := protocol.DialDaemonTimeout(h.link, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", h.link, err)
	}
	t.Cleanup(func() { conn.Close() })
	return &routeClient{t: t, conn: conn, enc: protocol.NewEncoder(conn), dec: protocol.NewDecoder(conn)}
}

// send writes one request frame.
func (c *routeClient) send(req *protocol.Request) {
	c.t.Helper()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := c.enc.Encode(req); err != nil {
		c.t.Fatalf("send %s: %v", req.Op, err)
	}
}

// recv reads one response frame, or fails after within.
func (c *routeClient) recv(within time.Duration) protocol.Response {
	c.t.Helper()
	var r protocol.Response
	c.conn.SetReadDeadline(time.Now().Add(within))
	if err := c.dec.Decode(&r); err != nil {
		c.t.Fatalf("no response frame within %v: %v", within, err)
	}
	return r
}

// do is one request and its one response.
func (c *routeClient) do(req *protocol.Request) protocol.Response {
	c.t.Helper()
	c.send(req)
	return c.recv(20 * time.Second)
}

// run executes cmd in the session named by sid and returns the ack and the
// done frame; frames between them (status, prompt) are dropped.
func (c *routeClient) run(sid, cmd string) (ack, done protocol.Response) {
	c.t.Helper()
	c.send(&protocol.Request{Op: protocol.OpExec, SID: sid, Cmd: cmd, TimeoutS: 30})
	ack = c.recv(20 * time.Second)
	if ack.Op != protocol.OpAck {
		c.t.Fatalf("exec %q in %q: want ack, got %+v", cmd, sid, ack)
	}
	for {
		r := c.recv(40 * time.Second)
		if r.Op == protocol.OpDone {
			return ack, r
		}
		if r.Op == protocol.OpError {
			c.t.Fatalf("exec %q in %q: %+v", cmd, sid, r)
		}
	}
}

// closed reports how the daemon ended this connection: it reads until the
// stream ends and returns every frame that arrived before that. It fails if
// the connection is still open after within.
func (c *routeClient) closed(within time.Duration) []protocol.Response {
	c.t.Helper()
	var got []protocol.Response
	c.conn.SetReadDeadline(time.Now().Add(within))
	for {
		var r protocol.Response
		err := c.dec.Decode(&r)
		if err == nil {
			got = append(got, r)
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			c.t.Fatalf("the daemon kept the connection open for %v (frames so far: %+v)", within, got)
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			// A reset is an ending too; a frame that does not parse is not.
			var op *net.OpError
			if !errors.As(err, &op) {
				c.t.Fatalf("the daemon sent something that is not a frame: %v", err)
			}
		}
		return got
	}
}

// routeMustOp fails unless r is a response of the wanted kind.
func routeMustOp(t *testing.T, r protocol.Response, op, what string) {
	t.Helper()
	if r.Op != op {
		t.Fatalf("%s: want op %q, got %+v", what, op, r)
	}
}

// routeSessions is the daemon's session list by SID, read over the wire.
func (h *routeHost) routeSessions(t *testing.T) map[string]protocol.SessionInfo {
	t.Helper()
	resp := h.dial(t).do(&protocol.Request{Op: protocol.OpList})
	routeMustOp(t, resp, protocol.OpSessions, "list")
	out := map[string]protocol.SessionInfo{}
	for _, s := range resp.Sessions {
		out[s.SID] = s
	}
	return out
}

// routeNoLibvirt makes this process a host without a hypervisor for the
// length of a test: no libvirt socket path exists and no qemu guest runs.
func routeNoLibvirt(t *testing.T, guestsRunning bool) {
	t.Helper()
	savedPaths, savedQemu := libvirtSocketPaths, qemuGuestsRunning
	t.Cleanup(func() { libvirtSocketPaths, qemuGuestsRunning = savedPaths, savedQemu })
	libvirtSocketPaths = []libvirtSocket{{filepath.Join(t.TempDir(), "absent", "libvirt-sock"), false}}
	qemuGuestsRunning = func() bool { return guestsRunning }
}

// routeExists reports whether path exists, without following a final link.
func routeExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
