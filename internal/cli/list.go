package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
)

// listOptions are the flags of `hauntty list`.
type listOptions struct {
	verbose bool
	lastCmd bool
}

// listLong is the help text of `hauntty list`.
const listLong = `List every session reachable through this machine's forwards: SID, name,
host (* = the daemon's primary), seq (the last command number assigned on that
session — the next exec gets seq+1), cwd, and idle time. A session running a
command right now shows running=seq N (for how long); exec on it is refused
with session_busy unless --queue.

--last-cmd adds each session's most recent command line (first line, 120
chars) and when it started — "who just restarted that unit?" without reading
journalctl TTYs. -v adds one line per daemon (version, leases, orphan grace)
and implies --last-cmd.`

// newListCmd is `hauntty list`, its flags bound to o.
func newListCmd(o *listOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List active sessions",
		Long:  listLong,
		RunE: func(cmd *cobra.Command, args []string) error {
			return o.run()
		},
	}
	cmd.Flags().BoolVarP(&o.verbose, "verbose", "v", false, "Also print one line per daemon: version, client leases held, orphan grace (implies --last-cmd)")
	cmd.Flags().BoolVar(&o.lastCmd, "last-cmd", false, "Show each session's most recent command line and when it started")
	return cmd
}

// run lists the sessions of every daemon whose socket this client can
// reach, then the sockets that could not be listed.
func (o *listOptions) run() error {
	// Find all hauntty sockets
	matches, _ := filepath.Glob(protocol.SocketGlob())
	if len(matches) == 0 {
		fmt.Println("no active sessions")
		return nil
	}

	// Problem sockets are reported AFTER the live table: leading with
	// them buried the alive sessions an agent was scanning for.
	type problem struct{ sid, line string }
	var problems []problem
	liveVia := map[string]string{} // live SID -> socket that reaches it
	// The record is read before any daemon is asked, so that what a
	// daemon no longer lists can be told from what was bound since.
	// An unusable record binds nothing: every name is then listed as
	// not bound, and the reason is said once.
	bound, boundErr := loadState()
	if boundErr != nil {
		fmt.Fprintf(os.Stderr, "warning: %v: names and hosts are not refs until it is replaced (%s writes a new one)\n", boundErr, newRecordCommand(len(matches)))
	}
	for _, sockPath := range matches {
		// Extract SID from socket path
		base := filepath.Base(sockPath)
		sid := strings.TrimPrefix(base, "hauntty-")
		sid = strings.TrimSuffix(sid, ".sock")

		conn, err := protocol.DialDaemonTimeout(sockPath, 500*time.Millisecond)
		if err != nil {
			// Stale socket
			problems = append(problems, problem{sid, fmt.Sprintf("%-10s  (stale, removed)%s", sid, targetHint(sid))})
			osguard.Remove(sockPath)
			// What was bound through a socket goes with it; a failure
			// leaves an entry no live socket answers to.
			_ = forgetTarget(sid)
			continue
		}

		conn.SetDeadline(time.Now().Add(5 * time.Second))
		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
		conn.Close()

		if err != nil {
			problems = append(problems, problem{sid, describeSockError(sid, err)})
			continue
		}

		if o.verbose {
			resident := ""
			if resp.ResidentInventory {
				resident = "  resident-inventory"
			}
			fmt.Printf("  daemon %s  %s  leases=%d  orphan-grace=%s%s\n", sid, shortVersion(resp.DaemonVersion), resp.Leases, graceLabel(resp.OrphanGraceS), resident)
		}

		// Names and spawned IDs bound through this socket whose
		// sessions its daemon no longer lists; a failure leaves entries
		// that match nothing.
		_ = forgetEndedSessions(sid, resp.Sessions, bound)
		var unbound []string

		// Collect dead non-primary sessions for pruning
		var deadSIDs []string
		for _, s := range resp.Sessions {
			if _, byName := bound.refsOf(sid, s); !byName && s.Name != "" {
				unbound = append(unbound, shown(s.Name))
			}
			liveVia[s.SID] = sockPath
			marker := "  "
			if s.Primary {
				marker = "* "
			}
			status := "alive"
			if !s.Alive {
				status = "dead"
				if !s.Primary {
					deadSIDs = append(deadSIDs, s.SID)
				}
			}
			o.printSession(s, marker, status)
		}
		// What is said about this daemon comes after its rows, before the
		// next daemon's: printed first, it sat under the previous daemon.
		o.printSkew(sid, resp)
		// A session is addressed by name only where this client bound
		// the name (bindings.go). Say which listed names are not refs
		// here, and how one becomes one.
		if len(unbound) > 0 {
			target := bound.targetOf(sid)
			if target == "" {
				target = "<user@host>"
			}
			fmt.Printf("  ! not bound on this client, so not a ref here: %s — use the session ID, or bind a name: hauntty connect %s --name <name>\n",
				strings.Join(unbound, ", "), target)
		}
		printLeaseWarning(resp)

		pruneDead(sockPath, deadSIDs)
	}
	if len(problems) > 0 {
		fmt.Println()
		for _, p := range problems {
			fmt.Println(p.line)
			// The usual way to get here: an older connect forwarded a
			// SPAWNED session's SID, which never has a socket of its own.
			if via, ok := liveVia[p.sid]; ok {
				fmt.Printf("            note: %s is a live spawned session reached through %s — this forward is spurious, 'hauntty clean' removes it\n", p.sid, via)
			}
		}
	}
	return nil
}

