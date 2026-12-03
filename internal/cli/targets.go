package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"

	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The client's own record of what it connected to: ~/.hauntty/targets.json.
//
// A daemon runs on a host the operator may not control, and everything it
// says about itself (its host name, its sessions' names and IDs) is its own
// claim. What the client knows for itself is which ssh target each forwarded
// socket was created for, because `connect` created it, and which names and
// session IDs the operator created or adopted through that socket. This file
// holds exactly that, keyed by the socket's session ID, and a ref other than
// a socket's own ID resolves only through it (bindings.go, conn.go).
//
// The file decides where a command runs, so it is accepted only as what this
// account wrote: a regular file, not a symlink, owned by the caller, not
// writable by group or others, of bounded size. Anything else is refused
// with the reason, and name and host refs are refused with it. Writers take
// an exclusive lock and replace the file by rename, so two processes that
// bind at the same moment (two agents sharing one client machine) both keep
// their entries and a reader never sees half a file.

// stateVersion is the format this build writes. A file with no version is
// the format of earlier builds: a flat object of session ID to ssh target.
const stateVersion = 2

// stateMaxBytes bounds the file. A record is a few hundred bytes per
// daemon; a larger file is not one this client wrote.
const stateMaxBytes = 1 << 20

const (
	stateFileName = "targets.json"
	stateLockName = "targets.json.lock"
)

// Who chose a bound name. The operator typed it (`connect --name`, `spawn
// --name`), or the daemon generated it and the client printed it as the name
// of the session the operator had just created there.
const (
	namedByOperator = "operator"
	namedByDaemon   = "daemon"
)

// clientState is the content of targets.json.
type clientState struct {
	Version int `json:"version"`
	// Daemons is keyed by the session ID a forwarded socket is named after:
	// the daemon's primary session.
	Daemons map[string]*daemonBinding `json:"daemons"`
}

// daemonBinding is what the client recorded about one forwarded socket.
type daemonBinding struct {
	// Target is the ssh target the operator typed to create the forward.
	Target string `json:"target"`
	// An earlier build also recorded here the host name and user the daemon
	// reported at connect (keys "host", "user"), and resolved a host ref
	// through them. They are no longer read: a host ref is the typed target
	// or its host part (bindings.go).
	// Names are the session names bound through this socket, each with who
	// chose it (namedByOperator, namedByDaemon).
	Names map[string]string `json:"names,omitempty"`
	// SIDs are the spawned sessions the operator created or adopted through
	// this socket. The primary's ID is the key of the entry itself.
	SIDs []string `json:"sids,omitempty"`
}

// stateMu serializes this process's updates. The file lock does the same
// between processes; flock locks are per open file, so two goroutines of one
// process are held apart by it as well, and the mutex only saves the wait
// from being spent in the kernel.
var stateMu sync.Mutex

// statePath is where the record is kept, or "" when this account has no
// state directory.
func statePath() string {
	dir, err := stateDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, stateFileName)
}

// loadState returns the record. With no file it is empty. An error means
// there is a file and it cannot be used; the returned state is then empty
// too, so that a caller that goes on resolves nothing through it.
func loadState() (*clientState, error) {
	empty := &clientState{Version: stateVersion, Daemons: map[string]*daemonBinding{}}
	p := statePath()
	if p == "" {
		return empty, nil
	}
	data, err := readOwnStateFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return empty, nil
		}
		return empty, fmt.Errorf("%s is not used: %w", p, err)
	}
	st, err := parseState(data)
	if err != nil {
		return empty, fmt.Errorf("%s is not used: %w", p, err)
	}
	return st, nil
}

// parseState decodes the current format, or the flat `sid: target` object
// earlier builds wrote. An earlier entry becomes a daemon with a target and
// nothing bound through it: the target was typed by the operator and is
// honoured, a name was never recorded and is not invented.
func parseState(data []byte) (*clientState, error) {
	st := &clientState{Version: stateVersion, Daemons: map[string]*daemonBinding{}}
	if len(bytes.TrimSpace(data)) == 0 {
		return st, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("it is not a JSON object: %w", err)
	}
	if _, versioned := raw["version"]; !versioned {
		for sid, v := range raw {
			var target string
			if err := json.Unmarshal(v, &target); err != nil {
				return nil, fmt.Errorf("entry %q is neither this format nor the earlier one", sid)
			}
			if looksLikeSIDRef(sid) && target != "" {
				st.Daemons[sid] = &daemonBinding{Target: target}
			}
		}
		return st, nil
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("it does not decode: %w", err)
	}
	if st.Version != stateVersion {
		return nil, fmt.Errorf("it is format version %d; this build reads version %d", st.Version, stateVersion)
	}
	if st.Daemons == nil {
		st.Daemons = map[string]*daemonBinding{}
	}
	for sid, d := range st.Daemons {
		if d == nil || !looksLikeSIDRef(sid) {
			delete(st.Daemons, sid)
		}
	}
	return st, nil
}

