package daemon

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Guest-exec replies: bounded in the guest, compressed where it can be.
//
// A command run over the guest agent is captured in the guest and comes back
// whole when it ends, base64 inside one JSON reply that libvirt carries. Two
// libvirt limits stand behind that reply (protocol.MaxGuestReply): past the
// smaller one the call fails, past the larger one libvirt drops the domain's
// agent channel and refuses every later agent call to it until the channel
// reconnects. So the commands whose output is the answer (guest exec, a
// census's script or guest binary, the collectors run over the agent) run in
// a wrapper that bounds their output INSIDE the guest, before the agent
// captures a byte, and, where the guest has gzip, compresses it first. The
// caller gets the bytes, the lines and the exit code it would have got
// without the wrapper, up to the bound; past it, the output is cut and the
// reply says how much the command wrote and how much came back.
//
// The rules, each one a reason this file is shaped as it is:
//
//   - The bound is enforced where the output is made. Each stream is passed
//     through `head -c` at its share of protocol.MaxGuestReply (stderr a
//     quarter, stdout the rest less a frame for the marks: GuestReplyCaps),
//     and what is past it is read
//     and dropped, so the command never meets a closed pipe and its exit
//     status stays its own. `tee` hands a copy of each stream to `wc -c`, so
//     the reply says how many bytes the command wrote, exactly. Compressed,
//     the share is counted on the compressed bytes; plain, it is a 64th
//     smaller, the most gzip -1 adds to output that does not compress, so
//     that output under the plain share is never cut in either mode.
//   - Detection is by artifact: `command -v`, a PATH lookup that runs
//     nothing. The wrapper itself looks for gzip, so the first command to a
//     guest needs no round trip of its own, and agentProbe's existing round
//     trip looks too. A guest found without gzip is remembered
//     (guestReplies), and commands to it are sent with compression off until
//     the memory expires. A guest without head, tee, wc, cat or /dev/fd
//     cannot be bounded: the command is not run there, and the reply says so
//     (replyMarkNoCap).
//   - The exit status is the command's, never gzip's or head's. POSIX sh has
//     no pipefail, so the command's status is carried out of the pipeline on
//     a descriptor of its own and the wrapper exits with it. A command that
//     dies of signal N exits 128+N in both forms.
//   - The wrapper marks the first line of stdout with how the output follows
//     (replyMarkGzip or replyMarkPlain), and its last line (replyEnd) with
//     the exit status and the bytes each stream carried before the cut, so
//     a reply is never guessed at from its bytes. A reply without a mark or
//     an end, a stream that does not unpack, or bytes after a stream are an
//     error, never output: the command ran, and its answer is said to be
//     lost rather than replaced by garbage. The guest is then remembered as
//     plain.
//   - A guest is not trusted. What a reply unpacks to is bounded
//     (protocol.MaxGuestExecUnpacked, both streams together): a reply that
//     would unpack past it is refused, whatever its size on the wire, and
//     what the end line says is checked against what arrived.
//   - The wrapper writes nothing in the guest: its redirections name
//     descriptors and /dev/null, and tee's second copy goes to /dev/fd/8, a
//     pipe. A census stays read-only inside a guest.
//   - Commands of the daemon's own whose output is a few lines by
//     construction (hostname, a digest, a mode, a version) are not wrapped:
//     starting the wrapper's processes costs the guest a few milliseconds
//     that such a command would pay for nothing.
//   - The daemon flag --guest-gzip=false, or HAUNTTY_GUEST_GZIP=0 in its
//     environment (or that of an in-process census), switches compression
//     off; the bound stays. The flag sets the variable too, so the staged
//     census a session's shell runs is switched off with the daemon. capabilities reports guest_reply, guest ls and a
//     census report the agent's reply, and every guest exec result its own.

// The first line of a wrapped command's stdout.
const (
	replyMarkGzip  = "hauntty-reply gzip\n"
	replyMarkPlain = "hauntty-reply plain\n"
	// replyMarkNoCap is the whole stdout of a wrapper that found no way to
	// bound the command's output in this guest, and so did not run it.
	replyMarkNoCap = "hauntty-reply nocap\n"
	// replyEnd begins the last line of stdout: the command's exit status and
	// the bytes it wrote to stdout and to stderr, each "-" when it did not
	// reach the wrapper.
	replyEnd = "hauntty-reply end "
)

