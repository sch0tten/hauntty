package daemon

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The qemu-guest-agent transport: reach a running guest through its
// virtio-serial channel — no sshd, no guest credentials, no guest networking.
// Everything here is request/response and bounded; this is a reach, not a
// session (ADR-0003).
//
// Two rules in this file are safety, not style. Breaking either leaves a
// guest that can only be repaired by logging in to it, which is the access
// this transport exists to make unnecessary:
//
//   - Every agent call carries a deadline of its own (agentTimeoutS,
//     censusAgentTimeoutS), never one of libvirt's non-positive timeout
//     values. An agent can stop answering; a call that waits without bound
//     then never returns, and takes its handler with it.
//   - A guest-file-write carries at most protocol.GuestFileChunk bytes. The
//     agent accepts 128 KiB in one write and stops answering for good after
//     one of 256 KiB; the chunk is half the size known to be accepted.
//
// Every function here reaches the guest through an agentCaller
// (guest_agent.go), and the tests put an agent behind it that enforces both
// rules.

const (
	// agentTimeoutS bounds one agent RPC. Generous for a healthy agent
	// (a 64 KiB write lands in single-digit ms), short enough that a wedged
	// one becomes an honest blind spot instead of a hang.
	agentTimeoutS = 15

	// guestExecPollMax caps the adaptive poll interval. Starting tight and
	// backing off matters: a census probe finishes in tens of ms, so a flat
	// interval dominates per-guest wall time.
	guestExecPollMin = 25 * time.Millisecond
	guestExecPollMax = 150 * time.Millisecond

	// defaultGuestDest is where `guest deploy` puts hauntty.
	//
	// Deliberately NOT /usr/local/bin: writing a binary into a system path is
	// an install, and installs are an infrastructure decision, not a
	// transport's.
	//
	// Deliberately NOT /tmp/hauntty either, which is where `connect` scps to.
	// A deploy runs as root, so it would leave a root-owned /tmp/hauntty — and
	// /tmp is sticky, so the session user could then neither replace nor
	// remove it. One deploy would permanently break `connect` for that guest.
	defaultGuestDest = "/tmp/hauntty-agent"
)

// guestHaunttyPaths is where a guest-side hauntty is looked for. Both
// deployment routes are searched: this transport's own destination, and the
// /tmp/hauntty that `connect` leaves behind on a guest that has a session.
var guestHaunttyPaths = []string{defaultGuestDest, "/tmp/hauntty", "/usr/local/bin/hauntty"}

// agentCall issues one guest-agent RPC and returns the raw JSON reply.
func agentCall(l agentCaller, dom libvirt.Domain, req map[string]any) ([]byte, error) {
	return agentCallT(l, dom, req, agentTimeoutS)
}

// agentCallT is agentCall with an explicit per-RPC deadline. A census uses a
// shorter one than an interactive verb: a guest whose agent has stopped
// answering must cost the census a few seconds, not a quarter of a minute.
func agentCallT(l agentCaller, dom libvirt.Domain, req map[string]any, timeoutS int32) ([]byte, error) {
	raw, err := agentCommandJSON(req)
	if err != nil {
		return nil, err
	}
	res, err := l.QEMUDomainAgentCommand(dom, string(raw), timeoutS, 0)
	if err != nil {
		return nil, translateAgentError(err)
	}
	if len(res) == 0 {
		return nil, fmt.Errorf("guest agent returned an empty reply")
	}
	return []byte(res[0]), nil
}

// agentCommandJSON marshals one guest-agent command as ASCII-only JSON: every
// non-ASCII rune is written as a \uXXXX escape (a surrogate pair above the
// BMP). libvirt rejects an agent command whose JSON carries raw non-ASCII
// UTF-8 ("internal error: failed to parse JSON: invalid utf-8 string"), so
// a command or a script holding one such byte would never reach the guest.
// Escaped, the same text arrives there unchanged. This is the one place an
// agent command is built for libvirt.
func agentCommandJSON(req map[string]any) ([]byte, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return asciiJSON(raw), nil
}

