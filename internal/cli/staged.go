package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	hauntSSH "github.com/sch0tten/hauntty/internal/sshx"
)

// Staged binaries (ADR-0005): new capabilities reach a host whose daemon is
// older WITHOUT restarting it.
//
// A daemon restart ends every session on the host, other agents' included, so
// it is never the price of a new collector. Instead the client places a
// binary of its OWN build on the host — next to the daemon's, never over it —
// and runs that binary's in-process form (`inventory --self`, `kernel --self`)
// as an ordinary command in the caller's own session. The daemon keeps
// running its old code; the census and the kernel query are this client's.
//
// Where: /tmp/hauntty-staged-<uid>-<version>-<sha8>, owned by the session
// user. It never collides with /tmp/hauntty (connect's, which a running
// daemon executes) or /tmp/hauntty-agent (guest deploy's), and /tmp/hauntty
// is never reused even when it is this build: another agent's `connect` can
// `mv -f` a different binary over it between the check and the run.
//
// Guarded: the digest is compared before use, in the same shell line that
// executes it; a symlink, or a file the session user does not own, is never
// run (in sticky /tmp only that user or root can then replace it).
// Idempotent: a matching digest moves no bytes.
//
// Gated: only a daemon at or above stagedMinDaemon is staged through. One
// below it ignores if_busy (the run would queue behind a busy shell), and
// one without subshell exec would let the guard's exit end the session's
// shell. And the
// cross binary staged must BE this client's build (its embedded -ldflags
// stamp), never a stale hauntty-<os>-<arch> left beside it.

// stagedDirPrefix is the path prefix of every staged binary.
const stagedDirPrefix = "/tmp/hauntty-staged-"

// stagedBadDigestRC is the exit code of the run guard when the staged file
// changed or is not the session user's.
const stagedBadDigestRC = 97

// stagedMinDaemon is the oldest daemon a staged run goes through: the first
// release that refuses a command on a busy session (if_busy) and runs a
// command in a subshell on request. A daemon below it ignores if_busy
// without a word, so nothing it sends says which it is: the version decides.
//
// Why a threshold names a version nobody can download: the builds between
// 0.2.0 and 0.11.4 were development builds and were not published (tags
// v0.5.0 to v0.7.0 were public briefly and withdrawn), but hosts may still
// run one, so each threshold is the build that first had the capability.
// What a published client meets is 0.2.0 or a release from 0.11.4 on: 0.2.0
// and the withdrawn tags are below every threshold (stagedMinDaemon,
// guestTrustMin, scopedCensusMin), and 0.11.4 and later are above all of
// them (docs/protocol.md, "Compatibility with an older daemon").
const stagedMinDaemon = "v0.10.0"

// stagingSupported says whether a daemon of version daemonVer can carry a
// staged run safely: it must honour if_busy and subshell exec.
func stagingSupported(daemonVer string) (bool, string) {
	// This client's own build has both, whatever its version looks like: a
	// build stamped from a tree with no tag (`git describe --always`: a bare
	// commit) is no release, but it is this code. Without this, every
	// narrowed `ask` through a daemon of that very build was silently taken
	// in full (applyCollect: collected=full). An unstamped dev build is never
	// taken for the same code: two of them cannot be told apart.
	if me := VersionString(); daemonVer != "" && !devVersion(me) && (daemonVer == me || sameCommit(daemonVer, me)) {
		return true, ""
	}
	v, ok := parseVersion(shortVersion(daemonVer))
	min, _ := parseVersion(stagedMinDaemon)
	if !ok {
		return false, fmt.Sprintf("the daemon's version %q is not a release, so whether it refuses a command on a busy shell is unknown", daemonVer)
	}
	for i := 0; i < 3; i++ {
		if v[i] != min[i] {
			if v[i] < min[i] {
				return false, fmt.Sprintf("the daemon runs %s, which does not refuse a command on a busy shell: it would queue a staged run behind one — restart it onto a current build when its sessions allow (hauntty upgrade)", shortVersion(daemonVer))
			}
			break
		}
	}
	return true, ""
}

func stagingSupportedVer(v string) bool { ok, _ := stagingSupported(v); return ok }

