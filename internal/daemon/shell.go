package daemon

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

// ringBuffer is a simple circular buffer for PTY output lines, and the
// line the terminal has not ended yet.
type ringBuffer struct {
	mu    sync.Mutex
	lines []string
	cap   int
	pos   int
	full  bool
	// partial is the terminal's current line, up to maxPTYLine bytes: what
	// was written after the last newline. A prompt that a program writes to
	// the terminal itself (sudo's, ssh's) ends no line until it is answered.
	partial []byte
}

// newRingBuffer returns a buffer that keeps the last capacity lines.
func newRingBuffer(capacity int) *ringBuffer {
	return &ringBuffer{
		lines: make([]string, capacity),
		cap:   capacity,
	}
}

// Write appends one line, overwriting the oldest once the buffer is full.
func (rb *ringBuffer) Write(line string) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.writeLocked(line)
}

func (rb *ringBuffer) writeLocked(line string) {
	rb.lines[rb.pos] = line
	rb.pos = (rb.pos + 1) % rb.cap
	if rb.pos == 0 {
		rb.full = true
	}
}

// feed takes bytes as the terminal sent them: each newline ends the current
// line, which is kept with its ANSI sequences stripped; carriage returns are
// dropped. Past maxPTYLine the rest of a line is dropped: a stream that
// never ends a line (a progress bar redrawn with carriage returns for
// hours, a binary sent to the terminal) must not grow this buffer for as
// long as the session lives.
func (rb *ringBuffer) feed(chunk []byte) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	for _, b := range chunk {
		switch {
		case b == '\n':
			rb.writeLocked(stripANSI(string(rb.partial)))
			rb.partial = rb.partial[:0]
		case b == '\r':
		case len(rb.partial) < maxPTYLine:
			rb.partial = append(rb.partial, b)
		}
	}
}

// resetPartial drops the current line: a new shell starts on a line of its
// own.
func (rb *ringBuffer) resetPartial() {
	rb.mu.Lock()
	rb.partial = nil
	rb.mu.Unlock()
}

// pending is the terminal's current line, ANSI sequences stripped; "" when
// the last thing written ended a line.
func (rb *ringBuffer) pending() string {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return stripANSI(string(rb.partial))
}

// lastN returns up to the n most recent lines, oldest first.
func (rb *ringBuffer) lastN(n int) []string {
	rb.mu.Lock()
	defer rb.mu.Unlock()

	total := rb.pos
	if rb.full {
		total = rb.cap
	}
	if n > total {
		n = total
	}

	result := make([]string, n)
	start := rb.pos - n
	if start < 0 {
		if rb.full {
			start += rb.cap
		} else {
			start = 0
			n = rb.pos
			result = make([]string, n)
		}
	}

	for i := 0; i < n; i++ {
		idx := (start + i) % rb.cap
		result[i] = rb.lines[idx]
	}
	return result
}

// startShell launches a fresh bash on a new PTY for the given session dir.
//
// The returned channel is closed when the shell process has exited (a waiter
// goroutine reaps it). That is the only evidence of shell death the daemon
// acts on. A /proc sample (tpgid -1, a failed stat read) describes one moment
// and can be wrong about a live shell under load; a restart decided on one
// would kill a healthy shell in the middle of a command.
func startShell(sid string) (*exec.Cmd, *os.File, chan struct{}, error) {
	shell := exec.Command("/bin/bash", "--norc", "--noprofile")
	shell.Env = append(os.Environ(),
		"TERM=xterm-256color",
		"PS1=$ ",
		fmt.Sprintf("HAUNTTY_SID=%s", sid),
	)
	ptmx, err := pty.Start(shell)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("start pty: %w", err)
	}
	// A wide terminal keeps long lines of the terminal copy unwrapped. If
	// the size cannot be set the shell runs at the default size.
	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: 50, Cols: 200}); err != nil {
		log.Printf("session %s: terminal size not set: %v", sid, err)
	}
	exited := make(chan struct{})
	go func() {
		// The exit status of the session shell decides nothing: that it
		// exited is the fact, and closing the channel reports it.
		_ = shell.Wait()
		close(exited)
	}()
	return shell, ptmx, exited, nil
}

