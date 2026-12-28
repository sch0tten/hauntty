package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The steps of a change on one machine.
//
// converge: check → (already: done) → capture → the previous bytes of each
// file (read by the check) → write the files → apply → validate → reload →
// verify → persist → check again. A step that fails, or passes its
// deadline, is a failure at that step: nothing after it runs, and the
// machine is undone when its undo is known (the files' previous bytes, the
// undo command with the captured state on its stdin, then validate before
// reload again). Every step is recorded with its time and its result.

// fileProof is one file of a machine's proof: its digest before and after.
type fileProof struct {
	Path   string `json:"path"`
	Before string `json:"before"` // sha256 of the previous bytes, or "absent"
	After  string `json:"after"`  // sha256 of the bytes written, or "absent"
	// The owner, group and mode before and after ("uid=0 gid=0 mode=0644"; ""
	// = absent, or, after, not read: the change did not get there).
	BeforeAttrs string `json:"before_attrs,omitempty"`
	AfterAttrs  string `json:"after_attrs,omitempty"`
}

// proofOf is a file's proof from its states. open: who owns it after is not
// known yet.
func proofOf(path string, before, after fileState, open bool) fileProof {
	fp := fileProof{Path: path, Before: before.digest(), After: after.digest(), BeforeAttrs: before.attrs()}
	if !open {
		fp.AfterAttrs = after.attrs()
	}
	return fp
}

// stepRecord is one step, as it ran.
type stepRecord struct {
	Step string `json:"step"`
	At   string `json:"at"` // when it started (RFC 3339, UTC)
	stepResult
}

// machineProof is what a change did on one machine.
type machineProof struct {
	Machine string `json:"machine"`
	// Outcome: changed (and verified), already, failed, unknown (a step's end
	// was not seen, and what was sent may still be running there: neither
	// changed nor undone), unread (could not be checked), cannot (the check
	// says the change cannot apply there),
	// not-started (the roll-out stopped first), unverified (changed; the
	// census query after it could not read the machine; in an undo, a machine
	// undone before that differs now, as Undo says).
	Outcome  string `json:"outcome"`
	FailedAt string `json:"failed_at,omitempty"`
	Why      string `json:"why,omitempty"`
	// Undo is what happened to a machine that failed after it was touched:
	// "undone", "undo failed at <step>: <why>", or "no undo known".
	Undo string `json:"undo,omitempty"`
	// NotCompared: an undo asked for later restored the captured state, and
	// the state the change left was not recorded: an edit made since would
	// have been overwritten unseen.
	NotCompared bool         `json:"not_compared,omitempty"`
	Route       string       `json:"route,omitempty"` // agent-ssh: the guest agent's own ssh calls; shell
	CheckBefore *int         `json:"check_before,omitempty"`
	CheckAfter  *int         `json:"check_after,omitempty"`
	StateBefore string       `json:"state_before,omitempty"` // sha256 of what the capture printed
	StateAfter  string       `json:"state_after,omitempty"`
	Files       []fileProof  `json:"files,omitempty"`
	Steps       []stepRecord `json:"steps"`
	Started     string       `json:"started"`
	Ended       string       `json:"ended"`

	late    bool // a step since the machine was touched may still be running
	touched bool // an undo went past its comparison, and restored something or tried to
}

// add appends a step.
func (p *machineProof) add(step string, at time.Time, r stepResult) {
	p.Steps = append(p.Steps, stepRecord{Step: step, At: stamp(at), stepResult: r})
	p.late = p.late || r.MayRun
}

// fileState is what a file was at one moment, in what can be compared
// without its bytes. Everything that compares a file with a moment before
// (left as found, changed since) goes through differs, so that an attribute
// added here is compared everywhere.
type fileState struct {
	// Seen: the path itself was looked at, so that Absent means that nothing
	// is there, and a file's owner, group and mode are known.
	Seen   bool   `json:"seen"`
	Absent bool   `json:"absent,omitempty"`
	Link   string `json:"link,omitempty"` // a symlink, and its target
	SHA256 string `json:"sha256,omitempty"`
	UID    uint32 `json:"uid"`
	GID    uint32 `json:"gid"`
	Mode   uint32 `json:"mode"`
}

// state is the file as read, as a state.
func (fr fileRead) state() fileState {
	s := fileState{Seen: fr.Unseen == "", Absent: fr.Absent, Link: fr.Link}
	if fr.Absent || fr.Link != "" {
		return s
	}
	s.SHA256 = sha256Hex(fr.Data)
	if a := fr.Attrs; a != nil {
		s.UID, s.GID, s.Mode = a.UID, a.GID, a.Mode
	} else {
		s.Seen = false
	}
	return s
}

// differs says how s is not want ("" = it is the same). Two states of which
// one was not seen whole are not the same.
func (s fileState) differs(want fileState) string {
	switch {
	case s.Link != want.Link:
		return "is a symlink, and was not one, or leads elsewhere"
	case want.Absent && !s.Absent:
		return "was absent and is there"
	case !want.Absent && s.Absent:
		return "was there and is absent"
	case s.SHA256 != want.SHA256:
		return "has other bytes"
	case !s.Seen || !want.Seen:
		return "cannot be compared: its owner and mode were not read"
	case s.attrs() != want.attrs():
		return "has " + s.attrs() + ", not " + want.attrs()
	}
	return ""
}

// attrs is a file's owner, group and mode as a proof prints them ("" =
// absent, or not read).
func (s fileState) attrs() string {
	if s.Absent || s.Link != "" || !s.Seen {
		return ""
	}
	return fmt.Sprintf("uid=%d gid=%d mode=%04o", s.UID, s.GID, s.Mode)
}

// digest is a state as a proof prints it: the bytes' sha256, or "absent".
func (s fileState) digest() string {
	if s.Absent {
		return "absent"
	}
	return s.SHA256
}