// devVersion says whether a version line is an unstamped dev build's.
func devVersion(v string) bool { return strings.Contains(v, " dev") || v == "hauntty dev" }

// stageDecision says whether a daemon of version daemonVer needs a staged
// binary to answer with this client's collectors: only when it is OLDER (a
// rebuilt same commit has the same collectors; a newer daemon has more, and
// staging an older client over it would lose them). Dev builds never stage.
func stageDecision(daemonVer, clientVer string) (bool, string) {
	switch {
	case daemonVer == "":
		return false, "daemon did not report its version"
	case devVersion(clientVer):
		return false, "this client is an unstamped dev build"
	case daemonVer == clientVer || sameCommit(daemonVer, clientVer):
		return false, ""
	case compareVersions(daemonVer, clientVer) > 0:
		return false, "the daemon is newer than this client"
	}
	return true, fmt.Sprintf("daemon runs %s, client %s", shortVersion(daemonVer), shortVersion(clientVer))
}

// sessionExec runs one command in a session as a subshell (so its exit cannot
// end the session shell), refusing a busy session rather than queueing behind
// it, and returns the exit code with the command's full stdout and stderr.
func sessionExec(sock, sid, command string, timeout time.Duration) (int, []string, []string, error) {
	return sessionExecInput(sock, sid, command, nil, timeout)
}

// sessionExecInput is sessionExec with a stdin payload: the request's Stdin,
// which the daemon never records and masks wherever the command echoes it
// into its recorded output (the rule of `exec --stdin-file`). `bmc` sends a
// BMC's credentials to its staged run this way.
func sessionExecInput(sock, sid, command string, stdin []byte, timeout time.Duration) (int, []string, []string, error) {
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("dial daemon: %w", err)
	}
	defer conn.Close()
	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)
	conn.SetDeadline(time.Now().Add(timeout + 30*time.Second))
	if err := enc.Encode(&protocol.Request{
		Op: protocol.OpExec, SID: sid, Cmd: command, Subshell: true, IfBusy: "fail",
		TimeoutS: int(timeout.Seconds()), Stdin: stdin,
	}); err != nil {
		return 0, nil, nil, fmt.Errorf("send exec: %w", err)
	}
	var ack protocol.Response
	if err := dec.Decode(&ack); err != nil {
		return 0, nil, nil, fmt.Errorf("read ack: %w", err)
	}
	if ack.Op == protocol.OpError {
		if ack.ErrorCode == "session_busy" {
			return 0, nil, nil, &codedError{Code: "session_busy", Msg: ack.Error,
				Hint: fmt.Sprintf("hauntty wait -s %s --seq %d", sid, ack.QueuedBehind)}
		}
		return 0, nil, nil, fmt.Errorf("exec: %s", ack.Error)
	}
	var done protocol.Response
	for {
		if err := dec.Decode(&done); err != nil {
			return 0, nil, nil, &verdictLostError{Seq: ack.Seq, err: err}
		}
		if done.Op == protocol.OpError {
			return 0, nil, nil, fmt.Errorf("exec: %s", done.Error)
		}
		if done.Op == protocol.OpDone {
			break
		}
	}
	rc := 0
	if done.RC != nil {
		rc = *done.RC
	}
	conn.SetDeadline(time.Now().Add(60 * time.Second))
	var out, errLines []string
	if done.StdoutLines > 0 {
		if out, err = fetchStream(enc, dec, sid, ack.Seq, "stdout", 0, 0); err != nil {
			return rc, nil, nil, fmt.Errorf("read stdout of seq %d: %w", ack.Seq, err)
		}
	}
	if done.StderrLines > 0 {
		errLines, _ = fetchStream(enc, dec, sid, ack.Seq, "stderr", 0, 200)
	}
	if done.TimedOut {
		return rc, out, errLines, &codedError{Code: "timeout", Msg: fmt.Sprintf("seq %d hit its %s deadline", ack.Seq, timeout)}
	}
	return rc, out, errLines, nil
}