// writePTY serializes writes to the PTY and is safe across the PTY swap of a
// restart.
func (s *Session) writePTY(b []byte) error {
	_, err := s.typeInto(b)
	return err
}

// typeInto writes to the PTY and reports which shell received the bytes
// (shellGen). The write and the number come from one critical section, the
// one restart swaps the PTY in, so a command line is never attributed to a
// shell other than the one it was typed into.
func (s *Session) typeInto(b []byte) (int, error) {
	s.ptyMu.Lock()
	defer s.ptyMu.Unlock()
	if s.pty == nil {
		return s.shellGen, fmt.Errorf("pty closed")
	}
	_, err := s.pty.Write(b)
	return s.shellGen, err
}

// nudge types keystrokes at a shell that is being interrupted, answered or
// told to source the wrapper again. If the PTY is gone the write fails, and
// nothing is done about it here: the shell's waiter goroutine reports the
// exit and the caller's next step (a readiness wait, the next poll) acts on
// it.
func (s *Session) nudge(keys ...byte) {
	_ = s.writePTY(keys)
}

// maxPTYLine is the longest line kept for peek; see readPTY.
const maxPTYLine = 64 << 10

// readPTY continuously reads from the given PTY and distributes output. It is
// bound to a specific PTY instance so a restart (which closes the old PTY and
// opens a new one) cleanly retires the old reader.
func (s *Session) readPTY(ptmx *os.File) {
	buf := make([]byte, 4096)
	s.ptyBuf.resetPartial()

	for {
		n, err := ptmx.Read(buf)
		if err != nil {
			return
		}
		chunk := buf[:n]

		// Distribute to spectators (non-blocking: a stuck spectator must never
		// stall the PTY drain, which would back-pressure and freeze the shell).
		s.watchMu.Lock()
		alive := s.watchers[:0]
		for _, w := range s.watchers {
			if writeNonBlocking(w, chunk) {
				alive = append(alive, w)
			}
		}
		s.watchers = alive
		s.watchMu.Unlock()

		// Lines for peek.
		s.ptyBuf.feed(chunk)
	}
}

// writeNonBlocking writes to a spectator with a short deadline when possible,
// so a slow/blocked watcher is dropped instead of stalling the session.
func writeNonBlocking(w io.Writer, b []byte) bool {
	type deadlineWriter interface{ SetWriteDeadline(time.Time) error }
	if dw, ok := w.(deadlineWriter); ok {
		// A deadline that cannot be armed belongs to a connection that is
		// already closed; the write below then fails and drops the watcher.
		_ = dw.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := w.Write(b)
		_ = dw.SetWriteDeadline(time.Time{})
		return err == nil
	}
	_, err := w.Write(b)
	return err == nil
}

// terminalLines returns the last n lines of PTY output, without the
// wrapper's bookkeeping. With current, the line the terminal has not ended
// yet is the last of them when it holds anything.
func (s *Session) terminalLines(n int, current bool) []string {
	raw := s.ptyBuf.lastN(s.ptyBuf.cap)
	if current {
		if p := s.ptyBuf.pending(); p != "" {
			raw = append(raw, p)
		}
	}
	filtered := make([]string, 0, len(raw))
	for _, line := range raw {
		if isWrapperNoise(line) {
			continue
		}
		filtered = append(filtered, line)
	}
	if n < len(filtered) {
		filtered = filtered[len(filtered)-n:]
	}
	return filtered
}

// isWrapperNoise reports whether a PTY line is internal wrapper bookkeeping
// that should be hidden from peek output.
func isWrapperNoise(line string) bool {
	t := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(t, "### CMD "), strings.HasPrefix(t, "### END "):
		return true
	case strings.HasPrefix(t, "$ source ") && strings.Contains(t, ".hauntty_wrapper.sh"):
		return true
	case strings.HasPrefix(t, "$ __hauntty_exec "):
		return true
	case strings.HasPrefix(t, "__hauntty_dir="):
		return true
	}
	return false
}

