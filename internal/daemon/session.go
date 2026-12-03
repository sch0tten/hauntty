package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// Session represents a persistent shell session with a PTY.
type Session struct {
	SID      string
	Name     string // memorable alias (adjective-noun); assigned by the controller at registration, immutable after
	User     string
	Hostname string
	IP       string
	Created  time.Time
	Dir      string // ~/.hauntty/<sid>

	mu         sync.Mutex // guards seq, cwd, dead, running, last, shell, restarting, killed
	seq        int
	cwd        string
	dead       bool
	restarting *restartFlight // the rebuild in flight (shell.go, restart), nil when none
	killed     bool
	running    map[int]*commandState // seq -> state; see commandState for what is kept and for how long
	last       commandSummary        // the most recently started command, for `list`
	shell      *exec.Cmd
	exited     chan struct{} // closed by the waiter goroutine when THIS shell process has exited
	lastActive time.Time     // last exec/input on this session; zero = never (reads as Created)

	ptyMu    sync.Mutex // guards pty and shellGen, and serializes writes
	pty      *os.File
	shellGen int // counts the shells this session has had; restart increments it with the PTY swap

	ptyBuf   *ringBuffer // circular buffer of recent PTY output
	watchers []io.Writer // spectators receiving raw PTY bytes
	watchMu  sync.Mutex

	// killGrace is how long a deadline's SIGTERM gets before the SIGKILL
	// (defaultKillGrace). Set when the session is made; a test shortens it
	// before it runs a command.
	killGrace time.Duration
}

// commandState tracks one command of a session from the moment it is sent to the
// shell. An entry stays in Session.running only while something still needs
// it: until the command has ended and, if its output is to be masked, until
// the masks are written. After that the record on disk (cmd.<seq>/) is the
// only state, so the table is bounded by the commands in flight and does not
// grow with the session's history. A record whose masking failed keeps its
// entry: forgetting it would make the record readable.
type commandState struct {
	Seq       int
	StartTime time.Time
	Done      bool
	RC        int
	// Unmasked is true from the moment a command whose output is to be
	// masked starts until the masks have been written. While it is set the
	// record on disk may hold the secret, so it is not served.
	Unmasked bool
	// shellGen is the shell the command line was typed into (Session.shellGen
	// at that moment). A command whose shell has been replaced can never
	// finish.
	shellGen int
}

// commandSummary is what `list` shows of the most recently started command: its
// first line, clipped, and when it started. The full text is in the record.
type commandSummary struct {
	line string
	at   time.Time
}

// sidAttempts bounds the search for a session ID that is not taken. With
// 2^32 IDs, a second attempt is already rare; needing all of them means the
// directory cannot be created for another reason, and that error is returned.
const sidAttempts = 16

// generateSID returns a random session ID: eight hex digits, the shape every
// validator of a SID on the client and in the bootstrap expects. crypto/rand
// does not return an error: if the system's random source fails, the Go
// runtime ends the process.
func generateSID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// claimSessionDir picks a session ID and creates its directory. The ID space
// is 32 bits, so an ID can repeat on a host that has had many sessions. The
// directory is the claim: it is created with Mkdir, which fails if the name
// exists, so a new session never takes the ID, the socket name or the records
// of a session that is running or that ran before under this base directory.
func claimSessionDir(baseDir string, newSID func() string) (sid, dir string, err error) {
	if err := os.MkdirAll(baseDir, stateDirMode); err != nil {
		return "", "", fmt.Errorf("create session dir: %w", err)
	}
	for i := 0; i < sidAttempts; i++ {
		sid = newSID()
		dir = filepath.Join(baseDir, sid)
		err = os.Mkdir(dir, stateDirMode)
		if err == nil {
			return sid, dir, nil
		}
		if !os.IsExist(err) {
			break
		}
	}
	return "", "", fmt.Errorf("create session dir: %w", err)
}