// asciiJSON rewrites valid JSON so that it holds only ASCII bytes. JSON's
// own syntax is ASCII, so a non-ASCII rune can only sit inside a string,
// where a \u escape means the same rune.
func asciiJSON(raw []byte) []byte {
	ascii := true
	for _, b := range raw {
		if b >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return raw
	}
	out := make([]byte, 0, len(raw)+len(raw)/4)
	for _, r := range string(raw) {
		switch {
		case r < utf8.RuneSelf:
			out = utf8.AppendRune(out, r) // one byte, the rune itself
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			out = append(out, fmt.Sprintf("\\u%04x\\u%04x", hi, lo)...)
		default:
			out = append(out, fmt.Sprintf("\\u%04x", r)...)
		}
	}
	return out
}

// translateAgentError turns libvirt's wording into something that says what
// happened and what to do about it. Two cases surprise people: the command
// ran fine in the guest and its OUTPUT is what could not come back; and a
// channel libvirt holds broken on the hypervisor's side, where the agent in
// the guest may be perfectly well.
func translateAgentError(err error) error {
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "unable to encode message payload"):
		return guestError{protocol.ErrGuestReplyTooLarge, fmt.Errorf("guest-agent reply exceeded libvirt's message limit (one RPC string of 4 MiB, about 3 MiB of output as base64); hauntty bounds a command's output at %d bytes inside the guest, so this was a command run without that bound — bound the command's output (head/tail/grep) or move the file with 'hauntty guest pull'",
			protocol.MaxGuestReply)}
	case strings.Contains(s, "no complete agent response"):
		return guestError{protocol.ErrGuestChannelBroken, fmt.Errorf("the guest's reply was larger than libvirt's agent buffer (10 MiB), and libvirt has dropped this domain's agent channel: %s", channelRecovery)}
	case strings.Contains(s, "not available due to an error"):
		return guestError{protocol.ErrGuestChannelBroken, fmt.Errorf("libvirt holds this domain's guest-agent channel in an error state, on the hypervisor's side (for one, after a reply larger than its 10 MiB agent buffer); the agent in the guest may be fine: %s", channelRecovery)}
	case strings.Contains(s, "not configured"):
		return guestError{protocol.ErrGuestAgentUnavailable, fmt.Errorf("this domain has no guest-agent channel — it needs a virtio-serial channel named org.qemu.guest_agent.0 and qemu-guest-agent installed in the guest")}
	case strings.Contains(s, "not connected"), strings.Contains(s, "not responding"):
		return guestError{protocol.ErrGuestAgentUnavailable, fmt.Errorf("guest-agent channel exists but the agent is not answering — check `systemctl status qemu-guest-agent` inside the guest")}
	}
	return err
}

// channelRecovery is what brings back a channel libvirt holds broken.
const channelRecovery = "every agent call to it is refused until the channel reconnects — restart libvirtd (or virtqemud) on the hypervisor, which running guests survive, reboot the guest, or restart qemu-guest-agent inside it"

// guestError is a guest-agent failure with the error_code a client branches
// on (protocol.ErrGuest*).
type guestError struct {
	code string
	err  error
}

func (e guestError) Error() string { return e.err.Error() }
func (e guestError) Unwrap() error { return e.err }

// guestErrorCode is the error_code of a failed guest op: the class the
// failure was given where it was made, protocol.ErrGuestAgentUnavailable for
// a guest this transport cannot reach, else "".
func guestErrorCode(err error) string {
	var ge guestError
	if errors.As(err, &ge) {
		return ge.code
	}
	if isAgentUnusable(err) {
		return protocol.ErrGuestAgentUnavailable
	}
	return ""
}

// censusAgentTimeoutS is the per-RPC deadline while taking a census. A census
// visits every guest, so an unresponsive agent must be a few seconds of blind
// spot rather than a stall proportional to how many guests are broken.
const censusAgentTimeoutS = 5