// printSkew says when the daemon behind sid runs other code than this
// client: the deployed binary and the RUNNING daemon are different things.
// The command it offers names that daemon: the target this client typed
// for it, or — a daemon this client has no record of — the host the daemon
// reports with --sid, as a plain connect --upgrade is refused there.
func (o *listOptions) printSkew(sid string, resp *protocol.Response) {
	if resp.DaemonVersion != "" && resp.DaemonVersion != VersionString() {
		host := ""
		for _, s := range resp.Sessions {
			if s.Primary {
				host = s.User + "@" + s.Host
			}
		}
		if t := targetFor(sid); t != "" {
			host = t // what the operator typed, rather than what the daemon says it is
		} else {
			host += " --sid " + sid
		}
		dv := shortVersion(resp.DaemonVersion)
		if sameCommit(resp.DaemonVersion, VersionString()) {
			if o.verbose {
				fmt.Printf("  · daemon %s is the same commit as this client, built at another time — nothing to upgrade\n", dv)
			}
		} else if compareVersions(resp.DaemonVersion, VersionString()) > 0 {
			fmt.Printf("  ! daemon runs %s, newer than this client %s — update the client (an --upgrade from here would downgrade it)\n",
				dv, shortVersion(VersionString()))
		} else {
			fmt.Printf("  ! daemon runs %s (client %s, %s) — restart to adopt the client's build: hauntty connect %s --upgrade\n",
				dv, shortVersion(VersionString()), shown(skewDirection(resp.DaemonVersion)), shown(host))
		}
	}
}

// printSession is one session's row (and, with --last-cmd, its last
// command).
func (o *listOptions) printSession(s protocol.SessionInfo, marker, status string) {
	identity := shown(s.User) + "@" + shown(s.Host)
	if s.IP != "" {
		identity += " (" + shown(s.IP) + ")"
	}
	running := ""
	if s.RunningSeq > 0 {
		running = fmt.Sprintf("  running=seq %d (%s)", s.RunningSeq, idleDuration(time.Duration(s.RunningFor)*time.Second))
	}
	// Every field is the daemon's text, escaped: one session is one
	// row, and the cwd field ends where "  created=" begins. The
	// upgrade path parses these rows from a remote list and
	// reverses the escaping (sshx.parseRemoteSession).
	fmt.Printf("%s%-10s  %-20s  %-35s  seq=%-4d  [%s]  cwd=%s  created=%s%s%s\n",
		marker, shown(s.SID), shown(s.Name), identity, s.LastSeq, status, shownCWD(s.CWD), shown(s.Created), idleSuffix(s.LastActive), running)
	if (o.lastCmd || o.verbose) && s.LastCmd != "" {
		at := shown(s.LastCmdAt)
		if t, err := time.Parse(time.RFC3339, s.LastCmdAt); err == nil {
			at = t.Local().Format("2006-01-02 15:04:05") + " (" + idleDuration(time.Since(t)) + " ago)"
		}
		fmt.Printf("              last: %s  — %s\n", at, shownCommand(s.LastCmd))
	}
}

