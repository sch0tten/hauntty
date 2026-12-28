package daemon

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A hypervisor and a guest agent for tests.
//
// fakeHypervisor answers the libvirt calls of the hypervisor interface;
// each of its guests may have a fakeAgent, which speaks the qemu-guest-agent
// protocol: the same JSON commands, the same replies, and the limits of the
// real one enforced instead of assumed. It is a model, not an agent: what it
// shows is that hauntty's side of the conversation is well formed and stays
// inside those limits. Where each modelled behaviour comes from:
//
// From the QEMU guest agent's documented protocol (qga/qapi-schema.json):
//
//   - guest-ping and guest-info, with supported_commands[].enabled as the
//     per-command gate; a command the image disables answers an error;
//   - guest-file-open (mode as for fopen, default "r") returning an integer
//     handle; guest-file-write taking buf-b64 and returning count;
//     guest-file-read taking count (default 4 KiB, refused above 48 MiB) and
//     returning count, buf-b64 and eof; guest-file-close;
//   - guest-exec returning a pid at once, guest-exec-status returning
//     exited, exitcode or signal, base64 out-data and err-data, and
//     out-truncated / err-truncated when the capture limit was reached;
//   - guest-network-get-interfaces, guest-get-osinfo, guest-get-host-name.
//
// From the agent's POSIX implementation, which the schema does not spell
// out: eof is reported by the read that comes up short, so a file whose size
// is a multiple of the count needs one more read; a finished command's
// status can be collected once; a new file is created with mode 0666; the
// capture limit is 16 MiB per stream.
//
// From libvirt, which carries every command: a timeout in seconds when
// positive, and below 1 the three values that set no bound of the caller's
// own (-2 block, -1 libvirt's default, 0 no wait); the errors for a domain
// that is not running, has no agent channel, or whose agent is not
// connected; an agent's error reply turned into an error of the call; the
// 4 MiB ceiling on a string in a reply; the 10 MiB buffer libvirt reads an
// agent's reply into, past which it drops the domain's agent channel and
// refuses every later agent call to it ("not available due to an error")
// until the channel reconnects. The fake fails the test when a reply breaks
// the channel, and keeps it broken for the rest of the test.
//
// From this project's own measurements, not from any documentation:
//
//   - a guest-file-write carrying more than 128 KiB of data leaves the
//     agent unresponsive until it is restarted inside the guest (256 KiB
//     was the size that did it; 128 KiB was accepted). The fake wedges for
//     good above 128 KiB and remembers which call did it;
//   - libvirt refuses a command whose JSON holds a byte outside ASCII.
//
// The fake fails the test, whatever the test was looking at, when a call
// arrives without a bounded deadline, wedges the agent, or brings back a
// reply that breaks libvirt's channel: those are the safety rules of the
// transport (guest.go, guest_reply.go).

const (
	fakeWedgeAbove      = 128 << 10 // bytes of data in one guest-file-write
	fakeReadCountMax    = 48 << 20  // guest-file-read count
	fakeReadCountUnset  = 4 << 10
	fakeExecCapture     = 16 << 20 // per stream
	fakeLibvirtString   = 4 << 20  // one string in a libvirt reply
	fakeAgentBuffer     = 10 << 20 // libvirt's buffer for one agent reply
	fakeAgentVersion    = "8.2.2"
	errAgentUnavailable = "Guest agent is not responding: Guest agent not available for now"
)

// fakeUUIDs numbers the fake guests of the whole test binary.
var fakeUUIDs atomic.Uint32

// fakeHypervisor is a libvirt daemon with the guests a test gave it.
type fakeHypervisor struct {
	t  testing.TB
	mu sync.Mutex

	guests      []*fakeGuest
	listErr     error
	connections int // virtConns handed out
	closed      int // Disconnect calls
}

func newFakeHypervisor(t testing.TB) *fakeHypervisor {
	return &fakeHypervisor{t: t}
}

// conn is an open read-write connection to this hypervisor. Its siblings
// (virtConn.again) are further connections to the same one.
func (h *fakeHypervisor) conn() *virtConn {
	h.mu.Lock()
	h.connections++
	h.mu.Unlock()
	return &virtConn{l: h, sock: "fake-libvirt-sock", again: func() (*virtConn, error) { return h.conn(), nil }}
}

// fakeGuest is one domain.
type fakeGuest struct {
	dom     libvirt.Domain
	state   libvirt.DomainState
	vcpu    uint16
	memKiB  uint64
	xml     string
	leases  []string   // IPv4 addresses the DHCP server leased
	channel bool       // the domain has an agent channel
	agent   *fakeAgent // what answers on it
	// broken is why libvirt holds this domain's agent channel in its error
	// state: every agent call is refused until it reconnects.
	broken string
}

// addGuest defines a running domain with an agent that answers.
func (h *fakeHypervisor) addGuest(name string) *fakeGuest {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	n := len(h.guests) + 1
	g := &fakeGuest{
		dom:     libvirt.Domain{Name: name, ID: int32(n)},
		state:   libvirt.DomainRunning,
		vcpu:    2,
		memKiB:  2 << 20,
		xml:     "<domain type='kvm'><name>" + name + "</name></domain>",
		channel: true,
	}
	// Unique across every hypervisor of the test binary: the daemon keeps
	// per-guest memory by UUID (guest_reply.go), and parallel tests must not
	// share a guest.
	g.dom.UUID[0], g.dom.UUID[15] = 0xfa, byte(n)
	binary.BigEndian.PutUint32(g.dom.UUID[1:5], fakeUUIDs.Add(1))
	g.agent = newFakeAgent(h.t, name)
	h.guests = append(h.guests, g)
	return g
}

