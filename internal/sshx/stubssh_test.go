package sshx

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// A stand-in for ssh and scp.
//
// This package's job is to run `ssh` and `scp`, so most of it cannot be
// tested without something answering to those names. installStubs puts this
// test binary, copied as `ssh` and `scp`, first on PATH for the whole run.
// Started under one of those names it does three things and nothing else:
//
//   - it appends its arguments to the call log of the host it was pointed at;
//   - it prints the reply the test registered for that call, and exits with
//     the status the test chose;
//   - for a reply that asks for it, it leaves a background process behind
//     that stands in for an `ssh -f -L` forwarder.
//
// It never runs the remote command it is handed. That text names the paths a
// production daemon uses (/tmp/hauntty, the well-known sockets, ~/.hauntty);
// run on the machine the tests are on, it would act on the sessions that are
// live there. A call the test registered no reply for fails with stubNoRule,
// so an unexpected remote invocation is a test failure, not a silent no-op.

const (
	stubRootEnv = "HAUNTTY_TEST_SSHX_STUBS"     // the directory installStubs made
	stubRoleEnv = "HAUNTTY_TEST_SSHX_FORWARDER" // set on the background half of a forwarder: its mode
	stubNoRule  = 97                            // exit status: the test registered no reply for this call
)

// What the background half of a stand-in forwarder does with the local end
// of the forward.
const (
	fwdHold       = "hold"        // binds nothing: the socket never appears
	fwdReset      = "reset"       // accepts and closes: a forward with no daemon behind it
	fwdServe      = "serve"       // answers every request the way a daemon answers `list`
	fwdServeError = "serve-error" // answers every request with an error
)

// stubRule is one reply a test registers: for calls of Prog whose text
// contains Match. The n-th such call takes the n-th reply; the last repeats.
type stubRule struct {
	Prog    string      `json:"prog"`
	Match   string      `json:"match"`
	Replies []stubReply `json:"replies"`
}

type stubReply struct {
	Stdout  string `json:"stdout,omitempty"`
	Stderr  string `json:"stderr,omitempty"`
	Exit    int    `json:"exit,omitempty"`
	Forward string `json:"forward,omitempty"` // one of the fwd* modes
}

// stubCall is one recorded invocation.
type stubCall struct {
	Prog string   `json:"prog"`
	Args []string `json:"args"`
	Rule int      `json:"rule"` // index of the rule that answered, -1 for none
}

// installStubs runs once per test run, after testenv has made the private
// root (see TestMain).
func installStubs() {
	if os.Getenv(stubRootEnv) != "" {
		return // a helper process of this test binary: its parent installed them
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, "sshx tests: installing the stand-in ssh:", err)
		os.Exit(2)
	}
	root := filepath.Join(testenv.Root(), "sshstub")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{bin, filepath.Join(root, "hosts")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fail(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		fail(err)
	}
	// A copy, not a link to the test binary: the process name a forwarder is
	// recognised by is the name of the file that was executed.
	src, err := os.ReadFile(self)
	if err != nil {
		fail(err)
	}
	ssh := filepath.Join(bin, "ssh")
	if err := os.WriteFile(ssh, src, 0o700); err != nil {
		fail(err)
	}
	if err := os.Link(ssh, filepath.Join(bin, "scp")); err != nil {
		if err := os.WriteFile(filepath.Join(bin, "scp"), src, 0o700); err != nil {
			fail(err)
		}
	}
	if err := os.Setenv(stubRootEnv, root); err != nil {
		fail(err)
	}
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		fail(err)
	}
	// Under -race a process that exits 0 first sleeps for a second, in case
	// another of its threads still has a race to report. A stand-in has one
	// thread of interest and runs hundreds of times. The variable is read
	// when a process starts, so this changes the stand-ins, not this binary.
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		fail(err)
	}
}

func stubBinDir() string { return filepath.Join(os.Getenv(stubRootEnv), "bin") }

// sameDir compares two directories through their symlinks (/tmp is one on macOS).
func sameDir(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// runningAsStub reports whether this process is the stand-in, and for which
// program: it is the file installStubs wrote, not a copy somewhere else.
func runningAsStub() (string, bool) {
	if os.Getenv(stubRootEnv) == "" {
		return "", false
	}
	self, err := os.Executable()
	if err != nil {
		return "", false
	}
	prog := filepath.Base(self)
	if prog != "ssh" && prog != "scp" {
		return "", false
	}
	return prog, sameDir(filepath.Dir(self), stubBinDir())
}

// stubTarget returns the host a call names and the text rules match against:
// for ssh the remote command, for scp the whole argument list.
func stubTarget(prog string, args []string) (host, text string) {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) {
		return "", ""
	}
	if prog == "scp" {
		host, _, _ = strings.Cut(args[len(args)-1], ":")
		return host, strings.Join(args, " ")
	}
	return args[sep+1], strings.Join(args[sep+2:], " ")
}

