package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A fleet of machines for `hauntty ensure`: each machine of the fake fleet
// (frontharness_test.go) has a filesystem and a little state, and the
// commands of the specs these tests write are read by a small interpreter.
// Nothing is dialled for a step: ensureIOFn is pointed here.
//
// The fake keeps the limits of the real thing, because a fake without them
// hides the defects they cause:
//
//   - a step's output goes through the policy and the row the real run uses
//     (ensureRunPolicy, stepOf): what is not inlined is not there;
//   - a command in a guest that passes its deadline is not stopped: it has no
//     exit code, and what it does lands later (settle). On a host it is
//     stopped;
//   - a write makes a new file: whose it is and its mode are the writer's,
//     unless the write says them and the account may give them; a symlink at
//     the path is refused, and a read says that it is one;
//   - an undo command does what its text does: one that exits 0 and restores
//     nothing leaves the machine changed.

// fakeBox is one machine.
type fakeBox struct {
	files  map[string][]byte
	modes  map[string]uint32
	owners map[string]string // user:group; "" = the writer's (see owner)
	links  map[string]string // a symlink and its target
	// account is who the daemon runs as on a host ("" = root, as in a guest);
	// groups is the groups that account is in besides its own.
	account string
	groups  []string
	// noLook: its daemon is older, or no command runs in the guest: a read
	// goes through a symlink and says neither owner nor mode.
	noLook bool
	// losesOwner: a write says it went through and gives the file the
	// writer's owner.
	losesOwner bool
	kv         map[string]string
	keys       []string // the ssh user's keys (agent route)
	native     bool     // its agent has the ssh calls
	reloads    int
	// fail makes a step fail (rc=1) by its first word ("validate", the
	// command's verb); hang makes it pass its deadline.
	fail, hang map[string]bool
	// dead makes the session's shell end before a step (by its whole name)
	// runs: on a host, the daemon's row for a command that never ran.
	dead map[string]bool
	// cut makes a host's session end while a step (by its whole name) runs:
	// the daemon's row for it, and the step goes on all the same.
	cut map[string]bool
	// late is what commands past their deadline are still going to do.
	late     []func()
	writeErr string
	// writeErrs fails the write of one path.
	writeErrs map[string]string
	// readErrs fails the read of one path.
	readErrs map[string]error
}

func newBox() *fakeBox {
	return &fakeBox{files: map[string][]byte{}, modes: map[string]uint32{}, owners: map[string]string{}, links: map[string]string{}, kv: map[string]string{},
		fail: map[string]bool{}, hang: map[string]bool{}, dead: map[string]bool{}, cut: map[string]bool{}, writeErrs: map[string]string{}, readErrs: map[string]error{}}
}

// clone is the machine as it is now, for a test that goes back to it.
func (b *fakeBox) clone() *fakeBox {
	c := newBox()
	for p, d := range b.files {
		c.files[p] = append([]byte(nil), d...)
	}
	c.modes, c.owners, c.links, c.kv = maps.Clone(b.modes), maps.Clone(b.owners), maps.Clone(b.links), maps.Clone(b.kv)
	c.keys, c.native, c.reloads = slices.Clone(b.keys), b.native, b.reloads
	c.account, c.groups = b.account, b.groups
	return c
}

// owner is user:group of the file at a path.
func (b *fakeBox) owner(p string) string {
	o := firstNonEmpty(b.owners[p], b.account, "root")
	if !strings.Contains(o, ":") {
		o += ":" + o
	}
	return o
}

// mayGive says why the account a machine's daemon runs as cannot give a file
// to user:group ("" = it can).
func (b *fakeBox) mayGive(owner string) string {
	u, g, _ := strings.Cut(owner, ":")
	switch {
	case b.account == "" || b.account == "root":
		return ""
	case u != b.account:
		return "it belongs to " + u
	case g != b.account && !slices.Contains(b.groups, g):
		return "its group is " + g
	}
	return ""
}

