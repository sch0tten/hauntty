package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// wait answers once, with what it waited for: a process that exited, a
// command's verdict read from its record, a file that appeared, a line that
// matched. What cannot be waited for is refused at once.
func TestRouteWaitAnswers(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	c := h.dial(t)
	work := t.TempDir()
	if _, done := c.run("", "cd "+work); done.RC == nil || *done.RC != 0 {
		t.Fatalf("cd: %+v", done)
	}

	if r := c.do(&protocol.Request{Op: protocol.OpWait}); r.Op != protocol.OpError || !strings.Contains(r.Error, "--pid, --seq or --file") {
		t.Errorf("wait with nothing to wait for = %+v", r)
	}
	// A match with no file is nothing to wait for either.
	if r := c.do(&protocol.Request{Op: protocol.OpWait, WaitMatch: "ready"}); r.Op != protocol.OpError {
		t.Errorf("wait with a match and no file = %+v", r)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpWait, Seq: 40}); r.Op != protocol.OpError || r.ErrorCode != "no_such_seq" || !strings.Contains(r.Error, "last seq is 1") {
		t.Errorf("wait for a command that was never run = %+v, want no_such_seq naming the last seq", r)
	}
	if r := c.do(&protocol.Request{Op: protocol.OpWait, WaitFile: "x", WaitMatch: "(unclosed"}); r.Op != protocol.OpError || !strings.Contains(r.Error, "--match") {
		t.Errorf("wait with a regexp that does not compile = %+v", r)
	}

	// A finished command: the verdict comes from its record.
	ack, _ := c.run("", "echo one; echo two; echo oops >&2; (exit 3)")
	w := c.do(&protocol.Request{Op: protocol.OpWait, Seq: ack.Seq, TimeoutS: 10})
	// The subshell is a job of its own: on a loaded macOS host bash can add
	// its job-control notice to the stderr record (jobnotice_test.go).
	stderr, notices := ownLines(c.do(&protocol.Request{Op: protocol.OpRead, Seq: ack.Seq, Stream: "stderr"}).DataLines)
	if w.Op != protocol.OpDone || w.RC == nil || *w.RC != 3 || w.Seq != ack.Seq || w.StdoutLines != 2 || w.StderrLines-notices != 1 || w.State != protocol.StateDone {
		t.Errorf("wait --seq of a finished command = %+v (%d of the stderr lines are bash's notices)", w, notices)
	}
	if len(stderr) != 1 || stderr[0] != "oops" {
		t.Errorf("the command's stderr = %q, want [oops]", stderr)
	}
	if !strings.HasSuffix(w.CWD, filepath.Base(work)) {
		t.Errorf("wait --seq reported cwd %q, want %s", w.CWD, work)
	}

	// A process that exits while it is waited for.
	proc := exec.Command("sleep", "0.4")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	go proc.Wait()
	start := time.Now()
	if r := c.do(&protocol.Request{Op: protocol.OpWait, WaitPID: proc.Process.Pid, TimeoutS: 20}); r.Op != protocol.OpDone || r.State != "exited" {
		t.Errorf("wait --pid = %+v, want exited", r)
	} else if time.Since(start) > 10*time.Second {
		t.Errorf("wait --pid took %v for a 0.4 s process", time.Since(start))
	}

	// A file named relative to the session's working directory.
	flag := filepath.Join(work, "ready.flag")
	time.AfterFunc(300*time.Millisecond, func() { os.WriteFile(flag, nil, 0o600) })
	r := c.do(&protocol.Request{Op: protocol.OpWait, WaitFile: "ready.flag", TimeoutS: 20})
	if r.Op != protocol.OpDone || r.State != "exists" || len(r.DataLines) != 1 || filepath.Base(r.DataLines[0]) != "ready.flag" || !filepath.IsAbs(r.DataLines[0]) {
		t.Errorf("wait --file = %+v, want exists with the absolute path", r)
	}

	// A line that matches, appended after the wait began; lines that do not
	// match are passed over.
	logPath := filepath.Join(work, "job.log")
	if err := os.WriteFile(logPath, []byte("starting\nloading model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(700*time.Millisecond, func() {
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer f.Close()
		f.WriteString("still loading\nserver ready on :8000\nafter\n")
	})
	r = c.do(&protocol.Request{Op: protocol.OpWait, WaitFile: logPath, WaitMatch: `ready on :\d+$`, TimeoutS: 20})
	if r.Op != protocol.OpDone || r.State != "matched" || len(r.DataLines) != 1 || r.DataLines[0] != "server ready on :8000" {
		t.Errorf("wait --file --match = %+v, want the matching line", r)
	}
}