// NewSession creates a new persistent shell session.
func NewSession(baseDir string) (*Session, error) {
	sid, dir, err := claimSessionDir(baseDir, generateSID)
	if err != nil {
		return nil, err
	}

	shell, ptmx, exited, err := startShell(sid)
	if err != nil {
		osguard.RemoveAll(dir)
		return nil, err
	}

	hostname, _ := os.Hostname()
	user := os.Getenv("USER")

	// SSH_CONNECTION = "client_ip client_port server_ip server_port"
	var serverIP string
	if sshConn := os.Getenv("SSH_CONNECTION"); sshConn != "" {
		parts := strings.Fields(sshConn)
		if len(parts) >= 3 {
			serverIP = parts[2]
		}
	}

	s := &Session{
		SID:      sid,
		User:     user,
		Hostname: hostname,
		IP:       serverIP,
		Created:  time.Now().UTC(),
		Dir:      dir,
		shell:    shell,
		exited:   exited,
		pty:      ptmx,
		cwd:      os.Getenv("HOME"),
		running:  make(map[int]*commandState),
		ptyBuf:   newRingBuffer(1000),

		killGrace: defaultKillGrace,
	}

	s.writePIDFile()

	// session.log exists, with the daemon's mode, from the session's first
	// moment. It is appended to with O_CREATE, so a failure here costs
	// nothing but is worth a line in the daemon log.
	if err := os.WriteFile(filepath.Join(dir, "session.log"), nil, stateFileMode); err != nil {
		log.Printf("session %s: session.log not created: %v", sid, err)
	}

	// Start PTY reader bound to this PTY instance.
	go s.readPTY(ptmx)

	// Inject the exec wrapper and confirm the shell sourced it.
	if err := s.injectWrapper(); err != nil {
		shell.Process.Kill()
		ptmx.Close()
		osguard.RemoveAll(dir)
		return nil, fmt.Errorf("wrapper injection: %w", err)
	}

	return s, nil
}

// writePIDFile records the shell's pid for an operator looking at the session
// directory. Nothing in hauntty reads the file back, so a failed write is
// logged and changes nothing.
func (s *Session) writePIDFile() {
	pid := 0
	if s.shell != nil && s.shell.Process != nil {
		pid = s.shell.Process.Pid
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "hauntty.pid"), []byte(fmt.Sprintf("%d", pid)), stateFileMode); err != nil {
		log.Printf("session %s: pid file not written: %v", s.SID, err)
	}
}

// Seq returns the current (last-assigned) sequence number.
func (s *Session) Seq() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// ClaimSeq assigns the sequence number of a new command: the next one when
// want is 0, or want itself when the peer names one (claimSeqLocked).
func (s *Session) ClaimSeq(want int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimSeqLocked(want)
}

// maxSeqSkip is how far past the session's last sequence number a peer may
// name the next one. The hauntty client never names one; the bound keeps a
// peer from pushing the counter to where the next assigned number would
// overflow, or record names grow without end.
const maxSeqSkip = 1_000_000

// errSeqUsed and errSeqRange are why claimSeqLocked refused a number.
var (
	errSeqUsed  = errors.New("a record is never written twice")
	errSeqRange = fmt.Errorf("a named seq may be at most %d above the last one", maxSeqSkip)
)

// claimSeqLocked is ClaimSeq with s.mu held. A named number has to be above
// every number this session has assigned, because a sequence number is the
// name of a record (cmd.<seq>/) and a number that was used before would let
// a peer write over that record; and at most maxSeqSkip above the last one.
func (s *Session) claimSeqLocked(want int) (int, error) {
	if want == 0 {
		s.seq++
		return s.seq, nil
	}
	if want <= s.seq {
		return 0, fmt.Errorf("seq %d is not above the session's last seq %d: %w", want, s.seq, errSeqUsed)
	}
	if want-s.seq > maxSeqSkip {
		return 0, fmt.Errorf("seq %d is more than %d above the session's last seq %d: %w", want, maxSeqSkip, s.seq, errSeqRange)
	}
	s.seq = want
	return want, nil
}

// errSessionBusy is Admit's refusal of a command on a busy session.
var errSessionBusy = errors.New("session is busy")

// Admission is what Admit decided about one command.
type Admission struct {
	Seq     int       // the command's number, reserved in the session's table
	BusySeq int       // the command it was admitted (or refused) behind; 0 = none
	BusyAt  time.Time // when that command started
}

// Admit decides whether a new command may be sent to the session, and if so
// gives it its number and reserves its place, under one hold of the lock.
// Two requests that arrive together therefore cannot both see an idle
// session: the first one admitted is running for the second.
//
// With refuseIfBusy a session that has a command not yet done refuses with
// errSessionBusy (and BusySeq says which); without it the command is
// admitted to queue behind that one. want is the number the peer named, 0
// for the next one (claimSeqLocked). quiet marks the command's output as
// waiting for its masks from this moment on (commandState.Unmasked).
//
// The reservation is completed by ExecWith, which removes it again if the
// command could not be sent; an admitted command is always handed to it.
func (s *Session) Admit(want int, refuseIfBusy, quiet bool) (Admission, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a Admission
	a.BusySeq, a.BusyAt = s.runningBeforeLocked()
	if a.BusySeq > 0 && refuseIfBusy {
		return a, errSessionBusy
	}
	seq, err := s.claimSeqLocked(want)
	if err != nil {
		return a, err
	}
	a.Seq = seq
	s.running[seq] = &commandState{Seq: seq, StartTime: time.Now().UTC(), Unmasked: quiet}
	return a, nil
}

