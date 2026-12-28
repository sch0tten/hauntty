package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/osguard"
)

// The change record: what taking a change back needs, on disk before a
// machine is touched.
//
//	~/.hauntty/changes/<change-id>/change.json   the change: its spec, the targets that reach its machines
//	~/.hauntty/changes/<change-id>/m-<hash>.json one machine: its previous bytes and state, and how far the change got
//	~/.hauntty/changes/<change-id>/lock          held by the call that works on it
//
// A machine's file is written, and synced, before the first step that
// touches it, again before each write, the apply and the reload, once the
// state after the change is read, and when the machine ends. A client
// that dies at any point leaves a record that says at least as much as was
// done, never less. `hauntty undo` works from this record alone: the handle
// of a proof only names it, so a handle that expired, or a handle file that
// cannot be read, takes nothing away. Directories are 0700 and files 0600:
// any session of the account may undo, and no other account.

// changeIDRE is the form of a change id.
var changeIDRE = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{6}$`)

// The kinds of a change record.
const (
	kindRollout   = "roll-out"
	kindRehearsal = "rehearsal"
)

// Where one machine stands, as its record says it. Every one but
// machineUndone may differ from what was found there, and is what an undo
// is for; so is a machine that is undone and was unknown once (undoable).
const (
	machineTouching   = "touching"   // the change was started and its end was never recorded
	machineChanged    = "changed"    // changed and verified
	machineUnverified = "unverified" // changed; nothing could verify it
	machineUnknown    = "unknown"    // a step's end was not seen: it may still be running there
	machineFailed     = "failed"     // failed, and not put back
	machineUndone     = "undone"     // compared with what was found, and the same
)

// changeRecordFile is change.json.
type changeRecordFile struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	Caller  string            `json:"caller"` // who made it: said, never checked
	Name    string            `json:"name"`
	Spec    string            `json:"spec"`   // the digest
	Change  *ensureSpec       `json:"change"` // the change spec itself
	Plan    string            `json:"plan,omitempty"`
	Targets string            `json:"targets,omitempty"`
	Hosts   map[string]string `json:"hosts"` // as a handle's: the target that reaches each host
	Started string            `json:"started"`
	Ended   string            `json:"ended,omitempty"`  // "" = the client never got to the end
	Handle  string            `json:"handle,omitempty"` // the proof [cN] that names it
}

// changeStore is one change record, open.
type changeStore struct {
	changeRecordFile
	dir    string
	unlock func()

	mu       sync.Mutex
	machines map[string]string // machine → status, as last kept
	// wasUnknown is the machines on which a step's end was not seen once.
	wasUnknown map[string]bool
}

// noted takes note of a machine as it is on the disk.
func (cs *changeStore) noted(u *machineUndo) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.machines == nil {
		cs.machines, cs.wasUnknown = map[string]string{}, map[string]bool{}
	}
	cs.machines[u.Machine], cs.wasUnknown[u.Machine] = u.Status, u.WasUnknown || u.Status == machineUnknown
}

// changesDir is ~/.hauntty/changes, made when it is not there.
func changesDir() (string, error) {
	root, err := stateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "changes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, checkPrivateDir(dir)
}

// checkPrivateDir accepts a directory only this account can write in: what
// is read from it is written to machines and run there.
func checkPrivateDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return ownedPrivately(dir, st)
}

func ownedPrivately(path string, st fs.FileInfo) error {
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("%s does not belong to this account", path)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s can be written by others (mode %04o)", path, st.Mode().Perm())
	}
	return nil
}

// readPrivate reads a file of a change record: a regular file of this
// account that no other can write, never through a symlink.
func readPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if err := ownedPrivately(path, st); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// writeDurable replaces a 0600 file and returns once it is on the disk, the
// rename included: the machine it is about is touched next.
func writeDurable(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".new-*") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(raw, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = osguard.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = osguard.Remove(tmp.Name())
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// tryLock takes a change's lock, or says that another call holds it. The
// lock goes with the process that holds it.
func tryLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// newChange starts a record. Nothing is touched before it returns.
func newChange(rec changeRecordFile) (*changeStore, error) {
	root, err := changesDir()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var tail [3]byte
	if _, err := rand.Read(tail[:]); err != nil {
		return nil, err
	}
	rec.ID = now.Format("20060102-150405") + "-" + hex.EncodeToString(tail[:])
	rec.Caller, rec.Started = autoPrefix(), stamp(now)
	cs := &changeStore{changeRecordFile: rec, dir: filepath.Join(root, rec.ID)}
	if err := os.Mkdir(cs.dir, 0o700); err != nil {
		return nil, err // an id that exists is somebody else's record
	}
	if cs.unlock, err = tryLock(filepath.Join(cs.dir, "lock")); err != nil {
		return nil, err
	}
	if err := cs.saveChange(); err != nil {
		cs.close()
		return nil, err
	}
	return cs, nil
}

func (cs *changeStore) saveChange() error {
	return writeDurable(filepath.Join(cs.dir, "change.json"), cs.changeRecordFile)
}

func (cs *changeStore) close() {
	if cs.unlock != nil {
		cs.unlock()
		cs.unlock = nil
	}
}

// keep writes one machine's undo data as it is now.
func (cs *changeStore) keep(u *machineUndo) error {
	name := "m-" + sha256Hex([]byte(u.Machine))[:16] + ".json"
	if err := writeDurable(filepath.Join(cs.dir, name), u); err != nil {
		return err
	}
	cs.noted(u)
	return nil
}

// end records that the call got to its end, and the proof that names the
// change ("" = none could be made).
func (cs *changeStore) end(handle string) error {
	cs.Ended, cs.Handle = stamp(time.Now()), handle
	return cs.saveChange()
}

// mayDiffer is the machines this call touched that are not known to be as
// they were found.
func (cs *changeStore) mayDiffer() []string {
	return cs.pick(func(st string, _ bool) bool { return st != machineUndone })
}

// landLater is the machines that are undone and were unknown once: what was
// sent then may land after the undo. A later undo compares them again, and
// takes back one that differs only with --again (converger.undoLater).
func (cs *changeStore) landLater() []string {
	return cs.pick(func(st string, was bool) bool { return st == machineUndone && was })
}

// undoable is the machines an undo looks at: mayDiffer and landLater.
func (cs *changeStore) undoable() []string {
	return cs.pick(func(st string, was bool) bool { return st != machineUndone || was })
}

func (cs *changeStore) pick(is func(status string, wasUnknown bool) bool) []string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var out []string
	for m, st := range cs.machines {
		if is(st, cs.wasUnknown[m]) {
			out = append(out, m)
		}
	}
	census.SortMachines(out)
	return out
}

// readChange reads a change's own file.
func readChange(dir string) (changeRecordFile, error) {
	var rec changeRecordFile
	if err := checkPrivateDir(dir); err != nil {
		return rec, err
	}
	raw, err := readPrivate(filepath.Join(dir, "change.json"))
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, fmt.Errorf("%s: %w", dir, err)
	}
	if rec.ID != filepath.Base(dir) || rec.Change == nil || rec.Change.digest() != rec.Spec {
		return rec, fmt.Errorf("%s does not read back as itself", dir)
	}
	return rec, nil
}

// openChange opens a record by its id, for an undo: it holds the lock, so
// two calls never work on one change. The machines come in no order.
func openChange(id string) (*changeStore, []*machineUndo, error) {
	missing := func(err error) error {
		return &codedError{Code: "undo_missing", Msg: fmt.Sprintf("the record of change %s cannot be used (%s): it cannot be taken back from its record", id, oneLineErr(err))}
	}
	root, err := changesDir()
	if err != nil {
		return nil, nil, missing(err)
	}
	dir := filepath.Join(root, id)
	if _, err := readChange(dir); err != nil {
		return nil, nil, missing(err)
	}
	unlock, err := tryLock(filepath.Join(dir, "lock"))
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, nil, &codedError{Code: "change_in_progress", Msg: fmt.Sprintf("change %s is being worked on by another call (its roll-out, or an undo of it): nothing was touched", id)}
	} else if err != nil {
		return nil, nil, missing(err)
	}
	cs := &changeStore{dir: dir, unlock: unlock}
	// Read again under the lock: the call that held it may have ended just now.
	cs.changeRecordFile, err = readChange(dir)
	var us []*machineUndo
	if err == nil {
		us, err = cs.readMachines()
	}
	if err != nil {
		cs.close()
		return nil, nil, missing(err)
	}
	return cs, us, nil
}

// readMachines reads every machine of the record. One that cannot be read
// is the error: an undo that left it out would not say so.
func (cs *changeStore) readMachines() ([]*machineUndo, error) {
	files, err := filepath.Glob(filepath.Join(cs.dir, "m-*.json"))
	if err != nil {
		return nil, err
	}
	var us []*machineUndo
	for _, f := range files {
		raw, err := readPrivate(f)
		if err != nil {
			return nil, err
		}
		var u machineUndo
		if err := json.Unmarshal(raw, &u); err != nil || u.Machine == "" || u.Status == "" {
			return nil, fmt.Errorf("%s does not read back as a machine's record", f)
		}
		cs.noted(&u)
		us = append(us, &u)
	}
	return us, nil
}

// changesNamed is the ids of the changes a proof [cN] names. More than one
// is possible: a handle file that was moved away numbers from 1 again.
func changesNamed(handle string) ([]string, error) {
	root, err := changesDir()
	if err != nil {
		return nil, err
	}
	es, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range es {
		if !changeIDRE.MatchString(e.Name()) {
			continue
		}
		if rec, err := readChange(filepath.Join(root, e.Name())); err == nil && rec.Handle == handle {
			ids = append(ids, rec.ID)
		}
	}
	return ids, nil
}

// announce says on stderr where the record is, before the first machine is
// touched. Not on stdout: --json prints one object there, and the agent
// profile holds stdout back until the end, which a call that is cut short
// does not reach.
func (cs *changeStore) announce() {
	fmt.Fprintf(os.Stderr, "hauntty: change %s: what its undo needs is kept in %s — hauntty undo %s takes it back, also when this call is cut short\n", cs.ID, cs.dir, cs.ID)
}

// -------------------------------------------------------------- signals

// ensureSignals is the signals that ask a roll-out, a rehearsal or an undo
// to stop; tests put a channel of their own in its place.
var ensureSignals = func() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	return ch, func() { signal.Stop(ch) }
}

// ensureLeave ends the process on a second signal; a variable for the tests.
var ensureLeave = os.Exit

// stopper is what a signal does to a call that changes machines: no new
// machine is started, and the ones in progress go on to an end their record
// states. A second signal leaves at once; the record then says "touching" of
// what was in progress.
type stopper struct {
	mu   sync.Mutex
	why  string
	done chan struct{}
	off  func()
}

func newStopper(cs *changeStore) *stopper {
	ch, off := ensureSignals()
	st := &stopper{done: make(chan struct{}), off: off}
	go func() {
		for {
			select {
			case <-st.done:
				return
			case s := <-ch:
				if s != nil {
					st.signal(s, cs)
				}
			}
		}
	}()
	return st
}

func (st *stopper) signal(s os.Signal, cs *changeStore) {
	st.mu.Lock()
	first := st.why == ""
	if first {
		st.why = "interrupted (" + s.String() + ")"
	}
	st.mu.Unlock()
	if first {
		fmt.Fprintf(os.Stderr, "hauntty: %s: no further machine is started; the ones in progress are finished (a second signal leaves now)\n", s)
		return
	}
	left := cs.mayDiffer()
	what := "no machine was changed"
	if len(left) > 0 {
		what = "changed, or in progress: " + strings.Join(census.CompressMachines(left), " ")
	}
	fmt.Fprintf(os.Stderr, "hauntty: %s: left. %s — hauntty undo %s\n", s, what, cs.ID)
	code := 1
	if n, ok := s.(syscall.Signal); ok {
		code = 128 + int(n)
	}
	ensureLeave(code)
}

// stopped is why no further machine may be started ("" = go on).
func (st *stopper) stopped() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.why
}

func (st *stopper) close() {
	st.off()
	close(st.done)
}
