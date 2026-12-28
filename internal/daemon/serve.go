package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// peer is one client connection while it is served.
type peer struct {
	// ctx ends when the client has closed its side of the connection, or the
	// daemon has given the connection up. A handler that blocks watches it.
	ctx  context.Context
	conn net.Conn
	enc  *protocol.Encoder
	// reqs carries the frames the client sent, in order, and is closed when
	// it will send no more.
	reqs <-chan *protocol.Request
}

// route is how one op is served.
type route struct {
	// session: the op acts on one session. The request's ref is resolved
	// before the handler runs (an empty ref is the primary), and a ref that
	// names no session is answered with an error.
	session bool
	// observe: the op only reads the daemon's, the host's or a guest's
	// state, or holds a lease, and does not count as client activity. Every
	// other op is a client at work on this host: driving a session, or
	// running or writing something in a guest as root (guest-exec,
	// guest-deploy, guest-push). Activity is what keeps an orphaned daemon
	// from being reaped (ADR-0004).
	observe bool
	// activityIf, on an observing route, names the requests of that op that
	// are activity after all: a census that deploys into guests.
	activityIf func(*protocol.Request) bool
	// check, when set, refuses a request whose own fields are out of range
	// (error_code "usage") before it is admitted, so that it does not count
	// as activity. The handler may check the same again: it needs the value.
	check func(*protocol.Request) error
	// run serves the request. sess is nil unless session is set. It returns
	// false when the connection is finished and must not be read further.
	run func(d *Daemon, p *peer, sess *Session, req *protocol.Request) (more bool)
}

// routes is every op a client may send. An op that is not here is answered
// "unknown op", which is how a client recognises a daemon older than the op.
var routes = map[string]route{
	protocol.OpExec:  {session: true, check: timeoutCheck(protocol.OpExec), run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handleExec(p.enc, s, r) })},
	protocol.OpPoll:  {session: true, run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handlePoll(p.enc, s, r) })},
	protocol.OpRead:  {session: true, run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handleRead(p.enc, s, r) })},
	protocol.OpPeek:  {session: true, run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handlePeek(p.enc, s, r) })},
	protocol.OpInput: {session: true, run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handleInput(p.enc, s, r) })},
	protocol.OpWait:  {session: true, check: timeoutCheck(protocol.OpWait), run: answer(func(d *Daemon, p *peer, s *Session, r *protocol.Request) { d.handleWait(p.ctx, p.enc, s, r) })},
	protocol.OpPush:  {session: true, run: answer(func(_ *Daemon, p *peer, s *Session, r *protocol.Request) { servePush(p.enc, s, r) })},
	protocol.OpPull:  {session: true, run: answer(func(_ *Daemon, p *peer, s *Session, r *protocol.Request) { servePull(p.enc, s, r) })},
	protocol.OpWatch: {session: true, run: func(_ *Daemon, p *peer, s *Session, _ *protocol.Request) bool { return serveWatch(p, s) }},

	protocol.OpSpawn: {run: answer(func(d *Daemon, p *peer, _ *Session, r *protocol.Request) { d.handleSpawn(p.enc, r) })},
	protocol.OpKill:  {run: func(d *Daemon, p *peer, _ *Session, r *protocol.Request) bool { return !d.handleKill(p.enc, r) }},

	protocol.OpLease:       {observe: true, run: func(d *Daemon, p *peer, _ *Session, r *protocol.Request) bool { return d.handleLease(p, r) }},
	protocol.OpList:        {observe: true, run: answer(func(d *Daemon, p *peer, _ *Session, _ *protocol.Request) { d.handleList(p.enc) })},
	protocol.OpHealth:      {observe: true, run: answer(func(_ *Daemon, p *peer, _ *Session, _ *protocol.Request) { serveHealth(p.enc) })},
	protocol.OpCaps:        {observe: true, run: answer(func(_ *Daemon, p *peer, _ *Session, _ *protocol.Request) { serveCaps(p.enc) })},
	protocol.OpInventory:   {observe: true, activityIf: func(r *protocol.Request) bool { return r.NestDeploy }, check: censusCheck, run: answer(func(d *Daemon, p *peer, _ *Session, r *protocol.Request) { serveInventory(p.enc, r, d.resident) })},
	protocol.OpGuestList:   {observe: true, run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestList(p.enc, r) })},
	protocol.OpGuestExec:   {run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestExec(p.enc, r) })},
	protocol.OpGuestDeploy: {run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestDeploy(p.enc, r) })},
	protocol.OpGuestPush:   {run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestPush(p.enc, r) })},
	protocol.OpGuestPull:   {observe: true, run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestPull(p.enc, r) })},
	protocol.OpGuestSSHKeys: {activityIf: func(r *protocol.Request) bool { return r.SSHAction != "get" }, observe: true, check: checkSSHKeysRequest,
		run: answer(func(_ *Daemon, p *peer, _ *Session, r *protocol.Request) { serveGuestSSHKeys(p.enc, r) })},
}