func (h *fakeHypervisor) find(dom libvirt.Domain) (*fakeGuest, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.guests {
		if g.dom.UUID == dom.UUID {
			return g, nil
		}
	}
	return nil, libvirt.Error{Code: uint32(libvirt.ErrNoDomain), Message: "Domain not found: no domain with matching uuid"}
}

func (h *fakeHypervisor) ConnectListAllDomains(int32, libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listErr != nil {
		return nil, 0, h.listErr
	}
	doms := make([]libvirt.Domain, len(h.guests))
	for i, g := range h.guests {
		doms[i] = g.dom
	}
	return doms, uint32(len(doms)), nil
}

func (h *fakeHypervisor) DomainGetInfo(dom libvirt.Domain) (uint8, uint64, uint64, uint16, uint64, error) {
	g, err := h.find(dom)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	return uint8(g.state), g.memKiB, g.memKiB, g.vcpu, 0, nil
}

func (h *fakeHypervisor) DomainGetXMLDesc(dom libvirt.Domain, _ libvirt.DomainXMLFlags) (string, error) {
	g, err := h.find(dom)
	if err != nil {
		return "", err
	}
	return g.xml, nil
}

func (h *fakeHypervisor) DomainLookupByName(name string) (libvirt.Domain, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.guests {
		if g.dom.Name == name {
			return g.dom, nil
		}
	}
	return libvirt.Domain{}, libvirt.Error{Code: uint32(libvirt.ErrNoDomain), Message: "Domain not found: no domain with matching name '" + name + "'"}
}

func (h *fakeHypervisor) DomainLookupByUUID(u libvirt.UUID) (libvirt.Domain, error) {
	g, err := h.find(libvirt.Domain{UUID: u})
	if err != nil {
		return libvirt.Domain{}, err
	}
	return g.dom, nil
}

// DomainInterfaceAddresses answers for the lease source only. With the
// agent as its source libvirt waits on the agent with no timeout of the
// caller's, so a call that asks for it fails the test.
func (h *fakeHypervisor) DomainInterfaceAddresses(dom libvirt.Domain, source, _ uint32) ([]libvirt.DomainInterface, error) {
	g, err := h.find(dom)
	if err != nil {
		return nil, err
	}
	if source != 0 {
		h.t.Errorf("DomainInterfaceAddresses(%s) asked with source %d: only the lease source (0) may be asked of libvirt, the agent source waits without a deadline", dom.Name, source)
		return nil, libvirt.Error{Code: uint32(libvirt.ErrAgentUnresponsive), Message: errAgentUnavailable}
	}
	var addrs []libvirt.DomainIPAddr
	for _, ip := range g.leases {
		addrs = append(addrs, libvirt.DomainIPAddr{Type: 0, Addr: ip, Prefix: 24})
	}
	if len(addrs) == 0 {
		return nil, nil
	}
	return []libvirt.DomainInterface{{Name: "vnet0", Addrs: addrs}}, nil
}

func (h *fakeHypervisor) Disconnect() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed++
	return nil
}

