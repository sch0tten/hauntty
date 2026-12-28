package sshx

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// RemoteState is what a host reports about its own daemon when asked over a
// plain ssh command — the honest answer for a host with no local forward.
type RemoteState struct {
	PrimarySID    string // "" = no daemon running
	PrimaryName   string
	Sessions      int
	BinaryVersion string // what RemoteBinary prints for `version`
	DaemonVersion string // the running daemon's version: the binary's unless the remote list flags skew
	// List is every live session the remote `list` printed, primary
	// included — what an upgrade through the remote CLI must re-create.
	List []RemoteSession
	// ResidentInventory: the remote `list -v` printed the daemon's line with
	// `resident-inventory`, so it was started with that flag. A binary or a
	// daemon that predates the word never prints it: false, "not asked".
	ResidentInventory bool
}

// RemoteSession is one session line of the remote binary's `list` text.
type RemoteSession struct {
	SID        string
	Name       string // "" when the daemon predates names
	Primary    bool
	CWD        string
	RunningSeq int // the seq running right now (0 = idle, or a binary too old to say)
}

// ProbeRemote asks the remote binary to list its own daemon's sessions and to
// print its version. The remote `list` is run BY the remote binary, so when
// the daemon runs older code than that binary the skew line appears there.
func ProbeRemote(host string) (RemoteState, error) {
	// The verbose list comes last and on its own: a binary whose list has no
	// -v prints an error there, which only leaves the flag unreported.
	out, err := sshRun(host, guardedSh(RemoteBinary, "__ht list 2>&1; echo __HAUNTTY_VERSION__; __ht version 2>&1; echo __HAUNTTY_VERBOSE__; __ht list -v 2>&1"))
	if err != nil && strings.TrimSpace(out) == "" {
		return RemoteState{}, err
	}
	return parseRemoteProbe(out), nil
}

func parseRemoteProbe(out string) RemoteState {
	var st RemoteState
	out, verbose, _ := strings.Cut(out, "__HAUNTTY_VERBOSE__")
	listPart, verPart, _ := strings.Cut(out, "__HAUNTTY_VERSION__")
	if v := strings.TrimSpace(verPart); strings.HasPrefix(v, "hauntty ") {
		st.BinaryVersion = strings.Split(v, "\n")[0]
	}
	for _, line := range strings.Split(strings.TrimSpace(listPart), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 2 && f[0] == "*" && looksLikeSID(f[1]):
			st.PrimarySID = f[1]
			if len(f) >= 3 && !strings.Contains(f[2], "@") {
				st.PrimaryName = f[2]
			}
			st.Sessions++
			st.List = append(st.List, parseRemoteSession(f[1:], line, true))
		case len(f) >= 1 && looksLikeSID(f[0]) && !problemRow(line):
			st.Sessions++
			st.List = append(st.List, parseRemoteSession(f, line, false))
		case strings.Contains(line, "daemon runs "):
			// "  ! daemon runs v1.2.3 (client v1.2.4) — restart to upgrade: ..."
			rest := line[strings.Index(line, "daemon runs ")+len("daemon runs "):]
			if v := strings.Fields(rest); len(v) > 0 { // a line that ends here names no version
				st.DaemonVersion = "hauntty " + v[0]
			}
		}
	}
	if st.PrimarySID != "" && st.DaemonVersion == "" {
		st.DaemonVersion = st.BinaryVersion
	}
	st.ResidentInventory = st.PrimarySID != "" && verboseListsResident(verbose, st.PrimarySID)
	return st
}

// verboseListsResident reports whether a remote `list -v` printed the line
// of the daemon whose socket is sid ("  daemon <sid>  <version>  leases=…
// orphan-grace=…") ending in the word resident-inventory. Only that daemon
// line counts: a session's cwd or name is text a client does not control.
func verboseListsResident(verbose, sid string) bool {
	for _, line := range strings.Split(verbose, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == "daemon" && f[1] == sid && f[len(f)-1] == "resident-inventory" {
			return true
		}
	}
	return false
}