// timeoutCheck refuses an op whose timeout_s a daemon does not accept, in
// the words its handler uses.
func timeoutCheck(op string) func(*protocol.Request) error {
	return func(req *protocol.Request) error {
		if _, err := requestTimeout(req); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
		return nil
	}
}

// censusCheck refuses a census request whose options are not valid.
func censusCheck(req *protocol.Request) error {
	_, err := censusOptsFromRequest(req)
	return err
}

// answer makes a route's run of a handler that answers and leaves the
// connection open for the next request, which is all but three of them.
func answer(h func(d *Daemon, p *peer, sess *Session, req *protocol.Request)) func(*Daemon, *peer, *Session, *protocol.Request) bool {
	return func(d *Daemon, p *peer, sess *Session, req *protocol.Request) bool {
		h(d, p, sess, req)
		return true
	}
}

// handleConn serves one client connection: its requests one at a time, in
// the order they were sent, until the client closes or a handler finishes
// the connection.
//
// The connection is read by one goroutine and answered by this one. That
// split is what lets a handler that blocks (wait, watch, lease) learn that
// its client is gone: the reader sees the end of the stream while the
// handler is busy, and ends the peer's context.
func (d *Daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	defer recoverRequest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &peer{ctx: ctx, conn: conn, enc: protocol.NewEncoder(conn), reqs: readRequests(ctx, cancel, conn)}
	for req := range p.reqs {
		if !d.serve(p, req) {
			return
		}
	}
}

// readRequests decodes the frames of a connection onto the returned channel
// until the stream ends or stops being frames, then cancels and closes the
// channel. End of stream is the client closing its write side: closing only
// that half is leaving, for a handler that is still waiting.
//
// One frame is read ahead of the handler and no more, so a client cannot
// make the daemon hold a queue. The cost: while a request is being handled
// and the next one is already read, the end of the stream is not seen until
// the handler returns, which its own deadline bounds.
func readRequests(ctx context.Context, cancel context.CancelFunc, conn net.Conn) <-chan *protocol.Request {
	reqs := make(chan *protocol.Request)
	go func() {
		defer close(reqs)
		defer cancel()
		defer recoverRequest()
		dec := protocol.NewDecoder(conn)
		for {
			req := new(protocol.Request)
			if err := dec.Decode(req); err != nil {
				// A closed connection is how every conversation ends, also
				// when it is this side that closed it.
				if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
					log.Printf("decode error: %v", err)
				}
				return
			}
			select {
			case reqs <- req:
			case <-ctx.Done():
				return
			}
		}
	}()
	return reqs
}

// serve answers one request. It returns false when the connection is
// finished.
//
// What is refused before admission (an op this daemon does not know, a
// request whose own fields are out of range, a session it does not have) is
// not client activity: a newer client probing with a new op, or a local
// process sending garbage, must not keep an orphaned daemon alive.
func (d *Daemon) serve(p *peer, req *protocol.Request) (more bool) {
	rt, known := routes[req.Op]
	if !known {
		p.enc.Encode(&protocol.Response{Op: protocol.OpError, Error: fmt.Sprintf("unknown op: %s", req.Op)})
		return true
	}
	if rt.check != nil {
		if err := rt.check(req); err != nil {
			p.enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "usage", Error: err.Error()})
			return true
		}
	}
	sess, err := d.admit(rt, req)
	if err != nil {
		p.enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return true
	}
	return rt.run(d, p, sess, req)
}