// QEMUDomainAgentCommand carries one command to a guest's agent, as libvirt
// does: it refuses what libvirt refuses before the agent sees anything, turns
// the agent's error reply into an error, and will not return a reply larger
// than libvirt encodes.
func (h *fakeHypervisor) QEMUDomainAgentCommand(dom libvirt.Domain, cmd string, timeout int32, flags uint32) (libvirt.OptString, error) {
	g, err := h.find(dom)
	if err != nil {
		return nil, err
	}
	if flags != 0 {
		h.t.Errorf("agent command to %s with flags %d: libvirt accepts only 0", dom.Name, flags)
	}
	for i := 0; i < len(cmd); i++ {
		if cmd[i] >= 0x80 {
			return nil, libvirt.Error{Code: uint32(libvirt.ErrInternalError), Message: "internal error: failed to parse JSON: invalid utf-8 string"}
		}
	}
	var req struct {
		Execute   string          `json:"execute"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(cmd), &req); err != nil || req.Execute == "" {
		h.t.Errorf("agent command to %s is not a guest-agent command: %s (%v)", dom.Name, clip(cmd, 200), err)
		return nil, libvirt.Error{Code: uint32(libvirt.ErrInternalError), Message: "internal error: failed to parse JSON"}
	}
	switch {
	case g.state != libvirt.DomainRunning:
		return nil, libvirt.Error{Code: uint32(libvirt.ErrOperationInvalid), Message: "Requested operation is not valid: domain is not running"}
	case !g.channel:
		return nil, libvirt.Error{Code: uint32(libvirt.ErrArgumentUnsupported), Message: "argument unsupported: QEMU guest agent is not configured"}
	}
	h.mu.Lock()
	broken := g.broken
	h.mu.Unlock()
	if broken != "" {
		return nil, libvirt.Error{Code: uint32(libvirt.ErrAgentUnresponsive), Message: "Guest agent is not responding: QEMU guest agent is not available due to an error"}
	}
	reply, err := g.agent.call(req.Execute, req.Arguments, timeout)
	if err != nil {
		return nil, err
	}
	if len(reply) > fakeAgentBuffer {
		h.mu.Lock()
		g.broken = fmt.Sprintf("a %s reply of %d bytes, past libvirt's %d-byte agent buffer", req.Execute, len(reply), fakeAgentBuffer)
		h.mu.Unlock()
		h.t.Errorf("libvirt dropped the agent channel of %s: %s. On a real hypervisor every later agent call to this domain is refused until the guest reboots, its agent restarts, or libvirtd restarts", dom.Name, g.broken)
		return nil, libvirt.Error{Code: uint32(libvirt.ErrSystemError), Message: fmt.Sprintf("No complete agent response found in %d bytes: Numerical result out of range", fakeAgentBuffer)}
	}
	if len(reply) > fakeLibvirtString {
		return nil, libvirt.Error{Code: uint32(libvirt.ErrInternalError), Message: "Unable to encode message payload"}
	}
	return libvirt.OptString{reply}, nil
}

// fakeCall is one command as the agent received it.
type fakeCall struct {
	name    string
	args    json.RawMessage
	timeout int32
}

// fakeAgent is the qemu-guest-agent of one guest. The guest's filesystem is
// a directory of the test: a path in the guest is that path under root, for
// the file commands and for every script (see inGuest). A script is run by
// this machine's /bin/sh with a PATH of the guest's own bin directory and
// the system's, so `hostname` and `uname -m` answer what the test set.
type fakeAgent struct {
	t        testing.TB
	root     string
	hostname string

	mu          sync.Mutex
	connected   bool
	disabled    map[string]bool
	hang        map[string]bool   // commands that never answer
	replies     map[string]string // a canned reply for a command, verbatim
	script      func(script string) (stdout, stderr string, rc int, handled bool)
	captureCap  int
	corrupt     bool // a written byte arrives changed
	noGzip      bool // the guest has no gzip on its PATH
	mangleReply bool // a byte of a compressed stdout arrives changed
	// lastStatusBytes is the base64 output the last finished command's
	// status reply carried.
	lastStatusBytes int
	wedged          string // why every later call goes unanswered
	calls           []fakeCall
	waitedS         int64 // seconds callers spent waiting for an answer that never came
	unbounded       []string
	largestData     int // the most data one guest-file-write carried
	largestRead     int // the largest count one guest-file-read asked for
	handles         map[int]*os.File
	nextHandle      int
	procs           map[int]*fakeProc
	nextPID         int
}

// fakeProc is a command started by guest-exec.
type fakeProc struct {
	done     chan struct{}
	cmd      *exec.Cmd
	out, err bytes.Buffer
	exitCode int
	signal   int
}

// The guest's directories that exist in the test's directory. A script or a
// file command that names a path under one of them is working in the guest.
var fakeGuestDirs = []string{"/tmp", "/srv", "/opt", "/usr/local", "/root", "/home"}

func newFakeAgent(t testing.TB, hostname string) *fakeAgent {
	t.Helper()
	// The directory by its real name: `pwd -P` in a script prints that one,
	// and fromGuest has to recognise it.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range append([]string{"/bin", "/usr/local/bin", "/home/ops"}, fakeGuestDirs...) {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, "tmp"), 0o1777); err != nil {
		t.Fatal(err)
	}
	a := &fakeAgent{
		t: t, root: root, hostname: hostname, connected: true,
		disabled: map[string]bool{}, hang: map[string]bool{}, replies: map[string]string{},
		captureCap: fakeExecCapture,
		handles:    map[int]*os.File{}, nextHandle: 1000,
		procs: map[int]*fakeProc{}, nextPID: 4000,
	}
	a.setTool("hostname", "echo "+shellQuote(hostname))
	t.Cleanup(a.shutdown)
	return a
}

// setTool puts a program of the guest's own first on its PATH.
func (a *fakeAgent) setTool(name, shBody string) {
	a.t.Helper()
	if err := os.WriteFile(filepath.Join(a.root, "bin", name), []byte("#!/bin/sh\n"+shBody+"\n"), 0o755); err != nil {
		a.t.Fatal(err)
	}
}

// setArch makes the guest's `uname -m` answer machine.
func (a *fakeAgent) setArch(machine string) {
	a.setTool("uname", `if [ "$1" = -m ]; then echo `+shellQuote(machine)+`; else exec /usr/bin/uname "$@"; fi`)
}

// stopAnswering makes the agent unresponsive from now on, as a wedged one
// is: every command goes unanswered until its timeout.
func (a *fakeAgent) stopAnswering() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.wedged = "the test stopped it"
}

// disable marks commands as blocked by the guest image.
func (a *fakeAgent) disable(names ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, n := range names {
		a.disabled[n] = true
	}
}

// The commands a RHEL-family image blocks by default.
var fakeRHELBlocked = []string{"guest-exec", "guest-exec-status", "guest-file-open", "guest-file-close", "guest-file-read", "guest-file-write", "guest-file-seek", "guest-file-flush"}

// hostPath is where a guest path is on this machine.
func (a *fakeAgent) hostPath(guestPath string) string {
	return filepath.Join(a.root, guestPath)
}

// knownGuestPath says whether a guest path is inside the guest's filesystem
// as the fake has it.
func knownGuestPath(p string) bool {
	for _, d := range fakeGuestDirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// inGuest rewrites a script so that every path it names under one of the
// guest's directories is that path under root. A path is recognised where a
// shell word can begin: at the start, or after a blank, a quote or one of
// the characters that end a word.
func (a *fakeAgent) inGuest(script string) string {
	var b strings.Builder
	for i := 0; i < len(script); {
		if script[i] == '/' && (i == 0 || strings.IndexByte(" \t\n'\"=<>(;:|&", script[i-1]) >= 0) && !strings.HasPrefix(script[i:], a.root) {
			matched := ""
			for _, d := range fakeGuestDirs {
				rest, ok := strings.CutPrefix(script[i:], d)
				if ok && (rest == "" || strings.IndexByte("/ \t\n'\";)|&", rest[0]) >= 0) && len(d) > len(matched) {
					matched = d
				}
			}
			if matched != "" {
				b.WriteString(a.root + matched)
				i += len(matched)
				continue
			}
		}
		b.WriteByte(script[i])
		i++
	}
	return b.String()
}

// writesOutside finds, in a script already rewritten by inGuest, a path that
// a writing command or a redirection names outside the guest's directory:
// that script would write on the machine running the test.
var writeTarget = regexp.MustCompile(`(?:\bmktemp|\brm -f|\bmv -f|\bchmod [0-7]+|>>?)\s*['"]?(/[^\s'";)]*)`)

func (a *fakeAgent) writesOutside(script string) string {
	for _, m := range writeTarget.FindAllStringSubmatch(script, -1) {
		if p := m[1]; !strings.HasPrefix(p, a.root+"/") && !strings.HasPrefix(p, "/dev/") {
			return p
		}
	}
	return ""
}

// fromGuest is the reverse of inGuest, for what a script printed: hauntty
// only ever sees the guest's own paths.
func (a *fakeAgent) fromGuest(out []byte) []byte {
	return bytes.ReplaceAll(out, []byte(a.root), nil)
}

func (a *fakeAgent) shutdown() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, f := range a.handles {
		f.Close()
	}
	for _, p := range a.procs {
		if p.cmd != nil && p.cmd.Process != nil {
			osguard.SignalGroup(p.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}

// names lists the commands received, in order.
func (a *fakeAgent) names() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.calls))
	for i, c := range a.calls {
		out[i] = c.name
	}
	return out
}

// count is how many times a command was received.
func (a *fakeAgent) count(name string) int {
	n := 0
	for _, c := range a.names() {
		if c == name {
			n++
		}
	}
	return n
}

func agentError(cmd, desc string) error {
	return libvirt.Error{Code: uint32(libvirt.ErrInternalError),
		Message: "internal error: unable to execute QEMU agent command '" + cmd + "': " + desc}
}

func agentReply(v any) (string, error) {
	b, err := json.Marshal(map[string]any{"return": v})
	return string(b), err
}

// call is one command arriving at the agent with the timeout libvirt was
// given for it.
func (a *fakeAgent) call(name string, args json.RawMessage, timeout int32) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, fakeCall{name: name, args: args, timeout: timeout})
	if timeout <= 0 {
		// Reported and still answered: the test fails on the rule, and goes
		// on to show what else the operation did.
		a.unbounded = append(a.unbounded, name)
		a.t.Errorf("%s arrived with libvirt timeout %d: only a positive number of seconds is a deadline of the caller's own (-2 blocks for ever, -1 is libvirt's default, which blocks, 0 does not wait)", name, timeout)
	}
	unanswered := func() (string, error) {
		if timeout > 0 {
			a.waitedS += int64(timeout)
		}
		return "", libvirt.Error{Code: uint32(libvirt.ErrAgentUnresponsive), Message: errAgentUnavailable}
	}
	switch {
	case !a.connected:
		return "", libvirt.Error{Code: uint32(libvirt.ErrAgentUnresponsive), Message: "Guest agent is not responding: QEMU guest agent is not connected"}
	case a.wedged != "", a.hang[name]:
		return unanswered()
	}
	if canned, ok := a.replies[name]; ok {
		return canned, nil
	}
	if a.disabled[name] {
		return "", agentError(name, "Command "+name+" has been disabled")
	}
	h, ok := fakeCommands[name]
	if !ok {
		return "", agentError(name, "The command "+name+" has not been found")
	}
	v, err := h(a, args)
	if err != nil {
		if a.wedged != "" {
			return unanswered()
		}
		return "", agentError(name, err.Error())
	}
	return agentReply(v)
}