// parseRemoteSession reads one session line of `hauntty list`:
// "<sid>  <name>  user@host (ip)  seq=N  [alive]  cwd=<path>  created=…  idle=…  running=seq N (…)".
// f starts at the SID. Older binaries print fewer columns (no name, nothing
// after cwd); what is missing stays empty.
//
// list prints a daemon's text escaped (protocol.TermEscape), so the working
// directory is unescaped here: a session restored into a directory whose
// name holds a newline or an escape sequence is restored into that
// directory, not into its printed form. A name is taken as printed: a valid
// session name never needs escaping, and one that did is refused where it
// becomes shell text (checkSessionName).
func parseRemoteSession(f []string, line string, primary bool) RemoteSession {
	rs := RemoteSession{SID: f[0], Primary: primary}
	if len(f) >= 2 && !strings.Contains(f[1], "@") && !strings.HasPrefix(f[1], "seq=") {
		rs.Name = f[1]
	}
	if _, rest, ok := strings.Cut(line, "  cwd="); ok {
		if i := strings.Index(rest, "  created="); i >= 0 {
			// Delimited: keep the path exactly, trailing space included
			// (`/tmp/build ` must not restore to `/tmp/build`).
			rs.CWD = protocol.TermUnescape(rest[:i])
		} else {
			// An older binary ends the line with cwd: nothing delimits a
			// trailing space from the line's own padding.
			rs.CWD = protocol.TermUnescape(strings.TrimSpace(rest))
		}
	}
	if _, rest, ok := strings.Cut(line, "running=seq "); ok {
		n := 0
		for _, c := range rest {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		rs.RunningSeq = n
	}
	return rs
}

// StopRemoteDaemon ends a daemon through its own CLI on the host — the path
// `upgrade` takes when it has no local forward to the daemon.
func StopRemoteDaemon(host, primarySID string) error {
	// primarySID becomes part of a remote command line and can come from a
	// daemon's own report.
	if !looksLikeSID(primarySID) {
		return fmt.Errorf("%q is not a session ID (8 lowercase hex characters)", primarySID)
	}
	out, err := sshRun(host, stopRemoteDaemonCmd(primarySID))
	if err != nil {
		return fmt.Errorf("stop daemon %s: %w (%s)", primarySID, err, strings.TrimSpace(out))
	}
	return nil
}

// stopRemoteDaemonCmd kills the primary, which is the whole daemon. A remote
// `kill` refuses a primary while other sessions live unless --daemon, and a
// host with other sessions is exactly what an upgrade restarts. A binary too
// old to know --daemon has no such refusal either, so the plain form runs
// when the first one fails.
func stopRemoteDaemonCmd(primarySID string) string {
	k := "__ht kill " + primarySID
	return guardedSh(RemoteBinary, k+" --daemon 2>&1 || "+k+" 2>&1")
}

// errNoSessions means the remote has no live daemon: start one.
var errNoSessions = errors.New("no sessions")

func findExistingSession(host, remotePath string) (string, error) {
	out, err := sshRun(host, guardedSh(remotePath, "__ht list 2>/dev/null || true"))
	if err != nil {
		return "", err
	}
	return parsePrimarySID(out)
}

// parsePrimarySID extracts the PRIMARY session ID from `hauntty list` output —
// the line carrying the "* " marker, and only that line.
//
// Only a primary SID has a socket (~/.hauntty/<sid>/hauntty.sock); spawned sessions
// are reached through it, and the list does not promise the primary comes
// first. Taking "the first SID-shaped line" would forward a socket that does
// not exist whenever a spawned session is listed before it.
//
// The "*" marker itself is never returned as the SID: it would become the
// path /tmp/hauntty-*.sock. Live sessions with no primary marker is an error,
// not "no sessions": starting a second daemon next to a live one is worse
// than refusing.
func parsePrimarySID(listOutput string) (string, error) {
	sawLive := false
	for _, line := range strings.Split(strings.TrimSpace(listOutput), "\n") {
		if problemRow(line) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] != "*" {
			if looksLikeSID(fields[0]) {
				sawLive = true
			}
			continue
		}
		if len(fields) > 1 && looksLikeSID(fields[1]) {
			return fields[1], nil
		}
	}
	if sawLive {
		return "", fmt.Errorf("remote daemon lists sessions but none is marked primary — refusing to guess which socket to forward:\n%s", listOutput)
	}
	return "", errNoSessions
}

