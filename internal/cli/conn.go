package cli

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// sessionCandidate is one session a local daemon reported, annotated with the
// socket it is reachable through.
type sessionCandidate struct {
	Sock      string
	Info      protocol.SessionInfo
	MachineID string // the daemon's host identity, when it reports one
	DaemonVer string // the daemon's running version (list.daemon_version)
}

// resolveSession dials the right daemon for a session ref and returns the
// connection plus the in-daemon SID to route to.
//
// The ref may be a SID, a session name (`spectral-willow`), or a host
// (`node02` / `ops@node02`, resolving to that daemon's primary session). An
// empty ref falls back to $HAUNTTY_SID. A primary SID has its own forwarded
// socket and is dialled directly. Anything else is looked up in the client's
// record of what it bound (bindings.go) and then confirmed against the
// session list of the daemon it is bound to: the record says where a ref may
// lead, the daemon only whether the session is still there.
func resolveSession(ref string) (net.Conn, string, error) {
	d, err := dialRef(ref)
	return d.Conn, d.SID, err
}

// dialedSession is a resolved ref: the connection to its daemon, the session
// to route to inside it, and how the client got there.
type dialedSession struct {
	Conn net.Conn
	SID  string
	// Sock is the well-known socket name that was dialled: the forwarded
	// socket whose entry in the client's record the session is bound
	// through. It is the name the client chose to dial, not the address the
	// peer reports for itself.
	Sock string
	Tier string // tierSID, tierName or tierHost
}

// dialRef resolves a ref and connects to its daemon.
func dialRef(ref string) (dialedSession, error) {
	if ref == "" {
		ref = os.Getenv("HAUNTTY_SID")
	}
	if ref == "" {
		return dialedSession{}, &sessionError{Code: "no_session_ref", Msg: "no session specified — pass -s <sid|name|host> or set HAUNTTY_SID",
			Hint: "hauntty list"}
	}

	// A ref shaped like a session ID is first tried as the name of a
	// forwarded socket. Only such a ref is ever turned into a path.
	if looksLikeSIDRef(ref) {
		sock := protocol.SocketPath(ref)
		if conn, err := protocol.DialDaemon(sock); err == nil {
			return dialedSession{Conn: conn, SID: ref, Sock: sock, Tier: tierSID}, nil
		}
	}

	st, stErr := loadState()
	socks, _ := filepath.Glob(protocol.SocketGlob())
	m := st.match(listAllDaemons(socks), ref)
	switch len(m.Picked) {
	case 1:
		pick := m.Picked[0]
		conn, err := protocol.DialDaemon(pick.Sock)
		if err != nil {
			return dialedSession{}, &sessionError{Code: "session_unreachable", Ref: ref,
				Msg:  fmt.Sprintf("session %s: daemon went away — try 'hauntty connect <user@host>' to re-establish: %v", ref, err),
				Hint: connectHint(ref)}
		}
		return dialedSession{Conn: conn, SID: pick.Info.SID, Sock: pick.Sock, Tier: m.Tier}, nil
	case 0:
		return dialedSession{}, unresolvedRef(st, stErr, m, ref, len(socks))
	default:
		var opts []string
		for _, c := range m.Picked {
			opts = append(opts, fmt.Sprintf("%s (%s, %s@%s)", c.Info.SID, c.Info.Name, c.Info.User, c.Info.Host))
		}
		return dialedSession{}, &sessionError{Code: "ambiguous_ref", Ref: ref,
			Msg: fmt.Sprintf("session ref %q is ambiguous — use a SID: %s", ref, strings.Join(opts, ", "))}
	}
}

// unresolvedRef is the error for a ref no bound, live session answers to.
// It says which of four things is the case, because the remedy differs: the
// client's record cannot be used; the ref is bound and its daemon is away;
// the ref is only reported by a daemon it was never bound to; nothing knows
// it at all.
func unresolvedRef(st *clientState, stErr error, m refMatch, ref string, sockets int) error {
	if stErr != nil {
		return &sessionError{Code: "client_state_rejected", Ref: ref,
			Msg: fmt.Sprintf("session %s: %v. A name or a host resolves only through that record; the session ID of a forwarded socket (hauntty list) works without it, and %s writes a new record",
				ref, stErr, newRecordCommand(sockets)),
			Hint: "hauntty list"}
	}
	switch {
	case len(m.Bound) > 0:
		return boundElsewhere(st, m, ref)
	case len(m.Reported) > 0:
		return unboundRef(st, m, ref)
	}
	// Nothing answers to it — distinguish the two common failure modes
	// instead of always blaming the socket.
	if _, statErr := os.Stat(protocol.SocketPath(ref)); !looksLikeSIDRef(ref) || os.IsNotExist(statErr) {
		if sockets == 0 {
			return &sessionError{Code: "no_sessions", Ref: ref,
				Msg:  fmt.Sprintf("session %s: no active sessions — run 'hauntty connect <user@host>' to start (or re-establish) one", ref),
				Hint: connectHint(ref)}
		}
		return &sessionError{Code: "session_not_found", Ref: ref,
			Msg:  fmt.Sprintf("session %s: not found in any active daemon — run 'hauntty list' to see live sessions", ref),
			Hint: connectHint(ref)}
	}
	return &sessionError{Code: "session_unreachable", Ref: ref,
		Msg:  fmt.Sprintf("session %s: connection refused — the SSH tunnel or daemon may be down, try 'hauntty connect <user@host>' to re-establish", ref),
		Hint: connectHint(ref)}
}