// remotePlatform maps `uname -sm` to GOOS/GOARCH.
func remotePlatform(unameSM string) (string, string, error) {
	f := strings.Fields(unameSM)
	if len(f) != 2 {
		return "", "", fmt.Errorf("cannot read the platform from %q", unameSM)
	}
	goos := map[string]string{"Linux": "linux", "Darwin": "darwin"}[f[0]]
	goarch := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[f[1]]
	if goos == "" || goarch == "" {
		return "", "", fmt.Errorf("no hauntty build for %s", unameSM)
	}
	return goos, goarch, nil
}

var (
	digestMu    sync.Mutex
	digestCache = map[string]string{}
)

// localBinary is localBinaryFor, swappable in tests.
var localBinary = localBinaryFor

// localBinaryFor is this client's own build for a platform: the running
// binary when it matches, else the cross binary beside it.
func localBinaryFor(goos, goarch string) (string, string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	path := exe
	if goos != runtime.GOOS || goarch != runtime.GOARCH {
		if path, err = hauntSSH.FindCrossBinary(exe, goos, goarch); err != nil {
			return "", "", err
		}
		if err := verifyBuildStamp(path); err != nil {
			return "", "", err
		}
	}
	digestMu.Lock()
	defer digestMu.Unlock()
	if d, ok := digestCache[path]; ok {
		return path, d, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(data)
	d := hex.EncodeToString(sum[:])
	digestCache[path] = d
	return path, d, nil
}

// BuildStamp is the stamp the Makefile compiled into this binary: the
// version, commit and build date in one string (stampOf). Empty in a build
// made without the Makefile.
var BuildStamp string

// The parts of a stamp. They are joined at run time, never written as one
// literal, so that the only place a whole stamp occurs in a binary is the
// value the linker put there.
var stampOpen, stampClose = []string{"hauntty", "build"}, "end"

// stampOf is the stamp of a build.
func stampOf(version, commit, date string) string {
	return strings.Join(append(append([]string{}, stampOpen...), version, commit, date, stampClose), "|")
}

// findStamp returns the version, commit and date of the first stamp in a
// binary's bytes, or ok false when it carries none.
func findStamp(data []byte) (version, commit, date string, ok bool) {
	open := []byte(strings.Join(stampOpen, "|") + "|")
	for from := 0; ; {
		i := bytes.Index(data[from:], open)
		if i < 0 {
			return "", "", "", false
		}
		rest := data[from+i+len(open):]
		if len(rest) > 256 {
			rest = rest[:256]
		}
		f := strings.SplitN(string(rest), "|", 4)
		if len(f) == 4 && strings.HasPrefix(f[3], stampClose) && plainStampField(f[0]) && plainStampField(f[1]) && plainStampField(f[2]) {
			return f[0], f[1], f[2], true
		}
		from += i + len(open)
	}
}

// plainStampField is true for what a version, a commit or a date can be.
func plainStampField(s string) bool {
	if s == "" || len(s) > 80 {
		return false
	}
	for _, c := range s {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

// verifyBuildStamp refuses a cross binary that is not this client's build.
// A stale hauntty-linux-amd64 left beside the client would otherwise be
// staged on a host under this client's version label.
func verifyBuildStamp(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: cannot read it (%w) — rebuild with 'make build-all'", filepath.Base(path), err)
	}
	return checkBuildStamp(filepath.Base(path), data, BuildStamp)
}

// checkBuildStamp compares the stamp in a binary's bytes with this client's.
// The stamp is read from the bytes and not from the binary's build info:
// -trimpath, which release builds use, leaves the linker flags out of it.
// A client with no stamp (built without the Makefile) accepts only a binary
// with no stamp either.
func checkBuildStamp(name string, data []byte, clientStamp string) error {
	gv, gc, gd, has := findStamp(data)
	if clientStamp == "" && !has {
		return nil
	}
	if clientStamp != "" && bytes.Contains(data, []byte(clientStamp)) {
		return nil
	}
	got := "carries no build stamp"
	if has {
		got = fmt.Sprintf("is build %s (%s, %s)", gv, gc, gd)
	}
	mine := "has no build stamp"
	if clientStamp != "" {
		mine = fmt.Sprintf("is %s (%s, %s)", orStr(Version, "dev"), orStr(Commit, "unknown"), orStr(BuildDate, "unknown"))
	}
	return &codedError{Code: "stale_cross_binary",
		Msg:  fmt.Sprintf("%s beside this client %s; this client %s — it will not be staged under this client's version", name, got, mine),
		Hint: "build every artifact together with the Makefile: make build-all (or put this release's assets beside the client)"}
}

// stagedName is the staged path for a uid, version and digest.
func stagedName(uid, version, digest string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, version)
	return fmt.Sprintf("%s%s-%s-%s", stagedDirPrefix, uid, clean, digest[:8])
}

// stagedProbe is the one command that reads platform, uid and the digests of
// every staged binary the session user owns (regular files, never symlinks)
// that could already be this build. /tmp/hauntty is deliberately not one.
const stagedProbe = `uname -sm; id -u; for f in ` + stagedDirPrefix + `"$(id -u)"-*; do [ -f "$f" ] && [ ! -L "$f" ] && [ -O "$f" ] && [ -x "$f" ] && { sha256sum "$f" 2>/dev/null || shasum -a 256 "$f" 2>/dev/null; }; done; true`

// parseStagedProbe reads stagedProbe's output: platform, uid, digest → path.
func parseStagedProbe(lines []string) (unameSM, uid string, have map[string]string, err error) {
	if len(lines) < 2 {
		return "", "", nil, fmt.Errorf("probe returned %d line(s)", len(lines))
	}
	have = map[string]string{}
	for _, l := range lines[2:] {
		f := strings.Fields(l)
		if len(f) == 2 && len(f[0]) == 64 {
			if _, ok := have[f[0]]; !ok {
				have[f[0]] = f[1]
			}
		}
	}
	return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), have, nil
}

