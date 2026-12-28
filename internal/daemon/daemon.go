package daemon

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// DefaultBaseDir returns ~/.hauntty (user-writable, no root needed), or ""
// when the account has no home directory. There is no fallback: the client
// forwards to ~/.hauntty/<sid>/hauntty.sock and the lease holder looks there
// too, so a daemon anywhere else could not be reached by them; and the
// shared name /tmp/hauntty, the old fallback, is the path of the binary
// itself (sshx.RemoteBinary). Start refuses an empty base directory.
func DefaultBaseDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".hauntty")
	}
	return ""
}

// errNoBaseDir is Start's refusal when no base directory was given and the
// account has no home directory to put ~/.hauntty in.
var errNoBaseDir = errors.New("no base directory: this account has no home directory ($HOME is not set); pass --base-dir")

// MaxSessions is the maximum number of parallel sessions per daemon.
const MaxSessions = 16

// Daemon manages sessions and listens on a unix socket.
type Daemon struct {
	BaseDir     string
	PrimaryName string // explicit name for the primary session ("" = auto-generate)
	controller  *Controller
	listener    net.Listener
	primarySID  string      // SID of the first session, used as default
	closing     atomic.Bool // set before the listener is closed so Accept errors aren't logged as failures

	// OrphanGrace is how long sessions survive with no client lease and no
	// client activity before the reaper ends them (ADR-0004). 0 disables.
	OrphanGrace time.Duration
	leases      leaseRegistry
	// reaperTick is how often the reaper looks (defaultReaperTick); a test
	// shortens it before Start.
	reaperTick time.Duration

	// ResidentInventory starts the resident inventory with the daemon
	// (off unless asked: `hauntty daemon --resident-inventory`): on
	// a host with a libvirt socket, one goroutine that reads each domain's
	// host devices from libvirt every ResidentInterval, with no request in
	// flight, and never calls a guest agent. It ends with the daemon and is
	// not client activity: the reaper's clock does not see it.
	ResidentInventory bool
	// ResidentInterval is the time between two passes (0 = DefaultResidentInterval).
	ResidentInterval time.Duration
	// resident is the running resident inventory; nil when it was not asked
	// for or this host has no libvirt socket. residentDial, when a test sets
	// it, stands in for the poller's libvirt connection.
	resident     *residentInventory
	residentDial residentDialer

	// exitFn is how the daemon ends itself: on a signal, when its primary
	// session is killed, and when the reaper has ended its last session. It
	// is Shutdown, which makes Start return; the process ends when Start's
	// caller does. Nothing in this package exits the process, so a daemon
	// inside a test ends the same way as one that is the whole process. A
	// test replaces it to see that it was called.
	exitFn       func()
	shutdownOnce sync.Once

	// lifecycle serializes the two requests that change which sessions
	// exist, spawn and kill, so that "the primary is the only session left"
	// is still true when the kill it permits is carried out. stopping, under
	// the same lock, is set once a kill has decided to stop the daemon: a
	// spawn after that would hand out a session that is about to end.
	lifecycle sync.Mutex
	stopping  bool

	// admission is held (shared) by serve while a request counts as
	// activity and has its session resolved, and (exclusive) by the reaper
	// while it re-checks its decision and takes sessions out. A request is
	// therefore admitted either before the reap, and the reap is called
	// off, or after it, and finds the session gone: never in between, with
	// a session that is removed under it.
	admission sync.RWMutex
	// reapDecided, when set by a test, runs between the reaper's decision
	// and its re-check: the window in which a request can arrive.
	reapDecided func()
}

// New creates a new daemon.
func New(baseDir string) *Daemon {
	if baseDir == "" {
		baseDir = DefaultBaseDir()
	}
	d := &Daemon{
		BaseDir:     baseDir,
		controller:  NewController(baseDir),
		OrphanGrace: DefaultOrphanGrace,
		reaperTick:  defaultReaperTick,
	}
	d.exitFn = d.Shutdown
	d.leasesInit(time.Now())
	return d
}

