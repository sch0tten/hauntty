package sshx

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Forward forwards the socket of this account's daemon sid on host to the
// well-known local path, and proves it with a real request/response before
// reporting success.
//
// The far end of the forward is the daemon's own socket,
// ~/.hauntty/<sid>/hauntty.sock, never the shared name /tmp/hauntty-<sid>.sock:
// sshd connects to whatever listens at the path it is given, with no owner
// check, and any local account can create a name in /tmp. Before anything
// is forwarded the host is asked where that socket is (privateSocket). A
// SID with no socket of this account's own there is refused: it may be
// another account's daemon, or a name someone planted after this account's
// daemon exited.
//
// A forward whose remote end does not exist still binds locally and accepts
// connect(2) — ssh only fails the remote connect when the first client
// arrives, which the client sees as ECONNRESET on its first read. A forward
// is therefore reported only after a request went through it. On failure
// the dead forward is torn down and the error names the remote path that
// was expected and what exists instead.
func Forward(host, sid string) (*BootstrapResult, error) {
	if !looksLikeSID(sid) {
		return nil, fmt.Errorf("%q is not a session ID (8 lowercase hex characters)", sid)
	}
	remoteSock, err := privateSocket(host, sid)
	if err != nil {
		return nil, fmt.Errorf("%w%s", err, describeRemoteSockets(host))
	}
	localSock, err := forwardSocket(host, sid, remoteSock)
	if err != nil {
		return nil, fmt.Errorf("forward socket: %w", err)
	}
	if err := verifyForward(localSock); err != nil {
		osguard.Remove(localSock)
		KillTunnel(sid)
		return nil, fmt.Errorf("forwarded %s -> %s:%s, but no daemon answered through it (%w)%s",
			localSock, host, remoteSock, err, describeRemoteSockets(host))
	}
	// The forward just proven is the newest; any older forwarder for this SID
	// (an earlier connect, connect --sid, a reattach) is now a duplicate that
	// would otherwise live until its ssh link dies.
	PruneDuplicateTunnels(sid)
	return &BootstrapResult{SID: sid, SockPath: localSock, Host: host}, nil
}

// ErrNotOwnSocket is the refusal of a session ID for which the host has no
// socket of this account's own daemon.
var ErrNotOwnSocket = errors.New("no socket of this account's daemon")

// privateSocketProbe is the remote script that reports where this account's
// daemon sid listens. It answers one line: HAUNTTY_PRIVATE=<absolute path>
// when ~/.hauntty and ~/.hauntty/<sid> are directories of this account that
// neither group nor others can write, and the socket in the second is a
// socket of this account's, not a symlink; HAUNTTY_PRIVATE=open when one of
// the directories can be written by others; HAUNTTY_PRIVATE=none otherwise.
// The path is the directory's physical path (pwd -P), so a symlinked state
// directory is followed once, here, by the account that owns it.
//
// It runs only test, ls, cd and pwd: no hauntty binary is involved, so the
// answer does not depend on which build is in /tmp.
const privateSocketProbe = `/bin/sh -c 'd="$HOME/.hauntty/@SID@"; ` +
	`for p in "$HOME/.hauntty" "$d"; do ` +
	`if [ ! -d "$p" ] || [ ! -O "$p" ]; then echo HAUNTTY_PRIVATE=none; exit 0; fi; ` +
	`set -- $(ls -lndL "$p"); case $1 in ?????w*|????????w*) echo HAUNTTY_PRIVATE=open; exit 0;; esac; ` +
	`done; ` +
	`s="$d/` + protocol.DaemonSocketName + `"; ` +
	`if [ -S "$s" ] && [ ! -L "$s" ] && [ -O "$s" ]; then echo "HAUNTTY_PRIVATE=$(cd "$d" && pwd -P)/` + protocol.DaemonSocketName + `"; else echo HAUNTTY_PRIVATE=none; fi'`