// boundElsewhere is the error for a ref this client bound to a daemon that
// does not answer to it now. If another daemon reports the same ref, the
// error names both and says nothing was sent: a report is not a binding.
func boundElsewhere(st *clientState, m refMatch, ref string) error {
	var where []string
	for _, psid := range m.Bound {
		where = append(where, st.describeDaemon(psid))
	}
	hint := "hauntty connect <user@host>"
	if t := st.targetOf(m.Bound[0]); t != "" {
		hint = "hauntty connect " + t
	}
	if m.Tier == tierName {
		hint += " --name " + ref
	}
	msg := fmt.Sprintf("session %s: this client bound it at %s, where no live session answers to it now — re-establish it: %s",
		ref, strings.Join(where, " and "), hint)
	if len(m.Reported) > 0 {
		msg += fmt.Sprintf(". %s; nothing was sent there, because a daemon's own report does not make a ref its own",
			reportedBy(st, m.Reported, ref))
	}
	return &sessionError{Code: "session_unreachable", Ref: ref, Msg: msg, Hint: hint}
}

// unboundRef is the error for a ref that daemons report and this client
// never bound: a session created from another machine, by a build that kept
// no bindings, or a claim. The client cannot tell these apart, so it sends
// nothing and names the command that binds the ref to a target of the
// operator's choosing.
func unboundRef(st *clientState, m refMatch, ref string) error {
	hint := "hauntty connect <user@host>"
	if len(m.Reported) == 1 {
		if t := st.targetOf(socketSID(m.Reported[0].Sock)); t != "" {
			hint = "hauntty connect " + t
		}
	}
	if m.Tier != tierHost {
		name := ref
		if m.Tier == tierSID && len(m.Reported) == 1 && m.Reported[0].Info.Name != "" {
			name = m.Reported[0].Info.Name
		}
		hint += " --name " + name
	}
	// The operator can always say which daemon they mean by naming its
	// socket: the session is then picked inside that daemon, by --target.
	through := ""
	if len(m.Reported) == 1 && m.Tier != tierHost {
		through = fmt.Sprintf("address it through that daemon's socket (-s %s --target %s), or ", socketSID(m.Reported[0].Sock), m.Reported[0].Info.SID)
	}
	if m.Tier == tierHost {
		return reportedHostRef(st, m, ref, hint)
	}
	return &sessionError{Code: "unbound_ref", Ref: ref,
		Msg: fmt.Sprintf("session %s: not bound on this client. %s, but this client did not create or adopt it there, and a daemon's own report does not make a ref its own; nothing was sent. To use it, %sbind it to the target you mean: %s",
			ref, reportedBy(st, m.Reported, ref), through, hint),
		Hint: hint}
}

// reportedHostRef is the error for a host ref that only daemons report as
// their host name. A reported host name is never a ref, also for the daemon
// that reports it: the operator may mean another machine of that name, one
// this client never connected to. The message names the refs that do reach
// each reporting daemon: the target typed at connect and the socket's ID.
func reportedHostRef(st *clientState, m refMatch, ref, hint string) error {
	var use []string
	for _, c := range m.Reported {
		psid := socketSID(c.Sock)
		if t := st.targetOf(psid); t != "" {
			use = append(use, fmt.Sprintf("-s %s or -s %s", t, psid))
		} else {
			use = append(use, "-s "+psid)
		}
	}
	return &sessionError{Code: "unbound_ref", Ref: ref,
		Msg: fmt.Sprintf("session %s: not bound on this client. %s as its host. A host name a daemon reports is shown, never used as a ref, so nothing was sent. A host ref is the ssh target you typed at connect, or its host part. To reach the daemon that reports this name, use %s; to reach a machine of that name, connect to it: hauntty connect <user@%s>",
			ref, reportedBy(st, m.Reported, ref), strings.Join(use, "; "), targetHostPart(ref)),
		Hint: hint}
}