// Start creates the primary session, publishes the daemon's socket and
// serves connections on it. It returns nil once Shutdown has run, and an
// error if the daemon could not be brought up.
func (d *Daemon) Start() error {
	if d.BaseDir == "" {
		return errNoBaseDir
	}
	if err := ensureStateDir(d.BaseDir); err != nil {
		return fmt.Errorf("create base dir: %w", err)
	}
	sess, err := NewSession(d.BaseDir)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	if d.PrimaryName != "" {
		if err := ValidateName(d.PrimaryName); err != nil {
			return endSession(sess, fmt.Errorf("--name: %w", err))
		}
		sess.Name = d.PrimaryName
	}
	d.primarySID = sess.SID
	d.controller.PrimarySID = sess.SID
	d.controller.AddSession(sess)
	log.Printf("session created: %s (%s) (dir: %s)", sess.SID, sess.Name, sess.Dir)

	ln, globalSock, err := d.listen(sess)
	if err != nil {
		return err
	}
	log.Printf("session ID: %s", sess.SID)
	// The grace is the time a client has to arrive, so it runs from the
	// moment one can. Started any earlier it would also count the start of
	// the primary's shell, which takes seconds on a loaded host, and a short
	// --orphan-grace could be over before the socket existed.
	d.leasesInit(time.Now())
	if d.OrphanGrace > 0 {
		log.Printf("orphan grace: %s (sessions are reaped and the daemon exits after that long with no client lease and no activity)", d.OrphanGrace)
		go d.reaperLoop()
	} else {
		log.Printf("orphan grace disabled: sessions persist until killed")
	}
	d.startResidentInventory()
	// The three lines a client reads over ssh to learn what it started.
	fmt.Printf("HAUNTTY_SID=%s\n", sess.SID)
	fmt.Printf("HAUNTTY_NAME=%s\n", sess.Name)
	fmt.Printf("HAUNTTY_SOCK=%s\n", globalSock)

	// SIGINT and SIGTERM stop the daemon the way a kill of its primary does.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	served := make(chan struct{})
	defer close(served)
	go func() {
		select {
		case <-sigCh:
			log.Println("shutting down...")
			d.exitFn()
		case <-served:
		}
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if d.closing.Load() {
				return nil // the listener was closed by Shutdown
			}
			log.Printf("accept error: %v", err)
			continue
		}
		go d.handleConn(conn)
	}
}

// startResidentInventory starts the resident inventory when the daemon was
// asked for one and this host has a libvirt socket. It is the
// daemon's and ends in Shutdown. Nothing it does is client activity: it
// takes no lease and never touches the reaper's clock, so a daemon nobody
// holds still exits after the orphan grace, and its memory goes with it.
func (d *Daemon) startResidentInventory() {
	if !d.ResidentInventory {
		return
	}
	if d.residentDial == nil && !libvirtSocketPresent() {
		log.Printf("resident inventory: asked for, and this host has no libvirt socket: not started")
		return
	}
	d.resident = newResidentInventory(d.ResidentInterval, d.residentDial)
	log.Printf("resident inventory: started, one pass every %s (reads each domain's host devices from libvirt with no request in flight; never a guest agent)", d.resident.interval)
	d.resident.start()
}

// listen binds the daemon's socket in the primary session's directory,
// restricts it to its owner and publishes it under its well-known name,
// which it returns. Anything left by a daemon that had the same SID is
// removed first.
//
// The socket itself is what a client's ssh forward connects to: it lies in
// a directory only this account can enter. The well-known name is how a
// `hauntty` run on this host finds the daemon, and how a client older than
// the private forward reaches it; every dial of that name checks the
// owner of the name and of the listener (protocol.DialDaemon).
func (d *Daemon) listen(sess *Session) (ln net.Listener, globalSock string, err error) {
	sockPath := filepath.Join(sess.Dir, protocol.DaemonSocketName)
	globalSock = protocol.SocketPath(sess.SID)
	osguard.Remove(sockPath)
	osguard.Remove(globalSock)

	ln, err = net.Listen("unix", sockPath)
	if err != nil {
		return nil, "", endSession(sess, fmt.Errorf("listen unix: %w", err))
	}
	// Anyone who can reach the socket can run commands as this user.
	if err := restrictSocket(sockPath); err != nil {
		return nil, "", d.abortStart(ln, sess, sockPath, fmt.Errorf("restrict socket to its owner: %w", err))
	}
	d.listener = ln
	if err := publishSocket(sockPath, globalSock); err != nil {
		return nil, "", d.abortStart(ln, sess, sockPath, fmt.Errorf("publish socket as %s: %w", globalSock, err))
	}
	log.Printf("listening on %s", sockPath)
	return ln, globalSock, nil
}