// privateSocket asks host where this account's daemon sid listens and
// returns that path, checked: it must be absolute, clean, end in
// /<sid>/hauntty.sock, and contain only characters that ssh takes literally
// in a -L argument (no ':' that would split it, no '%' or '$' that ssh
// expands, no whitespace).
func privateSocket(host, sid string) (string, error) {
	out, err := sshRun(host, strings.ReplaceAll(privateSocketProbe, "@SID@", sid))
	if err != nil {
		return "", fmt.Errorf("ask %s where the daemon %s listens: %w", host, sid, err)
	}
	answer := ""
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "HAUNTTY_PRIVATE="); ok {
			answer = v
		}
	}
	switch answer {
	case "":
		return "", fmt.Errorf("ask %s where the daemon %s listens: no answer", host, sid)
	case "none":
		return "", fmt.Errorf("%w with session ID %s on %s (%s is not there): it may be another account's daemon, or one that has exited, and a session ID is forwarded only to a socket in this account's own state directory",
			ErrNotOwnSocket, sid, host, RemoteSocketHint(sid))
	case "open":
		return "", fmt.Errorf("%w with session ID %s on %s: ~/.hauntty or ~/.hauntty/%s there can be written by its group or by others, so a socket in it proves nothing; make both mode 0700", ErrNotOwnSocket, sid, host, sid)
	}
	if err := checkPrivateSocketPath(answer, sid); err != nil {
		return "", fmt.Errorf("%s reported the socket of %s as %q: %w", host, sid, answer, err)
	}
	return answer, nil
}

// checkPrivateSocketPath accepts what privateSocketProbe can print for sid
// on a host whose home directory has an ordinary name.
func checkPrivateSocketPath(p, sid string) error {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p || !strings.HasSuffix(p, "/"+sid+"/"+protocol.DaemonSocketName) {
		return errors.New("not an absolute, clean path to that session's socket")
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-+@", c)) {
			return fmt.Errorf("it contains %q, which ssh would not take literally in a forward; forward it by hand with ssh -L", c)
		}
	}
	return nil
}

// verifyForward performs one OpList round-trip through the forward, retrying
// briefly while ssh finishes binding. Every failure mode of a dead forward
// (no local socket, refused, reset on first read) ends up here.
func verifyForward(localSock string) error {
	var lastErr error
	for i := 0; i < 10; i++ {
		lastErr = probeSocket(localSock)
		if lastErr == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return lastErr
}

func probeSocket(sock string) error {
	conn, err := protocol.DialDaemonTimeout(sock, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return err
	}
	if resp.Op == protocol.OpError {
		return fmt.Errorf("daemon error: %s", resp.Error)
	}
	return nil
}

// describeRemoteSockets lists the sockets of this account's daemons on the
// remote, so that a failed forward says what to forward instead. It runs only
// on the failure path and adds nothing when the host cannot be asked.
//
// Every line of the answer is text from the remote host, and the message it
// goes into ends with a command for whoever reads it to run. So nothing of
// the answer is repeated as it came: a line counts only if it has the exact
// shape of a socket path or of a session ID, and the message is built from
// the session IDs taken out of those. Anything else is counted, not quoted.
func describeRemoteSockets(host string) string {
	out, err := sshRun(host, `for s in ~/.hauntty/*/`+protocol.DaemonSocketName+`; do [ -S "$s" ] && [ -O "$s" ] && echo "$s"; done; grep -h '^HAUNTTY_SID=' ~/.hauntty/boot.out 2>/dev/null`)
	if err != nil && strings.TrimSpace(out) == "" {
		return ""
	}
	var socks []string
	live := map[string]bool{}
	boot, odd := "", 0
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if v, ok := strings.CutPrefix(l, "HAUNTTY_SID="); ok {
			if looksLikeSID(v) {
				boot = v
			} else {
				odd++
			}
			continue
		}
		if sid, ok := remoteSocketSID(l); ok {
			socks = append(socks, RemoteSocketHint(sid))
			live[sid] = true
		} else {
			odd++
		}
	}
	msg := "\n  this account's daemon sockets there: "
	if len(socks) == 0 {
		msg += "none"
	} else {
		msg += strings.Join(socks, ", ")
	}
	// The last daemon started is suggested only while its socket is there:
	// a daemon that has exited would be refused.
	if boot != "" && live[boot] {
		msg += fmt.Sprintf("\n  last daemon started reported SID %s — force it with: hauntty connect %s --sid %s", boot, host, boot)
	}
	if odd > 0 {
		msg += fmt.Sprintf("\n  (%d line(s) of the host's answer were neither a socket path nor a session ID and are not shown)", odd)
	}
	return msg
}

// RemoteSocketHint is how a message names the socket of sid on a host, the
// far end of its forward: the path under the remote home directory.
func RemoteSocketHint(sid string) string {
	return protocol.DaemonSocketPath("~/.hauntty", sid)
}