// looksLikeSID reports whether s is a hauntty session ID: 8 lowercase hex
// characters. Every value that claims to be one, whoever reported it, passes
// through here before it becomes a socket path, a remote command word or
// part of a line shown to an operator.
func looksLikeSID(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// startRemoteDaemon starts a daemon on the host and returns the session ID
// it printed. The daemon runs in foreground mode under nohup, backgrounded,
// with ~/.hauntty as its base directory (writable without root), and prints
// HAUNTTY_SID=... before it enters its accept loop.
func startRemoteDaemon(host, remotePath string, name string) (string, error) {
	return startRemoteDaemonWith(host, remotePath, name, DaemonFlags{})
}

// DaemonFlags are the options a daemon is started with beyond its name.
// Each is a switch that becomes fixed text of the start line: nothing a
// caller or a host supplies is embedded in it.
type DaemonFlags struct {
	// ResidentInventory starts the daemon with --resident-inventory: on a
	// host with libvirt it keeps each domain's host devices in memory, read
	// from libvirt with no request in flight. Off unless the operator asked.
	ResidentInventory bool
}

// args is the flags as the text appended to the start line.
func (f DaemonFlags) args() string {
	if f.ResidentInventory {
		return " --resident-inventory"
	}
	return ""
}

// startRemoteDaemonWith is startRemoteDaemon for a daemon with flags.
func startRemoteDaemonWith(host, remotePath string, name string, flags DaemonFlags) (string, error) {
	nameArg := ""
	if name != "" {
		// Embedded unquoted in the remote command line, and not every caller
		// takes it from the operator: `upgrade` passes the name the old
		// daemon reported. Checked here, where it becomes shell text.
		if err := checkSessionName(name); err != nil {
			return "", err
		}
		nameArg = " --name " + name
	}
	out, err := sshRun(host, daemonStartCmd(remotePath, nameArg+flags.args()))
	if err != nil {
		if out != "" {
			return parseSID(out)
		}
		return "", fmt.Errorf("start daemon: %w (output: %s)", err, out)
	}
	return parseSID(out)
}

func parseSID(output string) (string, error) {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "HAUNTTY_SID=") {
			return strings.TrimPrefix(line, "HAUNTTY_SID="), nil
		}
	}
	return "", fmt.Errorf("could not parse SID from daemon output: %s", output)
}

// daemonStartCmd is the remote command that starts a daemon. It runs under
// /bin/sh, never the login shell: on macOS that is zsh, whose default BG_NICE
// starts every `&` job at nice +5, and the daemon, its session shells and
// every command run through them inherit it. Started through /bin/sh they
// all run at nice 0. remotePath and nameArg (the checked name and the fixed
// text of DaemonFlags) contain no single quotes.
//
// The boot output goes to ~/.hauntty/boot.out, not to a fixed name in /tmp:
// a redirection there would write through a symlink another user planted.
//
// A daemon that ran here before left its own boot output, with its session
// ID. It is removed before the new daemon is started: the new daemon's
// redirection truncates the file only once the backgrounded shell runs,
// which can be after the first look for the line, and that look would then
// report the earlier daemon's ID.
//
// The daemon prints HAUNTTY_SID= once it listens, which can take a while on
// a loaded host (its first shell has to start and take the wrapper). The
// script polls the boot output for that line every tenth of a second, for at
// most daemonStartPolls polls, and stops early when the daemon has exited;
// then it prints what the daemon wrote, which is the SID or the reason.
func daemonStartCmd(remotePath, nameArg string) string {
	return guardedSh(remotePath, fmt.Sprintf(
		"mkdir -p ~/.hauntty && chmod 700 ~/.hauntty && __ht_ok && { rm -f ~/.hauntty/boot.out; nohup %s daemon --foreground --base-dir ~/.hauntty%s > ~/.hauntty/boot.out 2>&1 < /dev/null & "+
			"p=$!; n=0; while [ $n -lt %d ] && ! grep -q ^HAUNTTY_SID= ~/.hauntty/boot.out 2>/dev/null && kill -0 $p 2>/dev/null; do sleep 0.1 2>/dev/null || sleep 1; n=$((n+1)); done; "+
			"head -5 ~/.hauntty/boot.out; }",
		remotePath, nameArg, daemonStartPolls,
	))
}

// daemonStartPolls bounds the wait for a starting daemon's session ID: 300
// polls of a tenth of a second, 30 s. That is six times the bound the daemon
// gives its first shell to take the wrapper (wrapperReadyTimeout), so a
// daemon that will come up has, and one that hangs is reported.
const daemonStartPolls = 300