// resolveSession finds the session for a request — by SID, or by memorable
// name. If the ref is empty, uses the primary session.
func (d *Daemon) resolveSession(sid string) (*Session, error) {
	if sid == "" {
		sid = d.primarySID
	}
	if sess, ok := d.controller.GetSession(sid); ok {
		return sess, nil
	}
	if sess, ok := d.controller.GetSessionByName(sid); ok {
		return sess, nil
	}
	return nil, fmt.Errorf("session not found: %s", sid)
}

// handleSpawn starts a session beside the ones the daemon has.
func (d *Daemon) handleSpawn(enc *protocol.Encoder, req *protocol.Request) {
	// A first look, so that no shell is started only to be discarded. The
	// limit itself is enforced where the session is registered.
	if count := d.controller.SessionCount(); count >= MaxSessions {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("session limit reached (%d/%d)", count, MaxSessions),
		})
		return
	}

	sess, err := NewSession(d.BaseDir)
	if err != nil {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("spawn session: %v", err),
		})
		return
	}
	sess.Name = req.Name // "" = generated when the session is registered

	if err := d.register(sess); err != nil {
		err = endSession(sess, err)
		osguard.RemoveAll(sess.Dir)
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return
	}
	log.Printf("spawned session: %s (%s) (dir: %s)", sess.SID, sess.Name, sess.Dir)

	enc.Encode(&protocol.Response{
		Op:   protocol.OpOK,
		SID:  sess.SID,
		Name: sess.Name,
	})
}

// register adds a spawned session to the daemon: under the session limit,
// with a valid and unused name, and not while the daemon is being stopped.
func (d *Daemon) register(sess *Session) error {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()
	if d.stopping {
		return fmt.Errorf("the daemon is stopping: its primary session was killed, or its last session was reaped")
	}
	return d.controller.AddSessionLimited(sess, MaxSessions)
}

// endSession ends the shell of a session that is not going to be used and
// returns err, with the shell's fate added if it could not be ended.
func endSession(sess *Session, err error) error {
	if kerr := sess.Kill(); kerr != nil {
		// Only err is wrapped: a caller matches on why the session was not
		// used, and the shell's fate is text for the reader.
		return fmt.Errorf("%w (and the session's shell could not be ended: %s)", err, kerr.Error())
	}
	return err
}

