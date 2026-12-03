package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What a ref may resolve to.
//
// A daemon reports its own host name and its sessions' names and IDs, and a
// daemon on a host the operator does not control can report anything. So a
// report selects nothing. A ref resolves to a session of the daemon behind a
// forwarded socket only if
//
//   - the ref is that socket's own session ID (the socket was created by the
//     operator's `connect` for one ssh target), or
//   - this client recorded, through that socket, the name or session ID the
//     ref uses (the operator typed the name, or was handed it by the command
//     that created the session), or
//   - the ref is the ssh target the operator typed for that socket, or its
//     host part.
//
// The daemon's report is then used for one thing: to see whether the bound
// session is still there. A session some other daemon reports under the same
// name, ID or host is never selected, whether or not the bound one answers.
// The host name a daemon reports is shown (list, messages) and never
// matched, not even for the daemon that reports it: a daemon reached as
// ops@192.0.2.10 that calls itself db01 would otherwise take `-s db01` from
// an operator who meant a machine this client never connected to.

// socketSID is the session ID a well-known socket path is named after: the
// key of that socket's entry in the client's record.
func socketSID(sock string) string {
	base := filepath.Base(sock)
	return strings.TrimSuffix(strings.TrimPrefix(base, "hauntty-"), ".sock")
}

// targetHostPart is an ssh target without its user: what `-s <host>` names
// when the operator connected as `user@host`.
func targetHostPart(target string) string {
	if i := strings.LastIndex(target, "@"); i >= 0 {
		return target[i+1:]
	}
	return target
}

// targetUserPart is the user of an ssh target, "" when it names none.
func targetUserPart(target string) string {
	if i := strings.LastIndex(target, "@"); i >= 0 {
		return target[:i]
	}
	return ""
}

// sameDaemonTarget says whether two spellings of an ssh target can be one
// account on one host: the same host by sameHostTarget, and no two different
// users. Two accounts on one host run two daemons; what was bound through
// one is not the other's.
func sameDaemonTarget(a, b string) bool {
	if a == "" || b == "" {
		return false // a socket with no recorded target is the same as nothing
	}
	if a == b {
		return true
	}
	if !sameHostTarget(a, b) {
		return false
	}
	ua, ub := targetUserPart(a), targetUserPart(b)
	return ua == "" || ub == "" || ua == ub
}

// daemon returns the entry of a socket, creating it.
func (st *clientState) daemon(psid string) *daemonBinding {
	d := st.Daemons[psid]
	if d == nil {
		d = &daemonBinding{}
		st.Daemons[psid] = d
	}
	return d
}

// bindDaemon records that the socket named after psid was forwarded to
// target. If the ID was recorded for a different host or account, the
// forward that carried the old bindings is gone (connect replaces the socket
// of an ID it forwards), and the daemon now behind the ID is another one:
// what was bound through the old socket is dropped, never inherited.
func (st *clientState) bindDaemon(psid, target string) (notes []string) {
	d := st.daemon(psid)
	if d.Target != "" && !sameDaemonTarget(d.Target, target) {
		if n := len(d.Names) + len(d.SIDs); n > 0 {
			notes = append(notes, fmt.Sprintf("session ID %s was connected as %s and is now the ID of the daemon at %s: the %d name(s) and session(s) bound through it were dropped (bind again what is yours there: hauntty connect %s --name <name>)",
				psid, d.Target, target, n, target))
		}
		*d = daemonBinding{}
	}
	d.Target = target
	return notes
}

// bindSID records a spawned session the operator created or adopted through
// the socket of psid. A daemon reports the ID; one that is already another
// socket's, or bound through another socket, is refused: handing it out
// would send the operator's next command to the session that owns it.
func (st *clientState) bindSID(psid, sid string) error {
	if sid == psid {
		return nil
	}
	if !looksLikeSIDRef(sid) {
		return fmt.Errorf("%s reported a session ID that is not one", st.describeDaemon(psid))
	}
	if o := st.Daemons[sid]; o != nil {
		// An entry with a target and nothing else, for the same target, is
		// what an earlier build recorded for a spawned session it created
		// by name. It is this session's own record and gives way.
		leftover := sameDaemonTarget(o.Target, st.daemon(psid).Target) && len(o.Names) == 0 && len(o.SIDs) == 0
		if !leftover {
			return fmt.Errorf("%s reported session ID %s, which is the ID of %s", st.describeDaemon(psid), sid, st.describeDaemon(sid))
		}
		delete(st.Daemons, sid)
	}
	for q, o := range st.Daemons {
		if q != psid && containsString(o.SIDs, sid) {
			return fmt.Errorf("%s reported session ID %s, which this client bound through %s", st.describeDaemon(psid), sid, st.describeDaemon(q))
		}
	}
	d := st.daemon(psid)
	if !containsString(d.SIDs, sid) {
		d.SIDs = append(d.SIDs, sid)
	}
	return nil
}

