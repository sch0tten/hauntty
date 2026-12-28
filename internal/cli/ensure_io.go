package cli

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What `hauntty ensure` does on one machine, through the routes the rest
// of hauntty already has: a host's commands run in the caller's session
// there (a subshell, so a step cannot move the session), its files go
// through push and pull (written whole: a temporary file in the same
// directory, renamed into place); a guest's commands run over its guest
// agent (root, /bin/sh), its files through guest-file-* (64 KiB chunks), and
// a key for a user through the agent's own ssh calls when the guest's agent
// has them enabled. Every call carries the step's deadline.

// ensureMachine is one machine of a roll-out, and how it is reached.
type ensureMachine struct {
	Path  string // the census path: host, or host/guest
	host  *rHost
	guest string // "" = the host itself
	// native: the guest's agent has guest-ssh-*-authorized-keys enabled
	// (learnt by the plan, when the change spec has a key).
	native bool
}

// stepResult is what one command did on one machine.
type stepResult struct {
	RC       *int     `json:"rc,omitempty"`
	TimedOut bool     `json:"timed_out,omitempty"`
	Out      []string `json:"out,omitempty"` // its last lines, stdout then stderr (bounded); of a capture, the state's digest and size
	Error    string   `json:"error,omitempty"`
	MS       int64    `json:"ms"`
	// MayRun: its end was not seen, and nothing says it was never sent: it
	// may still be running there, and do what it does later.
	MayRun bool `json:"may_run,omitempty"`
	// Skipped says why the step was not run: it has no result, and needed none.
	Skipped string `json:"skipped,omitempty"`
}

// mayRunError is a write (a file, an agent's key call) whose answer did not
// come: it may have happened, or happen yet.
type mayRunError struct{ err error }

func (e *mayRunError) Error() string {
	return e.err.Error() + " (it may still happen there)"
}
func (e *mayRunError) Unwrap() error { return e.err }