// handleExec starts a command in the session and hands it to the
// controller, which reports on it until it ends.
func (d *Daemon) handleExec(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	timeout, err := requestTimeout(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "usage", Error: "exec: " + err.Error()})
		return
	}
	// A session runs one command at a time; a second exec queues in the
	// shell behind the first. To its caller a queued command looks like one
	// that hangs, so the caller is always told what it waits behind
	// (queued_behind, busy_for_s), and one that sent if_busy "fail" is
	// refused instead of queued. The check, the sequence number and the
	// command's place in the session are one step (Session.Admit): two
	// requests that arrive together cannot both find the session idle.
	//
	// The sequence number names the command's record. The daemon assigns
	// it; a peer that names one gets it only if no record can have it yet.
	red := RedactOptions{Credentials: req.Redact}
	if len(req.Stdin) > 0 && !req.NoRedactStdin {
		red.Secrets = stdinSecrets(req.Stdin)
	}
	adm, err := sess.Admit(req.Seq, req.IfBusy == "fail", red.active())
	var busyFor float64
	if adm.BusySeq > 0 {
		busyFor = float64(int(time.Since(adm.BusyAt).Seconds()*10)) / 10
	}
	switch {
	case errors.Is(err, errSessionBusy):
		enc.Encode(&protocol.Response{
			Op:           protocol.OpError,
			ErrorCode:    "session_busy",
			QueuedBehind: adm.BusySeq,
			BusyForS:     busyFor,
			Error: fmt.Sprintf("session %s is busy: seq %d has been running for %s — use another session (hauntty spawn -s %s --name <new>), wait for it (hauntty wait -s %s --seq %d), or pass --queue to run after it",
				sessRef(sess), adm.BusySeq, (time.Duration(busyFor) * time.Second).String(), sessRef(sess), sessRef(sess), adm.BusySeq),
		})
		return
	case errors.Is(err, errSeqRange):
		enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "usage", Error: "exec: " + err.Error()})
		return
	case err != nil:
		enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "seq_used", Error: "exec: " + err.Error()})
		return
	}
	seq, busySeq := adm.Seq, adm.BusySeq

	sess.Touch()
	if err := sess.ExecWith(seq, req.Cmd, ExecOptions{Subshell: req.Subshell, Stdin: req.Stdin, Quiet: red.active()}); err != nil {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("exec: %v", err),
		})
		return
	}

	enc.Encode(&protocol.Response{
		Op:           protocol.OpAck,
		Seq:          seq,
		QueuedBehind: busySeq,
		BusyForS:     busyFor,
	})

	// A timeout of 0 is the controller's default deadline.
	d.controller.ExecCommandRedacted(sess, seq, req.Cmd, enc, req.NonInteractive, timeout, red)
}

func (d *Daemon) handleInput(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	if req.Input == "" {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: "input: empty input",
		})
		return
	}

	sess.Touch()
	if err := d.controller.SendInput(sess, req.Input); err != nil {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("input: %v", err),
		})
		return
	}

	enc.Encode(&protocol.Response{Op: protocol.OpOK})
}

func (d *Daemon) handlePoll(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	done, rc, err := sess.Poll(req.Seq)
	if err != nil {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("poll: %v", err),
		})
		return
	}

	if done {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpStatus,
			Seq:   req.Seq,
			State: protocol.StateDone,
			RC:    &rc,
		})
	} else {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpStatus,
			Seq:   req.Seq,
			State: protocol.StateRunning,
		})
	}
}

func (d *Daemon) handleRead(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	stream := req.Stream
	if stream == "" {
		stream = "stdout"
	}

	// A command run with --stdin-file or --redact has its output masked when
	// it completes. Until then the record may hold the secret.
	if stream != "cmdline" && sess.OutputUnmasked(req.Seq) {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("read: the output of seq %d is masked when the command completes and is not readable before that", req.Seq),
		})
		return
	}

	lines, next, err := sess.ReadOutputCapped(req.Seq, stream, req.Offset, req.Limit)
	if err != nil {
		enc.Encode(&protocol.Response{
			Op:    protocol.OpError,
			Error: fmt.Sprintf("read: %v", err),
		})
		return
	}

	enc.Encode(&protocol.Response{
		Op:        protocol.OpData,
		Seq:       req.Seq,
		Stream:    stream,
		DataLines: lines, NextOffset: next,
	})
}

func (d *Daemon) handlePeek(enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	n := req.Lines
	if n <= 0 {
		n = 20
	}

	// The lines carry everything a client prints, the running command's
	// record included, so a client that predates that part shows it too;
	// seq names that command (absent when none runs).
	v := sess.peek(n)
	enc.Encode(&protocol.Response{
		Op:        protocol.OpScreen,
		Seq:       v.seq,
		DataLines: v.lines,
	})
}

func (d *Daemon) handleList(enc *protocol.Encoder) {
	held, idleSince := d.leaseState()
	resp := &protocol.Response{
		Op:            protocol.OpSessions,
		Sessions:      d.controller.ListSessions(),
		DaemonVersion: Version,
		MachineID:     cachedMachineID(),
		Leases:        held,
		OrphanGraceS:  int(d.OrphanGrace / time.Second),
		// What the daemon was started with, so a restart can start the
		// next one the same way; fixed after Start, read without a lock.
		ResidentInventory: d.ResidentInventory,
	}
	if !idleSince.IsZero() {
		resp.OrphanedSince = idleSince.UTC().Format(time.RFC3339)
	}
	enc.Encode(resp)
}

