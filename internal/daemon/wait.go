package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The wait handlers hold a goroutine for as long as the thing waited for
// takes, so each of them ends on the first of three events: the thing
// happened, the deadline passed, or the client that asked is gone (ctx). The
// first two are answered; the third has nobody left to answer.

const (
	// waitTick is how often a wait on a pid or a command looks again.
	waitTick = 200 * time.Millisecond
	// waitFileTick is how often a wait on a file looks again.
	waitFileTick = 500 * time.Millisecond
	// waitFileChunk bounds what one look at a file reads.
	waitFileChunk = 64 << 20
	// maxCarriedLine bounds two things about a line of unknown length: how
	// much of an unterminated line wait --file carries to its next look, and
	// how much of a matched line is sent back. The match itself is tested on
	// the whole line read so far.
	maxCarriedLine = 64 << 10
)

// requestTimeout is the timeout a request asks for: 0 when it asks for none
// and the daemon's default applies, an error when it is outside what a
// daemon accepts (protocol.MaxTimeoutS says why there is a maximum).
func requestTimeout(req *protocol.Request) (time.Duration, error) {
	if req.TimeoutS < 0 || req.TimeoutS > protocol.MaxTimeoutS {
		return 0, fmt.Errorf("timeout_s %d is outside 0..%d (%s): for anything longer, wait again when this one returns",
			req.TimeoutS, protocol.MaxTimeoutS, time.Duration(protocol.MaxTimeoutS)*time.Second)
	}
	return time.Duration(req.TimeoutS) * time.Second, nil
}

// pause waits for d and reports true, or reports false as soon as ctx ends.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// handleWait blocks until a process exits, a command completes or a file
// has a matching line, then sends one response. The daemon waits where the
// thing is (its own /proc, the command's rc file, the file), so a client
// does not poll over ssh at an interval it has to guess.
func (d *Daemon) handleWait(ctx context.Context, enc *protocol.Encoder, sess *Session, req *protocol.Request) {
	timeout, err := requestTimeout(req)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "usage", Error: "wait: " + err.Error()})
		return
	}
	if timeout == 0 {
		timeout = DefaultHardDeadline
	}
	deadline := time.Now().Add(timeout)

	switch {
	case req.WaitPID > 0:
		waitPID(ctx, enc, req.WaitPID, deadline)
	case req.WaitFile != "":
		waitFile(ctx, enc, sess, req, deadline)
	case req.Seq > 0:
		d.waitSeq(ctx, enc, sess, req.Seq, deadline)
	default:
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "wait requires --pid, --seq or --file"})
	}
}

// waitPID answers when the process is gone (or a zombie: it has exited and
// only its parent's wait is missing).
func waitPID(ctx context.Context, enc *protocol.Encoder, pid int, deadline time.Time) {
	for {
		st, err := readProcessState(pid)
		if err != nil || st.State == 'Z' {
			enc.Encode(&protocol.Response{Op: protocol.OpDone, State: "exited"})
			return
		}
		if time.Now().After(deadline) {
			enc.Encode(&protocol.Response{Op: protocol.OpStatus, State: "timeout",
				Error: fmt.Sprintf("pid %d still running after wait deadline", pid)})
			return
		}
		if !pause(ctx, waitTick) {
			return
		}
	}
}

// waitSeq answers when command seq of the session has ended, with the same
// verdict its exec would have carried: the counts come from the record, so a
// client that lost its exec connection gets the whole of it.
func (d *Daemon) waitSeq(ctx context.Context, enc *protocol.Encoder, sess *Session, seq int, deadline time.Time) {
	cmdDir := filepath.Join(sess.Dir, fmt.Sprintf("cmd.%d", seq))
	if _, err := os.Stat(cmdDir); err != nil && sess.Seq() < seq && sess.cmdState(seq) == nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "no_such_seq",
			Error: fmt.Sprintf("session %s has no command %d (last seq is %d)", sessRef(sess), seq, sess.Seq())})
		return
	}
	verdict := func(rc int, cwd, note string) {
		// The monitor may still be masking the record; it finishes within a
		// moment of the command ending.
		d.controller.waitMonitorDone(sess.SID, seq, 5*time.Second)
		enc.Encode(&protocol.Response{
			Op:          protocol.OpDone,
			Seq:         seq,
			RC:          &rc,
			State:       protocol.StateDone,
			CWD:         cwd,
			StdoutLines: CountLines(filepath.Join(cmdDir, "stdout")),
			StderrLines: CountLines(filepath.Join(cmdDir, "stderr")),
			Error:       note,
		})
	}
	for {
		if done, rc, err := sess.Poll(seq); err == nil && done {
			verdict(rc, sess.LoadCWD(seq), "")
			return
		}
		if cs := sess.cmdState(seq); cs != nil && cs.Done {
			// Ended without an rc file: the deadline ended a shell builtin,
			// or the shell died.
			verdict(cs.RC, sess.GetCWD(), "command ended without writing an exit code (hard timeout or shell reset); rc -1")
			return
		}
		if time.Now().After(deadline) {
			enc.Encode(&protocol.Response{Op: protocol.OpStatus, Seq: seq, State: "timeout",
				Error: fmt.Sprintf("command %d still running after wait deadline", seq)})
			return
		}
		if !pause(ctx, waitTick) {
			return
		}
	}
}