// ExecOptions modifies how one command runs.
type ExecOptions struct {
	// Subshell isolates the session from the command's `exit` / `set -e`.
	Subshell bool
	// Stdin is fed to the command's standard input. It is never written to
	// cmdline, session.log, the PTY, or the corpus — the payload is for the
	// process, not the transcript (see ExecWith for the on-disk handling).
	Stdin []byte
	// Quiet keeps the command's output out of the PTY (peek/attach/ring
	// buffer), and out of what peek shows of a running command's record.
	// Used whenever the output is redacted after the fact: the wrapper
	// echoes into the PTY before the daemon sees the files.
	Quiet bool
}

// ExecWith sends a command to the shell. Without Subshell it runs inline:
// what it changes in the shell (cd, export, functions) stays for the next
// command.
//
// The command text goes to cmd.<seq>.pending (0600, it may hold secrets) and
// the wrapper reads it from there, so no shell metacharacter is interpreted
// on the way. A stdin payload goes to cmd.<seq>.stdin; the wrapper opens it
// as the command's stdin and removes the file before the command starts, so
// the payload is never part of a transcript and does not stay on disk.
//
// A command that could not be sent leaves nothing behind: no entry in the
// table (which would make the session report itself busy for good) and
// neither file (the stdin payload may be a secret).
func (s *Session) ExecWith(seq int, cmd string, opts ExecOptions) error {
	s.mu.Lock()
	if s.dead {
		delete(s.running, seq) // an Admit reservation, if there was one
		s.mu.Unlock()
		return fmt.Errorf("session shell has exited; spawn a new session or reconnect")
	}
	started := time.Now().UTC()
	// An admitted command already has its entry (Admit); a caller that did
	// not go through Admit gets one here.
	cs, ok := s.running[seq]
	if !ok {
		cs = &commandState{Seq: seq}
		s.running[seq] = cs
	}
	cs.StartTime, cs.Unmasked = started, opts.Quiet
	s.mu.Unlock()

	gen, err := s.sendCommand(seq, cmd, opts)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		delete(s.running, seq)
		return err
	}
	if cs, ok := s.running[seq]; ok {
		cs.shellGen = gen
	}
	s.last = commandSummary{line: clipCommand(cmd), at: started}
	return nil
}

// sendCommand writes the files of one command and types its wrapper line. It
// reports the shell that received the line. On failure it removes the files
// it wrote.
func (s *Session) sendCommand(seq int, cmd string, opts ExecOptions) (gen int, err error) {
	stdinFile := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.stdin", seq))
	cmdFile := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.pending", seq))
	defer func() {
		if err != nil {
			osguard.Remove(stdinFile)
			osguard.Remove(cmdFile)
		}
	}()
	// Stdin lands first so the wrapper always finds it before it runs.
	if len(opts.Stdin) > 0 {
		if err := os.WriteFile(stdinFile, opts.Stdin, 0600); err != nil {
			return 0, fmt.Errorf("write stdin file: %w", err)
		}
	}
	if err := os.WriteFile(cmdFile, []byte(cmd), 0600); err != nil {
		return 0, fmt.Errorf("write cmd file: %w", err)
	}
	mode := "inline"
	if opts.Subshell {
		mode = "sub"
	}
	quiet := ""
	if opts.Quiet {
		quiet = " q"
	}
	gen, err = s.typeInto([]byte(fmt.Sprintf("__hauntty_exec %d %s%s\n", seq, mode, quiet)))
	if err != nil {
		return 0, fmt.Errorf("send to the shell: %w", err)
	}
	return gen, nil
}

// clipCommand is the first line of a command, at most 120 bytes, with a mark
// when there was more.
func clipCommand(cmd string) string {
	line, _, multi := strings.Cut(cmd, "\n")
	if len(line) > 120 {
		return line[:117] + "..."
	}
	if multi {
		line += " …"
	}
	return line
}

// settleLocked records that seq has ended and drops its entry unless the
// record is still waiting for its masks. Caller holds s.mu.
func (s *Session) settleLocked(seq, rc int) {
	cs, ok := s.running[seq]
	if !ok {
		return
	}
	cs.Done, cs.RC = true, rc
	if !cs.Unmasked {
		delete(s.running, seq)
	}
}

// OutputUnmasked reports whether seq's recorded output is still waiting for
// its masks (see commandState.Unmasked).
func (s *Session) OutputUnmasked(seq int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.running[seq]
	return ok && cs.Unmasked
}

// markMasked records that seq's output has been masked and may be served.
func (s *Session) markMasked(seq int) {
	s.mu.Lock()
	if cs, ok := s.running[seq]; ok {
		cs.Unmasked = false
		if cs.Done {
			delete(s.running, seq)
		}
	}
	s.mu.Unlock()
}