// gzipProbe prints gzipProbeYes when the guest has gzip on its PATH. It runs
// nothing: `command -v` is a lookup. It exits 0 either way, so it never
// fails the probe it is part of.
const (
	gzipProbe    = "if command -v gzip >/dev/null 2>&1; then echo gzip-yes; fi"
	gzipProbeYes = "gzip-yes"
)

// The shares of protocol.MaxGuestReply. replyFrame is room for the mark and
// the end line (a few dozen bytes); stderr gets a quarter, stdout the rest.
// A stream sent plain is cut a 64th earlier than its share (plainCap).
const (
	replyFrame    = 4 << 10
	replyShareErr = protocol.MaxGuestReply / 4
	replyShareOut = protocol.MaxGuestReply - replyShareErr - replyFrame
)

// plainCap is a share as the plain wrapper applies it.
func plainCap(share int) int { return share - share/64 }

// GuestReplyCaps are the bytes at which the wrapper cuts each stream: stdout
// and stderr counted compressed (where the guest has gzip), then plain. What
// the help and the documents state comes from here, not from a fraction.
func GuestReplyCaps() (stdout, stderr, plainStdout, plainStderr int) {
	return replyShareOut, replyShareErr, plainCap(replyShareOut), plainCap(replyShareErr)
}

// replyCap is where a stream is cut, as the wrapper of reply mode cuts it.
func replyCap(share int, reply string) int {
	if reply == protocol.ReplyGzip {
		return share
	}
	return plainCap(share)
}

// guestReplyScript wraps script for the guest; compress asks for gzip where
// the guest has it. In the guest:
//
//   - fd 3 and 4 are the agent's stdout and stderr;
//   - the command runs with stdout into one pipe and stderr into another.
//     Its redirections are made in a subshell that then execs it, so the
//     command sees fds 0, 1 and 2 only, as it would unwrapped, and no shell
//     that waits for it has one of the pipes as its stderr: dash reports a
//     child killed by a signal ("Terminated") on the stderr it has while it
//     waits;
//   - each pipe is read by k: tee, gzip when compressing, then head -c at
//     the stream's cap, after which cat reads the rest into /dev/null. tee's
//     second copy goes to fd 8, read by wc -c, which writes "o N" or "e N"
//     to fd 5;
//   - `echo $?` after the command writes its status to fd 5 too. fd 5 is a
//     pipe read by the last element of the pipeline, which collects the
//     three lines, writes the end line after everything else on fd 3, and
//     exits with the command's status. Every process of the two readers
//     holds fd 5, so the end line is written only when both streams are
//     done. POSIX sh has no pipefail; this needs none;
//   - the shells in between write their own messages to /dev/null, so
//     nothing but the streams and the marks reaches the agent.
func guestReplyScript(script string, compress bool) string {
	g := "0"
	if compress {
		g = "1"
	}
	return "c=" + shellQuote(script) + "\ng=" + g + "\n" + guestReplyBody
}

var guestReplyBody = `for t in head tee wc cat; do command -v "$t" >/dev/null 2>&1 || { echo 'hauntty-reply nocap'; exit 125; }; done
[ -d /dev/fd ] || { echo 'hauntty-reply nocap'; exit 125; }
if [ "$g" = 1 ] && command -v gzip >/dev/null 2>&1; then echo 'hauntty-reply gzip'; else g=0; echo 'hauntty-reply plain'; fi
k() { if [ "$g" = 1 ]; then tee /dev/fd/8 | gzip -1 | { head -c "$1"; exec cat >/dev/null; }; else tee /dev/fd/8 | { head -c "$2"; exec cat >/dev/null; }; fi; }
exec 3>&1 4>&2
{ { { (exec 2>&7 3>&- 4>&- 5>&- 6>&- 7>&-; exec /bin/sh -c "$c"); echo $? >&5; } 7>&1 >&6 | { { k ` +
	strconv.Itoa(replyShareErr) + ` ` + strconv.Itoa(plainCap(replyShareErr)) + ` >&4; } 8>&1 | { n=$(wc -c); echo "e $n"; } >&5; } >/dev/null 3>&- 6>&-; } 6>&1 | { { k ` +
	strconv.Itoa(replyShareOut) + ` ` + strconv.Itoa(plainCap(replyShareOut)) + ` >&3; } 8>&1 | { n=$(wc -c); echo "o $n"; } >&5; } 4>&-; } 5>&1 2>/dev/null | { r=; o=; e=; while read -r a b; do case $a in o) o=$b;; e) e=$b;; *) r=$a;; esac; done; echo "hauntty-reply end ${r:--} ${o:--} ${e:--}" >&3; [ -n "$r" ] || exit 125; exit "$r"; }`