// waitFile answers when a file exists and, with WaitMatch, when one of its
// lines matches: the gate for a job detached from the session (nohup,
// setsid), whose pid is not the session's to wait on.
//
// Existence is asked with stat and never by opening, so the path may be
// anything. Matching reads, and reads only a regular file: a FIFO or a
// device at the path is answered with an error at once (openRegular).
func waitFile(ctx context.Context, enc *protocol.Encoder, sess *Session, req *protocol.Request, deadline time.Time) {
	path, err := resolvePath(sess, req.WaitFile)
	if err != nil {
		enc.Encode(&protocol.Response{Op: protocol.OpError, Error: err.Error()})
		return
	}
	var tail *fileTail
	if req.WaitMatch != "" {
		re, err := regexp.Compile(req.WaitMatch)
		if err != nil {
			enc.Encode(&protocol.Response{Op: protocol.OpError, Error: fmt.Sprintf("--match: %v", err)})
			return
		}
		tail = &fileTail{path: path, re: re}
	}
	for {
		if tail == nil {
			if _, err := os.Stat(path); err == nil {
				enc.Encode(&protocol.Response{Op: protocol.OpDone, State: "exists", DataLines: []string{path}})
				return
			}
		} else {
			line, matched, err := tail.look()
			var special *notRegularError
			if errors.As(err, &special) {
				enc.Encode(&protocol.Response{Op: protocol.OpError,
					Error: fmt.Sprintf("wait --file --match reads regular files; %s is %s", path, special.kind)})
				return
			}
			if matched {
				enc.Encode(&protocol.Response{Op: protocol.OpDone, State: "matched", DataLines: []string{clipLine(line)}})
				return
			}
		}
		if time.Now().After(deadline) {
			what := "to appear"
			if tail != nil {
				what = "to contain a line matching " + req.WaitMatch
			}
			enc.Encode(&protocol.Response{Op: protocol.OpStatus, State: "timeout",
				Error: fmt.Sprintf("waited for %s %s; deadline reached", path, what)})
			return
		}
		if !pause(ctx, waitFileTick) {
			return
		}
	}
}

// fileTail reads a growing file for the first line that matches re. It
// remembers how far it has read, so each look costs what was appended since
// the one before and a log of any size is read once.
type fileTail struct {
	path    string
	re      *regexp.Regexp
	offset  int64  // bytes consumed so far
	partial string // the unterminated end of what was read, at most maxCarriedLine of it
}

// look reads what the file gained since the last look, at most
// waitFileChunk of it, and reports the first matching line. A file that is
// not there or cannot be read yet is no match and no error (the wait goes
// on); a path that is not a regular file is a notRegularError.
func (t *fileTail) look() (line string, matched bool, err error) {
	f, st, err := openRegular(t.path)
	if err != nil {
		var special *notRegularError
		if errors.As(err, &special) {
			return "", false, err
		}
		return "", false, nil
	}
	defer f.Close()
	if st.Size() < t.offset {
		t.offset, t.partial = 0, "" // truncated or replaced: start over
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return "", false, nil
	}
	// A read error leaves what was read before it: those bytes are consumed
	// and the next look goes on from there.
	buf, _ := io.ReadAll(io.LimitReader(f, waitFileChunk))
	t.offset += int64(len(buf))
	lines := strings.Split(t.partial+string(buf), "\n")
	t.partial = lines[len(lines)-1] // an unterminated last line is tested again once it has grown
	for _, l := range lines[:len(lines)-1] {
		if t.re.MatchString(l) {
			return l, true, nil
		}
	}
	if t.partial != "" && t.re.MatchString(t.partial) {
		return t.partial, true, nil
	}
	// A file that never ends a line (a binary, one endless record) is not
	// carried whole from look to look: its tail is.
	if len(t.partial) > maxCarriedLine {
		t.partial = t.partial[len(t.partial)-maxCarriedLine:]
	}
	return "", false, nil
}

// clipLine returns line, cut to maxCarriedLine with a note saying so.
func clipLine(line string) string {
	if len(line) <= maxCarriedLine {
		return line
	}
	return line[:maxCarriedLine] + fmt.Sprintf(" … [%d more bytes not shown]", len(line)-maxCarriedLine)
}