// errCode is the error_code an error carries, or "".
func errCode(err error) string {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// errDenied says whether a read failed because the account may not read it.
func errDenied(err error) bool { return errCode(err) == protocol.ErrFileDenied }

// fileCallsOff says whether a read failed because the guest's agent refuses
// both commands and file calls: no file can be changed there.
func fileCallsOff(err error) bool {
	return errCode(err) == protocol.ErrGuestAgentUnavailable && strings.Contains(err.Error(), "guest-exec and guest-file-* are both disabled")
}

// sentErr is a failed write's error, as a mayRunError unless the daemon
// answered that it failed. lost: no answer came at all.
func sentErr(err error, lost bool) error {
	code := errCode(err)
	switch {
	case err == nil:
		return nil
	case lost, code == protocol.ErrGuestDeadline, code == protocol.ErrGuestChannelBroken, code == protocol.ErrGuestAgentUnavailable:
		return &mayRunError{err}
	}
	// A daemon that gives a file call no code says it in words.
	for _, w := range []string{"may still be running", "did not finish within", "the agent is not answering", "guest-agent channel in an error state", "has dropped this domain's agent channel"} {
		if strings.Contains(err.Error(), w) {
			return &mayRunError{err}
		}
	}
	return err
}

// ok says the command ran and exited 0 within its deadline.
func (r stepResult) ok() bool { return r.Error == "" && !r.TimedOut && r.RC != nil && *r.RC == 0 }

// why is a failed step in a few words: its exit code and first line, or
// what kept it from running.
func (r stepResult) why() string {
	switch {
	case r.Error != "":
		return r.Error
	case r.Skipped != "":
		return r.Skipped
	case r.TimedOut && r.MayRun:
		return "past its deadline, and the command line went on after it"
	case r.TimedOut:
		return "past its deadline (stopped there; nothing after it ran)"
	case r.RC == nil:
		return "no result"
	}
	w := fmt.Sprintf("rc=%d", *r.RC)
	if len(r.Out) > 0 {
		w += " " + oneLine(r.Out[len(r.Out)-1], 160)
	}
	return w
}

// fileRead is what is at a path: a file with its bytes, owner, group and
// mode, a symlink, or nothing.
type fileRead struct {
	Data   []byte
	Absent bool
	Link   string              // the path is a symlink to this; its target was not read
	Attrs  *protocol.FileAttrs // nil: see Unseen
	// Unseen says why the path itself was not looked at ("" = it was): then
	// the owner and mode are not known, a file may have been read through a
	// symlink, and an absent one may be a symlink that leads nowhere. Nothing
	// is written on such a read, and no undo is shown by one.
	Unseen string
	// NoKeep says why the account could not write the file back as it is.
	NoKeep string
}

// ensureIO is what a converge asks of a machine. The real one is
// realEnsureIO; tests put a fake fleet of machines in its place.
type ensureIO interface {
	// run runs a command, with stdin on its standard input (nil: none), and
	// keeps the last lines of what it printed.
	run(m *ensureMachine, step, cmd string, stdin []byte, deadline time.Duration) stepResult
	// capture runs a command and returns the bytes of its stdout, and only
	// them. A stdout that cannot be returned exactly is an error of the step,
	// never a shorter one.
	capture(m *ensureMachine, step, cmd string, deadline time.Duration) ([]byte, stepResult)
	read(m *ensureMachine, path string, deadline time.Duration) (fileRead, error)
	// write writes a file whole. With attrs the file has exactly that owner,
	// group and mode before it gets its name, or is not written; without them
	// the file is new, the writer's, with mode. A symlink at the path is
	// refused.
	write(m *ensureMachine, path string, data []byte, mode uint32, attrs *protocol.FileAttrs, deadline time.Duration) error
	// sshKeys runs one of the agent's ssh calls (get, add, remove) and
	// returns the user's keys after it; errSSHNative when the guest's
	// agent (or its daemon) does not have them.
	sshKeys(m *ensureMachine, action, user string, keys []string, deadline time.Duration) ([]string, error)
}

// errSSHNative: the agent's own ssh calls cannot be used for this guest.
var errSSHNative = errors.New("the guest agent's ssh calls are not enabled")

// ensureIOFn is the seam tests replace.
var ensureIOFn = func() ensureIO { return realEnsureIO{} }

// realEnsureIO reaches machines through the caller's sessions.
type realEnsureIO struct{}

// ensureOutLines bounds what a step keeps of its output.
const ensureOutLines = 20

// ensureRunPolicy is what a step asks a session or a guest to send back of
// its output (the tests' fake machines apply it too): the last lines, which
// say why a check or a validation failed.
var ensureRunPolicy = inlinePolicy{Limit: ensureOutLines, Tail: ensureOutLines, Stderr: true}

// ensureStateMax bounds a captured state.
const ensureStateMax = 256 << 10

// captureMark is what a capture's line prints after the command's output. The
// transports carry lines, and drop whether the last one ended in a newline:
// with a byte after it, nothing of the output is at the end.
const captureMark = "x"

// captureCommand is the line sent for a capture: the command in a subshell
// (its own `exit` ends only that), then the mark, then the command's status.
func captureCommand(cmd string) string {
	return "(\n" + cmd + "\n)\nrc=$?\nprintf " + captureMark + "\nexit $rc"
}

// ensureGuestArgMax bounds a command line in a guest that carries a state.
// The line is one argument of the guest's shell, which Linux ends at 128
// KiB; the rest is for the wrapper that bounds the output there.
const ensureGuestArgMax = 120 << 10

func ensureJob(step, cmd string, stdin []byte, deadline time.Duration) eachJob {
	return eachJob{Cmd: declaredCommand("hauntty ensure: "+step, cmd), Subshell: true, Stdin: stdin, ExecTimeout: deadline, Timeout: deadline, Queue: true}
}

// guestStdinCommand is a command with its standard input, for a guest: the
// agent's transport carries no stdin for a command, so the bytes go in the
// line the agent runs. Nothing records that line, neither here nor in the
// guest; while it runs, it is in the guest's process list.
func guestStdinCommand(cmd string, stdin []byte) string {
	if stdin == nil {
		return cmd
	}
	return "printf '%s' " + shellQuote(string(stdin)) + " | {\n" + cmd + "\n}"
}

// stdinRefused says why a machine could not be given stdin for cmd ("" = it
// can). It is asked before a machine is touched.
func stdinRefused(m *ensureMachine, cmd string, stdin []byte) string {
	if m.guest == "" {
		return ""
	}
	if n := len(shellQuote(guestStdinCommand(cmd, stdin))); n > ensureGuestArgMax {
		return fmt.Sprintf("the captured state (%d bytes) could not be handed back to the undo in a guest: its command line would be %d bytes, and at most %d are sent", len(stdin), n, ensureGuestArgMax)
	}
	return ""
}

func (realEnsureIO) run(m *ensureMachine, step, cmd string, stdin []byte, deadline time.Duration) stepResult {
	start := time.Now()
	if m.guest == "" {
		if stdin != nil && len(stdin) == 0 {
			// No bytes on the wire is no stdin at all: the command would read
			// the session's terminal. An empty state is an end of file.
			cmd = "{\n" + cmd + "\n} </dev/null"
		}
		return stepOf(runOnSession(m.host.t, ensureJob(step, cmd, stdin, deadline), ensureRunPolicy), start)
	}
	return stepOf(guestRunFn(m.host.label, m.host.t.Sock, m.host.t.Info.SID, m.guest, ensureJob(step, guestStdinCommand(cmd, stdin), nil, deadline), ensureRunPolicy), start)
}

func (realEnsureIO) capture(m *ensureMachine, step, cmd string, deadline time.Duration) ([]byte, stepResult) {
	start := time.Now()
	job := ensureJob(step, captureCommand(cmd), nil, deadline)
	if m.guest != "" {
		return captureOf(guestRunFn(m.host.label, m.host.t.Sock, m.host.t.Info.SID, m.guest, job, inlinePolicy{Limit: math.MaxInt32, Stderr: true}), start)
	}
	r := runOnSession(m.host.t, job, ensureRunPolicy)
	if !stepOf(r, start).ok() {
		return nil, stepOf(r, start)
	}
	lines, err := readState(m.host.t, r.Seq, r.StdoutLines)
	if err != nil {
		s := stepOf(r, start)
		s.Error = "its output could not be read back whole: " + oneLine(err.Error(), 200)
		return nil, s
	}
	r.Stdout, r.StdoutTruncated = lines, r.StdoutLines-len(lines)
	return captureOf(r, start)
}

// readState reads the recorded stdout of a command in pages, and stops once
// it is past the bound of a state (captureOf then refuses it).
func readState(t eachTarget, seq, total int) ([]string, error) {
	conn, err := protocol.DialDaemonTimeout(t.Sock, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	enc, dec := protocol.NewEncoder(conn), protocol.NewDecoder(conn)
	const page = 2000
	var lines []string
	size := 0
	for {
		part, err := fetchStream(enc, dec, t.Info.SID, seq, "stdout", len(lines), page)
		if err != nil {
			return nil, err
		}
		for _, l := range part {
			size += len(l) + 1
		}
		lines = append(lines, part...)
		if size > ensureStateMax+len(captureMark)+1 {
			return lines, nil
		}
		if len(part) < page {
			break
		}
	}
	if len(lines) != total {
		return nil, fmt.Errorf("the daemon counted %d line(s) and returned %d", total, len(lines))
	}
	return lines, nil
}

// captureOf is the row of a captureCommand, with every line of its stdout, as
// a captured state: the bytes the command printed, or an error that says why
// they are not known.
func captureOf(r eachResult, start time.Time) ([]byte, stepResult) {
	s := stepOf(r, start)
	if !s.ok() {
		return nil, s
	}
	state, marked := bytes.CutSuffix([]byte(strings.Join(r.Stdout, "\n")), []byte(captureMark))
	switch {
	case len(state) > ensureStateMax:
		s.Error = fmt.Sprintf("the state it prints is more than %d bytes: it could not be kept for the undo", ensureStateMax)
	case r.AgentTruncated || r.StdoutTruncated > 0 || !marked:
		// Not marked: cut short, or something went on printing after its end.
		s.Error = "the state it prints did not come back whole: it could not be kept for the undo"
	case bytes.ContainsRune(state, utf8.RuneError):
		// The transport replaces what is not UTF-8 by U+FFFD.
		s.Error = "the state it prints is not valid UTF-8: it could not be kept exactly for the undo (print it encoded: base64)"
	case bytes.IndexByte(state, 0) >= 0:
		s.Error = "the state it prints has a NUL byte: it could not be handed back to the undo (print it encoded: base64)"
	default:
		// The proof names a state by its digest and never shows it.
		s.Out = []string{fmt.Sprintf("sha256:%s %d bytes", sha256Hex(state), len(state))}
		return state, s
	}
	s.Out = nil
	return nil, s
}

// stepOf is a fan-out row as a step's result. A negative exit code is the
// daemon's way to say that there is none. Unless the row says that it is known
// not to be running, it may still run: on a host too, where its shell went
// away under it and it need not have gone with it.
func stepOf(r eachResult, start time.Time) stepResult {
	s := stepResult{RC: r.RC, TimedOut: r.TimedOut, MS: time.Since(start).Milliseconds()}
	if r.RC == nil || *r.RC < 0 {
		s.RC = nil
		s.Error = oneLine(firstNonEmpty(r.Error, r.ErrorCode, "no result"), 300)
		s.MayRun = !r.notRunning
	} else if r.TimedOut && strings.Contains(r.Error, protocol.DeadlineWentOn) {
		s.MayRun = true
	}
	out := append(append([]string{}, r.Stdout...), r.Stderr...)
	if len(out) > ensureOutLines {
		out = out[len(out)-ensureOutLines:]
	}
	s.Out = out
	return s
}

// read asks the daemon for the file as its account may read it (in a guest
// the agent's, root): it never adds sudo. A file is absent only when the
// daemon's code says so, or the errno an older daemon words for this path.
func (realEnsureIO) read(m *ensureMachine, path string, deadline time.Duration) (fileRead, error) {
	conn, err := protocol.DialDaemonTimeout(m.host.t.Sock, 5*time.Second)
	if err != nil {
		return fileRead{}, err
	}
	defer conn.Close()
	var resp *protocol.Response
	if m.guest == "" {
		conn.SetDeadline(time.Now().Add(deadline))
		r, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpPull, SID: m.host.t.Info.SID, Path: path, NoFollow: true})
		if err != nil {
			return fileRead{}, err
		}
		if r.Op == protocol.OpError {
			return notRead(daemonError(r), protocol.HostPullErrno(path, r.Error))
		}
		resp = r
	} else {
		resp, err = guestRequest(conn, m.host.t.Info.SID, &protocol.Request{Op: protocol.OpGuestPull, VM: m.guest, Path: path, NoFollow: true}, deadline)
		if err != nil {
			return notRead(err, protocol.AgentOpenErrno(path, err.Error()))
		}
	}
	return fileOf(path, resp)
}