// admit resolves the session a request acts on and then counts the request
// as activity, unless its route only observes, under the admission lock the
// reaper takes to carry out a reap (lease.go): the activity and the session
// are both from before a reap, or both from after it. A request naming a
// session this daemon does not have is refused and is not activity.
func (d *Daemon) admit(rt route, req *protocol.Request) (*Session, error) {
	d.admission.RLock()
	defer d.admission.RUnlock()
	var sess *Session
	if rt.session {
		var err error
		if sess, err = d.resolveSession(req.SID); err != nil {
			return nil, err
		}
	}
	if !rt.observe || (rt.activityIf != nil && rt.activityIf(req)) {
		d.touch()
	}
	return sess, nil
}

// untilGone blocks until the client has closed its side. Frames it sends
// meanwhile are read and dropped: the reader has to keep reading to see the
// end of the stream.
func (p *peer) untilGone() {
	for range p.reqs {
	}
}

// serveWatch streams the session's terminal to the client until the client
// leaves; the connection is finished then.
func serveWatch(p *peer, sess *Session) (more bool) {
	sess.AddWatcher(p.conn)
	p.untilGone()
	return false
}

func servePush(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	info, err := handlePushFile(sess, req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpOK, File: info})
}

func servePull(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	info, data, err := handlePullFile(sess, req)
	if err != nil {
		code := ""
		switch {
		case errors.Is(err, fs.ErrNotExist):
			code = protocol.ErrFileAbsent
		case errors.Is(err, fs.ErrPermission):
			code = protocol.ErrFileDenied
		}
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error(), ErrorCode: code})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpOK, File: info, Data: data})
}

func serveHealth(enc *protocol.Encoder) {
	enc.Encode(&protocol.Response{Op: protocol.OpHealth, Health: gatherHealth()})
}

func serveCaps(enc *protocol.Encoder) {
	enc.Encode(&protocol.Response{Op: protocol.OpCaps, Caps: gatherCapabilities()})
}

func serveInventory(enc *protocol.Encoder, req *protocol.Request, resident *residentInventory) {
	opts, err := censusOptsFromRequest(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error(), ErrorCode: "usage"})
		return
	}
	opts.resident = resident
	enc.Encode(&protocol.Response{Op: protocol.OpInventory, Inventory: Census(opts)})
}

func serveGuestList(enc *protocol.Encoder, req *protocol.Request) {
	guests, filtered, fanout, err := handleGuestList(req)
	if err != nil {
		resp := &protocol.Response{Op: protocol.OpError, Error: err.Error()}
		if errors.Is(err, errLibvirtAbsent) {
			resp.ErrorCode = "libvirt_absent"
		}
		enc.Encode(resp)
		return
	}
	// vm_match is echoed in canonical form: the client's proof that this
	// daemon narrowed the list (one that does not know the field sends no
	// echo). The request's globs were validated by handleGuestList.
	echo, _ := CleanVMMatch(req.VMMatch)
	enc.Encode(&protocol.Response{Op: protocol.OpGuestList, Guests: guests, VMMatch: echo, VMsFiltered: filtered, Fanout: fanout})
}

func serveGuestExec(enc *protocol.Encoder, req *protocol.Request) {
	res, err := handleGuestExec(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error(), ErrorCode: guestErrorCode(err)})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpGuestExec, Guest: res})
}

func serveGuestDeploy(enc *protocol.Encoder, req *protocol.Request) {
	results, fanout, err := handleGuestDeploy(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpGuestDeploy, GuestResults: results, Fanout: fanout})
}

func serveGuestPush(enc *protocol.Encoder, req *protocol.Request) {
	res, err := handleGuestPush(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpOK, Guest: res, File: res.File})
}

func serveGuestSSHKeys(enc *protocol.Encoder, req *protocol.Request) {
	res, err := handleGuestSSHKeys(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error(), ErrorCode: guestErrorCode(err)})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpOK, Guest: res})
}

func serveGuestPull(enc *protocol.Encoder, req *protocol.Request) {
	res, data, err := handleGuestPull(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error(), ErrorCode: guestErrorCode(err)})
		return
	}
	enc.Encode(&protocol.Response{Op: protocol.OpOK, Guest: res, File: res.File, Data: data})
}