// ensureStaged finds, or places, this client's build on the session's host.
func ensureStaged(sock, sid string, force bool) (*protocol.StagedInfo, error) {
	ver, err := daemonVersionOf(sock)
	if err != nil {
		// A transport failure is not "too old": it is retried by the caller.
		return nil, fmt.Errorf("ask the daemon its version: %w", err)
	}
	if ok, why := stagingSupported(ver); !ok {
		return nil, &codedError{Code: "daemon_too_old", Msg: "not staged: " + why}
	}
	rc, out, errLines, err := sessionExec(sock, sid, stagedProbe, 30*time.Second)
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return nil, fmt.Errorf("staging probe exited %d: %s", rc, strings.Join(errLines, " "))
	}
	unameSM, uid, have, err := parseStagedProbe(out)
	if err != nil {
		return nil, err
	}
	goos, goarch, err := remotePlatform(unameSM)
	if err != nil {
		return nil, err
	}
	local, digest, err := localBinary(goos, goarch)
	if err != nil {
		return nil, err
	}
	info := &protocol.StagedInfo{Version: VersionString(), SHA256: digest}
	if p, ok := have[digest]; ok && !force && strings.HasPrefix(p, stagedDirPrefix) {
		info.Path = p
		return info, nil
	}

	data, err := os.ReadFile(local)
	if err != nil {
		return nil, err
	}
	if len(data) > protocol.MaxTransferBytes {
		return nil, fmt.Errorf("%s is %d bytes, over the %d-byte transfer cap", filepath.Base(local), len(data), protocol.MaxTransferBytes)
	}
	target := stagedName(uid, shortVersion(VersionString()), digest)
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(180 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{
		Op: protocol.OpPush, SID: sid, Path: target, Data: data, Mode: 0o755,
	})
	if err != nil {
		return nil, fmt.Errorf("stage %s: %w", target, err)
	}
	if resp.Op == protocol.OpError {
		return nil, fmt.Errorf("stage %s: %s", target, resp.Error)
	}
	if resp.File == nil || resp.File.SHA256 != digest {
		return nil, fmt.Errorf("stage %s: digest mismatch after transfer", target)
	}
	info.Path, info.Pushed = target, true
	return info, nil
}