// shReply is a finished guest shell command, as the caller sees it.
type shReply struct {
	stdout, stderr string
	rc             int
	truncated      bool               // cut in the guest at the bound, or by the agent
	cut            *protocol.GuestCut // how much was written and returned, when cut in the guest
	reply          string             // protocol.ReplyGzip or protocol.ReplyPlain
}

// errNoCap is a guest in which a command's output cannot be bounded.
var errNoCap = guestError{protocol.ErrGuestNoBound, errors.New("this guest lacks head, tee, wc, cat or /dev/fd, which hauntty needs to bound a command's output inside the guest before the agent captures it; the command was not run (an unbounded reply can cost the domain its agent channel)")}

// agentShReply runs a shell command in the guest with its output bounded
// there, compressed on the way back where the guest has gzip and
// compression is on. It answers as agentSh does; reply says which way the
// output came, and cut how much of it was cut.
func agentShReply(l agentCaller, dom libvirt.Domain, script string, deadline time.Duration) (shReply, error) {
	compress := guestReplyOn() && !guestReplies.isPlain(dom.UUID)
	raw, err := agentExecRaw(l, dom, "/bin/sh", []string{"-c", guestReplyScript(script, compress)}, deadline)
	if err != nil {
		return shReply{rc: -1}, err
	}
	w, err := unpackReply(raw, protocol.MaxGuestExecUnpacked)
	if err != nil {
		var over unpackBoundError
		switch {
		case errors.Is(err, errNoCap):
			return shReply{rc: -1}, err
		case errors.As(err, &over):
			// The guest's gzip works; the output is too large.
			return shReply{rc: -1}, guestError{protocol.ErrGuestUnpackBound, fmt.Errorf("the command ran (exit %d), but %w — bound the command's output (head/tail/grep) or move the file with 'hauntty guest pull'", raw.rc, err)}
		case !compress:
			return shReply{rc: -1}, guestError{protocol.ErrGuestReplyLost, fmt.Errorf("guest-exec reply: the command ran (exit %d), but its output did not arrive as the wrapper sent it (%w): none of it is returned", raw.rc, err)}
		}
		guestReplies.learn(dom.UUID, false)
		return shReply{rc: -1}, guestError{protocol.ErrGuestReplyLost, fmt.Errorf("guest-exec reply: the command ran (exit %d), but its compressed output could not be unpacked (%w): none of it is returned, and later commands to this guest return plain output", raw.rc, err)}
	}
	if compress {
		guestReplies.learn(dom.UUID, w.reply == protocol.ReplyGzip)
	}
	return shReply{
		stdout: string(w.stdout), stderr: string(w.stderr), rc: raw.rc,
		truncated: w.cut != nil || raw.outTrunc || raw.errTrunc, cut: w.cut, reply: w.reply,
	}, nil
}

// unpackBoundError is a compressed reply that would unpack past
// protocol.MaxGuestExecUnpacked.
type unpackBoundError struct{}

func (unpackBoundError) Error() string {
	return fmt.Sprintf("its output unpacks to more than %d MiB, the bound on a compressed guest reply", protocol.MaxGuestExecUnpacked>>20)
}

// unwrapped is what a wrapped command wrote, as unpackReply reads it back.
type unwrapped struct {
	stdout, stderr []byte
	reply          string
	cut            *protocol.GuestCut // nil: nothing was cut in the guest
}