func stubMain(prog string, args []string) int {
	host, text := stubTarget(prog, args)
	if host == "" || host == "." || host == ".." || strings.ContainsAny(host, `/\`) {
		fmt.Fprintf(os.Stderr, "stand-in %s: no test host in: %q\n", prog, args)
		return stubNoRule
	}
	if mode := os.Getenv(stubRoleEnv); mode != "" {
		return stubForwarder(mode, args)
	}
	dir := filepath.Join(os.Getenv(stubRootEnv), "hosts", host)
	if _, err := os.Stat(dir); err != nil {
		fmt.Fprintf(os.Stderr, "stand-in %s: %s is not a host of any test\n", prog, host)
		return stubNoRule
	}
	var rules []stubRule
	if b, err := os.ReadFile(filepath.Join(dir, "rules.json")); err == nil {
		if err := json.Unmarshal(b, &rules); err != nil {
			fmt.Fprintf(os.Stderr, "stand-in %s: rules: %v\n", prog, err)
			return stubNoRule
		}
	}
	idx := -1
	for i, r := range rules {
		if r.Prog == prog && strings.Contains(text, r.Match) {
			idx = i
			break
		}
	}
	nth := 0
	for _, c := range readStubCalls(dir) {
		if c.Rule == idx {
			nth++
		}
	}
	line, _ := json.Marshal(stubCall{Prog: prog, Args: args, Rule: idx})
	log, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = log.Write(append(line, '\n'))
		log.Close()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "stand-in %s: call log: %v\n", prog, err)
		return stubNoRule
	}
	if idx < 0 || len(rules[idx].Replies) == 0 {
		fmt.Fprintf(os.Stderr, "stand-in %s: the test registered no reply for: %s\n", prog, text)
		return stubNoRule
	}
	replies := rules[idx].Replies
	reply := replies[min(nth, len(replies)-1)]
	fmt.Fprint(os.Stdout, reply.Stdout)
	fmt.Fprint(os.Stderr, reply.Stderr)
	if reply.Forward != "" {
		if err := startStubForwarder(dir, reply.Forward, args); err != nil {
			fmt.Fprintf(os.Stderr, "stand-in %s: forwarder: %v\n", prog, err)
			return 1
		}
	}
	return reply.Exit
}

func readStubCalls(dir string) []stubCall {
	f, err := os.Open(filepath.Join(dir, "calls.jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var calls []stubCall
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var c stubCall
		if json.Unmarshal(sc.Bytes(), &c) == nil {
			calls = append(calls, c)
		}
	}
	return calls
}

// stubLocalSocket is the local end of the -L argument.
func stubLocalSocket(args []string) string {
	for i, a := range args {
		if a == "-L" && i+1 < len(args) {
			local, _, _ := strings.Cut(args[i+1], ":")
			return local
		}
	}
	return ""
}

// startStubForwarder is what `ssh -f` does: leave a process behind and
// return. The process is this same file with the same arguments, so it is
// named "ssh" and carries the socket path the way a real forwarder does.
func startStubForwarder(dir, mode string, args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), stubRoleEnv+"="+mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pids, err := os.OpenFile(filepath.Join(dir, "forwarders"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fmt.Fprintln(pids, cmd.Process.Pid)
	pids.Close()
	// The forwarder outlives this process, as one left by `ssh -f` does, and
	// is then nobody's descendant: registered, the test run may still find
	// and end it.
	if err := osguard.Adopt(cmd.Process.Pid); err != nil {
		return err
	}
	if mode == fwdHold {
		return nil
	}
	local := stubLocalSocket(args)
	for i := 0; i < 250; i++ {
		if _, err := os.Stat(local); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("%s was not bound", local)
}

// stubForwarder is the background half. It ends on SIGINT, which is how
// KillTunnel and PruneDuplicateTunnels end a forwarder, and by itself after a
// minute, so a failed test leaves nothing behind for long.
func stubForwarder(mode string, args []string) int {
	time.AfterFunc(time.Minute, func() { os.Exit(0) })
	if mode == fwdHold {
		time.Sleep(2 * time.Minute)
		return 0
	}
	ln, err := net.Listen("unix", stubLocalSocket(args))
	if err != nil {
		return 1
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			return 1
		}
		if mode == fwdReset {
			conn.Close()
			continue
		}
		go func() {
			defer conn.Close()
			dec, enc := protocol.NewDecoder(conn), protocol.NewEncoder(conn)
			for {
				var req protocol.Request
				if err := dec.Decode(&req); err != nil {
					return
				}
				resp := &protocol.Response{Op: protocol.OpSessions}
				if mode == fwdServeError {
					resp = &protocol.Response{Op: protocol.OpError, Error: "the session store is unreadable"}
				}
				if err := enc.Encode(resp); err != nil {
					return
				}
			}
		}()
	}
}

// ------------------------------------------------------------ the test side

// stubHost is one imaginary host: the replies a test registered for it and
// the calls that reached it. Its name does not resolve (RFC 2606), and is
// unique in the run, so tests that use different hosts can run in parallel.
type stubHost struct {
	t     testing.TB
	name  string
	dir   string
	rules []stubRule
}

var stubHostSeq atomic.Int64

func newStubHost(t testing.TB) *stubHost {
	t.Helper()
	// The guarantee the whole file rests on: `ssh` and `scp` are the
	// stand-ins. If PATH resolved either to a real client, stop here.
	for _, prog := range []string{"ssh", "scp"} {
		p, err := exec.LookPath(prog)
		if err != nil || !sameDir(filepath.Dir(p), stubBinDir()) {
			t.Fatalf("%s resolves to %q (%v), not to the stand-in in %s: refusing to run a test that could reach a real host", prog, p, err, stubBinDir())
		}
	}
	h := &stubHost{t: t, name: fmt.Sprintf("n%d-%d.invalid", os.Getpid(), stubHostSeq.Add(1))}
	h.dir = filepath.Join(os.Getenv(stubRootEnv), "hosts", h.name)
	if err := os.Mkdir(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, pid := range h.forwarders() {
			_ = osguard.Signal(pid, syscall.SIGKILL)
		}
		os.RemoveAll(h.dir)
	})
	return h
}

// on registers the replies for calls of prog whose text contains match.
// Rules are tried in the order they were registered.
func (h *stubHost) on(prog, match string, replies ...stubReply) *stubHost {
	h.t.Helper()
	h.rules = append(h.rules, stubRule{Prog: prog, Match: match, Replies: replies})
	b, err := json.Marshal(h.rules)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "rules.json"), b, 0o600); err != nil {
		h.t.Fatal(err)
	}
	return h
}

func (h *stubHost) calls() []stubCall { return readStubCalls(h.dir) }

// remote returns, for every ssh call in order, the remote command it carried.
func (h *stubHost) remote() []string {
	var cmds []string
	for _, c := range h.calls() {
		if c.Prog == "ssh" {
			_, text := stubTarget("ssh", c.Args)
			cmds = append(cmds, text)
		}
	}
	return cmds
}

// forwarders returns the pids of the background processes this host's
// forwarder replies started, alive or not.
func (h *stubHost) forwarders() []int {
	b, err := os.ReadFile(filepath.Join(h.dir, "forwarders"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// processRuns reports whether pid is a running process. A process that has
// exited and was not yet collected by its parent still has a pid; on Linux
// it is told apart by its state.
func processRuns(pid int) bool {
	if osguard.Signal(pid, 0) != nil {
		return false
	}
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		if i := strings.LastIndex(string(b), ")"); i >= 0 && strings.HasPrefix(strings.TrimSpace(string(b)[i+1:]), "Z") {
			return false
		}
	}
	return true
}

// waitGone waits for pid to end.
func waitGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for processRuns(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) is still running", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// guarded reports whether a remote command line is the guarded form: run
// under /bin/sh, with the owner check defined for the remote binary.
func guarded(cmd string) bool {
	return strings.HasPrefix(cmd, "/bin/sh -c '__ht_ok() {") && strings.HasSuffix(cmd, "'") &&
		strings.Contains(cmd, "[ ! -O "+RemoteBinary+" ]") && strings.Contains(cmd, "__ht_ok || return $?")
}

// homeSocket is where the stand-in host's account keeps the socket of its
// daemon sid: what the private-socket probe of a real host would print.
func homeSocket(sid string) string { return protocol.DaemonSocketPath("/home/ops/.hauntty", sid) }

// onOwnSocket registers the answer of a host on which this account's daemon
// sid has its socket.
func (h *stubHost) onOwnSocket(sid string) *stubHost {
	h.t.Helper()
	return h.on("ssh", "HAUNTTY_PRIVATE", stubReply{Stdout: "HAUNTTY_PRIVATE=" + homeSocket(sid) + "\n"})
}

// The stand-ins really are what `ssh` and `scp` resolve to, and a call no
// test registered a reply for fails instead of being quietly accepted.
func TestStandInShadowsSSHAndSCP(t *testing.T) {
	h := newStubHost(t)
	for _, prog := range []string{"ssh", "scp"} {
		p, err := exec.LookPath(prog)
		if err != nil || !sameDir(filepath.Dir(p), stubBinDir()) {
			t.Fatalf("%s resolves to %q (%v)", prog, p, err)
		}
	}
	out, err := sshRun(h.name, "echo this must not be run")
	if !exitedWith(err, stubNoRule) || out != "" {
		t.Errorf("a call with no registered reply: out=%q err=%v, want exit %d", out, err, stubNoRule)
	}
	if out, err := sshRun("another-test.invalid", "true"); !exitedWith(err, stubNoRule) || out != "" {
		t.Errorf("a host no test made: out=%q err=%v, want exit %d", out, err, stubNoRule)
	}
	calls := h.calls()
	if len(calls) != 1 || calls[0].Rule != -1 {
		t.Errorf("call log = %+v, want the one unanswered call", calls)
	}
}

func exitedWith(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}