// The session's own HAUNTTY_GUEST_PARALLEL is cleared: the bound is the
// CALLER's (it travels as --guest-parallel), never whatever the remote shell
// happens to export.
//
// stagedCommand is the guarded invocation: verify it is a regular file (not
// a symlink) the session user owns, and its digest, then run, in one shell
// line — in sticky /tmp nothing can swap that file between check and exec
// without the session user's own rights.
func stagedCommand(info *protocol.StagedInfo, args string) string {
	p := shellQuote(info.Path)
	return fmt.Sprintf(`p=%s; if [ -L "$p" ] || [ ! -f "$p" ] || [ ! -O "$p" ]; then echo "hauntty: staged binary $p is a symlink or not ours" >&2; exit %d; fi; `+
		`got=$( (sha256sum "$p" 2>/dev/null || shasum -a 256 "$p" 2>/dev/null) | cut -d' ' -f1); `+
		`if [ "$got" != %s ]; then echo "hauntty: staged binary $p changed" >&2; exit %d; fi; `+
		`HAUNTTY_JSON_PRETTY=0 HAUNTTY_LEAN= HAUNTTY_SID= HAUNTTY_GUEST_PARALLEL= "$p" %s`,
		p, stagedBadDigestRC, shellQuote(info.SHA256), stagedBadDigestRC, args)
}

// daemonVersionOf is the running version a daemon reports, swappable in
// tests. A transport failure is an error (retried), never an empty version
// (which would read as "too old to stage").
var daemonVersionOf = func(sock string) (string, error) {
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return "", err
	}
	return resp.DaemonVersion, nil
}

// runStaged ensures a staged binary and runs it with args through the
// session, returning its stdout. A staged run is a read-only query by
// construction (ADR-0005), so a transport failure is retried under the
// fan-out rule (retry.go) — every caller, `inventory` included, gets that.
func runStaged(sock, sid, args string, timeout time.Duration) (string, *protocol.StagedInfo, error) {
	out, info, _, err := runStagedAttempts(sock, sid, args, timeout)
	return out, info, err
}

// runStagedAttempts is runStaged, also reporting how many tries it took.
func runStagedAttempts(sock, sid, args string, timeout time.Duration) (string, *protocol.StagedInfo, int, error) {
	return runStagedAttemptsInput(sock, sid, args, nil, timeout)
}

// runStagedAttemptsInput is runStagedAttempts with a stdin payload for the
// staged binary (never recorded; see sessionExecInput).
func runStagedAttemptsInput(sock, sid, args string, stdin []byte, timeout time.Duration) (string, *protocol.StagedInfo, int, error) {
	type res struct {
		out  string
		info *protocol.StagedInfo
	}
	// timeout is the WHOLE call's budget: every try, and the re-stage inside
	// one, gets only what is left of it.
	deadline := time.Now().Add(timeout)
	v, n, err := withRetryBy(deadline, retryIdempotent, settleLostSeq(sock, sid, deadline), func() (res, error) {
		out, info, err := runStagedOnce(sock, sid, args, stdin, deadline)
		return res{out, info}, err
	})
	return v.out, v.info, n, err
}

// runStagedOnce is one try: ensure the staged binary, run it. A guard
// failure re-stages once. A verdict lost after the ack is collected, not
// re-run (sessionExecBy).
func runStagedOnce(sock, sid, args string, stdin []byte, deadline time.Time) (string, *protocol.StagedInfo, error) {
	info, err := ensureStaged(sock, sid, false)
	if err != nil {
		return "", nil, err
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 && time.Until(deadline) < minTryBudget {
			return "", info, &codedError{Code: "timeout", Msg: "the call's deadline was spent before the re-staged binary could run"}
		}
		rc, out, errLines, err := sessionExecInputBy(sock, sid, stagedCommand(info, args), stdin, deadline)
		if err != nil {
			return "", info, err
		}
		if rc == stagedBadDigestRC && attempt == 0 {
			if info, err = ensureStaged(sock, sid, true); err != nil {
				return "", nil, err
			}
			continue
		}
		if rc != 0 {
			return "", info, fmt.Errorf("staged %s exited %d: %s", filepath.Base(info.Path), rc,
				firstNonEmpty(strings.Join(errLines, " "), strings.Join(out, " ")))
		}
		return strings.Join(out, "\n"), info, nil
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			if len(s) > 300 {
				s = s[:297] + "..."
			}
			return s
		}
	}
	return ""
}

// intArg formats a flag value.
func intArg(name string, v int) string { return " --" + name + " " + strconv.Itoa(v) }