// AddWatcher adds a spectator writer.
func (s *Session) AddWatcher(w io.Writer) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	s.watchers = append(s.watchers, w)
}

// PID returns the current shell PID (0 if unavailable).
func (s *Session) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shell != nil && s.shell.Process != nil {
		return s.shell.Process.Pid
	}
	return 0
}

// shellRunning reports whether the shell process is still alive: its waiter
// goroutine has not seen it exit. Deterministic — no /proc read, so neither a
// transient read error nor an odd tpgid can make a live shell look dead.
func (s *Session) shellRunning() bool {
	s.mu.Lock()
	exited := s.exited
	s.mu.Unlock()
	if exited == nil {
		return false
	}
	select {
	case <-exited:
		return false
	default:
		return true
	}
}

// restartShell is how restart starts the new shell: a variable so that a
// test can hold a restart in flight, or make it fail.
var restartShell = startShell

// errSessionKilled is what restart returns for a session that was ended on
// purpose: it stays ended.
var errSessionKilled = errors.New("session killed")

// restart rebuilds the shell in place after it has died, preserving the SID,
// directory, and sequence counter so the session stays addressable. Shell
// state (cwd, env, shell vars) is necessarily lost — the shell exited — and the
// cwd resets to HOME. Returns an error if a fresh shell cannot be started.
//
// Single-flight: a killed session never restarts, and concurrent death
// detections collapse to one rebuild. A caller that finds a rebuild in
// flight waits for it and returns its result, so it never takes a shell for
// restored before it is, or one that failed to start for alive.
func (s *Session) restart() error {
	s.mu.Lock()
	if s.killed {
		s.mu.Unlock()
		return errSessionKilled
	}
	if f := s.restarting; f != nil {
		s.mu.Unlock()
		<-f.done
		return f.err
	}
	f := &restartFlight{done: make(chan struct{})}
	s.restarting = f
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.restarting = nil
		s.mu.Unlock()
		close(f.done)
	}()
	f.err = s.rebuildShell()
	return f.err
}

// restartFlight is one rebuild of a session's shell: done is closed when it
// has finished, and err is its result from then on.
type restartFlight struct {
	done chan struct{}
	err  error
}

// rebuildShell is restart's work: a new shell on a new PTY in place of the
// dead one.
func (s *Session) rebuildShell() error {
	shell, ptmx, exited, err := restartShell(s.SID)
	if err != nil {
		return err
	}

	// The new shell takes over the PTY and the generation moves with it, in
	// one critical section. Commands typed into the old shell are orphaned
	// from here on (Session.orphaned): each one's monitor closes its record
	// and reports it, so none of them waits for a shell that is gone.
	s.ptyMu.Lock()
	oldPty := s.pty
	s.pty = ptmx
	s.shellGen++
	s.ptyMu.Unlock()
	if oldPty != nil {
		oldPty.Close() // retires the previous readPTY goroutine
	}

	s.mu.Lock()
	oldShell := s.shell
	s.shell = shell
	s.exited = exited
	s.cwd = os.Getenv("HOME")
	if !s.killed {
		s.dead = false
	}
	s.mu.Unlock()

	if oldShell != nil && oldShell.Process != nil {
		oldShell.Process.Kill() // its waiter goroutine reaps it
	}

	s.writePIDFile()
	go s.readPTY(ptmx)

	if err := s.injectWrapper(); err != nil {
		s.markDead()
		return fmt.Errorf("restart wrapper injection: %w", err)
	}
	return nil
}

// rebuild replaces the shell on a recovery path. If that fails too the
// session cannot run anything: it is marked dead, which `list` shows and
// which makes the next exec fail with a message that says so.
func (s *Session) rebuild(why string) {
	if err := s.restart(); err != nil && !errors.Is(err, errSessionKilled) {
		log.Printf("session %s: %s and a new shell could not be started: %v", s.SID, why, err)
		s.markDead()
	}
}