var fakeCommands map[string]func(a *fakeAgent, args json.RawMessage) (any, error)

func init() {
	fakeCommands = map[string]func(a *fakeAgent, args json.RawMessage) (any, error){
		"guest-ping":                   func(*fakeAgent, json.RawMessage) (any, error) { return struct{}{}, nil },
		"guest-info":                   (*fakeAgent).info,
		"guest-file-open":              (*fakeAgent).fileOpen,
		"guest-file-write":             (*fakeAgent).fileWrite,
		"guest-file-read":              (*fakeAgent).fileRead,
		"guest-file-close":             (*fakeAgent).fileClose,
		"guest-exec":                   (*fakeAgent).exec,
		"guest-exec-status":            (*fakeAgent).execStatus,
		"guest-network-get-interfaces": (*fakeAgent).interfaces,
		"guest-get-osinfo": func(*fakeAgent, json.RawMessage) (any, error) {
			return map[string]any{"id": "debian", "version-id": "12", "pretty-name": "Debian GNU/Linux 12 (bookworm)",
				"kernel-release": "6.1.0-18-amd64", "machine": "x86_64"}, nil
		},
		"guest-get-host-name": func(a *fakeAgent, _ json.RawMessage) (any, error) {
			return map[string]any{"host-name": a.hostname}, nil
		},
		"guest-ssh-get-authorized-keys":    (*fakeAgent).sshGet,
		"guest-ssh-add-authorized-keys":    (*fakeAgent).sshAdd,
		"guest-ssh-remove-authorized-keys": (*fakeAgent).sshRemove,
		// Known to the agent and never called by hauntty; listed so that
		// guest-info describes a whole agent.
		"guest-file-seek":  func(*fakeAgent, json.RawMessage) (any, error) { return nil, errors.New("not modelled") },
		"guest-file-flush": func(*fakeAgent, json.RawMessage) (any, error) { return nil, errors.New("not modelled") },
	}
}