// readOwnStateFile reads the record through a descriptor on which the
// acceptance rule is checked, so that what was checked is what is read:
// O_NOFOLLOW refuses a symlink, O_NONBLOCK keeps a FIFO from blocking the
// open, and fstat sees what was actually opened.
func readOwnStateFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("it is a symbolic link")
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkOwnStateFile(fi, protocol.EUID()); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, stateMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > stateMaxBytes {
		return nil, fmt.Errorf("it is larger than %d bytes", stateMaxBytes)
	}
	return data, nil
}

// checkOwnStateFile is the acceptance rule: a regular file, owned by uid me,
// that neither group nor others can write, of at most stateMaxBytes.
func checkOwnStateFile(fi fs.FileInfo, me uint32) error {
	if mode := fi.Mode(); !mode.IsRegular() {
		return fmt.Errorf("it is not a regular file (%s)", mode.Type())
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read")
	}
	if sys.Uid != me {
		return fmt.Errorf("it is owned by uid %d, not by you (uid %d)", sys.Uid, me)
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("it is writable by group or others (mode %04o); run: chmod go-w %s", perm, stateFileName)
	}
	if fi.Size() > stateMaxBytes {
		return fmt.Errorf("it is %d bytes; the limit is %d", fi.Size(), stateMaxBytes)
	}
	return nil
}