// At its deadline a wait says so, as a timeout and never as done, for each
// thing it can wait on. One blocked wait does not hold up the others: each
// has its own connection, and all three answer within the same second.
func TestRouteWaitDeadlines(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	c := h.dial(t)
	gate := filepath.Join(t.TempDir(), "gate")
	c.send(&protocol.Request{Op: protocol.OpExec, Cmd: "until [ -e " + gate + " ]; do sleep 0.05; done", TimeoutS: 60})
	ack := c.recv(10 * time.Second)
	routeMustOp(t, ack, protocol.OpAck, "exec")
	defer os.WriteFile(gate, nil, 0o600)

	reqs := map[string]*protocol.Request{
		"pid":   {Op: protocol.OpWait, WaitPID: os.Getpid(), TimeoutS: 1},
		"seq":   {Op: protocol.OpWait, Seq: ack.Seq, TimeoutS: 1},
		"file":  {Op: protocol.OpWait, WaitFile: filepath.Join(t.TempDir(), "never"), TimeoutS: 1},
		"match": {Op: protocol.OpWait, WaitFile: "/etc/hosts", WaitMatch: "^no line of the file reads like this$", TimeoutS: 1},
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]protocol.Response{}
	start := time.Now()
	for name, req := range reqs {
		cl := h.dial(t)
		wg.Add(1)
		go func(name string, req *protocol.Request, cl *routeClient) {
			defer wg.Done()
			var r protocol.Response
			cl.conn.SetDeadline(time.Now().Add(30 * time.Second))
			if err := cl.enc.Encode(req); err == nil {
				if err := cl.dec.Decode(&r); err != nil {
					r = protocol.Response{Op: "recv-failed", Error: err.Error()}
				}
			}
			mu.Lock()
			got[name] = r
			mu.Unlock()
		}(name, req, cl)
	}
	wg.Wait()
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("four 1 s waits took %v: they ran one behind the other", took)
	}
	for name, r := range got {
		if r.Op != protocol.OpStatus || r.State != "timeout" || r.Error == "" || r.RC != nil {
			t.Errorf("wait on %s at its deadline = %+v, want a timeout status", name, r)
		}
	}
	if got["seq"].Seq != ack.Seq {
		t.Errorf("the seq timeout names seq %d, want %d", got["seq"].Seq, ack.Seq)
	}
}

// The census op re-validates everything a client sent. A request it cannot
// honour is refused as a usage error before anything is collected, and is
// never answered with a census of something else.
func TestRouteInventoryRefusesWhatItCannotHonour(t *testing.T) {
	routeNoLibvirt(t, false)
	h := routeStart(t, 0)
	c := h.dial(t)

	bad := map[string]*protocol.Request{
		"deploy without nesting":     {NestDeploy: true},
		"deploy without its tier":    {NestAgent: true, NestDeploy: true, NestTiers: []string{"shell-probe"}},
		"unknown tier":               {NestAgent: true, NestTiers: []string{"guest-root"}},
		"glob that does not parse":   {VMMatch: []string{"nn-[a"}},
		"glob with a space":          {VMMatch: []string{"app-* db-*"}},
		"glob with a control char":   {VMMatch: []string{"nn-\x1b[2J"}},
		"fan-out above the range":    {GuestParallel: 129},
		"fan-out below the range":    {GuestParallel: -1},
		"package that is not a name": {FacetPkgs: []string{"openssl; reboot"}},
		"package option":             {FacetPkgs: []string{"--root=/tmp"}},
		"unit that is not a name":    {FacetUnits: []string{"ssh.service; reboot"}},
		"unit option":                {FacetUnits: []string{"--user"}},
	}
	for name, req := range bad {
		req.Op, req.NoSudo = protocol.OpInventory, true
		r := c.do(req)
		if r.Op != protocol.OpError || r.ErrorCode != "usage" || r.Error == "" {
			t.Errorf("%s: answered %q (code %q), want a usage refusal", name, r.Op, r.ErrorCode)
		}
		if r.Inventory != nil {
			t.Errorf("%s: a census was taken for a request that was refused", name)
		}
	}
	if r := c.do(&protocol.Request{Op: protocol.OpList}); r.Op != protocol.OpSessions {
		t.Errorf("the connection did not survive refused censuses: %+v", r)
	}
}