// unpackReply turns what a wrapped command sent back into what the command
// wrote. limit bounds both streams together, unpacked. A stream cut at its
// cap in the guest, or by the agent at its capture limit (outTrunc,
// errTrunc), may end early: whatever unpacked up to the cut is returned.
func unpackReply(r execRaw, limit int) (unwrapped, error) {
	var w unwrapped
	var body []byte
	switch {
	case bytes.Equal(r.out, []byte(replyMarkNoCap)):
		return w, errNoCap
	case bytes.HasPrefix(r.out, []byte(replyMarkGzip)):
		w.reply, body = protocol.ReplyGzip, r.out[len(replyMarkGzip):]
	case bytes.HasPrefix(r.out, []byte(replyMarkPlain)):
		w.reply, body = protocol.ReplyPlain, r.out[len(replyMarkPlain):]
	default:
		return w, errors.New("the reply does not begin with the wrapper's mark")
	}
	data, end, err := splitReplyEnd(body, r.outTrunc)
	if err != nil {
		return unwrapped{}, err
	}
	outCap, errCap := replyCap(replyShareOut, w.reply), replyCap(replyShareErr, w.reply)
	if w.reply == protocol.ReplyGzip {
		stdout, rest, err := gunzipBounded(data, limit, r.outTrunc || len(data) >= outCap)
		if err != nil {
			return unwrapped{}, streamErr("stdout", err)
		}
		if len(rest) > 0 {
			return unwrapped{}, fmt.Errorf("stdout: %d bytes follow the compressed stream", len(rest))
		}
		stderr, rest, err := gunzipBounded(r.err, limit-len(stdout), r.errTrunc || len(r.err) >= errCap)
		if err != nil {
			return unwrapped{}, streamErr("stderr", err)
		}
		if len(rest) > 0 {
			return unwrapped{}, fmt.Errorf("stderr: %d bytes follow the compressed stream", len(rest))
		}
		w.stdout, w.stderr = stdout, stderr
	} else {
		if len(data) > outCap || len(r.err) > errCap {
			return unwrapped{}, fmt.Errorf("a stream is longer than the wrapper's cut (%d and %d bytes)", len(data), len(r.err))
		}
		w.stdout, w.stderr = data, r.err
	}
	if end == nil {
		// The agent cut stdout before the end line: what it cut is all
		// that is known.
		return w, nil
	}
	if end.rc < 0 {
		return unwrapped{}, errors.New("the command's exit status did not reach the wrapper")
	}
	if end.out >= 0 && end.out < len(w.stdout) || end.err >= 0 && end.err < len(w.stderr) {
		return unwrapped{}, fmt.Errorf("the reply holds more than the command wrote (%d and %d bytes, the end line says %d and %d)", len(w.stdout), len(w.stderr), end.out, end.err)
	}
	// A count the wrapper did not learn is taken for a cut when the stream
	// reached its cap.
	cutOut := end.out > len(w.stdout) || end.out < 0 && len(data) >= outCap
	cutErr := end.err > len(w.stderr) || end.err < 0 && len(r.err) >= errCap
	if cutOut || cutErr {
		w.cut = &protocol.GuestCut{
			StdoutBytes: int64(end.out), StdoutReturned: int64(len(w.stdout)),
			StderrBytes: int64(end.err), StderrReturned: int64(len(w.stderr)),
			Bound: protocol.MaxGuestReply,
		}
	}
	return w, nil
}

// replyEndLine is the wrapper's last line: the command's exit status and
// the bytes it wrote to each stream, -1 where the wrapper did not learn it.
type replyEndLine struct{ rc, out, err int }

// splitReplyEnd separates the stdout data from the end line that follows
// it. The end line is the last thing the wrapper writes, so it is found
// from the end; a reply the agent cut (cut) may have lost it, and then end
// is nil.
func splitReplyEnd(body []byte, cut bool) ([]byte, *replyEndLine, error) {
	i := bytes.LastIndex(body, []byte(replyEnd))
	if i < 0 {
		if cut {
			return body, nil, nil
		}
		return nil, nil, errors.New("the wrapper's end line is missing: the reply is not whole")
	}
	line, ok := bytes.CutSuffix(body[i+len(replyEnd):], []byte("\n"))
	f := strings.Fields(string(line))
	if !ok || len(f) != 3 || bytes.ContainsAny(line, "\n") {
		if cut {
			return body, nil, nil
		}
		return nil, nil, errors.New("the wrapper's end line is not one")
	}
	var end replyEndLine
	for j, p := range []*int{&end.rc, &end.out, &end.err} {
		if f[j] == "-" {
			*p = -1
			continue
		}
		n, err := strconv.Atoi(f[j])
		if err != nil || n < 0 {
			return nil, nil, fmt.Errorf("the wrapper's end line is not one: %q", line)
		}
		*p = n
	}
	return body[:i], &end, nil
}

func streamErr(stream string, err error) error {
	var over unpackBoundError
	if errors.As(err, &over) {
		return err
	}
	return fmt.Errorf("%s: %w", stream, err)
}