// remoteSocketSID returns the session ID in the path of a daemon's own
// socket (<anything>/<sid>/hauntty.sock), and false for any other text.
func remoteSocketSID(p string) (string, bool) {
	dir, ok := strings.CutSuffix(p, "/"+protocol.DaemonSocketName)
	if !ok || !strings.HasPrefix(p, "/") || strings.ContainsAny(p, " \t") {
		return "", false
	}
	sid := path.Base(dir)
	if !looksLikeSID(sid) || path.Clean(p) != p {
		return "", false
	}
	return sid, true
}

// leaseScript is the forwarder's remote command, run inside guardedSh. The
// binary must pass the guard, or the command ends at once and so does the
// forward. A binary that knows the lease verb runs the holder, and the
// holder's exit ends the forward: a holder that could not reach this
// account's daemon, or refused what it found, takes the forward down with it
// instead of leaving a link to something else.
//
// Only a binary that does not know the verb gets the fallback, a heartbeat
// loop that keeps the forward up without a lease and also ends with the
// link. Such a build answers `lease <sid>` with "unknown command" and exit
// status 1, the status a holder that refused also exits with, so the verb is
// recognised beforehand by its own usage line in `lease --help`, which such a
// build answers the same way: "unknown command", exit 1, no usage line.
func leaseScript(sid string) string {
	return fmt.Sprintf(`__ht_ok || exit $?; if __ht lease --help 2>/dev/null | grep -q "hauntty lease "; then __ht lease %s; else while echo; do sleep 20; done; fi`, sid)
}

// forwardSocket starts the ssh forwarder from the well-known local name of
// sid to remoteSock, the daemon's own socket on host. Returns the local
// socket path.
func forwardSocket(host, sid, remoteSock string) (string, error) {
	// sid can be what a just-started remote daemon printed. It becomes a
	// local path that is removed and bound, and part of a remote command.
	if !looksLikeSID(sid) {
		return "", fmt.Errorf("%q is not a session ID (8 lowercase hex characters)", sid)
	}
	if err := CheckTarget(host); err != nil {
		return "", err
	}
	if err := checkPrivateSocketPath(remoteSock, sid); err != nil {
		return "", err
	}
	localSock := protocol.SocketPath(sid)

	// Remove stale local socket
	osguard.Remove(localSock)

	// Start the SSH forwarder in the background. It is not `ssh -N`: its remote
	// command is the lease holder (ADR-0004) — `hauntty lease <sid>` keeps one
	// connection to the daemon open for exactly as long as this ssh link lives,
	// so a dead link becomes a dropped lease and the daemon reaps its sessions.
	remoteCmd := guardedSh(RemoteBinary, leaseScript(sid))
	cmd := exec.Command("ssh",
		"-f",                             // go to background (implies -n)
		"-o", "ExitOnForwardFailure=yes", // fail if forwarding fails
		"-o", "StreamLocalBindUnlink=yes", // remove stale local socket
		"-o", "ServerAliveInterval=60", // send keepalive every 60s
		"-o", "ServerAliveCountMax=3", // die after 3 missed keepalives
		"-L", fmt.Sprintf("%s:%s", localSock, remoteSock), // forward unix socket
		"--", host,
		remoteCmd,
	)

	// The -f forwarder daemonizes and its children (including ProxyJump's -W
	// helper) inherit whatever stdio they are handed. With an inherited pipe,
	// `connect host | tail` would hang after connect exited: the pipe never
	// sees EOF. stdin/stdout go to /dev/null (nil); stderr is captured to a
	// temp file that is shown only when tunnel setup fails.
	cmd.Stdin = nil
	cmd.Stdout = nil
	errFile, tmpErr := os.CreateTemp("", "hauntty-tunnel-*.log")
	if tmpErr == nil {
		cmd.Stderr = errFile
	} else {
		cmd.Stderr = nil
	}

	runErr := cmd.Run()
	detail := ""
	if errFile != nil {
		errFile.Close()
		if runErr != nil {
			if b, rerr := os.ReadFile(errFile.Name()); rerr == nil && len(strings.TrimSpace(string(b))) > 0 {
				detail = ": " + strings.TrimSpace(string(b))
			}
		}
		// Unlinking is safe even though the daemonized child keeps the fd.
		osguard.Remove(errFile.Name())
	}
	if runErr != nil {
		return "", fmt.Errorf("ssh tunnel: %w%s", runErr, detail)
	}

	// Wait for the socket to appear
	for i := 0; i < 20; i++ {
		if _, err := os.Stat(localSock); err == nil {
			return localSock, nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	return localSock, nil // return anyway — might work
}