// On a host with no hypervisor the guest ops say that there is none. The
// list is refused with a code a fleet sweep can count as "0 domains"; it is
// never answered with an empty list, which would read as a hypervisor whose
// guests are all gone. Where qemu guests run and only libvirt's socket is
// missing, the answer is a failure and carries no such code.
func TestRouteGuestOpsWithoutAHypervisor(t *testing.T) {
	routeNoLibvirt(t, false)
	h := routeStart(t, 0)
	c := h.dial(t)

	list := c.do(&protocol.Request{Op: protocol.OpGuestList})
	if list.Op != protocol.OpError || list.ErrorCode != "libvirt_absent" || list.Guests != nil {
		t.Fatalf("guest-list on a plain host = %+v, want error libvirt_absent", list)
	}

	// Requests that are wrong in themselves are refused for that, whatever
	// the host is.
	refusals := map[string]struct {
		req  *protocol.Request
		want string
	}{
		"exec with no guest":        {&protocol.Request{Op: protocol.OpGuestExec, Cmd: "id"}, "no guest named"},
		"push to a relative path":   {&protocol.Request{Op: protocol.OpGuestPush, VM: "vm01", Path: "etc/x", Data: []byte("x")}, "must be absolute"},
		"push with no path":         {&protocol.Request{Op: protocol.OpGuestPush, VM: "vm01", Data: []byte("x")}, "must be absolute"},
		"pull of a relative path":   {&protocol.Request{Op: protocol.OpGuestPull, VM: "vm01", Path: "etc/passwd"}, "must be absolute"},
		"push with no guest":        {&protocol.Request{Op: protocol.OpGuestPush, Path: "/etc/x", Data: []byte("x")}, "no guest named"},
		"pull with no guest":        {&protocol.Request{Op: protocol.OpGuestPull, Path: "/etc/passwd"}, "no guest named"},
		"list with a bad glob":      {&protocol.Request{Op: protocol.OpGuestList, VMMatch: []string{"["}}, "--vm-match"},
		"list with a bad fan-out":   {&protocol.Request{Op: protocol.OpGuestList, GuestParallel: 4096}, "--guest-parallel"},
		"deploy with a bad glob":    {&protocol.Request{Op: protocol.OpGuestDeploy, AllVMs: true, VMMatch: []string{"a b"}}, "--vm-match"},
		"deploy with a bad fan-out": {&protocol.Request{Op: protocol.OpGuestDeploy, AllVMs: true, GuestParallel: 4096}, "--guest-parallel"},
		"exec in a guest":           {&protocol.Request{Op: protocol.OpGuestExec, VM: "vm01", Cmd: "id"}, "no libvirt socket found"},
		"deploy to a guest":         {&protocol.Request{Op: protocol.OpGuestDeploy, VM: "vm01"}, "no libvirt socket found"},
		"deploy to every guest":     {&protocol.Request{Op: protocol.OpGuestDeploy, AllVMs: true}, "no libvirt socket found"},
		"push to a guest":           {&protocol.Request{Op: protocol.OpGuestPush, VM: "vm01", Path: "/etc/x", Data: []byte("x")}, "no libvirt socket found"},
		"pull from a guest":         {&protocol.Request{Op: protocol.OpGuestPull, VM: "vm01", Path: "/etc/passwd"}, "no libvirt socket found"},
	}
	for name, tc := range refusals {
		r := c.do(tc.req)
		if r.Op != protocol.OpError || !strings.Contains(r.Error, tc.want) {
			t.Errorf("%s = %+v, want an error containing %q", name, r, tc.want)
		}
		if r.Guest != nil || r.Guests != nil || r.GuestResults != nil || r.Data != nil || r.File != nil {
			t.Errorf("%s: a refusal carried a result: %+v", name, r)
		}
	}

	// A push over the transfer limit is refused for its size before any
	// hypervisor is looked for.
	big := c.do(&protocol.Request{Op: protocol.OpGuestPush, VM: "vm01", Path: "/tmp/big", Data: make([]byte, protocol.MaxTransferBytes+1)})
	if big.Op != protocol.OpError || !strings.Contains(big.Error, "operational files up to") {
		t.Errorf("oversize guest-push = %q, want the size refusal", big.Error)
	}

	// libvirt's socket is missing but guests run: not "absent".
	qemuGuestsRunning = func() bool { return true }
	stopped := c.do(&protocol.Request{Op: protocol.OpGuestList})
	if stopped.Op != protocol.OpError || stopped.ErrorCode == "libvirt_absent" || !strings.Contains(stopped.Error, "qemu guests are running") {
		t.Errorf("guest-list where guests run without a libvirt socket = %+v, want a failure that is not libvirt_absent", stopped)
	}

	if r := c.do(&protocol.Request{Op: protocol.OpList}); r.Op != protocol.OpSessions || len(r.Sessions) != 1 || r.Sessions[0].LastSeq != 0 {
		t.Errorf("after the guest ops: %+v (a guest op must not touch the session)", r)
	}
}