// notLookedAt is why a daemon's answer says nothing of the path itself, when
// the daemon gives no reason.
const notLookedAt = "the daemon there does not say whose a file is, its mode, or whether the path is a symlink (it is older than this client, or guest-exec is disabled in the guest)"

// fileOf is a pull's answer as a file. A daemon that does not know no_follow
// answers as to any pull: with none of what was asked for.
func fileOf(path string, resp *protocol.Response) (fileRead, error) {
	fi := resp.File
	switch {
	case fi != nil && fi.Link != "":
		return fileRead{Link: fi.Link}, nil
	case fi != nil && fi.Absent:
		return fileRead{Absent: true}, nil
	case fi != nil && fi.SHA256 != "" && fi.SHA256 != sha256Hex(resp.Data):
		return fileRead{}, fmt.Errorf("%s: what arrived is not what the daemon read (checksum mismatch)", path)
	}
	fr := fileRead{Data: resp.Data}
	if fi != nil {
		fr.Attrs, fr.NoKeep = fi.Attrs, fi.NoKeep
	}
	if fr.Attrs == nil {
		fr.Unseen = notLookedAt
		if resp.Guest != nil && resp.Guest.Note != "" {
			fr.Unseen = oneLine(resp.Guest.Note, 200)
		}
	}
	return fr, nil
}