// printLeaseWarning warns about a daemon nobody holds a lease on: it is
// counting down to reaping its sessions (ADR-0004). This client's own
// forward is either an older `ssh -N` one or the holder died — reconnecting
// re-leases it.
func printLeaseWarning(resp *protocol.Response) {
	if resp.OrphanGraceS > 0 && resp.Leases == 0 {
		host := ""
		for _, s := range resp.Sessions {
			if s.Primary {
				host = targetFor(s.SID)
				if host == "" {
					host = s.User + "@" + s.Host
				}
				host = shown(host)
			}
		}
		when := "soon"
		if t, err := time.Parse(time.RFC3339, resp.OrphanedSince); err == nil {
			when = t.Add(time.Duration(resp.OrphanGraceS) * time.Second).Local().Format("15:04:05")
		}
		fmt.Printf("  ! no client lease held — this daemon reaps its sessions and exits at %s unless a client reconnects: hauntty connect %s\n", when, host)
	}
}

// pruneDead kills the dead spawned sessions of the daemon behind sockPath.
func pruneDead(sockPath string, deadSIDs []string) {
	for _, deadSID := range deadSIDs {
		pruneConn, err := protocol.DialDaemon(sockPath)
		if err != nil {
			continue
		}
		resp, err := protocol.SendRequest(pruneConn, &protocol.Request{
			Op:  protocol.OpKill,
			SID: deadSID,
		})
		pruneConn.Close()
		if err == nil && resp.Op != protocol.OpError {
			fmt.Printf("  pruned dead session: %s\n", shown(deadSID))
		}
	}
}

var listCmd = newListCmd(&listOptions{})

// shownCWD is a session's working directory as a list row prints it: shown,
// and with the first space of a "  created=" inside it written \x20, so that
// the first "  created=" of a row is always the end of the cwd field. A
// parser of the row (sshx.parseRemoteSession) cuts there and unescapes,
// which gives the directory back exactly.
func shownCWD(cwd string) string {
	return strings.ReplaceAll(shown(cwd), "  created=", `\x20 created=`)
}

// describeSockError names what a failed socket actually means. A local socket
// that accepts the dial and then resets (or closes) on the first read is an
// ssh forward whose REMOTE end is missing — the daemon is gone, or the forward
// points at a socket that never existed — not a session that ended. Saying
// "connection reset by peer" sent people looking at the wrong side.
func describeSockError(sid string, err error) string {
	target := targetFor(sid)
	where := "the remote host"
	if target != "" {
		where = target
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE) {
		fix := "hauntty clean; hauntty connect <user@host>"
		if target != "" {
			fix = "hauntty clean; hauntty connect " + target
		}
		return fmt.Sprintf("%-10s  [stale: forward dead] the local ssh forward is up, but nothing answers at %s:%s (remote socket missing or daemon gone) — %s",
			sid, where, sshx.RemoteSocketHint(sid), fix)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("%-10s  [unresponsive] no reply within 5s through %s — the daemon or tunnel is wedged%s", sid, where, targetHint(sid))
	}
	return fmt.Sprintf("%-10s  (error: %s)%s", sid, shown(err.Error()), targetHint(sid))
}

// idleSuffix renders "  idle=11d2h" from a session's last_active stamp;
// nothing for an older daemon that does not report one.
func idleSuffix(lastActive string) string {
	t, err := time.Parse(time.RFC3339, lastActive)
	if lastActive == "" || err != nil {
		return ""
	}
	return "  idle=" + idleDuration(time.Since(t))
}

func idleDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "0m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func graceLabel(s int) string {
	if s <= 0 {
		return "off"
	}
	return (time.Duration(s) * time.Second).String()
}

// targetHint is " (was user@host)" when the target cache knows the SID.
func targetHint(sid string) string {
	if t := targetFor(sid); t != "" {
		return " (was " + t + ")"
	}
	return ""
}