// prevFile is one file of a change on one machine: what it was, with its
// bytes, and what the change made of it.
type prevFile struct {
	Path   string    `json:"path"`
	Before fileState `json:"before"`
	Data   []byte    `json:"data,omitempty"` // the previous bytes
	// Wanted is what the change is to write (nil: the file was already so,
	// and is not written). It is known before anything is touched.
	Wanted *fileState `json:"wanted,omitempty"`
	// OwnerOpen: the uid and gid of Wanted (and of After, until the check
	// after the change read them) are not known: the file is new, the change
	// spec names no owner, and it is its writer's.
	OwnerOpen bool `json:"owner_open,omitempty"`
	// Tried: the write was sent. After is set once the write is known to
	// have happened, and again from what the check after the change read.
	Tried bool       `json:"tried,omitempty"`
	After *fileState `json:"after,omitempty"`
}

// expected says whether a file as it is now is as this change can have left
// it: as it was before, or as the change wrote it.
func (pf prevFile) expected(cur fileState) bool {
	if cur.differs(pf.Before) == "" {
		return true
	}
	if pf.After != nil {
		return cur.differs(pf.filled(*pf.After, cur)) == ""
	}
	return pf.Wanted != nil && cur.differs(pf.filled(*pf.Wanted, cur)) == ""
}

// filled is want with the owner of cur, when who is to own the file is open.
func (pf prevFile) filled(want, cur fileState) fileState {
	if pf.OwnerOpen {
		want.UID, want.GID = cur.UID, cur.GID
	}
	return want
}

// give is the state's owner, group and mode, for a write to give a file.
func (s fileState) give() *protocol.FileAttrs {
	return &protocol.FileAttrs{UID: s.UID, GID: s.GID, Mode: s.Mode}
}

// Whether a change's reload was sent on a machine ("" = the record does not
// say: an older one, or the change has no reload).
const (
	reloadNotStarted = "not-started"
	reloadStarted    = "started"
)

// machineUndo is what taking a change back on one machine needs.
type machineUndo struct {
	Machine string     `json:"machine"`
	Status  string     `json:"status"` // where the machine stands (changes.go)
	Native  bool       `json:"native,omitempty"`
	Files   []prevFile `json:"files,omitempty"`
	// Capture is the state captured before the change, StateAfter the
	// digest of the one captured after it ("" = the change did not get
	// there).
	Capture    []byte `json:"capture,omitempty"`
	StateAfter string `json:"state_after,omitempty"`
	// Keys and KeysAfter: agent-ssh, the user's keys before and after.
	Keys      []string `json:"keys,omitempty"`
	KeysAfter []string `json:"keys_after,omitempty"`
	// Applied: the apply (the command, or the agent's add) was sent. An
	// apply that never ran is not undone.
	Applied bool `json:"applied,omitempty"`
	// Unproven: the apply was sent, there is no captured state to compare,
	// and the check was never seen to pass with the apply in. Such a check
	// saying "would change" after an undo shows nothing. An apply that failed
	// is held to it too: it may have done half of its work.
	Unproven bool `json:"unproven,omitempty"`
	// Reload is whether the change's reload was sent. Only the undo of the
	// same run goes by it, and only where no apply was sent (converger.undo).
	Reload string `json:"reload,omitempty"`
	// WasUnknown: once a step's end was not seen here. What was sent may land
	// after an undo too, so every later undo compares the machine again, and
	// takes it back again when it is asked to (--again).
	WasUnknown bool `json:"was_unknown,omitempty"`

	// reapplied: the rehearsal's second apply was sent after StateAfter (or
	// KeysAfter) was read, and may have moved the state. Its own undo does not
	// take that for somebody's edit.
	reapplied bool
}

// unknown takes note that a step's end was not seen.
func (u *machineUndo) unknown() { u.Status, u.WasUnknown = machineUnknown, true }

// seen takes note of a check made with the change in.
func (u *machineUndo) seen(st checkState) {
	if st.rc != nil && *st.rc == 0 {
		u.Unproven = false
	}
}

// tried says whether any file of the change may have been written.
func (u *machineUndo) tried() bool {
	return slices.ContainsFunc(u.Files, func(pf prevFile) bool { return pf.Tried })
}

// uncompared says whether an undo of u would restore the captured state with
// nothing to compare it with first: the state the change left was not
// recorded, so an edit made since cannot be seen.
func (s *ensureSpec) uncompared(u *machineUndo) bool {
	if s.Capture == "" || u.StateAfter != "" || s.SSHKey != nil && u.Native {
		return false
	}
	return u.Applied || s.Apply == "" && s.Undo != "" && u.tried()
}

// converger runs a spec's steps on machines.
type converger struct {
	spec     *ensureSpec
	reach    ensureIO
	deadline time.Duration
	now      func() time.Time
	// keep puts a machine's undo data on the disk (the change record). It is
	// called before every step that touches the machine: what it cannot keep
	// is not touched. nil keeps nothing (tests of the steps alone).
	keep func(*machineUndo) error
	// ask answers the census query of a spec's verify for one machine, in a
	// rehearsal ("" or "(none)": the census does not name it). A roll-out
	// asks a wave at a time (verifyByQuery).
	ask func(*ensureMachine) (string, error)
	// again and change are an undo's: whether it takes back a machine that is
	// undone and differs (--again), and the id of the change it is of.
	again  bool
	change string
}

// kept is keep, with its failure as a step's reason ("" = it is on the disk).
func (c *converger) kept(u *machineUndo) string {
	if c.keep == nil {
		return ""
	}
	if err := c.keep(u); err != nil {
		return "its undo data could not be kept (" + oneLine(oneLineErr(err), 200) + ")"
	}
	return ""
}

// ended records where m stands once nothing more happens to it.
func (c *converger) ended(p *machineProof, u *machineUndo) {
	if u == nil {
		return // not touched
	}
	switch {
	case p.Undo == undone:
		u.Status = machineUndone
	case p.Outcome == "changed":
		u.Status = machineChanged
	case p.Outcome == "unverified":
		u.Status = machineUnverified
	case p.Outcome == "unknown":
		u.unknown()
	default:
		u.Status = machineFailed
	}
	if why := c.kept(u); why != "" {
		// What is on the disk is from before its last step: it says less was
		// finished than was, and an undo from it compares before it restores.
		fmt.Fprintf(os.Stderr, "hauntty: warning: %s: how it ended is not in the change record: %s\n", shown(u.Machine), why)
	}
}