// The agent's ssh calls, as qga/commands-posix-ssh.c and
// qga/commands-common-ssh.c do them (read in QEMU's master and v5.2.0):
//
//   - the user's home is the one of its passwd entry (here: /root, or
//     /home/<user> for the users the guest has); an unknown user is refused
//     with the errno text GLib gives the lookup, which can be "Success" or
//     "No such file or directory";
//   - get reads the whole file and fails when it cannot, a missing file
//     included, with GLib's text of the open error; blank lines and
//     comments are left out, lines are stripped, and the list is in the
//     reverse order of the file;
//   - add ignores a file it cannot read, creates ~/.ssh (0700, not its
//     parents) when it is missing, and adds a key only when no line equals
//     it; remove does nothing when the file is missing;
//   - both write the lines joined with newlines, comments and blank lines
//     kept, no newline added at the end, to a new file of mode 0600.
var fakeGuestUsers = map[string]string{"root": "/root", "ops": "/home/ops"}

func (a *fakeAgent) sshArgs(args json.RawMessage, needKeys bool) (string, []string, error) {
	var in struct {
		User *string  `json:"username"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.User == nil {
		return "", nil, errors.New("Parameter 'username' is missing")
	}
	home, ok := fakeGuestUsers[*in.User]
	if !ok {
		return "", nil, fmt.Errorf("failed to lookup user '%s': No such file or directory", *in.User)
	}
	if needKeys && in.Keys == nil {
		return "", nil, errors.New("Parameter 'keys' is missing")
	}
	for _, k := range in.Keys {
		if strings.HasPrefix(k, "#") || strings.Contains(k, "\n") {
			return "", nil, fmt.Errorf("invalid OpenSSH public key: '%s'", k)
		}
	}
	return a.hostPath(home), in.Keys, nil
}

// sshLines is read_authkeys: every line of the file as it is, and none for
// an empty file.
func (a *fakeAgent) sshLines(home string) ([]string, error) {
	p := filepath.Join(home, ".ssh", "authorized_keys")
	raw, err := os.ReadFile(p)
	if err != nil {
		reason := err.Error()
		switch {
		case errors.Is(err, os.ErrNotExist):
			reason = "No such file or directory"
		case errors.Is(err, os.ErrPermission):
			reason = "Permission denied"
		}
		guest := strings.TrimPrefix(p, a.root)
		return nil, fmt.Errorf("failed to read '%s': Failed to open file “%s”: %s", guest, guest, reason)
	}
	if len(raw) == 0 {
		return []string{}, nil
	}
	return strings.Split(string(raw), "\n"), nil
}

func (a *fakeAgent) sshWrite(home string, lines []string) error {
	p := filepath.Join(home, ".ssh", "authorized_keys")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		return fmt.Errorf("failed to write to '%s': %w", strings.TrimPrefix(p, a.root), err)
	}
	return os.Chmod(p, 0o600)
}

func (a *fakeAgent) sshGet(args json.RawMessage) (any, error) {
	home, _, err := a.sshArgs(args, false)
	if err != nil {
		return nil, err
	}
	lines, err := a.sshLines(home)
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			keys = append(keys, l)
		}
	}
	slices.Reverse(keys)
	return map[string]any{"keys": keys}, nil
}

func (a *fakeAgent) sshAdd(args json.RawMessage) (any, error) {
	home, keys, err := a.sshArgs(args, true)
	if err != nil {
		return nil, err
	}
	have, err := a.sshLines(home)
	if err != nil {
		have = nil
		if dir := filepath.Join(home, ".ssh"); os.Mkdir(dir, 0o700) != nil {
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				return nil, fmt.Errorf("failed to create directory '%s'", strings.TrimPrefix(dir, a.root))
			}
		}
	}
	for _, k := range keys {
		if !slices.Contains(have, k) {
			have = append(have, k)
		}
	}
	return struct{}{}, a.sshWrite(home, have)
}

func (a *fakeAgent) sshRemove(args json.RawMessage) (any, error) {
	home, keys, err := a.sshArgs(args, true)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(home, ".ssh", "authorized_keys")); err != nil {
		return struct{}{}, nil
	}
	lines, err := a.sshLines(home)
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, k := range lines {
		if !slices.Contains(keys, k) {
			kept = append(kept, k)
		}
	}
	return struct{}{}, a.sshWrite(home, kept)
}

func (a *fakeAgent) info(json.RawMessage) (any, error) {
	type command struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
		Success bool   `json:"success-response"`
	}
	var cmds []command
	for name := range fakeCommands {
		cmds = append(cmds, command{Name: name, Enabled: !a.disabled[name], Success: true})
	}
	sort.Slice(cmds, func(i, j int) bool { return cmds[i].Name < cmds[j].Name })
	return map[string]any{"version": fakeAgentVersion, "supported_commands": cmds}, nil
}

func (a *fakeAgent) interfaces(json.RawMessage) (any, error) {
	type addr struct {
		Type   string `json:"ip-address-type"`
		Addr   string `json:"ip-address"`
		Prefix int    `json:"prefix"`
	}
	type iface struct {
		Name  string `json:"name"`
		Addrs []addr `json:"ip-addresses"`
	}
	return []iface{
		{Name: "lo", Addrs: []addr{{"ipv4", "127.0.0.1", 8}, {"ipv6", "::1", 128}}},
		{Name: "eth0", Addrs: []addr{{"ipv4", "192.0.2.77", 24}}},
	}, nil
}

func (a *fakeAgent) fileOpen(args json.RawMessage) (any, error) {
	var in struct {
		Path string  `json:"path"`
		Mode *string `json:"mode"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Path == "" {
		return nil, errors.New("Parameter 'path' is missing")
	}
	mode := "r"
	if in.Mode != nil {
		mode = *in.Mode
	}
	if !knownGuestPath(in.Path) {
		a.t.Errorf("guest-file-open %q: the fake guest has only %v", in.Path, fakeGuestDirs)
		return nil, fmt.Errorf("failed to open file '%s' (mode: '%s'): No such file or directory", in.Path, mode)
	}
	var flag int
	switch strings.ReplaceAll(mode, "b", "") {
	case "r":
		flag = os.O_RDONLY
	case "w":
		flag = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	case "a":
		flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	case "r+":
		flag = os.O_RDWR
	case "w+":
		flag = os.O_RDWR | os.O_CREATE | os.O_TRUNC
	default:
		return nil, fmt.Errorf("Invalid file open mode '%s'", mode)
	}
	host := a.hostPath(in.Path)
	_, statErr := os.Lstat(host)
	// As fopen does: a symlink is followed, and an existing file keeps its mode.
	f, err := os.OpenFile(host, flag, 0o666)
	if err != nil {
		var pe *os.PathError
		reason := err.Error()
		if errors.As(err, &pe) {
			reason = pe.Err.Error()
		}
		return nil, fmt.Errorf("failed to open file '%s' (mode: '%s'): %s", in.Path, mode, reason)
	}
	if statErr != nil {
		f.Chmod(0o666)
	}
	a.nextHandle++
	a.handles[a.nextHandle] = f
	return a.nextHandle, nil
}

func (a *fakeAgent) handle(args json.RawMessage) (*os.File, int, error) {
	var in struct {
		Handle *int `json:"handle"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Handle == nil {
		return nil, 0, errors.New("Parameter 'handle' is missing")
	}
	f, ok := a.handles[*in.Handle]
	if !ok {
		return nil, 0, fmt.Errorf("handle '%d' has not been found", *in.Handle)
	}
	return f, *in.Handle, nil
}

func (a *fakeAgent) fileWrite(args json.RawMessage) (any, error) {
	f, _, err := a.handle(args)
	if err != nil {
		return nil, err
	}
	var in struct {
		Buf   *string `json:"buf-b64"`
		Count *int    `json:"count"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Buf == nil {
		return nil, errors.New("Parameter 'buf-b64' is missing")
	}
	data, err := base64.StdEncoding.DecodeString(*in.Buf)
	if err != nil {
		return nil, errors.New("Invalid parameter 'buf-b64'")
	}
	if len(data) > a.largestData {
		a.largestData = len(data)
	}
	if len(data) > fakeWedgeAbove {
		a.wedged = fmt.Sprintf("a guest-file-write carried %d bytes of data, above the %d the agent survives", len(data), fakeWedgeAbove)
		a.t.Errorf("the guest agent is wedged: %s. On a real guest every later command to this domain now times out until the agent is restarted from inside the guest", a.wedged)
		return nil, errors.New("wedged")
	}
	if in.Count != nil {
		if *in.Count < 0 || *in.Count > len(data) {
			return nil, fmt.Errorf("value '%d' is invalid for argument count", *in.Count)
		}
		data = data[:*in.Count]
	}
	if a.corrupt && len(data) > 0 {
		data = append([]byte(nil), data...)
		data[len(data)/2] ^= 0x01
	}
	n, err := f.Write(data)
	if err != nil {
		return nil, fmt.Errorf("failed to write to file: %w", err)
	}
	return map[string]any{"count": n, "eof": false}, nil
}

func (a *fakeAgent) fileRead(args json.RawMessage) (any, error) {
	f, _, err := a.handle(args)
	if err != nil {
		return nil, err
	}
	var in struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, errors.New("Invalid parameter 'count'")
	}
	count := fakeReadCountUnset
	if in.Count != nil {
		count = *in.Count
	}
	if count < 0 || count > fakeReadCountMax {
		return nil, fmt.Errorf("value '%d' is invalid for argument count", count)
	}
	if count > a.largestRead {
		a.largestRead = count
	}
	buf := make([]byte, count)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	return map[string]any{"count": n, "buf-b64": base64.StdEncoding.EncodeToString(buf[:n]), "eof": n < count}, nil
}

func (a *fakeAgent) fileClose(args json.RawMessage) (any, error) {
	f, h, err := a.handle(args)
	if err != nil {
		return nil, err
	}
	delete(a.handles, h)
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("failed to close handle: %w", err)
	}
	return struct{}{}, nil
}