// notRead is a failed read: an absent file, or the error, with
// protocol.ErrFileDenied when the account may not read it. worded is the
// class of the error's text, for a daemon that sent no code.
func notRead(err error, worded string) (fileRead, error) {
	code := firstNonEmpty(errCode(err), worded)
	switch code {
	case protocol.ErrFileAbsent:
		// ENOENT is what a symlink that leads nowhere gives too. A daemon that
		// looked at the path itself answers with absent and not with an error.
		return fileRead{Absent: true, Unseen: notLookedAt}, nil
	case protocol.ErrFileDenied:
		return fileRead{}, &codedError{Code: code, Msg: err.Error()}
	}
	return fileRead{}, err
}

func (realEnsureIO) write(m *ensureMachine, path string, data []byte, mode uint32, attrs *protocol.FileAttrs, deadline time.Duration) error {
	if attrs != nil {
		mode = attrs.Mode & 0o777 // for reading only: attrs says it whole
	}
	conn, err := protocol.DialDaemonTimeout(m.host.t.Sock, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	var resp *protocol.Response
	if m.guest == "" {
		conn.SetDeadline(time.Now().Add(deadline))
		resp, err = protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpPush, SID: m.host.t.Info.SID, Path: path, Data: data, Mode: mode, NoFollow: true, Attrs: attrs})
		err = sentErr(err, true)
		if err == nil && resp.Op == protocol.OpError {
			err = errors.New(resp.Error)
		}
	} else {
		resp, err = guestRequest(conn, m.host.t.Info.SID, &protocol.Request{Op: protocol.OpGuestPush, VM: m.guest, Path: path, Data: data, Mode: mode, NoFollow: true, Attrs: attrs}, deadline)
		err = sentErr(err, lostAnswer(err))
		if err == nil && resp.Guest != nil && resp.Guest.Note != "" {
			// The daemon's one note on a push: written, but not as asked.
			err = fmt.Errorf("%s: %s", path, oneLine(resp.Guest.Note, 200))
		}
	}
	if err != nil {
		return err
	}
	// The daemon reports the digest of what it wrote: it must be ours.
	if resp.File != nil && resp.File.SHA256 != "" && resp.File.SHA256 != sha256Hex(data) {
		return fmt.Errorf("%s: the daemon wrote %s, not the %s sent", path, resp.File.SHA256, sha256Hex(data))
	}
	return nil
}