// snapshot is everything a change could have touched, as text: two equal
// snapshots are a machine left byte-identical.
func (b *fakeBox) snapshot() string {
	var out []string
	for p, d := range b.files {
		out = append(out, fmt.Sprintf("file %s mode=%o owner=%s %x", p, b.modes[p], b.owner(p), d))
	}
	for p, to := range b.links {
		out = append(out, "link "+p+" -> "+to)
	}
	for k, v := range b.kv {
		out = append(out, "kv "+k+"="+v)
	}
	keys := append([]string(nil), b.keys...)
	sort.Strings(keys)
	out = append(out, "keys "+strings.Join(keys, "|"))
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// fakeCmd is a command a test answers itself: its exit code and its lines. A
// line that starts with "2>" goes to stderr.
type fakeCmd func(b *fakeBox, stdin string) (int, []string)

// fakeEnsure is the ensureIO of the tests.
type fakeEnsure struct {
	mu    sync.Mutex
	boxes map[string]*fakeBox
	log   []string // "<machine> <step>", in order
	// cmdlines is every command line sent, "<machine> <step>: <text>".
	cmdlines []string
	// cmds answers a command exactly, before the interpreter.
	cmds map[string]fakeCmd
	// before, when set, is called as a step reaches a machine, before it
	// does anything (with no lock held).
	before func(machine, step string)
}

func withFakeEnsure(t *testing.T, machines ...string) *fakeEnsure {
	t.Helper()
	f := &fakeEnsure{boxes: map[string]*fakeBox{}, cmds: map[string]fakeCmd{}}
	for _, m := range machines {
		f.boxes[m] = newBox()
	}
	saved := ensureIOFn
	t.Cleanup(func() { ensureIOFn = saved })
	ensureIOFn = func() ensureIO { return f }
	return f
}

func (f *fakeEnsure) box(m *ensureMachine) *fakeBox {
	b := f.boxes[m.Path]
	if b == nil {
		panic("no fake box for " + m.Path)
	}
	return b
}

// steps is the steps run on a machine, in order.
func (f *fakeEnsure) steps(machine string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, l := range f.log {
		if m, s, _ := strings.Cut(l, " "); m == machine {
			out = append(out, s)
		}
	}
	return out
}

// touched is the machines any step ran on.
func (f *fakeEnsure) touched() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, l := range f.log {
		m, _, _ := strings.Cut(l, " ")
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// settle lets the commands that outlived their deadline on a machine finish.
func (f *fakeEnsure) settle(machine string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.boxes[machine]
	for _, fn := range b.late {
		fn()
	}
	b.late = nil
}

// enter logs a step and calls the test's hook.
func (f *fakeEnsure) enter(m *ensureMachine, step string) {
	f.mu.Lock()
	f.log = append(f.log, m.Path+" "+step)
	hook := f.before
	f.mu.Unlock()
	if hook != nil {
		hook(m.Path, step)
	}
}

// noNewline at the end of a fake command's last line: the output ends there,
// with no newline after it.
const noNewline = `\c`

// capture is the whole stdout, through the checks of the real one. The
// transport carries lines: whether the last one ended in a newline is lost
// on the way.
func (f *fakeEnsure) capture(m *ensureMachine, step, cmd string, deadline time.Duration) ([]byte, stepResult) {
	r := f.exec(m, step, cmd, cmd, "")
	text := ""
	for _, l := range r.Stdout {
		text += l + "\n"
	}
	text = strings.TrimSuffix(text, noNewline+"\n") + captureMark // what captureCommand prints
	r.Stdout = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	r.StdoutLines = len(r.Stdout)
	return captureOf(r, time.Now())
}

func (f *fakeEnsure) run(m *ensureMachine, step, cmd string, stdin []byte, deadline time.Duration) stepResult {
	sent := cmd
	if m.guest != "" {
		sent = guestStdinCommand(cmd, stdin) // its command line carries the stdin
		if len(shellQuote(sent)) > 128<<10 {
			return stepResult{Error: "guest-exec: argument list too long"}
		}
	}
	r := f.exec(m, step, sent, cmd, string(stdin))
	pol := ensureRunPolicy
	off, n := pol.stdoutWindow(len(r.Stdout))
	r.Stdout = r.Stdout[off : off+n]
	r.StdoutTruncated = r.StdoutLines - n
	if len(r.Stderr) > pol.limit() {
		r.Stderr = nil
	}
	return stepOf(r, time.Now())
}

// exec runs a command and returns its row with every line of both streams.
func (f *fakeEnsure) exec(m *ensureMachine, step, sent, cmd, stdin string) eachResult {
	f.enter(m, step)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmdlines = append(f.cmdlines, m.Path+" "+step+": "+sent)
	b := f.box(m)
	word := strings.Fields(step)[0]
	r := eachResult{Target: m.Path}
	if b.dead[step] {
		rc := -1
		r.RC, r.Error = &rc, "the session shell exited while this command was waiting behind another one; the command did not run"
		r.notRunning = protocol.SaysNeverRan(r.Error) // as the real run reads it
		return r
	}
	if b.cut[step] {
		rc := -1
		b.late = append(b.late, func() { f.eval(b, cmd, stdin) })
		r.RC, r.Error = &rc, "the session was ended while the command was running; output captured up to then is in the record"
		return r
	}
	if b.hang[word] {
		r.TimedOut = true
		if m.guest != "" {
			b.late = append(b.late, func() { f.eval(b, cmd, stdin) })
			r.ErrorCode = protocol.ErrGuestDeadline
			r.Error = "guest-exec: command did not finish within its deadline; it may still be running in the guest"
			return r
		}
		rc := 143
		r.RC, r.Error = &rc, "hard timeout: command exceeded its deadline and was stopped"
		return r
	}
	rc, out := 1, []string{word + ": failed by the test"}
	if !b.fail[word] {
		rc, out = f.eval(b, cmd, stdin)
	}
	r.RC = &rc
	for _, l := range out {
		if e, isErr := strings.CutPrefix(l, "2>"); isErr {
			r.Stderr = append(r.Stderr, e)
		} else {
			r.Stdout = append(r.Stdout, l)
		}
	}
	r.StdoutLines, r.StderrLines = len(r.Stdout), len(r.Stderr)
	return r
}

// eval does what a command's text says to a machine.
func (f *fakeEnsure) eval(b *fakeBox, cmd, stdin string) (int, []string) {
	if h := f.cmds[cmd]; h != nil {
		return h(b, stdin)
	}
	if strings.HasPrefix(cmd, "u=$(id -u ") {
		return b.ids(cmd)
	}
	rc, out := 0, []string(nil)
	for _, part := range strings.Split(cmd, " && ") {
		if h := f.cmds[part]; h != nil {
			rc, out = h(b, stdin)
		} else {
			rc, out = interpret(b, part, stdin)
		}
		if rc != 0 {
			break
		}
	}
	return rc, out
}

// interpret runs the commands these tests write:
//
//	kv-is K V · kv-set K V · kv-get K · kv-restore K (from stdin) ·
//	test -f 'P' · rm -f -- 'P'… · an ownerCommand · true · false · cannot <why>
func interpret(b *fakeBox, cmd, stdin string) (int, []string) {
	f := strings.Fields(cmd)
	switch {
	case len(f) == 0:
		return 0, nil
	case f[0] == "true":
		return 0, nil
	case f[0] == "false":
		return 1, nil
	case f[0] == "cannot":
		return specCannotApplyRC, []string{strings.Join(f[1:], " ")}
	case f[0] == "kv-is" && len(f) == 3:
		if b.kv[f[1]] == f[2] {
			return 0, nil
		}
		return 1, []string{f[1] + " is " + b.kv[f[1]]}
	case f[0] == "kv-set" && len(f) == 3:
		b.kv[f[1]] = f[2]
		return 0, nil
	case f[0] == "kv-get" && len(f) == 2:
		return 0, []string{b.kv[f[1]]}
	case f[0] == "kv-restore" && len(f) == 2:
		v := strings.TrimSuffix(stdin, "\n")
		if v == "" {
			delete(b.kv, f[1])
		} else {
			b.kv[f[1]] = v
		}
		return 0, nil
	case f[0] == "test" && len(f) == 3 && f[1] == "-f":
		if _, ok := b.files[unquoteShell(f[2])]; ok {
			return 0, nil
		}
		return 1, nil
	case f[0] == "rm" && len(f) >= 3:
		for _, p := range f[3:] {
			b.drop(unquoteShell(p))
		}
		return 0, nil
	}
	return 127, []string{"2>sh: " + f[0] + ": not found"}
}

// ids answers an ownerCommand (what a real shell makes of its text is
// TestTheOwnerIsReadAsIds): every name of fakeNames is a user and a group.
func (b *fakeBox) ids(cmd string) (int, []string) {
	me := firstNonEmpty(b.account, "root")
	for _, u := range append([]string{"nobody"}, fakeNames...) {
		for _, g := range append([]string{""}, fakeNames...) {
			if cmd != ownerCommand(strings.TrimSuffix(u+":"+g, ":")) {
				continue
			}
			if u == "nobody" {
				return specCannotApplyRC, []string{"there is no user nobody"}
			}
			l := fmt.Sprintf("ids %d %d %d %d", fakeID(u), fakeID(firstNonEmpty(g, me)), fakeID(me), fakeID(me))
			for _, x := range b.groups {
				l += fmt.Sprintf(" %d", fakeID(x))
			}
			return 0, []string{l}
		}
	}
	panic("an owner this fake does not have: " + cmd)
}

// drop removes whatever is at a path.
func (b *fakeBox) drop(p string) {
	delete(b.files, p)
	delete(b.modes, p)
	delete(b.owners, p)
	delete(b.links, p)
}

// unquoteShell undoes protocol.ShellQuote.
func unquoteShell(q string) string {
	q = strings.TrimPrefix(strings.TrimSuffix(q, "'"), "'")
	return strings.ReplaceAll(q, `'\''`, "'")
}

// follow is where a path leads: a read goes through a symlink.
func (b *fakeBox) follow(p string) string {
	for i := 0; i < 8 && b.links[p] != ""; i++ {
		p = b.links[p]
	}
	return p
}

func (f *fakeEnsure) read(m *ensureMachine, path string, deadline time.Duration) (fileRead, error) {
	f.enter(m, "read "+path)
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.box(m)
	if err := b.readErrs[path]; err != nil {
		return fileRead{}, err
	}
	fr := fileRead{}
	if b.noLook {
		path, fr.Unseen = b.follow(path), notLookedAt
	} else if to := b.links[path]; to != "" {
		return fileRead{Link: to}, nil
	}
	d, ok := b.files[path]
	if !ok {
		fr.Absent = true
		return fr, nil
	}
	fr.Data = append([]byte(nil), d...)
	if !b.noLook {
		u, g, _ := strings.Cut(b.owner(path), ":")
		fr.Attrs = &protocol.FileAttrs{UID: fakeID(u), GID: fakeID(g), Mode: b.modes[path], Owner: u + ":" + g}
		fr.NoKeep = b.mayGive(b.owner(path))
	}
	return fr, nil
}

// fakeID is a name's uid or gid; fakeName is the reverse.
func fakeID(name string) uint32 {
	if i := slices.Index(fakeNames, name); i >= 0 {
		return uint32(i)
	}
	panic("no id for " + name)
}

var fakeNames = []string{"root", "app", "web", "ops", "adm"}

// write is the daemon's: a new file with the owner, group and mode asked
// for, or the writer's own and mode, renamed over the path.
func (f *fakeEnsure) write(m *ensureMachine, path string, data []byte, mode uint32, keep *protocol.FileAttrs, deadline time.Duration) error {
	f.enter(m, "write "+path)
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.box(m)
	if why := firstNonEmpty(b.writeErrs[path], b.writeErr); why != "" {
		return errors.New(why)
	}
	if b.links[path] != "" {
		return errors.New(path + " is a symlink: it is not replaced")
	}
	owner := ""
	if keep != nil && !b.losesOwner {
		owner, mode = fakeNames[keep.UID]+":"+fakeNames[keep.GID], keep.Mode
		if why := b.mayGive(owner); why != "" {
			return errors.New("the file's owner and mode cannot be kept: " + why)
		}
	}
	land := func() {
		b.drop(path)
		b.files[path], b.modes[path] = append([]byte{}, data...), mode
		if owner != "" {
			b.owners[path] = owner
		}
	}
	if b.hang["write"] {
		// The answer is lost; the bytes land later.
		b.late = append(b.late, land)
		return sentErr(errors.New("read unix: i/o timeout"), true)
	}
	land()
	return nil
}

func (f *fakeEnsure) sshKeys(m *ensureMachine, action, user string, keys []string, deadline time.Duration) ([]string, error) {
	b := f.box(m)
	if !b.native || m.guest == "" {
		return nil, errSSHNative
	}
	f.enter(m, "agent-ssh "+action)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch action {
	case "add":
		for _, k := range keys {
			if !containsString(b.keys, k) {
				b.keys = append(b.keys, k)
			}
		}
	case "remove":
		var kept []string
		for _, k := range b.keys {
			if !containsString(keys, k) {
				kept = append(kept, k)
			}
		}
		b.keys = kept
	}
	return append([]string(nil), b.keys...), nil
}

// ensureFleet is a hypervisor of five guests for ensure: app-1..app-3
// read and runnable, db-1 runnable without the package the syslog spec is
// for, web-9 shut off. The hypervisor itself is a machine too (hv1).
func ensureFleet(t *testing.T) (*fakeFleet, *fakeEnsure) {
	t.Helper()
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	inv := func(name string, rsyslog bool) *protocol.InventoryInfo {
		i := guestInv(name, 22)
		st := "absent"
		ver := ""
		if rsyslog {
			st, ver = "installed", "8.2302.0-1"
		}
		i.Packages = []protocol.PackageInfo{{Name: "rsyslog", Version: ver, Manager: "dpkg", Status: st}}
		return i
	}
	fl := newFakeFleet(t, &fakeHost{name: "hv1", guests: []fakeGuest{
		{name: "app-1", inv: inv("app-1", true)},
		{name: "app-2", inv: inv("app-2", true)},
		{name: "app-3", inv: inv("app-3", true)},
		{name: "db-1", inv: inv("db-1", false)},
		{name: "web-9", state: "shut off"},
	}})
	fe := withFakeEnsure(t, "hv1", "hv1/app-1", "hv1/app-2", "hv1/app-3", "hv1/db-1", "hv1/web-9")
	return fl, fe
}

// sameBytes compares two snapshots and says how they differ.
func sameBytes(a, b string) (bool, string) {
	if a == b {
		return true, ""
	}
	return false, fmt.Sprintf("before:\n%s\nafter:\n%s", a, b)
}