func newConverger(spec *ensureSpec, deadline time.Duration) *converger {
	if deadline <= 0 {
		deadline = spec.timeout()
	}
	return &converger{spec: spec, reach: ensureIOFn(), deadline: deadline, now: time.Now}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// stamp is a time as a proof records it.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// checkState is what a check found on one machine.
type checkState struct {
	verdict string // already | change | cannot | unread
	why     string
	rc      *int
	reads   map[string]fileRead // the files as read (their previous bytes)
	keys    []string            // agent-ssh: the user's keys
	owners  map[string]ownerIDs // look: who is to own a file that is to change
}

// record runs one command step on m and appends it to the proof.
func (c *converger) record(m *ensureMachine, p *machineProof, step, cmd string) stepResult {
	at := c.now()
	r := c.reach.run(m, step, cmd, nil, c.deadline)
	p.add(step, at, r)
	return r
}

// captured runs the capture on m: the state it prints, whole.
func (c *converger) captured(m *ensureMachine, p *machineProof, step string) ([]byte, stepResult) {
	at := c.now()
	state, r := c.reach.capture(m, step, c.spec.Capture, c.deadline)
	p.add(step, at, r)
	return state, r
}

// skip appends a step that was not run, and why.
func (c *converger) skip(p *machineProof, step, why string) {
	p.add(step, c.now(), stepResult{Skipped: why})
}

// note appends a step that is not a command (a file, an agent call).
func (c *converger) note(p *machineProof, step string, at time.Time, err error, out ...string) stepResult {
	rc := 0
	r := stepResult{RC: &rc, Out: out, MS: c.now().Sub(at).Milliseconds()}
	if err != nil {
		r.RC, r.Error = nil, oneLine(err.Error(), 300)
		r.MayRun = errors.As(err, new(*mayRunError))
	}
	p.add(step, at, r)
	return r
}

// check reads where m stands: the files' bytes, the user's keys (agent
// route), the check command.
func (c *converger) check(m *ensureMachine, p *machineProof, step string) checkState {
	st := checkState{verdict: "already", reads: map[string]fileRead{}}
	worse := func(v, why string) {
		rank := map[string]int{"already": 0, "change": 1, "cannot": 2, "unread": 3}
		if rank[v] > rank[st.verdict] {
			st.verdict, st.why = v, why
		}
	}
	for _, f := range c.spec.Files {
		at := c.now()
		fr, err := c.reach.read(m, f.Path, c.deadline)
		if err != nil {
			c.note(p, step+" read "+f.Path, at, err)
			if off := fileCallsOff(err); off || errDenied(err) {
				why := "read " + f.Path + ": " + oneLine(err.Error(), 200)
				if m.guest == "" && !off {
					why += " (ensure adds no sudo: connect as an account that may read it)"
				}
				worse("cannot", why)
				continue
			}
			worse("unread", "read "+f.Path+": "+oneLine(err.Error(), 200))
			continue
		}
		if len(fr.Data) > specMaxFileBytes {
			c.note(p, step+" read "+f.Path, at, fmt.Errorf("%d bytes: its previous content could not be kept for undo (at most %d)", len(fr.Data), specMaxFileBytes))
			worse("unread", f.Path+" is larger than "+fmt.Sprint(specMaxFileBytes)+" bytes")
			continue
		}
		if fr.Link != "" {
			why := fmt.Sprintf("%s is a symlink to %q: a change states the file itself, not a link to it", f.Path, oneLine(fr.Link, 200))
			c.note(p, step+" read "+f.Path, at, errors.New(why))
			worse("cannot", why)
			continue
		}
		st.reads[f.Path] = fr
		seen := "absent"
		if !fr.Absent {
			seen = strings.TrimSpace("sha256:" + sha256Hex(fr.Data) + " " + fr.state().attrs())
		}
		if fileMatches(f, fr) {
			c.note(p, step+" "+f.Path, at, nil, seen+" (as wanted)")
			continue
		}
		worse("change", f.Path+" differs")
		if why := c.notWritable(m, f, fr); why != "" {
			worse("cannot", f.Path+" "+why)
			seen += " (cannot be changed)"
		} else {
			seen += " (would change)"
		}
		c.note(p, step+" "+f.Path, at, nil, seen)
	}
	if k := c.spec.SSHKey; k != nil && m.native {
		at := c.now()
		keys, err := c.reach.sshKeys(m, "get", k.User, nil, c.deadline)
		c.note(p, step+" agent-ssh get", at, err)
		switch {
		case err != nil:
			worse("unread", "guest-ssh-get-authorized-keys: "+oneLine(err.Error(), 200))
		case !slices.Contains(keys, k.Key):
			worse("change", "the key is not there")
		}
		st.keys = keys
	} else if c.spec.Check != "" {
		r := c.record(m, p, step, c.spec.Check)
		st.rc = r.RC
		switch {
		case r.Error != "" || r.TimedOut:
			worse("unread", r.why())
		case *r.RC == 126 || *r.RC == 127:
			// The shell's codes for a command it could not run: no answer.
			worse("unread", "the check could not be run: "+r.why())
		case *r.RC == specCannotApplyRC:
			why := "the check says it cannot apply here"
			if len(r.Out) > 0 {
				why = oneLine(r.Out[len(r.Out)-1], 240)
			}
			worse("cannot", why)
		case *r.RC != 0:
			worse("change", r.why())
		}
	}
	// A file that is as wanted is compared after an undo too: one that cannot
	// be would leave the undo of the rest unshown.
	for _, f := range c.spec.Files {
		if fr, ok := st.reads[f.Path]; ok && fr.Unseen != "" && st.verdict == "change" {
			worse("cannot", f.Path+" "+c.notWritable(m, f, fr))
		}
	}
	return st
}

// look is the check before a change: check, and who is to own each file that
// is to change and whose owner the change spec names. The ids are read before
// anything is touched, because the owner goes with the write: the new file
// has it before it has its name, and no command touches a path afterwards.
func (c *converger) look(m *ensureMachine, p *machineProof) checkState {
	st := c.check(m, p, "check")
	st.owners = map[string]ownerIDs{}
	for _, f := range c.spec.Files {
		fr, ok := st.reads[f.Path]
		if st.verdict != "change" || f.Owner == "" || !ok || fileMatches(f, fr) {
			continue
		}
		r := c.record(m, p, "check owner "+f.Path, ownerCommand(f.Owner))
		if r.RC != nil && *r.RC == specCannotApplyRC && len(r.Out) > 0 {
			st.verdict, st.why = "cannot", f.Path+" cannot have the owner "+f.Owner+": "+oneLine(r.Out[len(r.Out)-1], 160)
			continue
		}
		ids, err := parseOwner(r.Out)
		switch {
		case !r.ok():
			st.verdict, st.why = "unread", "the owner "+f.Owner+" could not be looked up: "+r.why()
			continue
		case err != nil:
			st.verdict, st.why = "unread", "the owner "+f.Owner+" could not be looked up: "+err.Error()
			continue
		case !strings.Contains(f.Owner, ":") && !fr.Absent && fr.Attrs != nil:
			ids.gid = fr.Attrs.GID // the user alone: the group stays
		}
		if why := ids.cannotGive(); why != "" {
			st.verdict, st.why = "cannot", f.Path+" cannot have the owner "+f.Owner+": "+why
		}
		st.owners[f.Path] = ids
	}
	return st
}

// ownerIDs is an owner as ids, and who asks.
type ownerIDs struct {
	uid, gid uint32
	me       uint32   // the account the daemon runs as
	groups   []uint32 // the groups it is in
}

// cannotGive says why the account could not give a file to this owner ("" =
// it can).
func (o ownerIDs) cannotGive() string {
	switch {
	case o.me == 0:
		return ""
	case o.uid != o.me:
		return fmt.Sprintf("this account (uid %d) cannot give a file to another (uid %d)", o.me, o.uid)
	case !slices.Contains(o.groups, o.gid):
		return fmt.Sprintf("this account (uid %d) is not in the group (gid %d)", o.me, o.gid)
	}
	return ""
}

// ownerCommand reads an owner (user, or user:group) as ids: "ids <uid> <gid>
// <own uid> <own groups…>". With no group, the gid is the account's own, as
// of a file it makes. It changes nothing. The names are held to specOwnerRE,
// so they need no quoting.
func ownerCommand(owner string) string {
	u, g, grouped := strings.Cut(owner, ":")
	cmd := "u=$(id -u " + u + " 2>/dev/null) || { echo 'there is no user " + u + "'; exit 125; }\n"
	if grouped {
		cmd += "g=$({ getent group " + g + " || cat /etc/group; } 2>/dev/null | awk -F: '$1 == \"" + g + "\" && !n++ { print $3 }')\n" +
			"[ -n \"$g\" ] || { echo 'there is no group " + g + "'; exit 125; }\n"
	} else {
		cmd += "g=$(id -g)\n"
	}
	return cmd + `echo "ids $u $g $(id -u) $(id -G)"`
}

// parseOwner reads what ownerCommand printed. It is the machine's text: read
// whole, or refused.
func parseOwner(out []string) (ownerIDs, error) {
	for _, l := range out {
		f := strings.Fields(l)
		if len(f) < 5 || f[0] != "ids" {
			continue
		}
		var n []uint32
		for _, x := range f[1:] {
			v, err := strconv.ParseUint(x, 10, 32)
			if err != nil {
				return ownerIDs{}, fmt.Errorf("the machine answered %q", oneLine(l, 120))
			}
			n = append(n, uint32(v))
		}
		return ownerIDs{uid: n[0], gid: n[1], me: n[2], groups: n[3:]}, nil
	}
	return ownerIDs{}, errors.New("the machine did not say its ids")
}

// notWritable says why a file that is to change cannot be written, or could
// not be put back as it is ("" = it can). It is asked before anything is
// written.
func (c *converger) notWritable(m *ensureMachine, f ensureFile, fr fileRead) string {
	switch {
	case fr.Unseen != "":
		return "cannot be rewritten and put back as it is: " + fr.Unseen
	case !fr.Absent && fr.NoKeep != "":
		return "would not keep its owner, group and mode: " + fr.NoKeep
	case m.guest == "" && f.Mode&^0o777 != 0:
		return fmt.Sprintf("cannot have mode %04o: on a host, permission bits only are set", f.Mode)
	}
	return ""
}

// fileMatches says whether a file as read is as the change spec wants it: its
// bytes, and the mode and owner it names. One that was not read is not
// as wanted.
func fileMatches(f ensureFile, fr fileRead) bool {
	if f.whole() {
		if fr.Absent || !bytes.Equal(fr.Data, f.Content) {
			return false
		}
	} else if has := !fr.Absent && hasLine(fr.Data, f.Line); has != (f.State == "present") {
		return false
	} else if fr.Absent {
		return true // a line absent from no file: there is no file to own
	}
	if f.Mode == 0 && f.Owner == "" {
		return true
	}
	a := fr.Attrs
	return a != nil && (f.Mode == 0 || a.Mode == f.Mode) && (f.Owner == "" || ownerIs(f.Owner, a.Owner))
}

// ownerIs says whether has (user:group) is the owner wanted (user, or
// user:group).
func ownerIs(want, has string) bool {
	wu, wg, grouped := strings.Cut(want, ":")
	hu, hg, _ := strings.Cut(has, ":")
	return wu == hu && (!grouped || wg == hg)
}

func hasLine(data []byte, line string) bool {
	for _, l := range strings.Split(string(data), "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// wanted is the bytes a file is written with, given its previous bytes:
// the content, or the previous bytes with the line added or removed (every
// other byte kept).
func wanted(f ensureFile, prev fileRead) []byte {
	if f.whole() {
		return f.Content
	}
	data := []byte{}
	if !prev.Absent {
		data = append(data, prev.Data...)
	}
	if f.State == "present" {
		if hasLine(data, f.Line) {
			return data
		}
		if len(data) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		return append(data, f.Line+"\n"...)
	}
	parts := strings.SplitAfter(string(data), "\n")
	var kept strings.Builder
	for _, l := range parts {
		if strings.TrimSuffix(l, "\n") == f.Line {
			continue
		}
		kept.WriteString(l)
	}
	return []byte(kept.String())
}

// converge brings m to the wanted state. It returns the proof and what an
// undo needs (nil when nothing was touched).
func (c *converger) converge(m *ensureMachine, mustChange bool) (machineProof, *machineUndo) {
	p, u := c.convergeSteps(m, mustChange)
	p.Ended = stamp(c.now())
	return p, u
}

func (c *converger) convergeSteps(m *ensureMachine, mustChange bool) (machineProof, *machineUndo) {
	p := machineProof{Machine: m.Path, Started: stamp(c.now()), Route: c.route(m)}
	st := c.look(m, &p)
	p.CheckBefore = st.rc
	switch st.verdict {
	case "unread":
		p.Outcome, p.FailedAt, p.Why = "unread", "check", st.why
		return p, nil
	case "cannot":
		p.Outcome, p.FailedAt, p.Why = "cannot", "check", st.why
		return p, nil
	case "already":
		if mustChange {
			p.Outcome, p.FailedAt, p.Why = "failed", "check", "already in the wanted state: there is nothing to rehearse on this machine"
			return p, nil
		}
		p.Outcome = "already"
		return p, nil
	}
	u := &machineUndo{Machine: m.Path, Native: m.native}
	if c.spec.Reload != "" {
		u.Reload = reloadNotStarted
	}
	// What an undo needs, before anything is touched.
	if c.spec.SSHKey != nil && m.native {
		u.Keys = st.keys
		p.StateBefore = sha256Hex([]byte(strings.Join(sortedCopy(st.keys), "\n")))
	} else if c.spec.Capture != "" {
		state, r := c.captured(m, &p, "capture")
		why := ""
		if !r.ok() {
			why = r.why()
		} else if c.spec.Undo != "" {
			why = stdinRefused(m, c.spec.Undo, state)
		}
		if why != "" {
			p.Outcome, p.FailedAt, p.Why = "failed", "capture", why
			return p, nil
		}
		u.Capture = state
		p.StateBefore = sha256Hex(state)
	}
	write := map[string][]byte{}
	for _, f := range c.spec.Files {
		prev := st.reads[f.Path]
		pf := prevFile{Path: f.Path, Before: prev.state(), Data: prev.Data}
		if !fileMatches(f, prev) { // else not written again, and nothing to undo
			data := wanted(f, prev)
			w := fileState{Seen: true, SHA256: sha256Hex(data), UID: pf.Before.UID, GID: pf.Before.GID, Mode: f.Mode}
			if w.Mode == 0 {
				w.Mode = pf.Before.Mode
				if prev.Absent {
					w.Mode = 0o644
				}
			}
			if ids, ok := st.owners[f.Path]; ok {
				w.UID, w.GID = ids.uid, ids.gid
			}
			pf.Wanted, pf.OwnerOpen = &w, prev.Absent && f.Owner == ""
			write[f.Path] = data
		}
		u.Files = append(u.Files, pf)
	}
	fail := func(step, why string) (machineProof, *machineUndo) {
		c.failed(m, &p, u, step, why)
		return p, u
	}
	u.Status = machineTouching
	if why := c.kept(u); why != "" {
		p.Outcome, p.FailedAt, p.Why = "failed", "record", why+": nothing was touched"
		return p, nil
	}
	// The files, whole.
	for i := range u.Files {
		pf := &u.Files[i]
		if pf.Wanted == nil {
			continue
		}
		pf.Tried = true
		if why := c.kept(u); why != "" {
			pf.Tried = false
			return fail("record", why+": stopped before writing "+pf.Path)
		}
		var attrs *protocol.FileAttrs
		if !pf.OwnerOpen {
			attrs = pf.Wanted.give()
		}
		at := c.now()
		err := c.reach.write(m, pf.Path, write[pf.Path], pf.Wanted.Mode, attrs, c.deadline)
		if r := c.note(&p, "write "+pf.Path, at, err, "sha256:"+pf.Wanted.SHA256); !r.ok() {
			return fail("write "+pf.Path, r.why())
		}
		pf.After = pf.Wanted
		p.Files = append(p.Files, proofOf(pf.Path, pf.Before, *pf.After, pf.OwnerOpen))
	}
	native := c.spec.SSHKey != nil && m.native
	if native || c.spec.Apply != "" {
		u.Applied, u.Unproven = true, !native && c.spec.Capture == ""
		if why := c.kept(u); why != "" {
			u.Applied, u.Unproven = false, false
			return fail("record", why+": stopped before the apply")
		}
	}
	if native {
		at := c.now()
		_, err := c.reach.sshKeys(m, "add", c.spec.SSHKey.User, []string{c.spec.SSHKey.Key}, c.deadline)
		if r := c.note(&p, "apply agent-ssh add", at, err); !r.ok() {
			return fail("apply", r.why())
		}
	} else if c.spec.Apply != "" {
		if r := c.record(m, &p, "apply", c.spec.Apply); !r.ok() {
			return fail("apply", r.why())
		}
	}
	if why, step := c.finish(m, &p, u); step != "" {
		return fail(step, why)
	}
	after := c.check(m, &p, "check after")
	p.CheckAfter = after.rc
	u.seen(after)
	if after.verdict != "already" {
		return fail("check after", firstNonEmpty(after.why, "the check does not say it is done"))
	}
	// The state after the change, as read: what an undo compares with, to
	// see what someone changed since.
	var files []fileProof
	for i := range u.Files {
		pf := &u.Files[i]
		if pf.After == nil {
			continue
		}
		now := after.reads[pf.Path].state()
		if how := now.differs(pf.filled(*pf.Wanted, now)); how != "" {
			return fail("check after", pf.Path+" "+how)
		}
		pf.After, pf.OwnerOpen = &now, false
		files = append(files, proofOf(pf.Path, pf.Before, now, false))
	}
	p.Files = files
	if c.spec.SSHKey != nil && m.native {
		u.KeysAfter = after.keys
		p.StateAfter = sha256Hex([]byte(strings.Join(sortedCopy(after.keys), "\n")))
	} else if c.spec.Capture != "" {
		state, r := c.captured(m, &p, "capture after")
		if !r.ok() {
			return fail("capture after", r.why())
		}
		p.StateAfter = sha256Hex(state)
		u.StateAfter = p.StateAfter
	}
	// On the disk now, and not with the outcome: a census may come between,
	// and an undo needs what the change left to see an edit made since.
	u.Status = machineUnverified
	if why := c.kept(u); why != "" {
		return fail("record", why+": an undo could not tell an edit made since")
	}
	p.Outcome = "changed"
	return p, u
}

// finish runs what follows a write and an apply: validate, reload, verify,
// persist. It returns the step that failed ("" = none) and why.
func (c *converger) finish(m *ensureMachine, p *machineProof, u *machineUndo) (why, step string) {
	if c.spec.Validate != "" {
		if r := c.record(m, p, "validate", c.spec.Validate); !r.ok() {
			return r.why(), "validate"
		}
	}
	if c.spec.Reload != "" {
		u.Reload = reloadStarted
		if why := c.kept(u); why != "" {
			u.Reload = reloadNotStarted
			return why + ": stopped before the reload", "record"
		}
		if r := c.record(m, p, "reload", c.spec.Reload); !r.ok() {
			return r.why(), "reload"
		}
	}
	if c.spec.Verify != "" {
		if r := c.record(m, p, "verify", c.spec.Verify); !r.ok() {
			return r.why(), "verify"
		}
	}
	if cmd := c.spec.persistCommand(); cmd != "" {
		if r := c.record(m, p, "persist", cmd); !r.ok() {
			return r.why(), "persist"
		}
	}
	return "", ""
}

// route is how m is changed, as the proof says it.
func (c *converger) route(m *ensureMachine) string {
	if c.spec.SSHKey == nil {
		return ""
	}
	if m.native {
		return "agent-ssh"
	}
	return "shell"
}

// failure is the outcome of a machine on which something did not go
// through: unknown when a step may still be running there, else failed.
func (p *machineProof) failure() string {
	if p.late {
		return "unknown"
	}
	return "failed"
}

// failed is what follows a step that did not go through, on a machine that
// was touched: the change is taken back, unless the step may still be
// running. An undo under a command that goes on could be overtaken by it, on
// a machine reported undone; its undo data is kept for one that is asked for.
func (c *converger) failed(m *ensureMachine, p *machineProof, u *machineUndo, step, why string) {
	p.FailedAt, p.Why = step, why
	if p.late {
		p.Outcome, p.Undo = p.failure(), "not undone: what was sent may still be running there"
		return
	}
	p.Undo = c.takeBack(m, p, u, false)
	p.Outcome = p.failure()
}

// undone is what takeBack says of a machine that is as it was found, and
// nothing else says it.
const undone = "undone"

// undoneAgain is said of a machine that was undone before, differed since,
// and was taken back once more because --again asked for it.
const undoneAgain = undone + " again"

// differsAgain is said of a machine that was undone, was unknown once, and is
// not as it was found now. Which of the two it is cannot be told: the same
// change made again on purpose looks as the late command does.
const differsAgain = "differs from what was found, after an undo: the command sent then may have landed, or it was changed since"

// notShown starts what takeBack says of a machine whose undo went through
// and of which nothing can say whether it is as it was found.
const notShown = "not shown to be as before"

// takeBack undoes the change on m and compares m with what was found there.
// It answers undone only when the two are the same: that every step of an
// undo exited 0 says nothing about the machine. later is an undo asked for
// after the run that made the change (the undo verb).
func (c *converger) takeBack(m *ensureMachine, p *machineProof, u *machineUndo, later bool) string {
	if u == nil {
		return ""
	}
	if u.Unproven {
		u.seen(c.check(m, p, "check before undo"))
	}
	if why := c.undo(m, p, u, later); why != "" {
		return why
	}
	if why := c.leftAsFound(m, p, u); strings.HasPrefix(why, notShown) {
		return why
	} else if why != "" {
		return "undo failed: " + why
	}
	return undone
}

// changedSince reads everything the undo would restore and compares it with
// what the change left. restore is the files to put back, with what they are
// now. changed names what is neither as before nor as the change left it: a
// file, or the state the capture prints. In the run that made the change the
// state is compared only when it was read after the last apply: a census may
// have come between. Before that the run's own steps still move it.
func (c *converger) changedSince(m *ensureMachine, p *machineProof, u *machineUndo, later bool) (restore map[string]fileState, changed []string, failed string) {
	restore = map[string]fileState{}
	for _, pf := range u.Files {
		if !pf.Tried {
			continue // never written
		}
		at := c.now()
		fr, err := c.reach.read(m, pf.Path, c.deadline)
		c.note(p, "undo read "+pf.Path, at, err)
		if err != nil {
			return nil, nil, "undo failed at read " + pf.Path + " (nothing was touched): " + oneLine(err.Error(), 200)
		}
		if fr.Unseen != "" {
			return nil, nil, "undo failed at read " + pf.Path + " (nothing was touched): " + fr.Unseen
		}
		cur := fr.state()
		switch {
		case !pf.expected(cur):
			changed = append(changed, pf.Path)
		case cur.differs(pf.Before) != "":
			restore[pf.Path] = cur
		}
	}
	if !later && (u.reapplied || u.StateAfter == "" && u.KeysAfter == nil) {
		return restore, changed, ""
	}
	const state = "the captured state"
	switch {
	case c.spec.SSHKey != nil && u.Native:
		if u.KeysAfter == nil {
			break // the change did not get to read them: there is nothing to compare with
		}
		at := c.now()
		keys, err := c.reach.sshKeys(m, "get", c.spec.SSHKey.User, nil, c.deadline)
		c.note(p, "undo agent-ssh get", at, err)
		if err != nil {
			return nil, nil, "undo failed at reading the user's keys (nothing was touched): " + oneLine(err.Error(), 200)
		}
		if !sameKeys(keys, u.KeysAfter) && !sameKeys(keys, u.Keys) {
			changed = append(changed, c.spec.SSHKey.User+"'s authorized keys")
		}
	case c.spec.uncompared(u):
		c.skip(p, "capture before undo", "not compared: the state the change left was not recorded")
	case c.spec.Capture != "" && u.StateAfter != "":
		now, r := c.captured(m, p, "capture before undo")
		if !r.ok() {
			return nil, nil, "undo failed at capture (nothing was touched): " + r.why()
		}
		if !bytes.Equal(now, u.Capture) && sha256Hex(now) != u.StateAfter {
			changed = append(changed, state)
		}
	}
	return restore, changed, ""
}

func sameKeys(a, b []string) bool {
	return slices.Equal(sortedCopy(a), sortedCopy(b))
}

// undo takes the change back on m. Everything it would restore is compared
// first: when anything changed since the change left it, nothing is touched.
// Then the files' previous bytes (a file that was absent is removed), the
// undo command with the captured state on its stdin (or the agent's remove
// call) when the apply ran, and validate before reload. It returns "" when
// every step went through, else what did not. Whether m is then as it was
// found is leftAsFound's to say.
func (c *converger) undo(m *ensureMachine, p *machineProof, u *machineUndo, later bool) string {
	if !c.spec.undoKnown() {
		return "no undo known: the apply command has no undo"
	}
	restore, changed, failed := c.changedSince(m, p, u, later)
	p.late = false // so far it only read
	switch {
	case failed != "":
		return failed
	case len(changed) > 0:
		it := map[bool]string{true: "wrote it", false: "wrote them"}[len(changed) == 1]
		what := strings.Join(changed, ", ") + " changed since this change " + it
		if !strings.HasPrefix(changed[0], "/") {
			what = strings.Join(changed, ", ") + " changed since this change"
		}
		return "not undone: " + what + " (nothing was touched)"
	}
	p.touched = true
	// Said of the machine, whatever comes of the undo.
	p.NotCompared = later && c.spec.uncompared(u)
	// What was restored by an undo that did not finish may not have been
	// read by whatever it configures: a later undo reloads again.
	restored := later && u.tried()
	var removes []prevFile
	for i := len(u.Files) - 1; i >= 0; i-- {
		pf := u.Files[i]
		cur, ok := restore[pf.Path]
		if !ok {
			continue
		}
		if pf.Before.Absent {
			removes = append(removes, pf)
			continue
		}
		at := c.now()
		err := c.reach.write(m, pf.Path, pf.Data, pf.Before.Mode, pf.Before.give(), c.deadline)
		if r := c.note(p, "undo write "+pf.Path, at, err, "sha256:"+pf.Before.SHA256); !r.ok() {
			return "undo failed at write " + pf.Path + ": " + r.why()
		}
		p.Files = append(p.Files, proofOf(pf.Path, cur, pf.Before, false))
		restored = true
	}
	if len(removes) > 0 {
		cmd := "rm -f --"
		for _, pf := range removes {
			cmd += " " + shellQuote(pf.Path)
		}
		if r := c.record(m, p, "undo remove", cmd); !r.ok() {
			return "undo failed at remove: " + r.why()
		}
		for _, pf := range removes {
			p.Files = append(p.Files, proofOf(pf.Path, restore[pf.Path], pf.Before, false))
		}
		restored = true
	}
	// An undo command belongs to the apply; a change of files alone may
	// have one too, and then it belongs to them.
	due := u.Applied || c.spec.Apply == "" && c.spec.SSHKey == nil && restored
	switch {
	case !due:
	case c.spec.SSHKey != nil && u.Native:
		if !slices.Contains(u.Keys, c.spec.SSHKey.Key) {
			at := c.now()
			_, err := c.reach.sshKeys(m, "remove", c.spec.SSHKey.User, []string{c.spec.SSHKey.Key}, c.deadline)
			if r := c.note(p, "undo agent-ssh remove", at, err); !r.ok() {
				return "undo failed at undo: " + r.why()
			}
		}
	case c.spec.Undo != "":
		if u.StateAfter != "" {
			// From here the state is neither the one before nor the one
			// after: a later undo must not take a half undone machine for one
			// somebody changed. Best effort: with the older record it leaves
			// the machine alone.
			u.StateAfter = ""
			_ = c.kept(u)
		}
		var stdin []byte
		if c.spec.Capture != "" {
			// The state captured before the change, on the undo's stdin.
			stdin = append([]byte{}, u.Capture...)
		}
		at := c.now()
		r := c.reach.run(m, "undo", c.spec.Undo, stdin, c.deadline)
		p.add("undo", at, r)
		if !r.ok() {
			return "undo failed at undo: " + r.why()
		}
	}
	// What the restored files configure is checked before anything reloads it.
	if restored && c.spec.Validate != "" {
		if r := c.record(m, p, "undo validate", c.spec.Validate); !r.ok() {
			return "undo failed at validate (not reloaded): " + r.why()
		}
	}
	if c.spec.Reload != "" && (restored || due && c.spec.Undo != "") {
		if !later && !u.Applied && u.Reload == reloadNotStarted {
			// Nothing this run sent can have made the service read the change.
			// A later undo cannot know that: it may have been started since.
			c.skip(p, "undo reload", "not needed: the change did not reload")
		} else if r := c.record(m, p, "undo reload", c.spec.Reload); !r.ok() {
			return "undo failed at reload: " + r.why()
		}
	}
	return ""
}

// leftAsFound checks, after an undo, that m is as it was ("" = it is).
func (c *converger) leftAsFound(m *ensureMachine, p *machineProof, u *machineUndo) string {
	how, _, state := c.compare(m, p, u, " after undo")
	if state != nil {
		u.StateAfter = sha256Hex(state) // what this undo left: the next one compares with it
	}
	if how == "" || strings.HasPrefix(how, notShown) {
		return how
	}
	return "after the undo " + how
}

// compare reads m and says how it is not as it was found ("" = it is): the
// check says it would change, every file has its previous bytes, owner, group
// and mode (or is absent), and the captured state is the same. unread: it
// could not be read. state is the captured state, when that is what differs.
// when ends the names of the steps.
func (c *converger) compare(m *ensureMachine, p *machineProof, u *machineUndo, when string) (how string, unread bool, state []byte) {
	st := c.check(m, p, "check"+when)
	switch {
	case st.verdict == "unread":
		return "the machine could not be read: " + st.why, true, nil
	case st.verdict != "change":
		return "the check says " + st.verdict + ", not that it would change again", false, nil
	}
	for _, pf := range u.Files {
		got, ok := st.reads[pf.Path]
		if !ok {
			return pf.Path + " was not read", true, nil
		}
		if how := got.state().differs(pf.Before); how != "" {
			return pf.Path + " " + how, false, nil
		}
	}
	if c.spec.SSHKey != nil && u.Native {
		if !sameKeys(st.keys, u.Keys) {
			return "the user's keys are not the ones before the change", false, nil
		}
	} else if c.spec.Capture != "" {
		got, r := c.captured(m, p, "capture"+when)
		if !r.ok() {
			return "the state could not be read: " + r.why(), true, nil
		}
		if !bytes.Equal(got, u.Capture) {
			return "the state is not the state before (capture differs)", false, got
		}
	} else if u.Applied && (u.Unproven || st.rc == nil || *st.rc == 0) {
		// The check command alone speaks for the apply: files that were put
		// back make the check as a whole say "would change" too.
		return notShown + ": the change has no capture, and its check was not seen to pass with the apply in and to fail after the undo", false, nil
	}
	return "", false, nil
}

// lookAgain compares a machine that is undone, and was unknown once, with
// what was found there before the change. It only reads. differs: it could be
// read, and is not as it was found.
func (c *converger) lookAgain(m *ensureMachine, p *machineProof, u *machineUndo) (differs bool) {
	how, unread, _ := c.compare(m, p, u, "")
	p.late = false // so far it only read
	switch {
	case unread:
		p.Outcome, p.Why = "unread", how
	case how == "":
		p.Outcome, p.Undo = "already", "as it was found"
	default:
		p.Outcome, p.Why = "unverified", how
		p.Undo = differsAgain + " — hauntty undo " + c.change + " --again --yes takes it back"
		return true
	}
	return false
}

// undoLater is an undo asked for after the run that made the change, on one
// machine. The proof has its outcome, and the record where m then stands.
func (c *converger) undoLater(m *ensureMachine, p *machineProof, u *machineUndo) {
	failed := func(step, why string) {
		p.Outcome, p.FailedAt, p.Why = p.failure(), step, why
	}
	again := u.Status == machineUndone
	switch u.Status {
	case machineUndone:
		if !c.lookAgain(m, p, u) || !c.again {
			return
		}
		p.Undo, p.Why = "", ""
		// On the disk before it is touched: a client that dies now leaves a
		// machine that is to be undone.
		u.unknown()
	case machineTouching:
		// The client died there, perhaps in the middle of a step.
		u.WasUnknown = true
	}
	if why := c.kept(u); why != "" {
		failed("record", why+": nothing was touched")
		return
	}
	res := c.takeBack(m, p, u, true)
	if res == undone {
		p.Outcome, p.Undo = "undone", res
		c.ended(p, u)
		if again {
			p.Undo = undoneAgain
		}
		return
	}
	failed("undo", res)
	// Else its status stands: this machine is still to be undone.
	if p.late {
		u.unknown()
	} else if again && !p.touched {
		// Left as it was: no later undo may take it back without --again.
		u.Status = machineUndone
	}
	if why := c.kept(u); why != "" {
		p.Why += "; " + why
	}
}

// rehearse is the rehearsal on one machine: converge, converge again (the
// check must say already, and the apply run once more must leave it so),
// undo, and the machine as it was found. It returns the proof and "" when
// it holds, else the step that failed and why.
func (c *converger) rehearse(m *ensureMachine) (p machineProof, step, why string) {
	p, u := c.converge(m, true)
	defer func() { c.ended(&p, u) }()
	if p.Outcome != "changed" {
		if p.FailedAt == "" {
			p.FailedAt = "check"
		}
		return p, p.FailedAt, firstNonEmpty(p.Why, p.Outcome)
	}
	fail := func(step, why string) (machineProof, string, string) {
		c.failed(m, &p, u, step, why)
		return p, step, why
	}
	if q := c.spec.VerifyQuery; q != "" {
		at := c.now()
		state, err := "", errors.New("no census can be taken here")
		if c.ask != nil {
			state, err = c.ask(m)
		}
		if err != nil {
			c.note(&p, "verify "+q, at, err)
			return fail("verify", "verify "+q+": "+oneLine(err.Error(), 240))
		}
		if state == "" || state == "(none)" {
			c.note(&p, "verify "+q, at, errors.New("not named by the census"))
			return fail("verify", "the census does not answer "+q+" for it")
		}
		c.note(&p, "verify "+q, at, nil, state)
	}
	if again := c.check(m, &p, "again: check"); again.verdict != "already" {
		return fail("again", "the check does not say already after the change: "+firstNonEmpty(again.why, again.verdict))
	}
	// The machine is touched again: a client that dies from here on did not
	// see the end of it.
	u.Status = machineTouching
	if why := c.kept(u); why != "" {
		return fail("record", why+": stopped before the apply run twice")
	}
	u.reapplied = c.spec.SSHKey != nil && m.native || c.spec.Apply != ""
	if c.spec.SSHKey != nil && m.native {
		at := c.now()
		_, err := c.reach.sshKeys(m, "add", c.spec.SSHKey.User, []string{c.spec.SSHKey.Key}, c.deadline)
		if r := c.note(&p, "again: apply agent-ssh add", at, err); !r.ok() {
			return fail("again", "the apply run twice failed: "+r.why())
		}
	} else if c.spec.Apply != "" {
		if r := c.record(m, &p, "again: apply", c.spec.Apply); !r.ok() {
			return fail("again", "the apply run twice failed: "+r.why())
		}
	}
	if again := c.check(m, &p, "again: check after apply"); again.verdict != "already" {
		return fail("again", "the apply is not idempotent: after it ran twice the check says "+firstNonEmpty(again.why, again.verdict))
	}
	if p.Undo = c.takeBack(m, &p, u, false); p.Undo != undone {
		p.Outcome, p.FailedAt, p.Why = p.failure(), "undo", p.Undo
		return p, "undo", p.Undo
	}
	p.Outcome = "rehearsed"
	p.Ended = stamp(c.now())
	return p, "", ""
}

func sortedCopy(ss []string) []string {
	out := append([]string(nil), ss...)
	sort.Strings(out)
	return out
}

// eachMachine runs fn on every machine, at most window at a time, and
// returns the results in the machines' order.
func eachMachine[T any](ms []*ensureMachine, window int, fn func(*ensureMachine) T) []T {
	if window < 1 {
		window = 1
	}
	out := make([]T, len(ms))
	sem := make(chan struct{}, window)
	var wg sync.WaitGroup
	for i, m := range ms {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, m *ensureMachine) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i] = fn(m)
		}(i, m)
	}
	wg.Wait()
	return out
}