// lostAnswer says whether a guest request failed with no answer from the
// daemon: protocol.SendRequest's own error, not one the daemon worded.
func lostAnswer(err error) bool {
	return err != nil && (strings.HasPrefix(err.Error(), "send request: ") || strings.HasPrefix(err.Error(), "read response: "))
}

func (realEnsureIO) sshKeys(m *ensureMachine, action, user string, keys []string, deadline time.Duration) ([]string, error) {
	if m.guest == "" {
		return nil, errSSHNative
	}
	conn, err := protocol.DialDaemonTimeout(m.host.t.Sock, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	resp, err := guestRequest(conn, m.host.t.Info.SID, &protocol.Request{Op: protocol.OpGuestSSHKeys, VM: m.guest,
		SSHAction: action, SSHUser: user, SSHKeys: keys}, deadline)
	if err != nil {
		var ce *codedError
		if errors.As(err, &ce) && ce.Code == "agent_ssh_disabled" || strings.Contains(err.Error(), "predates the guest-agent transport") {
			return nil, errSSHNative
		}
		if action != "get" {
			err = sentErr(err, lostAnswer(err))
		}
		return nil, err
	}
	if resp.Guest == nil {
		return nil, fmt.Errorf("guest-ssh-keys: the daemon answered without a result")
	}
	return resp.Guest.SSHKeys, nil
}