// handleKill ends one session. Ending the primary session is stopping the
// daemon, which ends every other session with it, so the daemon refuses that
// while other sessions are alive unless the request says stop_daemon. The
// rule is enforced here and not only in the client that typed --daemon:
// those other sessions may be another caller's, and a peer that writes the
// frame itself is held to it too. A client that does not know the field
// cannot stop a daemon that has other sessions; it can end those first.
//
// It reports whether the daemon was stopped: the connection is finished then.
func (d *Daemon) handleKill(enc *protocol.Encoder, req *protocol.Request) (stopped bool) {
	if req.SID == "" {
		// Never the primary by default: a kill names what it ends.
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "kill requires a session ID"})
		return false
	}
	sid, err := d.endSessionByRef(req.SID, req.StopDaemon)
	if err != nil {
		resp := &protocol.Response{Op: protocol.OpError, Error: err.Error()}
		var guard *primaryGuardError
		if errors.As(err, &guard) {
			resp.ErrorCode = "primary_has_sessions"
		}
		enc.Encode(resp)
		return false
	}
	// The answer is written before the daemon stops: once Encode returns,
	// the frame is in the socket and is delivered whatever this process does
	// next.
	enc.Encode(&protocol.Response{Op: protocol.OpOK})
	if sid != d.primarySID {
		return false
	}
	log.Printf("primary session killed, shutting down daemon")
	d.exitFn()
	return true
}

// primaryGuardError is the refusal to end the primary session while other
// sessions are alive.
type primaryGuardError struct {
	primary string
	others  []string
}

func (e *primaryGuardError) Error() string {
	return fmt.Sprintf("session %s is the primary: ending it stops the daemon and ends %d other session(s): %s. "+
		"Name a spawned session to end only that one; to stop the daemon, send the kill with stop_daemon (hauntty kill %s --daemon)",
		e.primary, len(e.others), strings.Join(e.others, ", "), e.primary)
}

// endSessionByRef removes and kills the session a kill names, by SID or by
// name, and returns its SID. The check that protects the other sessions and
// the removal happen under the lock a spawn takes, so no session can appear
// between them.
func (d *Daemon) endSessionByRef(ref string, stopDaemon bool) (sid string, err error) {
	d.lifecycle.Lock()
	defer d.lifecycle.Unlock()

	sid = ref
	if _, ok := d.controller.GetSession(sid); !ok {
		if sess, ok := d.controller.GetSessionByName(sid); ok {
			sid = sess.SID
		}
	}
	if sid == d.primarySID {
		var guard primaryGuardError
		for _, s := range d.controller.ListSessions() {
			if s.SID == sid {
				guard.primary = s.SID
				if s.Name != "" {
					guard.primary = s.Name
				}
				continue
			}
			guard.others = append(guard.others, fmt.Sprintf("%s (%s)", s.Name, s.SID))
		}
		if len(guard.others) > 0 && !stopDaemon {
			return "", &guard
		}
	}
	if err := d.controller.RemoveSession(sid); err != nil {
		return "", err
	}
	if sid == d.primarySID {
		d.stopping = true
	}
	return sid, nil
}

// Shutdown ends every session, removes the socket and its published name,
// and closes the listener, in that order.
//
// The order is the invariant. Closing the listener is what makes Start
// return, and the process ends when Start's caller does: whatever came after
// the close might not run. A published name left behind is a socket the next
// client finds, dials and takes for a daemon.
func (d *Daemon) Shutdown() {
	d.shutdownOnce.Do(func() {
		d.closing.Store(true)
		d.resident.close()
		d.controller.Shutdown()
		if d.primarySID != "" {
			osguard.Remove(protocol.SocketPath(d.primarySID))
			osguard.Remove(filepath.Join(d.BaseDir, d.primarySID, protocol.DaemonSocketName))
		}
		if d.listener != nil {
			d.listener.Close()
			d.listener = nil
		}
	})
}

// sessRef names a session the way a user would address it.
func sessRef(sess *Session) string {
	if sess.Name != "" {
		return sess.Name
	}
	return sess.SID
}