// bindName records that name is a session of the daemon behind psid.
//
// A name the operator typed is recorded as asked. If another target holds
// the name only because its daemon generated it, that binding is dropped:
// what the operator typed wins over what a daemon chose.
//
// A name the daemon generated is recorded only while no other target holds
// it. Otherwise it is not bound (the session is addressed by its ID), and
// the caller must not print it as a ref: on this client the name means the
// other target's session.
func (st *clientState) bindName(psid, name, by string) (bound bool, notes []string) {
	d := st.daemon(psid)
	if name == "" {
		return false, nil
	}
	for q, o := range st.Daemons {
		if q == psid || o.Names[name] == "" || sameDaemonTarget(o.Target, d.Target) {
			continue
		}
		if by != namedByOperator {
			return false, []string{fmt.Sprintf("%s calls this session %q, a name this client has bound through %s: it is not a ref for this session here; address it by its ID, or give it a name of your own (spawn --name, connect --name)",
				st.describeDaemon(psid), name, st.describeDaemon(q))}
		}
		if o.Names[name] == namedByDaemon {
			delete(o.Names, name)
			notes = append(notes, fmt.Sprintf("-s %s now means the session you named through %s; the session %s had given that name is addressed by its ID", name, st.describeDaemon(psid), st.describeDaemon(q)))
		}
	}
	if d.Names == nil {
		d.Names = map[string]string{}
	}
	if d.Names[name] != namedByOperator {
		d.Names[name] = by
	}
	return true, notes
}