// updateState changes the record: under the lock it reads the file as it is
// now, applies change, and if change reports a difference writes the result
// to a temporary file and renames it into place. Reading inside the lock is
// what keeps a concurrent writer's entries.
//
// A file that is there and is not accepted is not built upon: its content
// may be someone else's. The update then starts from an empty record and
// replaces the file, and the returned *stateReplaced says why the old
// content was dropped. An update that changes nothing writes nothing, so
// housekeeping never replaces a file: only a command that binds does.
func updateState(change func(st *clientState) bool) error {
	p := statePath()
	if p == "" {
		return errors.New("no state directory for this account")
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	unlock, err := lockState(filepath.Join(filepath.Dir(p), stateLockName))
	if err != nil {
		return err
	}
	defer unlock()

	st, loadErr := loadState()
	if !change(st) {
		return nil
	}
	if err := writeState(p, st); err != nil {
		return err
	}
	if loadErr != nil {
		return &stateReplaced{why: loadErr}
	}
	return nil
}

// stateReplaced is what updateState returns when the update was written and
// the file it replaced was one this client did not accept: the new record is
// in place, and whatever the old file bound is not in it.
type stateReplaced struct{ why error }

func (e *stateReplaced) Error() string {
	return e.why.Error() + "; it was replaced, and what it bound is gone"
}

// lockState takes the exclusive lock that orders writers of the record
// across processes, and returns the function that releases it.
func lockState(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil // closing the descriptor releases the lock
}

// writeState replaces the record: a temporary file in the same directory,
// written, synced and closed with every error checked, then renamed over the
// name. A rename replaces a symlink at the name instead of writing through
// it, and a reader sees the old file or the new one, never a part.
func writeState(path string, st *clientState) error {
	st.Version = stateVersion
	for _, d := range st.Daemons {
		if len(d.Names) == 0 {
			d.Names = nil
		}
		sort.Strings(d.SIDs)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".targets-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(data, '\n'))
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = osguard.Rename(tmp.Name(), path)
	}
	if werr != nil {
		osguard.Remove(tmp.Name())
		return werr
	}
	return nil
}

// rememberTarget records the ssh target a forwarded socket was created for.
// It is the anchor of every binding: a name or host ref resolves to the
// daemon behind a socket only through the entry made here. A failure is
// returned so that the caller can say that names will not resolve.
func rememberTarget(sid, target string) error {
	if !looksLikeSIDRef(sid) || target == "" {
		return nil
	}
	return updateState(func(st *clientState) bool {
		before := snapshotDaemonBinding(st.Daemons[sid])
		st.bindDaemon(sid, target)
		return before != snapshotDaemonBinding(st.Daemons[sid])
	})
}

// snapshotDaemonBinding renders an entry for comparison, so that an update
// that changes nothing writes nothing.
func snapshotDaemonBinding(d *daemonBinding) string {
	if d == nil {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

// targetFor returns the ssh target recorded for a session ID: the target of
// its own socket, or of the socket a spawned session was bound through. ""
// when nothing is recorded or the record is not usable.
func targetFor(sid string) string {
	st, _ := loadState() // an unusable record names no target; resolution reports why
	return st.targetOf(sid)
}

// targetOf is targetFor on a record already loaded.
func (st *clientState) targetOf(sid string) string {
	if d := st.Daemons[sid]; d != nil {
		return d.Target
	}
	for _, d := range st.Daemons {
		for _, s := range d.SIDs {
			if s == sid {
				return d.Target
			}
		}
	}
	return ""
}

// forgetTarget drops one socket's entry and everything bound through it.
// Called when the socket is reaped: a dead socket's bindings must not stay
// behind to be matched by whatever is later forwarded under that ID.
func forgetTarget(sid string) error {
	if st, err := loadState(); err == nil && st.Daemons[sid] == nil {
		return nil // nothing recorded: leave the state directory untouched
	}
	return updateState(func(st *clientState) bool {
		if _, ok := st.Daemons[sid]; !ok {
			return false
		}
		delete(st.Daemons, sid)
		return true
	})
}

// forgetGoneSockets drops the entries whose socket no longer exists, so the
// record cannot grow without bound on a long-lived workstation. Existence of
// the socket file is the test, not what any daemon reports: a daemon that
// answers late, or one that lies, cannot make the client forget what it
// bound through another daemon's socket.
func forgetGoneSockets(exists func(sid string) bool) error {
	gone := func(st *clientState) (sids []string) {
		for sid := range st.Daemons {
			if !exists(sid) {
				sids = append(sids, sid)
			}
		}
		return sids
	}
	if st, err := loadState(); err == nil && len(gone(st)) == 0 {
		return nil
	}
	return updateState(func(st *clientState) bool {
		sids := gone(st)
		for _, sid := range sids {
			delete(st.Daemons, sid)
		}
		return len(sids) > 0
	})
}

// forgetEndedSessions drops, from the entry of one socket, the names and
// spawned session IDs its daemon no longer lists. sessions is that daemon's
// own answer through that socket: a daemon decides what is bound through
// itself and nothing else, so it cannot remove another socket's bindings.
//
// asOf is the record as the caller read it before it asked the daemon.
// Nothing is dropped if the entry has changed since: a session another
// process spawned and bound after the list was taken is not in the list,
// and must not be forgotten for it.
func forgetEndedSessions(psid string, sessions []protocol.SessionInfo, asOf *clientState) error {
	stale := func(st *clientState) (names, sids []string) {
		d := st.Daemons[psid]
		if d == nil || snapshotDaemonBinding(d) != snapshotDaemonBinding(asOf.Daemons[psid]) {
			return nil, nil
		}
		liveName, liveSID := map[string]bool{}, map[string]bool{}
		for _, s := range sessions {
			liveName[s.Name], liveSID[s.SID] = true, true
		}
		for n := range d.Names {
			if !liveName[n] {
				names = append(names, n)
			}
		}
		for _, sid := range d.SIDs {
			if !liveSID[sid] {
				sids = append(sids, sid)
			}
		}
		return names, sids
	}
	if names, sids := stale(asOf); len(names)+len(sids) == 0 {
		return nil // nothing recorded that the daemon does not list
	}
	return updateState(func(st *clientState) bool {
		names, sids := stale(st)
		d := st.Daemons[psid]
		for _, n := range names {
			delete(d.Names, n)
		}
		for _, sid := range sids {
			d.SIDs = removeString(d.SIDs, sid)
		}
		return len(names)+len(sids) > 0
	})
}

func removeString(list []string, s string) []string {
	out := list[:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}
