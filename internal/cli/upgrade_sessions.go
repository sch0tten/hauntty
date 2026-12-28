package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
)

// Restarting a daemon ends every session on it. Agents address sessions by
// name, so a restart that brought back only the primary's name would break
// every other agent's `-s <name>` on that host. An upgrade therefore
// snapshots every session first, and after the restart re-creates each one
// under its name, in its working directory. What a fresh shell cannot have —
// environment, shell state, background jobs, a running command — is said,
// never implied.

// notPreservedNote is what a restart does not carry over, stated in the plan,
// the result and --json.
const notPreservedNote = "each session is re-created under its name in its working directory; " +
	"environment variables, shell variables/functions/aliases, background jobs, " +
	"command history, SIDs and seq numbers do not survive a restart"

// upgradeSession is one session a restart ends and re-creates.
type upgradeSession struct {
	Name        string `json:"name"`
	SID         string `json:"sid"` // the SID it has now; a restart never keeps it
	Primary     bool   `json:"primary,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	RunningSeq  int    `json:"running_seq,omitempty"` // a command runs right now: a restart kills it
	RunningForS int    `json:"running_for_s,omitempty"`
}

// restoredSession is a session re-created after the restart.
type restoredSession struct {
	Name        string `json:"name"`
	SID         string `json:"sid"` // its NEW SID
	OldSID      string `json:"old_sid,omitempty"`
	Primary     bool   `json:"primary,omitempty"`
	CWD         string `json:"cwd,omitempty"` // the cwd it had before the restart
	CWDRestored bool   `json:"cwd_restored"`
	Note        string `json:"note,omitempty"` // why the cwd was not restored
}

// lostSession is a session the restart ended and could not re-create.
type lostSession struct {
	Name   string `json:"name,omitempty"`
	OldSID string `json:"old_sid"`
	Reason string `json:"reason"`
}

// upgradeOutcome is what one daemon restart did.
type upgradeOutcome struct {
	Result   *sshx.BootstrapResult
	Before   []upgradeSession
	Restored []restoredSession
	Lost     []lostSession
	// Flags the new daemon was started with; Carried names those that came
	// from the daemon it replaced rather than from the call.
	Flags   sshx.DaemonFlags
	Carried []string
}

// restartFlags are what a restart starts the new daemon with. A flag the
// caller typed is used as typed, `--resident-inventory=false` included; one
// it did not type is carried over from the daemon the restart replaces, as
// that daemon reports it (list's resident_inventory), so an upgrade does not
// silently take away what a host was started with. A daemon that predates
// the report reads as started without it.
type restartFlags struct {
	typed         sshx.DaemonFlags
	residentTyped bool // --resident-inventory was on the command line
}

// resolve is the flags for the new daemon given whether the old one was
// started with --resident-inventory, and the names of the flags carried.
func (r restartFlags) resolve(oldResident bool) (sshx.DaemonFlags, []string) {
	f := r.typed
	if !r.residentTyped && oldResident && !f.ResidentInventory {
		f.ResidentInventory = true
		return f, []string{"resident-inventory"}
	}
	return f, nil
}

// carriedNote is the line a restart prints for the flags it carried over.
func carriedNote(host string, carried []string) string {
	return fmt.Sprintf("note: %s: the new daemon keeps --%s, as the one it replaced was started (pass --%s=false to drop it)",
		host, carried[0], carried[0])
}

// Swappable for tests: the restart's remote steps.
var (
	bootstrapHost    = bootstrapAccepted
	stopRemoteDaemon = sshx.StopRemoteDaemon
	probeRemote      = sshx.ProbeRemote
	// The sweep reports on stderr (stdout belongs to the result). Its own
	// error is that the socket directory cannot be listed, which the
	// bootstrap that follows meets and reports with the host's name.
	reapAfterKill = func() { _, _, _ = reapSocketsTo(os.Stderr, true) }
)

// snapshotFromInfos orders a daemon's sessions primary first, then as listed.
func snapshotFromInfos(infos []protocol.SessionInfo) []upgradeSession {
	var out []upgradeSession
	for pass := 0; pass < 2; pass++ {
		for _, s := range infos {
			if s.Primary != (pass == 0) {
				continue
			}
			out = append(out, upgradeSession{Name: s.Name, SID: s.SID, Primary: s.Primary, CWD: s.CWD,
				RunningSeq: s.RunningSeq, RunningForS: s.RunningFor})
		}
	}
	return out
}

// snapshotFromRemote is the same snapshot from a remote `list`'s text (the
// path upgrade takes when no local forward reaches the daemon).
func snapshotFromRemote(list []sshx.RemoteSession) []upgradeSession {
	infos := make([]protocol.SessionInfo, 0, len(list))
	for _, r := range list {
		infos = append(infos, protocol.SessionInfo{SID: r.SID, Name: r.Name, Primary: r.Primary, CWD: r.CWD, RunningSeq: r.RunningSeq})
	}
	return snapshotFromInfos(infos)
}

// snapshotDaemon lists a live daemon's sessions through its socket.
func snapshotDaemon(sock string) (string, []upgradeSession, error) {
	s, err := snapshotDaemonState(sock)
	return s.version, s.sessions, err
}

// daemonSnapshot is what a restart needs of the daemon it replaces.
type daemonSnapshot struct {
	version  string
	sessions []upgradeSession
	// resident: started with --resident-inventory (false from a daemon
	// that predates the report).
	resident bool
}

// snapshotDaemonState is snapshotDaemon with the flags the daemon reports.
func snapshotDaemonState(sock string) (daemonSnapshot, error) {
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return daemonSnapshot{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
	if err != nil {
		return daemonSnapshot{}, err
	}
	if resp.Op == protocol.OpError {
		return daemonSnapshot{}, fmt.Errorf("list: %s", resp.Error)
	}
	return daemonSnapshot{version: resp.DaemonVersion, sessions: snapshotFromInfos(resp.Sessions),
		resident: resp.ResidentInventory}, nil
}

// runningIn lists the sessions running a command right now.
func runningIn(snap []upgradeSession) []upgradeSession {
	var out []upgradeSession
	for _, s := range snap {
		if s.RunningSeq > 0 {
			out = append(out, s)
		}
	}
	return out
}

// primaryName is the name the restarted daemon's primary gets: the old
// primary's, else fallback (connect --name), else "" (auto-generated).
func primaryName(snap []upgradeSession, fallback string) string {
	for _, s := range snap {
		if s.Primary && s.Name != "" {
			return s.Name
		}
	}
	return fallback
}

// refuseRunning is the error for a host whose sessions run a command and no
// --force was given: a restart would kill them, and that is never silent.
func refuseRunning(host string, running []upgradeSession, flag string) error {
	var parts []string
	for _, s := range running {
		parts = append(parts, fmt.Sprintf("%s (seq %d, %ds)", sessionLabel(s), s.RunningSeq, s.RunningForS))
	}
	return &codedError{Code: "session_running",
		Msg: fmt.Sprintf("%s: %d session(s) are running a command that a restart would kill: %s",
			host, len(running), strings.Join(parts, ", ")),
		Hint: fmt.Sprintf("wait for them (hauntty wait -s <name> --seq N), or re-run with %s to kill them", flag)}
}

func sessionLabel(s upgradeSession) string {
	if s.Name != "" {
		return s.Name
	}
	return s.SID
}

// upgradeDaemon restarts a host's daemon so it adopts the deployed binary —
// snapshot every session, kill the primary (which shuts the daemon down),
// reap the local socket and tunnel, bootstrap again, then re-create every
// session by name in its cwd. Refused when a session runs a command, unless
// force. Shared by `connect --upgrade` and `upgrade --yes`; binary is the
// hauntty to deploy ("" = this build), rf the flags the call typed; one it
// did not type is carried over from the old daemon (restartFlags).
//
// The snapshot is taken HERE, immediately before the kill, so a session
// spawned (or a command started) since the plan was printed is not lost.
func upgradeDaemon(host, sockPath, binary, fallbackName string, force bool, rf restartFlags) (*upgradeOutcome, error) {
	old, err := snapshotDaemonState(sockPath)
	if err != nil {
		return nil, fmt.Errorf("upgrade: list sessions before the restart: %w", err)
	}
	snap := old.sessions
	flags, carried := rf.resolve(old.resident)
	if running := runningIn(snap); len(running) > 0 && !force {
		return &upgradeOutcome{Before: snap}, refuseRunning(host, running, "--force")
	}
	var primarySID string
	for _, s := range snap {
		if s.Primary {
			primarySID = s.SID
		}
	}
	fmt.Fprintf(os.Stderr, "upgrading %s: restarting the daemon (%d session(s) end and are re-created by name)...\n", host, len(snap))
	// Read before the stop: reaping the dead socket forgets its entry.
	bound := bindingOf(socketSID(sockPath))

	conn, err := protocol.DialDaemon(sockPath)
	if err != nil {
		return nil, fmt.Errorf("upgrade: dial daemon: %w", err)
	}
	// stop_daemon: the daemon refuses to end its primary beside other
	// sessions without it, and those are the sessions re-created below.
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpKill, SID: primarySID, StopDaemon: true})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("upgrade: kill daemon: %w", err)
	}
	if resp.Op == protocol.OpError {
		conn.Close()
		return nil, fmt.Errorf("upgrade: kill daemon: %s", resp.Error)
	}
	// A daemon that stopped ends this connection when it is gone (as for
	// `kill`): only then is the dead socket and its forwarder cleared, so the
	// fresh bootstrap binds cleanly. A sweep made while the old daemon still
	// answered, after a guessed interval, would have kept both.
	waitClosed(conn, daemonStopWait)
	conn.Close()
	reapAfterKill()

	out, err := bootstrapAndRestore(host, binary, snap, fallbackName, flags)
	if err != nil {
		return out, err
	}
	out.Carried = carried
	// The restart gave the daemon a new socket and every session a new ID.
	// What was bound through the old socket follows the sessions that were
	// re-created under their names, so `-s <name>` keeps meaning this host.
	notes, berr := moveBindings(bound, out.Result.SID, host, out.Restored)
	for _, n := range notes {
		fmt.Fprintf(os.Stderr, "note: %s\n", n)
	}
	if berr != nil {
		fmt.Fprintf(os.Stderr, "warning: %v: the re-created sessions are addressed by ID until their names are bound again (hauntty connect %s --name <name>)\n", berr, host)
	}
	return out, nil
}

// upgradeViaRemoteCLI is upgradeDaemon for a daemon no local forward reaches:
// stopped through its own CLI on the host. Like upgradeDaemon, it lists the
// sessions again (the remote `list`) immediately before the stop — never the
// plan's snapshot, which can be minutes old: a command started or a session
// spawned since then must be refused or re-created, not silently killed. It
// deploys this build. A flag rf does not type is carried over from what
// the remote `list -v` says of the daemon it stops.
func upgradeViaRemoteCLI(host string, force bool, rf restartFlags) (*upgradeOutcome, error) {
	st, err := probeRemote(host)
	if err != nil {
		return nil, fmt.Errorf("upgrade: list sessions before the restart: %w", err)
	}
	if st.PrimarySID == "" {
		// The daemon ended since the plan: nothing to stop, re-create or
		// carry over.
		flags, _ := rf.resolve(false)
		res, err := bootstrapHost(host, "", "", flags)
		if err != nil {
			return nil, err
		}
		return &upgradeOutcome{Result: res, Flags: flags}, nil
	}
	flags, carried := rf.resolve(st.ResidentInventory)
	snap := snapshotFromRemote(st.List)
	if running := runningIn(snap); len(running) > 0 && !force {
		return &upgradeOutcome{Before: snap}, refuseRunning(host, running, "--force")
	}
	fmt.Fprintf(os.Stderr, "upgrading %s: stopping the daemon via the remote CLI (%d session(s) end and are re-created by name)...\n", host, len(snap))
	if err := stopRemoteDaemon(host, st.PrimarySID); err != nil {
		return nil, err
	}
	out, err := bootstrapAndRestore(host, "", snap, "", flags)
	if out != nil {
		out.Carried = carried
	}
	return out, err
}

// bootstrapAndRestore starts the new daemon (binary; "" = this build) with
// the old primary's name and the flags the caller asked for, and re-creates
// every other session of the snapshot.
func bootstrapAndRestore(host, binary string, snap []upgradeSession, fallbackName string, flags sshx.DaemonFlags) (*upgradeOutcome, error) {
	res, err := bootstrapHost(host, binary, primaryName(snap, fallbackName), flags)
	if err != nil {
		return nil, err
	}
	out := &upgradeOutcome{Result: res, Before: snap, Flags: flags}
	out.Restored, out.Lost = restoreSessions(res.SockPath, res.SID, snap)
	return out, nil
}

// restoreSessions re-creates the snapshot on the restarted daemon: the
// primary already exists (res.SID), every other NAMED session is spawned
// under its name, and each one is moved back to its cwd. A session with no
// name cannot be re-addressed (SIDs are never preserved) and is reported lost.
func restoreSessions(sock, newPrimarySID string, snap []upgradeSession) ([]restoredSession, []lostSession) {
	var restored []restoredSession
	var lost []lostSession
	newPrimaryName := ""
	if _, now, err := snapshotDaemon(sock); err == nil {
		for _, s := range now {
			if s.Primary {
				newPrimaryName = s.Name
			}
		}
	}
	for _, s := range snap {
		r := restoredSession{Name: s.Name, OldSID: s.SID, Primary: s.Primary, CWD: s.CWD}
		switch {
		case s.Primary:
			r.SID = newPrimarySID
			if newPrimaryName != "" {
				r.Name = newPrimaryName
			}
		case s.Name == "":
			lost = append(lost, lostSession{OldSID: s.SID, Reason: "it had no name (its daemon predates names) and a SID is never preserved"})
			continue
		default:
			sid, _, err := ensureNamedSession(sock, s.Name, nil)
			if err != nil {
				lost = append(lost, lostSession{Name: s.Name, OldSID: s.SID, Reason: err.Error()})
				continue
			}
			r.SID = sid
		}
		if s.CWD != "" {
			r.CWDRestored, r.Note = restoreCWD(sock, r.SID, s.CWD)
		}
		restored = append(restored, r)
	}
	return restored, lost
}

// restoreCWD moves a fresh session's shell to cwd (a `cd` that persists: not
// a subshell). A cwd that no longer exists leaves the session in its home
// directory, and the note says why.
func restoreCWD(sock, sid, cwd string) (bool, string) {
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return false, fmt.Sprintf("cwd not restored: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	enc, dec := protocol.NewEncoder(conn), protocol.NewDecoder(conn)
	if err := enc.Encode(&protocol.Request{Op: protocol.OpExec, SID: sid, Cmd: "cd -- " + shellQuote(cwd),
		IfBusy: "fail", TimeoutS: 15}); err != nil {
		return false, fmt.Sprintf("cwd not restored: %v", err)
	}
	var seq int
	for {
		var resp protocol.Response
		if err := dec.Decode(&resp); err != nil {
			return false, fmt.Sprintf("cwd not restored: %v", err)
		}
		switch resp.Op {
		case protocol.OpAck:
			seq = resp.Seq
			continue
		case protocol.OpError:
			return false, "cwd not restored: " + resp.Error
		case protocol.OpDone:
		default:
			continue
		}
		if resp.RC != nil && *resp.RC == 0 {
			return true, ""
		}
		why := "it no longer exists or is not accessible"
		if resp.StderrLines > 0 {
			if lines, err := fetchStream(enc, dec, sid, seq, "stderr", 0, 1); err == nil && len(lines) > 0 {
				why = strings.TrimSpace(lines[0])
			}
		}
		return false, fmt.Sprintf("cwd %s not restored (%s); the session starts in its home directory", cwd, why)
	}
}

// printRestoreSummary is the text form of what a restart re-created.
func printRestoreSummary(o *upgradeOutcome, indent string) {
	for _, r := range o.Restored {
		mark := " "
		if r.Primary {
			mark = "*"
		}
		cwd := ""
		switch {
		case r.CWD == "":
		case r.CWDRestored:
			cwd = "  cwd=" + shown(r.CWD)
		default:
			cwd = "  cwd not restored: " + shown(r.Note)
		}
		fmt.Fprintf(os.Stderr, "%s%s %-20s %s%s\n", indent, mark, shown(r.Name), shown(r.SID), cwd)
	}
	for _, l := range o.Lost {
		fmt.Fprintf(os.Stderr, "%s! %-20s not re-created: %s\n", indent, shown(orStr(l.Name, l.OldSID)), shown(l.Reason))
	}
}

// bootstrapAccepted brings a daemon up on host after an upgrade stopped the
// old one. The new daemon reports a new session ID, which is accepted under
// the rule connect applies (acceptReportedSID).
func bootstrapAccepted(host, binary, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
	return sshx.BootstrapWith(host, sshx.BootstrapOptions{Binary: binary, Name: name, Daemon: flags,
		AcceptSID: acceptReportedSID(host)})
}