// reportedBy describes the daemons that list a session under ref, by the
// target this client reaches them through.
func reportedBy(st *clientState, reported []sessionCandidate, ref string) string {
	var who []string
	for _, c := range reported {
		who = append(who, fmt.Sprintf("%s (session %s)", st.describeDaemon(socketSID(c.Sock)), c.Info.SID))
	}
	return fmt.Sprintf("A session answering to %q is reported by %s", ref, strings.Join(who, " and by "))
}

// describeDaemon names the daemon behind a socket for a message: by the ssh
// target recorded for it, which the operator typed, never by what the
// daemon calls itself.
func (st *clientState) describeDaemon(psid string) string {
	if d := st.Daemons[psid]; d != nil && d.Target != "" {
		return fmt.Sprintf("the daemon at %s (%s)", d.Target, psid)
	}
	return fmt.Sprintf("the daemon behind socket %s (no target recorded)", psid)
}

// newRecordCommand is the connect form that writes a new record when the
// client's own cannot be used. With a socket still forwarded, connect must be
// told the session ID: a host that reports the ID of a live local socket is
// refused while no record says the two belong together, and typing the ID
// (--sid) says they do. With none forwarded, a plain connect binds.
func newRecordCommand(forwarded int) string {
	if forwarded > 0 {
		return "'hauntty connect <user@host> --sid <SID>' (the ID of a session listed)"
	}
	return "'hauntty connect <user@host> --name <name>'"
}

// connectHint is the command that most likely brings a lost session back: the
// ssh target cached for that SID, or a template naming the ref.
func connectHint(ref string) string {
	if t := targetFor(ref); t != "" {
		return "hauntty connect " + t
	}
	if looksLikeSIDRef(ref) {
		return "hauntty list; hauntty connect <user@host>"
	}
	return fmt.Sprintf("hauntty connect <user@host> --name %s", ref)
}

func looksLikeSIDRef(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// resolution says how resolveSessionDetail matched a ref, so a caller can
// tell "you named this session" from "you named a host and got whatever its
// primary is": the primary may be another agent's shell.
type resolution struct {
	Via     string // "sid" | "name" | "host" | "unknown" (the daemon's list did not confirm the match)
	Name    string // the session's name, when known
	Sock    string // local socket that reaches its daemon
	Primary bool
	User    string // the session's user (the identity a census it takes runs as)
}

// namedSession says whether a resolution is one the caller named outright
// (SID or session name) — the only kind a staged run may go through.
func (r resolution) namedSession() bool { return r.Via == "sid" || r.Via == "name" }

// resolveSessionDetail is resolveSession plus how the match was made.
func resolveSessionDetail(ref string) (net.Conn, string, resolution, error) {
	d, err := dialRef(ref)
	if err != nil {
		return nil, "", resolution{}, err
	}
	// Unconfirmed until the daemon's own list names the match: a failed list
	// round trip must never pass for "you named this session", because that
	// verdict gates writing and running a staged binary in its shell.
	res := resolution{Via: "unknown", Sock: d.Sock}
	// One list round-trip on the connection we already hold names the match.
	resp, lerr := protocol.SendRequest(d.Conn, &protocol.Request{Op: protocol.OpList})
	if lerr == nil {
		for _, s := range resp.Sessions {
			if s.SID == d.SID {
				res.Name, res.Primary, res.User = s.Name, s.Primary, s.User
				res.Via = d.Tier
			}
		}
	}
	return d.Conn, d.SID, res, nil
}

// listAllDaemons asks every local socket's daemon for its sessions in
// parallel, so resolving a name costs the slowest daemon's round trip, not
// the sum of all of them. A daemon that does not answer within 5 s is
// skipped. Results keep socket order, so resolution stays deterministic.
func listAllDaemons(socks []string) []sessionCandidate {
	per := make([][]sessionCandidate, len(socks))
	var wg sync.WaitGroup
	for i, m := range socks {
		wg.Add(1)
		go func(i int, m string) {
			defer wg.Done()
			conn, err := protocol.DialDaemonTimeout(m, time.Second)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
			if err != nil {
				return
			}
			for _, s := range resp.Sessions {
				per[i] = append(per[i], sessionCandidate{Sock: m, Info: s, MachineID: resp.MachineID, DaemonVer: resp.DaemonVersion})
			}
		}(i, m)
	}
	wg.Wait()
	var all []sessionCandidate
	for _, p := range per {
		all = append(all, p...)
	}
	return all
}
