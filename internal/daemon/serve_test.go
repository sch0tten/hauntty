package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// serveConn runs handleConn on one end of an in-memory connection and
// returns the client's end and a channel closed when handleConn has returned:
// when the daemon holds nothing for that client any more.
func serveConn(t *testing.T, d *Daemon) (cli net.Conn, served <-chan struct{}) {
	t.Helper()
	srv, cli := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.handleConn(srv)
	}()
	t.Cleanup(func() { cli.Close(); <-done })
	return cli, done
}

// A client that leaves while its request is being waited on ends the
// handler: the daemon notices the closed connection while the handler is
// busy, and does not hold the goroutine until the request's own deadline.
// A wait is the case that can last a week.
func TestHandlerEndsWhenItsClientLeaves(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	d := &Daemon{controller: c, primarySID: sess.SID}
	d.leasesInit(time.Now())

	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	defer func() { proc.Process.Kill(); proc.Wait() }()

	for name, req := range map[string]*protocol.Request{
		"wait on a pid":  {Op: protocol.OpWait, WaitPID: proc.Process.Pid, TimeoutS: protocol.MaxTimeoutS},
		"wait on a file": {Op: protocol.OpWait, WaitFile: "/nonexistent/never.log", TimeoutS: protocol.MaxTimeoutS},
		"watch":          {Op: protocol.OpWatch},
		"lease":          {Op: protocol.OpLease, Client: "ops@node01"},
	} {
		cli, served := serveConn(t, d)
		cli.SetDeadline(time.Now().Add(10 * time.Second))
		if err := protocol.NewEncoder(cli).Encode(req); err != nil {
			t.Fatalf("%s: send: %v", name, err)
		}
		if req.Op == protocol.OpLease {
			var ack protocol.Response
			if err := protocol.NewDecoder(cli).Decode(&ack); err != nil || ack.Op != protocol.OpOK {
				t.Fatalf("lease: %+v %v", ack, err)
			}
		}
		select {
		case <-served:
			t.Fatalf("%s: the connection was finished while its client was still there", name)
		case <-time.After(500 * time.Millisecond):
		}
		cli.Close()
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the daemon was still serving the connection 5s after its client left", name)
		}
	}
	if held, _ := d.leaseState(); held != 0 {
		t.Errorf("%d lease(s) held after every holder left", held)
	}
}

// Requests on one connection are answered in the order they were sent, one
// at a time, also when the client sends the next before the answer to the
// first has been read.
func TestRequestsOnOneConnectionAreAnsweredInOrder(t *testing.T) {
	c, sess := newTestController(t)
	d := &Daemon{controller: c, primarySID: sess.SID}
	d.leasesInit(time.Now())
	cli, _ := serveConn(t, d)
	cli.SetDeadline(time.Now().Add(20 * time.Second))

	sent := make(chan error, 1)
	go func() {
		enc := protocol.NewEncoder(cli)
		for _, req := range []*protocol.Request{
			{Op: protocol.OpPeek}, {Op: "no-such-op"}, {Op: protocol.OpList}, {Op: protocol.OpPoll, Seq: 1}, {Op: protocol.OpPeek, SID: "nobody"},
		} {
			if err := enc.Encode(req); err != nil {
				sent <- err
				return
			}
		}
		sent <- nil
	}()
	dec := protocol.NewDecoder(cli)
	var got []string
	for i := 0; i < 5; i++ {
		var r protocol.Response
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("answer %d: %v (so far %v)", i+1, err, got)
		}
		got = append(got, r.Op)
	}
	if err := <-sent; err != nil {
		t.Fatalf("send: %v", err)
	}
	if want := "screen error sessions status error"; strings.Join(got, " ") != want {
		t.Errorf("answers = %v, want %s", got, want)
	}
}

// The route table is the whole of what a client may ask: every request op
// the protocol package declares is in it, and it names no other. Which ops
// act on a session and which only observe is part of the wire contract (an
// observation does not keep an orphaned daemon alive), so the two sets are
// spelled out here.
func TestRouteTableCoversTheProtocol(t *testing.T) {
	// Ops a daemon sends; a client never does.
	responses := map[string]bool{
		protocol.OpAck: true, protocol.OpDone: true, protocol.OpData: true, protocol.OpScreen: true,
		protocol.OpStatus: true, protocol.OpSessions: true, protocol.OpOK: true, protocol.OpError: true, protocol.OpPrompt: true,
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../protocol/messages.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if !strings.HasPrefix(name.Name, "Op") || i >= len(vs.Values) {
				continue
			}
			if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if op, err := strconv.Unquote(lit.Value); err == nil && !responses[op] {
					declared = append(declared, op)
				}
			}
		}
		return true
	})
	if len(declared) < 15 {
		t.Fatalf("found only %d request ops in the protocol package: %v", len(declared), declared)
	}
	for _, op := range declared {
		if _, ok := routes[op]; !ok {
			t.Errorf("request op %q is declared by the protocol and has no route", op)
		}
	}
	if len(routes) != len(declared) {
		t.Errorf("%d routes for %d declared request ops", len(routes), len(declared))
	}

	var onSession, observing []string
	for op, rt := range routes {
		if rt.run == nil {
			t.Errorf("route %q has no handler", op)
		}
		if rt.session {
			onSession = append(onSession, op)
		}
		if rt.observe {
			observing = append(observing, op)
		}
		if rt.session && rt.observe {
			t.Errorf("route %q acts on a session and is an observation", op)
		}
	}
	sort.Strings(onSession)
	sort.Strings(observing)
	if got, want := strings.Join(onSession, " "), "exec input peek poll pull push read wait watch"; got != want {
		t.Errorf("ops that act on a session = %s, want %s", got, want)
	}
	if got, want := strings.Join(observing, " "), "capabilities guest-list guest-pull guest-ssh-keys health inventory lease list"; got != want {
		t.Errorf("ops that are not client activity = %s, want %s", got, want)
	}
	// Reading a guest user's keys is an observation; adding or removing one
	// is a client at work in the guest, as root.
	keys := routes[protocol.OpGuestSSHKeys].activityIf
	if keys == nil || keys(&protocol.Request{SSHAction: "get"}) || !keys(&protocol.Request{SSHAction: "add"}) || !keys(&protocol.Request{SSHAction: "remove"}) {
		t.Error("guest-ssh-keys: only add and remove are activity")
	}
}