// gunzipBounded unpacks the one gzip member at the start of b, and returns
// it with the bytes after it. More than limit bytes unpacked is an
// unpackBoundError: the reader stops one byte past the limit, so a stream
// that unpacks to gigabytes costs limit+1 bytes. cut accepts a stream that
// ends early, as one cut at its cap or by the agent does.
func gunzipBounded(b []byte, limit int, cut bool) ([]byte, []byte, error) {
	if limit < 0 {
		limit = 0
	}
	br := bytes.NewReader(b) // an io.ByteReader: gzip reads no further than its member
	zr, err := gzip.NewReader(br)
	if err != nil {
		if cut && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, nil, nil
		}
		if errors.Is(err, io.EOF) {
			return nil, nil, errors.New("no compressed stream (the guest's gzip wrote nothing)")
		}
		return nil, nil, err
	}
	zr.Multistream(false)
	out, err := io.ReadAll(io.LimitReader(zr, int64(limit)+1))
	if len(out) > limit {
		return nil, nil, unpackBoundError{}
	}
	if err != nil {
		if cut && errors.Is(err, io.ErrUnexpectedEOF) {
			return out, nil, nil
		}
		return nil, nil, err
	}
	return out, b[len(b)-br.Len():], nil
}

// guestReplyOff is the daemon's --guest-gzip=false.
var guestReplyOff atomic.Bool

// SetGuestReplyCompression switches compressed guest replies on or off for
// this process. HAUNTTY_GUEST_GZIP=0 (or off, false, no) switches them off
// as well. Off is also written into the process's environment: a narrowed
// census is taken by a staged copy of the client's build in a session's
// shell, which this daemon started and which reads only the environment,
// so the switch reaches every guest command made on the host, and
// capabilities tells the truth about all of them.
func SetGuestReplyCompression(on bool) {
	guestReplyOff.Store(!on)
	if !on {
		_ = os.Setenv("HAUNTTY_GUEST_GZIP", "0") // cannot fail for a valid name and value
	}
}

func guestReplyOn() bool {
	if guestReplyOff.Load() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HAUNTTY_GUEST_GZIP"))) {
	case "0", "off", "false", "no":
		return false
	}
	return true
}

// guestReplyMode is what capabilities reports as guest_reply.
func guestReplyMode() string {
	if guestReplyOn() {
		return protocol.ReplyGzip
	}
	return protocol.ReplyPlain
}

// replyPlainTTL is how long a guest found without a working gzip is sent
// unwrapped commands before it is looked at again: gzip may be installed,
// and an unpack that failed once may have been a command that killed its
// own wrapper.
const replyPlainTTL = 10 * time.Minute

// replyBook remembers, per domain UUID, the guests whose replies come back
// plain. A guest that has gzip needs no memory: the wrapper looks each time.
type replyBook struct {
	mu    sync.Mutex
	plain map[libvirt.UUID]time.Time
}

var guestReplies = &replyBook{plain: map[libvirt.UUID]time.Time{}}

// isPlain says whether commands to this guest go unwrapped.
func (b *replyBook) isPlain(u libvirt.UUID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, ok := b.plain[u]
	return ok && time.Since(at) < replyPlainTTL
}

// learn records whether this guest has a working gzip and returns how its
// replies come back now.
func (b *replyBook) learn(u libvirt.UUID, hasGzip bool) string {
	b.mu.Lock()
	if hasGzip {
		delete(b.plain, u)
	} else {
		if len(b.plain) >= 4096 {
			for k, at := range b.plain {
				if time.Since(at) >= replyPlainTTL {
					delete(b.plain, k)
				}
			}
		}
		b.plain[u] = time.Now()
	}
	b.mu.Unlock()
	if hasGzip && guestReplyOn() {
		return protocol.ReplyGzip
	}
	return protocol.ReplyPlain
}

// sh runs a census command in this guest, compressed on the way back where
// it can be, and says on the VM's agent which way it came.
func (g *guestReach) sh(script string, deadline time.Duration) (string, string, int, bool, error) {
	r, err := agentShReply(g.c.l, g.dom, script, deadline)
	if err == nil && g.vm != nil && g.vm.Agent != nil {
		g.vm.Agent.Reply = r.reply
	}
	return r.stdout, r.stderr, r.rc, r.truncated, err
}