// refsOf returns the refs that resolve to one listed session of the daemon
// behind psid: its ID when it is the socket's own or a bound spawned one,
// and its name when that is bound. A session with neither is listed by its
// daemon and not addressable from this client until it is bound.
func (st *clientState) refsOf(psid string, s protocol.SessionInfo) (sidRef, nameRef bool) {
	d := st.Daemons[psid]
	sidRef = s.SID == psid || d != nil && containsString(d.SIDs, s.SID)
	nameRef = d != nil && s.Name != "" && d.Names[s.Name] != ""
	return sidRef, nameRef
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// hostRefOf says whether ref names the daemon entry d as a host: the target
// the operator typed, or its host part. What the daemon reports as its host
// name is not consulted.
func (d *daemonBinding) hostRefOf(ref string) bool {
	if ref == "" || d.Target == "" {
		return false
	}
	return ref == d.Target || ref == targetHostPart(d.Target)
}

// Tiers of a match, in the order they are tried.
const (
	tierSID  = "sid"
	tierName = "name"
	tierHost = "host"
)

// refMatch is what the client's record and the daemons' lists say about one
// ref.
type refMatch struct {
	// Tier is how the ref matched: tierSID, tierName, tierHost, or "" when
	// nothing on this client or in any list answers to it.
	Tier string
	// Bound are the sockets (by session ID) this client's record allows the
	// ref to resolve through, sorted. Empty with a Tier set means the ref is
	// only reported by daemons, never bound here.
	Bound []string
	// Picked are the live sessions behind Bound that answer to the ref.
	Picked []sessionCandidate
	// Reported are sessions other daemons list under the ref. They are for
	// the error message; nothing is ever sent to them.
	Reported []sessionCandidate
}

// match resolves ref against the record and the sessions every local daemon
// listed. Tiers are tried in order (ID, name, host) and the first with a live
// bound session wins; with none, the first tier that is bound is returned so
// the caller can say where the session should have been; with none bound,
// the first tier some daemon merely reports.
func (st *clientState) match(all []sessionCandidate, ref string) refMatch {
	tiers := []refMatch{st.matchSID(all, ref), st.matchName(all, ref), st.matchHost(all, ref)}
	for _, m := range tiers {
		if len(m.Picked) > 0 {
			return m
		}
	}
	for _, m := range tiers {
		if len(m.Bound) > 0 {
			return m
		}
	}
	for _, m := range tiers {
		if len(m.Reported) > 0 {
			return m
		}
	}
	return refMatch{}
}

// matchSID: the ref is the ID of a forwarded socket, whose daemon lists it,
// or a spawned session bound through one.
func (st *clientState) matchSID(all []sessionCandidate, ref string) refMatch {
	m := refMatch{Tier: tierSID}
	if !looksLikeSIDRef(ref) {
		return m
	}
	bound := map[string]bool{}
	if st.Daemons[ref] != nil {
		bound[ref] = true
	}
	for psid, d := range st.Daemons {
		if containsString(d.SIDs, ref) {
			bound[psid] = true
		}
	}
	for _, c := range all {
		if c.Info.SID != ref {
			continue
		}
		via := socketSID(c.Sock)
		switch {
		case via == ref:
			bound[via] = true
			m.Picked = append(m.Picked, c)
		case bound[via]:
			m.Picked = append(m.Picked, c)
		default:
			m.Reported = append(m.Reported, c)
		}
	}
	m.Bound = sortedKeys(bound)
	return m
}

// matchName: the ref is a name bound through a socket, and that socket's
// daemon lists a session of that name.
func (st *clientState) matchName(all []sessionCandidate, ref string) refMatch {
	m := refMatch{Tier: tierName}
	bound := map[string]bool{}
	for psid, d := range st.Daemons {
		if d.Names[ref] != "" {
			bound[psid] = true
		}
	}
	for _, c := range all {
		if c.Info.Name == "" || c.Info.Name != ref {
			continue
		}
		if bound[socketSID(c.Sock)] {
			m.Picked = append(m.Picked, c)
		} else {
			m.Reported = append(m.Reported, c)
		}
	}
	m.Bound = sortedKeys(bound)
	return m
}

// matchHost: the ref names a socket's target, and resolves to the primary
// session of the daemon behind that socket, which is the session the socket
// is named after. Spawned sessions share the host and never match.
func (st *clientState) matchHost(all []sessionCandidate, ref string) refMatch {
	m := refMatch{Tier: tierHost}
	bound := map[string]bool{}
	for psid, d := range st.Daemons {
		if d.hostRefOf(ref) {
			bound[psid] = true
		}
	}
	for _, c := range all {
		via := socketSID(c.Sock)
		switch {
		case bound[via]:
			if c.Info.SID == via {
				m.Picked = append(m.Picked, c)
			}
		case c.Info.Primary && (c.Info.Host == ref || c.Info.User+"@"+c.Info.Host == ref):
			m.Reported = append(m.Reported, c)
		}
	}
	m.Bound = sortedKeys(bound)
	return m
}

// sessionBinding is what one command established and asks the record to
// keep: the socket, its target, and the session it hands to the caller.
type sessionBinding struct {
	PSID    string // the forwarded socket's session ID
	Target  string // the ssh target typed for it; "" leaves the entry's target as it is
	SID     string // the session handed to the caller (PSID for the primary)
	Name    string // its name, "" when the daemon has none
	NamedBy string // namedByOperator when the operator typed Name, else namedByDaemon
}

// record writes one binding into the client's record and reports whether
// Name is a ref for the session afterwards. notes are for the operator's
// stderr: each says what a ref means from now on.
//
// An error means nothing was bound: the session ID a daemon reported is
// another session's on this client, or the record could not be written. The
// caller must then not hand the name or a spawned ID out as a ref.
func (b sessionBinding) record() (nameBound bool, notes []string, err error) {
	if !looksLikeSIDRef(b.PSID) {
		return false, nil, fmt.Errorf("%q is not the session ID of a forwarded socket", b.PSID)
	}
	var bindErr error
	werr := updateState(func(st *clientState) bool {
		if b.Target != "" {
			notes = append(notes, st.bindDaemon(b.PSID, b.Target)...)
		} else if st.Daemons[b.PSID] == nil {
			// A session created through a socket this client has no entry
			// for: the socket is the operator's own forward (it was dialled
			// by its ID), so what is created through it is bound to it.
			st.daemon(b.PSID)
		}
		if bindErr = st.bindSID(b.PSID, b.SID); bindErr != nil {
			return true // the daemon entry above is still worth keeping
		}
		var n []string
		nameBound, n = st.bindName(b.PSID, b.Name, b.NamedBy)
		notes = append(notes, n...)
		return true
	})
	var replaced *stateReplaced
	if errors.As(werr, &replaced) {
		notes = append(notes, replaced.Error())
		werr = nil // the binding is in the new record
	}
	if bindErr != nil {
		return false, notes, bindErr
	}
	if werr != nil {
		return false, notes, fmt.Errorf("the client's record of this session could not be written (%w)", werr)
	}
	return nameBound, notes, nil
}

// moveBindings carries what was bound through one socket over to the socket
// of the daemon that replaced it, for the sessions that were re-created
// under their names. It is how names stay refs across `upgrade`, which
// restarts a daemon and gives every session a new ID. Only names that were
// bound before are bound after: re-creating a session does not make its
// name the operator's choice.
func moveBindings(old *daemonBinding, newPSID, target string, restored []restoredSession) (notes []string, err error) {
	err = updateState(func(st *clientState) bool {
		notes = append(notes, st.bindDaemon(newPSID, target)...)
		if old == nil {
			return true
		}
		for _, r := range restored {
			by := old.Names[r.Name]
			if by == "" {
				continue
			}
			if st.bindSID(newPSID, r.SID) != nil {
				continue
			}
			_, n := st.bindName(newPSID, r.Name, by)
			notes = append(notes, n...)
		}
		return true
	})
	var replaced *stateReplaced
	if errors.As(err, &replaced) {
		return append(notes, replaced.Error()), nil
	}
	return notes, err
}

// bindingOf returns a copy of the entry of one socket, nil when there is
// none: what `upgrade` reads before it stops the daemon, because reaping the
// dead socket forgets the entry.
func bindingOf(psid string) *daemonBinding {
	st, _ := loadState() // an unusable record binds nothing; there is nothing to carry over
	d := st.Daemons[psid]
	if d == nil {
		return nil
	}
	cp := *d
	cp.Names = map[string]string{}
	for k, v := range d.Names {
		cp.Names[k] = v
	}
	cp.SIDs = append([]string(nil), d.SIDs...)
	return &cp
}

// sortedKeys is the keys of a set, sorted.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