// watch turns the connection into a copy of the session's terminal: what a
// command prints there arrives on it, with no frames around it.
func TestRouteWatchCopiesTheTerminal(t *testing.T) {
	h := routeStart(t, 0)
	routeWatcherReady(t, h)
}

// A spectator that stops reading is dropped. It must never stall the
// terminal: the shell writes to a PTY the daemon drains, and a drain blocked
// on one watcher's full socket would freeze every command of the session.
func TestRouteStuckWatcherDoesNotStallTheSession(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	stuck := h.dial(t)
	stuck.send(&protocol.Request{Op: protocol.OpWatch})
	// Never read from: its socket buffer fills.

	c := h.dial(t)
	// Make sure the watcher is registered before the flood: a small command
	// first, visible to a second, reading watcher.
	routeWatcherReady(t, h)

	start := time.Now()
	c.send(&protocol.Request{Op: protocol.OpExec, Cmd: "seq 1 300000", TimeoutS: 60})
	routeMustOp(t, c.recv(10*time.Second), protocol.OpAck, "exec")
	var done protocol.Response
	for done.Op != protocol.OpDone {
		done = c.recv(60 * time.Second)
	}
	if done.RC == nil || *done.RC != 0 || done.StdoutLines != 300000 {
		t.Fatalf("a command that prints 2 MB with a stuck watcher attached: %+v", done)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("the command took %v with a stuck watcher attached", took)
	}
	// The session is still usable.
	if _, d := c.run("", "echo after-the-flood"); d.RC == nil || *d.RC != 0 {
		t.Errorf("the session does not run commands after the flood: %+v", d)
	}
}

// routeWatcherReady attaches a watcher to h's primary session and waits
// until it has seen a command's output on its connection, as raw terminal
// bytes. The daemon registers a watcher when it reads the request, which
// nothing on the wire acknowledges, so the command is repeated until the
// copy shows up; by then every watcher that asked earlier is registered too.
func routeWatcherReady(t *testing.T, h *routeHost) {
	t.Helper()
	w := h.dial(t)
	w.send(&protocol.Request{Op: protocol.OpWatch})
	c := h.dial(t)
	seen := make(chan struct{})
	go func() {
		var all []byte
		buf := make([]byte, 4096)
		w.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		for {
			n, err := w.conn.Read(buf)
			all = append(all, buf[:n]...)
			if strings.Contains(string(all), "probe-watch-ok") {
				close(seen)
				// Keep draining so this watcher is never a stuck one.
				w.conn.SetReadDeadline(time.Time{})
				for err == nil {
					_, err = w.conn.Read(buf)
				}
				return
			}
			if err != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		// The terminal shows the wrapper call, not the command text, so
		// the marker can only come from the command's output.
		c.run("", "echo probe-watch-o''k")
		select {
		case <-seen:
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("a watcher saw nothing of the terminal in 20 s")
		}
	}
}