// openHandles is how many guest-file handles were opened and not closed.
func (a *fakeAgent) openHandles() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.handles)
}

func (a *fakeAgent) exec(args json.RawMessage) (any, error) {
	var in struct {
		Path    string   `json:"path"`
		Arg     []string `json:"arg"`
		Capture bool     `json:"capture-output"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Path == "" {
		return nil, errors.New("Parameter 'path' is missing")
	}
	if in.Path != "/bin/sh" || len(in.Arg) != 2 || in.Arg[0] != "-c" {
		a.t.Errorf("guest-exec %s %q: the fake guest runs /bin/sh -c <script> only", in.Path, in.Arg)
		return nil, fmt.Errorf("Guest agent command failed, error was 'Failed to execute child process \"%s\" (No such file or directory)'", in.Path)
	}
	a.nextPID++
	p := &fakeProc{done: make(chan struct{})}
	a.procs[a.nextPID] = p
	script := in.Arg[1]
	if a.script != nil {
		// A test's hook answers for the command it knows; a command the
		// daemon wrapped for a compressed reply is unwrapped for it, and its
		// answer comes back as the wrapper would send it.
		inner, compress, wrapped := unwrapGuestReply(script)
		if out, errOut, rc, handled := a.script(inner); handled {
			if wrapped {
				out, errOut = a.wrapCanned(out, errOut, rc, compress)
			}
			p.out.WriteString(out)
			p.err.WriteString(errOut)
			p.exitCode = rc
			if rc != execNeverExits {
				close(p.done)
			}
			return map[string]any{"pid": a.nextPID}, nil
		}
	}
	mapped := a.inGuest(script)
	if p := a.writesOutside(mapped); p != "" {
		a.t.Errorf("a script writes to %s, which the fake guest does not have (it has %v): not run", p, fakeGuestDirs)
		delete(a.procs, a.nextPID)
		return nil, errors.New("Guest agent command failed")
	}
	p.cmd = exec.Command("/bin/sh", "-c", mapped)
	p.cmd.Dir = a.root
	path := filepath.Join(a.root, "bin") + ":/usr/bin:/bin:/usr/sbin:/sbin"
	if a.noGzip {
		path = filepath.Join(a.root, "bin") + ":" + a.systemWithoutGzip()
	}
	p.cmd.Env = []string{
		"PATH=" + path,
		"HOME=" + filepath.Join(a.root, "root"), "TMPDIR=" + filepath.Join(a.root, "tmp"), "LC_ALL=C",
	}
	// A session of its own, as qemu-ga's children have (no terminal). The
	// group shutdown signals is the session's, and while sh lives, a process
	// of the script whose parent has exited is still known as the test
	// run's by the session (osguard).
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if in.Capture {
		p.cmd.Stdout, p.cmd.Stderr = &p.out, &p.err
	}
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("Guest agent command failed, error was '%w'", err)
	}
	go func() {
		err := p.cmd.Wait()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.signal = int(ws.Signal())
			} else {
				p.exitCode = ee.ExitCode()
			}
		}
		close(p.done)
	}()
	return map[string]any{"pid": a.nextPID}, nil
}

// execNeverExits is the exit code a test's script hook returns for a command
// that is still running whenever its status is asked.
const execNeverExits = -999

func (a *fakeAgent) execStatus(args json.RawMessage) (any, error) {
	var in struct {
		PID *int `json:"pid"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.PID == nil {
		return nil, errors.New("Parameter 'pid' is missing")
	}
	p, ok := a.procs[*in.PID]
	if !ok {
		return nil, fmt.Errorf("PID %d does not exist", *in.PID)
	}
	select {
	case <-p.done:
	default:
		return map[string]any{"exited": false}, nil
	}
	delete(a.procs, *in.PID) // a finished command's status is collected once
	st := map[string]any{"exited": true}
	if p.signal != 0 {
		st["signal"] = p.signal
	} else {
		st["exitcode"] = p.exitCode
	}
	outData, errData := a.fromGuestReply(p.out.Bytes(), p.err.Bytes())
	for _, s := range []struct {
		key  string
		data []byte
	}{{"out", outData}, {"err", errData}} {
		data := s.data
		if len(data) == 0 {
			continue
		}
		if len(data) > a.captureCap {
			data = data[:a.captureCap]
			st[s.key+"-truncated"] = true
		}
		st[s.key+"-data"] = base64.StdEncoding.EncodeToString(data)
	}
	a.lastStatusBytes = 0
	for _, k := range []string{"out-data", "err-data"} {
		if v, ok := st[k].(string); ok {
			a.lastStatusBytes += len(v)
		}
	}
	return st, nil
}

// requireSafe fails the test unless every command the agent received
// carried a deadline of the caller's own, and none wedged it.
func (a *fakeAgent) requireSafe(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.unbounded) > 0 {
		t.Errorf("commands sent without a bounded deadline: %v", a.unbounded)
	}
	if a.wedged != "" {
		t.Errorf("the agent was wedged: %s", a.wedged)
	}
	if len(a.calls) == 0 {
		t.Error("the agent received no command: this test did not reach it")
	}
}