// withdraw takes back a command that is still waiting in the shell's queue,
// without touching the shell or the command running ahead of it. It leaves a
// marker the wrapper checks when the queued line is finally read, and removes
// the stdin payload now, since nothing will consume it.
//
// It reports false when the command has already started (its record
// directory exists and the marker was not consumed): the caller then treats
// it as a running command.
func (s *Session) withdraw(seq int) bool {
	marker := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.withdrawn", seq))
	if err := os.WriteFile(marker, nil, stateFileMode); err != nil {
		return false
	}
	cmdDir := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq))
	if _, err := os.Stat(cmdDir); err == nil {
		// The wrapper reached this command at the same moment. Either it saw
		// the marker (and removes it within milliseconds) or it did not.
		for i := 0; i < 20; i++ {
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				break // consumed: withdrawn after all
			}
			time.Sleep(25 * time.Millisecond)
		}
		if osguard.Remove(marker) == nil {
			return false // still there: the command started without seeing it
		}
	}
	osguard.Remove(filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.stdin", seq)))
	return true
}

// markDone records that a command has ended although the wrapper wrote no
// exit code for it (a deadline, a shell that exited, a command that never
// started). While an entry is not done, every later command of the session
// counts as queued behind it and is not sampled: no status, no prompt
// detection, and no foreground group for its own deadline.
func (s *Session) markDone(seq, rc int) {
	s.mu.Lock()
	s.settleLocked(seq, rc)
	s.mu.Unlock()
}

// orphaned reports whether seq was typed into a shell that has since been
// replaced. Such a command can never finish: the shell that would have run
// it, or was running it, is gone.
func (s *Session) orphaned(seq int) bool {
	s.mu.Lock()
	cs, ok := s.running[seq]
	gen := 0
	if ok {
		gen = cs.shellGen
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	s.ptyMu.Lock()
	defer s.ptyMu.Unlock()
	return gen != s.shellGen
}

// tableSize is the number of commands the session is keeping state for.
func (s *Session) tableSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

// GetCWD returns the last known working directory.
func (s *Session) GetCWD() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwd
}

// SetCWD updates the cached working directory.
func (s *Session) SetCWD(cwd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cwd = cwd
}

// Touch records client activity on this session (exec, input). The daemon's
// orphan reaper and `list`'s idle column read it; a session's own output or
// background jobs do not count — only a client asking for something does.
func (s *Session) Touch() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

// LastActive is the last client activity, or the creation time if none yet.
func (s *Session) LastActive() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastActive.IsZero() {
		return s.Created
	}
	return s.lastActive
}

// IsAlive reports whether the session can still run commands.
func (s *Session) IsAlive() bool {
	s.mu.Lock()
	if s.dead {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	return s.shellRunning()
}

// markDead flags the session as no longer usable.
func (s *Session) markDead() {
	s.mu.Lock()
	s.dead = true
	s.mu.Unlock()
}

// isDead reports whether the session has been marked dead.
func (s *Session) isDead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dead
}

// RunningBefore reports the earliest command still running on the session
// (seq 0 = none) and when it started. Commands serialize in the shell, so a new
// exec issued now would queue behind it.
func (s *Session) RunningBefore() (int, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runningBeforeLocked()
}

// runningBeforeLocked is RunningBefore with s.mu held.
func (s *Session) runningBeforeLocked() (int, time.Time) {
	best := 0
	var at time.Time
	for sq, cs := range s.running {
		if !cs.Done && (best == 0 || sq < best) {
			best, at = sq, cs.StartTime
		}
	}
	return best, at
}

// lastCommand returns the most recently started command (first line, at most
// 120 bytes) and its start time; "" when the session has run nothing.
func (s *Session) lastCommand() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last.line, s.last.at
}

// isOldestRunning reports whether seq is the earliest still-running command on
// this session. Commands serialize within a session (the shell runs them in
// FIFO order), so a later command is queued until earlier ones finish; the
// monitor uses this to avoid observing another command's foreground group.
func (s *Session) isOldestRunning(seq int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sq, cs := range s.running {
		if sq < seq && !cs.Done {
			return false
		}
	}
	return true
}

// Kill terminates the session permanently (it will not auto-restart).
func (s *Session) Kill() error {
	s.mu.Lock()
	s.killed = true
	s.dead = true
	shell := s.shell
	s.mu.Unlock()

	if shell != nil && shell.Process != nil {
		shell.Process.Kill() // its waiter goroutine reaps it
	}
	s.ptyMu.Lock()
	if s.pty != nil {
		s.pty.Close()
		s.pty = nil
	}
	s.ptyMu.Unlock()
	return nil
}

// cmdState returns a copy of a command's bookkeeping (nil if unknown).
func (s *Session) cmdState(seq int) *commandState {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.running[seq]
	if !ok {
		return nil
	}
	c := *cs
	return &c
}