// agentProbe establishes what this guest's agent will actually honour, and
// asks the guest its hostname and architecture.
func agentProbe(l agentCaller, dom libvirt.Domain) *protocol.GuestAgent {
	ga := agentProbeQuick(l, dom, agentTimeoutS)
	if ga.Present && ga.Exec {
		// The same round trip learns whether the guest has gzip, by its
		// presence on PATH (guest_reply.go).
		if out, _, rc, _, err := agentSh(l, dom, "hostname; uname -m; "+gzipProbe, 10*time.Second); err == nil && rc == 0 {
			f := strings.Fields(out)
			if len(f) >= 2 {
				ga.Hostname, ga.Arch = f[0], f[1]
			}
			ga.Reply = guestReplies.learn(dom.UUID, len(f) >= 3 && f[2] == gzipProbeYes)
		}
	}
	return ga
}

// agentProbeQuick answers only what two RPCs can: is the agent there, and
// which calls will it honour. The per-RPC gate is READ, never assumed —
// Debian/Ubuntu ship guest-exec enabled while RHEL-family images block
// guest-exec and guest-file-* by default, and a census that assumed either way
// would lie about one of them.
func agentProbeQuick(l agentCaller, dom libvirt.Domain, timeoutS int32) *protocol.GuestAgent {
	if _, err := agentCallT(l, dom, map[string]any{"execute": "guest-ping"}, timeoutS); err != nil {
		return &protocol.GuestAgent{Present: false, Detail: firstLine(err.Error())}
	}
	ga := &protocol.GuestAgent{Present: true}

	body, err := agentCallT(l, dom, map[string]any{"execute": "guest-info"}, timeoutS)
	if err != nil {
		ga.Detail = "agent answers but guest-info failed: " + firstLine(err.Error())
		return ga
	}
	var info struct {
		Return struct {
			Version   string `json:"version"`
			Supported []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"supported_commands"`
		} `json:"return"`
	}
	if json.Unmarshal(body, &info) != nil {
		return ga
	}
	ga.Version = info.Return.Version

	enabled := map[string]bool{}
	for _, c := range info.Return.Supported {
		enabled[c.Name] = c.Enabled
	}
	ga.Exec = enabled["guest-exec"] && enabled["guest-exec-status"]
	ga.FileIO = enabled["guest-file-open"] && enabled["guest-file-write"] && enabled["guest-file-close"]
	switch {
	case !ga.Exec && !ga.FileIO:
		ga.Detail = "agent answers but guest-exec and guest-file-* are both disabled in this image"
	case !ga.Exec:
		ga.Detail = "agent answers but guest-exec is disabled in this image"
	}
	return ga
}

// agentExec runs a program in the guest and waits for it. guest-exec is async
// by design — it returns a pid and the result is collected by polling — so the
// deadline here bounds the COMMAND, while agentTimeoutS bounds each RPC.
// Commands run as root; there is no cwd or environment to inherit.
func agentExec(l agentCaller, dom libvirt.Domain, path string, args []string, deadline time.Duration) (stdout, stderr string, rc int, truncated bool, err error) {
	r, err := agentExecRaw(l, dom, path, args, deadline)
	if err != nil {
		return "", "", -1, false, err
	}
	return string(r.out), string(r.err), r.rc, r.outTrunc || r.errTrunc, nil
}

// execRaw is a finished guest-exec as the agent reported it: the bytes of
// each stream after base64, the exit code (128+N for a signal) and whether
// the agent cut a stream at its capture limit.
type execRaw struct {
	out, err           []byte
	rc                 int
	outTrunc, errTrunc bool
}

// agentExecRaw is agentExec before the streams become text, for a caller
// that has to look at the bytes first (guest_reply.go unpacks them).
func agentExecRaw(l agentCaller, dom libvirt.Domain, path string, args []string, deadline time.Duration) (execRaw, error) {
	body, err := agentCall(l, dom, map[string]any{
		"execute": "guest-exec",
		"arguments": map[string]any{
			"path": path, "arg": args, "capture-output": true,
		},
	})
	if err != nil {
		return execRaw{rc: -1}, err
	}
	var started struct {
		Return struct {
			PID int `json:"pid"`
		} `json:"return"`
	}
	if err := json.Unmarshal(body, &started); err != nil {
		return execRaw{rc: -1}, fmt.Errorf("guest-exec reply: %w", err)
	}
	if started.Return.PID == 0 {
		return execRaw{rc: -1}, fmt.Errorf("guest-exec returned no pid — the agent may have it disabled")
	}

	until := time.Now().Add(deadline)
	interval := guestExecPollMin
	for time.Now().Before(until) {
		sb, err := agentCall(l, dom, map[string]any{
			"execute": "guest-exec-status", "arguments": map[string]any{"pid": started.Return.PID},
		})
		if err != nil {
			return execRaw{rc: -1}, err
		}
		var st struct {
			Return struct {
				Exited       bool   `json:"exited"`
				ExitCode     int    `json:"exitcode"`
				Signal       int    `json:"signal"`
				OutData      string `json:"out-data"`
				ErrData      string `json:"err-data"`
				OutTruncated bool   `json:"out-truncated"`
				ErrTruncated bool   `json:"err-truncated"`
			} `json:"return"`
		}
		if err := json.Unmarshal(sb, &st); err != nil {
			return execRaw{rc: -1}, fmt.Errorf("guest-exec-status reply: %w", err)
		}
		if !st.Return.Exited {
			time.Sleep(interval)
			if interval < guestExecPollMax {
				interval += guestExecPollMin
			}
			continue
		}
		// Output that cannot be decoded is not output that was empty: a
		// caller that parses it would read "nothing there" as an answer.
		o, oerr := base64.StdEncoding.DecodeString(st.Return.OutData)
		e, eerr := base64.StdEncoding.DecodeString(st.Return.ErrData)
		if oerr != nil || eerr != nil {
			return execRaw{rc: -1}, fmt.Errorf("guest-exec-status reply: the command's output is not base64")
		}
		code := st.Return.ExitCode
		if st.Return.Signal != 0 {
			code = 128 + st.Return.Signal
		}
		return execRaw{out: o, err: e, rc: code, outTrunc: st.Return.OutTruncated, errTrunc: st.Return.ErrTruncated}, nil
	}
	return execRaw{rc: -1}, guestError{protocol.ErrGuestDeadline, fmt.Errorf("command did not finish within %s; hauntty stopped waiting and sent nothing to stop it, so it may still be running in the guest", deadline)}
}

// agentSh runs a shell command in the guest.
func agentSh(l agentCaller, dom libvirt.Domain, script string, deadline time.Duration) (string, string, int, bool, error) {
	return agentExec(l, dom, "/bin/sh", []string{"-c", script}, deadline)
}

// agentCloseFile closes a guest-file handle. Its result is not looked at: it
// runs after the read or write it belongs to has already succeeded or
// failed, and that outcome is the one the caller reports.
func agentCloseFile(l agentCaller, dom libvirt.Domain, handle int) {
	_, _ = agentCall(l, dom, map[string]any{
		"execute": "guest-file-close", "arguments": map[string]any{"handle": handle},
	})
}

// agentWriteFile writes data into the guest in pieces of at most
// GuestFileChunk bytes. The chunk size is a safety limit, not a tuning knob
// (see the note at the top of this file).
func agentWriteFile(l agentCaller, dom libvirt.Domain, path string, data []byte) error {
	body, err := agentCall(l, dom, map[string]any{
		"execute": "guest-file-open", "arguments": map[string]any{"path": path, "mode": "wb"},
	})
	if err != nil {
		return fmt.Errorf("open %s in guest: %w", path, err)
	}
	var opened struct {
		Return int `json:"return"`
	}
	if err := json.Unmarshal(body, &opened); err != nil {
		return fmt.Errorf("guest-file-open reply: %w", err)
	}
	handle := opened.Return

	closeFile := func() { agentCloseFile(l, dom, handle) }

	for off := 0; off < len(data); off += protocol.GuestFileChunk {
		end := off + protocol.GuestFileChunk
		if end > len(data) {
			end = len(data)
		}
		wb, err := agentCall(l, dom, map[string]any{
			"execute": "guest-file-write",
			"arguments": map[string]any{
				"handle":  handle,
				"buf-b64": base64.StdEncoding.EncodeToString(data[off:end]),
			},
		})
		if err != nil {
			closeFile()
			return fmt.Errorf("write at offset %d: %w", off, err)
		}
		var wrote struct {
			Return struct {
				Count int `json:"count"`
			} `json:"return"`
		}
		if err := json.Unmarshal(wb, &wrote); err != nil {
			closeFile()
			return fmt.Errorf("guest-file-write reply: %w", err)
		}
		if wrote.Return.Count != end-off {
			closeFile()
			return fmt.Errorf("short write at offset %d: agent took %d of %d bytes", off, wrote.Return.Count, end-off)
		}
	}
	if _, err := agentCall(l, dom, map[string]any{
		"execute": "guest-file-close", "arguments": map[string]any{"handle": handle},
	}); err != nil {
		return fmt.Errorf("close %s in guest: %w", path, err)
	}
	return nil
}

// agentOpenError is the agent's refusal to open path for reading, with the
// error_code of its errno when it is one a client acts on.
func agentOpenError(path string, err error) error {
	code := protocol.AgentOpenErrno(path, err.Error())
	err = fmt.Errorf("open %s in guest: %w", path, err)
	if code == "" {
		return err
	}
	return guestError{code, err}
}

// agentReadFile reads a file out of the guest, refusing past max rather than
// holding a file of any size in the daemon's memory. The reply is written
// inside the guest, so the loop ends on what arrived and not on what the
// reply says about itself: a read that brought no bytes is the end of the
// file, whatever its count and eof fields claim.
func agentReadFile(l agentCaller, dom libvirt.Domain, path string, max int64) ([]byte, error) {
	body, err := agentCall(l, dom, map[string]any{
		"execute": "guest-file-open", "arguments": map[string]any{"path": path, "mode": "r"},
	})
	if err != nil {
		return nil, agentOpenError(path, err)
	}
	var opened struct {
		Return int `json:"return"`
	}
	if err := json.Unmarshal(body, &opened); err != nil {
		return nil, fmt.Errorf("guest-file-open reply: %w", err)
	}
	handle := opened.Return
	defer agentCloseFile(l, dom, handle)

	var out []byte
	for {
		rb, err := agentCall(l, dom, map[string]any{
			"execute":   "guest-file-read",
			"arguments": map[string]any{"handle": handle, "count": protocol.GuestFileChunk},
		})
		if err != nil {
			return nil, fmt.Errorf("read at offset %d: %w", len(out), err)
		}
		var got struct {
			Return struct {
				Count  int    `json:"count"`
				BufB64 string `json:"buf-b64"`
				EOF    bool   `json:"eof"`
			} `json:"return"`
		}
		if err := json.Unmarshal(rb, &got); err != nil {
			return nil, fmt.Errorf("guest-file-read reply: %w", err)
		}
		chunk, derr := base64.StdEncoding.DecodeString(got.Return.BufB64)
		if derr != nil {
			return nil, fmt.Errorf("guest-file-read payload: %w", derr)
		}
		if len(chunk) != got.Return.Count {
			return nil, fmt.Errorf("guest-file-read reply at offset %d: it says %d bytes and carries %d", len(out), got.Return.Count, len(chunk))
		}
		out = append(out, chunk...)
		if int64(len(out)) > max {
			return nil, fmt.Errorf("%s exceeds the %d-byte transfer cap — use scp/rsync for anything larger", path, max)
		}
		if got.Return.EOF || len(chunk) == 0 {
			return out, nil
		}
	}
}

// shellQuote is protocol.ShellQuote, the module's one quoting rule. Every
// path and id that reaches a guest shell goes through it: they come from
// libvirt and from the caller, and neither is a promise about what
// characters they contain.
var shellQuote = protocol.ShellQuote

// guestSHA256 asks the guest for a file's digest. Absence is not an error: a
// missing file is the ordinary answer on a first deploy. The read is the
// trust rule's bounded one: the path is usually in the guest's /tmp, where
// any guest user may have put a FIFO or a file of any size.
func guestSHA256(l agentCaller, dom libvirt.Domain, path string) string {
	out, _, rc, _, err := agentSh(l, dom, guestSumScript(path), guestCopyTimeoutS*time.Second+10*time.Second)
	if err != nil || rc != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

// guestArchOK reports whether a guest can run this daemon's binary. A KVM
// guest is its host's architecture in practice, but emulated guests exist and
// a mismatched binary fails as a confusing "cannot execute" much later.
func guestArchOK(l agentCaller, dom libvirt.Domain) (string, bool) {
	out, _, rc, _, err := agentSh(l, dom, "uname -m", 15*time.Second)
	if err != nil || rc != 0 {
		return "", true // unknown: let the deploy proceed and fail honestly
	}
	arch := strings.TrimSpace(out)
	switch arch {
	case "x86_64":
		return arch, runtime.GOARCH == "amd64"
	case "aarch64", "arm64":
		return arch, runtime.GOARCH == "arm64"
	}
	return arch, true
}

// guestDeploy places this daemon's own binary in the guest. It is the only
// operation in the transport that writes, and it is idempotent: a matching
// digest moves no bytes. The write goes to a temporary file that mktemp
// creates in the guest (guest_install.go) and is renamed into place, so a
// concurrent reader never sees a half-written binary.
func guestDeploy(c *virtConn, dom libvirt.Domain, name, dest string, self *selfBinary) (*protocol.GuestResult, error) {
	if dest == "" {
		dest = defaultGuestDest
	}
	res := &protocol.GuestResult{VM: name, Transport: "guest-agent"}
	start := time.Now()

	ga := agentProbe(c.l, dom)
	if !ga.Present {
		return nil, agentUnavailable(name, ga)
	}
	if !ga.FileIO || !ga.Exec {
		return nil, agentUnusableError{fmt.Sprintf(
			"guest %s: the agent has guest-file-* or guest-exec disabled, so hauntty cannot be placed or made executable there", name)}
	}

	if self == nil {
		self = readSelfBinary()
	}
	if self.err != nil {
		return nil, self.err
	}
	data, sum := self.data, self.sum

	if arch, ok := guestArchOK(c.l, dom); !ok {
		return nil, fmt.Errorf("guest %s runs %s but this daemon is %s — deploy a matching build instead",
			name, arch, runtime.GOARCH)
	}

	if guestSHA256(c.l, dom, dest) == sum {
		res.RC = 0
		res.Deployed = false
		res.ElapsedS = time.Since(start).Seconds()
		res.File = &protocol.FileInfo{Path: dest, Size: int64(len(data)), Mode: 0755, SHA256: sum}
		res.Note = "already current — no bytes moved"
		return res, nil
	}

	if err := agentInstall(c.l, dom, dest, data, 0755); err != nil {
		return nil, err
	}
	if got := guestSHA256(c.l, dom, dest); got != sum {
		return nil, fmt.Errorf("digest mismatch after deploy: sent %s, guest has %s", sum, got)
	}

	res.RC = 0
	res.Deployed = true
	res.ElapsedS = time.Since(start).Seconds()
	res.File = &protocol.FileInfo{Path: dest, Size: int64(len(data)), Mode: 0755, SHA256: sum}
	return res, nil
}

// findGuestHauntty locates a hauntty inside a guest that may run as root
// there, and reports whether it is the same build as the daemon asking. Every
// candidate is classified in one round trip (GuestTrustFuncs): a matching
// build wins, so a stale copy left at one path never shadows a current one at
// another; a candidate that is neither this build nor root-only comes back
// Trust "untrusted" and is never executed — not even for its version.
func findGuestHauntty(l agentCaller, dom libvirt.Domain, selfSum string) *protocol.GuestBin {
	out, _, _, _, err := agentSh(l, dom, guestHaunttyProbe(digestList(selfSum)), 20*time.Second)
	if err != nil {
		return nil
	}
	bin := pickGuestHauntty(out, selfSum)
	if bin == nil || bin.Trust == protocol.TrustUntrusted {
		return bin
	}
	return withGuestVersion(l, dom, bin, selfSum)
}

// withGuestVersion asks a trusted guest binary for its version. A version
// that could not be read is said to be unread, with the reason, rather than
// left as an empty string a caller could take for an answer.
func withGuestVersion(l agentCaller, dom libvirt.Domain, bin *protocol.GuestBin, selfSum string) *protocol.GuestBin {
	v, _, rc, _, err := agentSh(l, dom, GuestBinCommand(digestList(selfSum), bin, "version 2>&1"), guestVersionTimeout)
	switch {
	case err != nil:
		bin.VersionNote = "version not read: " + firstLine(err.Error())
	case rc != 0:
		bin.VersionNote = fmt.Sprintf("version not read: `hauntty version` exited %d", rc)
		if detail := firstLine(v); detail != "" {
			bin.VersionNote += ": " + detail
		}
	default:
		bin.Version = firstLine(v)
		if bin.Version == "" {
			bin.VersionNote = "version not read: `hauntty version` printed nothing"
		}
	}
	return bin
}

// guestVersionTimeout bounds asking a guest binary for its version. Its
// private copy and re-digest are two bounded reads of a file of a few MiB.
const guestVersionTimeout = 15 * time.Second

// digestList is the one-element vouched-for list, or none.
func digestList(sum string) []string {
	if sum == "" {
		return nil
	}
	return []string{sum}
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = shellQuote(s)
	}
	return out
}

// selfBinary is the running binary read once for an operation that ships it
// to several guests: a fan-out must not hold one copy per guest in flight.
// It is read per OPERATION, never cached for the life of a daemon — the file
// at the daemon's path is what a later operation should see.
type selfBinary struct {
	data []byte
	sum  string
	err  error
}

func readSelfBinary() *selfBinary {
	self, err := os.Executable()
	if err != nil {
		return &selfBinary{err: fmt.Errorf("locate this daemon's binary: %w", err)}
	}
	data, err := readOwnFile(self)
	if err != nil {
		return &selfBinary{err: err}
	}
	return &selfBinary{data: data, sum: hashBytes(data)}
}

// readOwnFile reads path only if it is a regular file that belongs to this
// process's account, that nobody else can write, and that has one link. The
// daemon's binary is re-read per operation by design, and it lives in /tmp:
// if a cleaner removed it and another local user put a file of theirs at the
// same path, the daemon would otherwise vouch for those bytes and place
// them, as root, in guests. A hard link would let another user put one of
// this account's other files at the path (with fs.protected_hardlinks off,
// or on macOS), the same reason the guest-binary rule requires one link.
// The checks are made on the open descriptor, so they describe the bytes
// that are read.
func readOwnFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file; refusing to ship it", path)
	case !ok || st.Uid != protocol.EUID():
		return nil, fmt.Errorf("%s no longer belongs to the account this daemon runs as; refusing to ship it (reconnect to redeploy)", path)
	case fi.Mode().Perm()&0o022 != 0:
		return nil, fmt.Errorf("%s is writable by group or others; refusing to ship it", path)
	case st.Nlink != 1:
		return nil, fmt.Errorf("%s has %d links (another name for the same file); refusing to ship it (reconnect to redeploy)", path, st.Nlink)
	}
	return io.ReadAll(f)
}

// selfSHA256 is this daemon's own binary digest, used to tell a guest-side
// hauntty of the same build from a stale one.
func selfSHA256() string {
	return readSelfBinary().sum
}