// otherArch is a machine name `uname -m` prints for an architecture this
// test binary is not built for.
func otherArch() string {
	if runtime.GOARCH == "arm64" {
		return "x86_64"
	}
	return "aarch64"
}

// unwrapGuestReply is the command inside a script guestReplyScript made,
// whether it asked for compression, and whether it was one.
func unwrapGuestReply(script string) (string, bool, bool) {
	rest, ok := strings.CutPrefix(script, "c='")
	if !ok {
		return script, false, false
	}
	for _, g := range []string{"0", "1"} {
		if quoted, ok := strings.CutSuffix(rest, "'\ng="+g+"\n"+guestReplyBody); ok {
			return strings.ReplaceAll(quoted, `'\''`, "'"), g == "1", true
		}
	}
	return script, false, false
}

// wrapCanned is a canned answer as the wrapper sends it from this guest:
// marked, compressed where it would be, each stream cut at its cap, and
// the end line with what the command wrote.
func (a *fakeAgent) wrapCanned(out, errOut string, rc int, compress bool) (string, string) {
	reply := protocol.ReplyPlain
	if compress && !a.noGzip {
		reply = protocol.ReplyGzip
	}
	stream := func(s string, share int) []byte {
		b := []byte(s)
		if reply == protocol.ReplyGzip {
			b = gzipBytes(a.t, b)
		}
		if c := replyCap(share, reply); len(b) > c {
			b = b[:c]
		}
		return b
	}
	mark := replyMarkPlain
	if reply == protocol.ReplyGzip {
		mark = replyMarkGzip
	}
	end := fmt.Sprintf("%s%d %d %d\n", replyEnd, rc, len(out), len(errOut))
	return mark + string(stream(out, replyShareOut)) + end, string(stream(errOut, replyShareErr))
}

// gzipBytes is b as `gzip -1` writes it.
func gzipBytes(t testing.TB, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fromGuestReply is fromGuest for what a command sent back, compressed or
// not: the path mapping is the fake's own, so it is undone inside a
// compressed stream too (a stream that does not unpack, as one cut at its
// cap, is left as it is), and the counts on the wrapper's end line are made
// those of the guest's own paths. With mangleReply a byte of a compressed
// stdout is changed after.
func (a *fakeAgent) fromGuestReply(out, errOut []byte) ([]byte, []byte) {
	mark := ""
	for _, m := range []string{replyMarkGzip, replyMarkPlain} {
		if bytes.HasPrefix(out, []byte(m)) {
			mark = m
		}
	}
	if mark == "" {
		return a.fromGuest(out), a.fromGuest(errOut)
	}
	body := out[len(mark):]
	var end []byte
	if i := bytes.LastIndex(body, []byte(replyEnd)); i >= 0 {
		body, end = body[:i], body[i:]
	}
	var dOut, dErr int
	if mark == replyMarkGzip {
		body, dOut = a.regzip(body)
		errOut, dErr = a.regzip(errOut)
		if a.mangleReply && len(body) > 12 {
			body = append([]byte(nil), body...)
			body[len(body)/2] ^= 0x40
		}
	} else {
		m := a.fromGuest(body)
		body, dOut = m, len(body)-len(m)
		m = a.fromGuest(errOut)
		errOut, dErr = m, len(errOut)-len(m)
	}
	if f := strings.Fields(strings.TrimPrefix(string(end), replyEnd)); len(f) == 3 && (dOut != 0 || dErr != 0) {
		o, _ := strconv.Atoi(f[1])
		e, _ := strconv.Atoi(f[2])
		end = []byte(fmt.Sprintf("%s%s %d %d\n", replyEnd, f[0], o-dOut, e-dErr))
	}
	return append(append([]byte(mark), body...), end...), errOut
}

// regzip unpacks one gzip stream, undoes the path mapping in it and packs it
// again; it returns how many bytes the mapping took out. A stream that does
// not unpack whole is returned as it is.
func (a *fakeAgent) regzip(b []byte) ([]byte, int) {
	br := bytes.NewReader(b)
	zr, err := gzip.NewReader(br)
	if err != nil {
		return b, 0
	}
	zr.Multistream(false)
	plain, err := io.ReadAll(zr)
	if err != nil {
		return b, 0
	}
	m := a.fromGuest(plain)
	return append(gzipBytes(a.t, m), b[len(b)-br.Len():]...), len(plain) - len(m)
}

// systemWithoutGzip is a directory that holds every program of the
// system's bin directories but gzip, for a guest that has none.
func (a *fakeAgent) systemWithoutGzip() string {
	dir := filepath.Join(a.root, "sysbin")
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		a.t.Fatal(err)
	}
	for _, d := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.Name() == "gzip" {
				continue
			}
			_ = os.Symlink(filepath.Join(d, e.Name()), filepath.Join(dir, e.Name())) // the first of a name wins
		}
	}
	return dir
}
