package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// noRetryPause makes retries instant for the test.
func noRetryPause(t *testing.T) {
	t.Helper()
	saved := retrySleep
	retrySleep = func(time.Duration) {}
	t.Cleanup(func() { retrySleep = saved })
}

func TestTransientTransportClassification(t *testing.T) {
	dialTimeout := &net.OpError{Op: "dial", Net: "unix", Err: timeoutErr{}}
	readTimeout := &net.OpError{Op: "read", Net: "unix", Err: timeoutErr{}}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"eof", io.EOF, true},
		{"wrapped eof", fmt.Errorf("read response: %w", io.EOF), true},
		{"unexpected eof", fmt.Errorf("read ack: %w", io.ErrUnexpectedEOF), true},
		{"reset", &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{"broken pipe", &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}, true},
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		{"not connected (darwin write)", &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.ENOTCONN)}, true},
		{"dial timeout", dialTimeout, true},
		{"lost verdict", &verdictLostError{Seq: 4, err: io.EOF}, true},
		{"read deadline is not transient", readTimeout, false},
		{"no socket file", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENOENT)}, false},
		// What the daemon ANSWERED is a result, even when its words say EOF.
		{"daemon error mentioning EOF", fmt.Errorf("guest-exec: %s", "agent: read: EOF"), false},
		{"coded daemon error", &codedError{Code: "session_busy", Msg: "busy"}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := transientTransport(c.err); got != c.want {
			t.Errorf("%s: transientTransport(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestWithRetryFailsNTimesThenSucceeds(t *testing.T) {
	noRetryPause(t)
	for fails := 0; fails <= 2; fails++ {
		calls := 0
		v, n, err := withRetry(retryIdempotent, nil, func() (string, error) {
			calls++
			if calls <= fails {
				return "", fmt.Errorf("read response: %w", io.EOF)
			}
			return "ok", nil
		})
		if err != nil || v != "ok" || n != fails+1 || calls != fails+1 {
			t.Errorf("fails=%d: v=%q n=%d calls=%d err=%v", fails, v, n, calls, err)
		}
		if want := map[int]int{0: 0, 1: 2, 2: 3}[fails]; attemptsField(n) != want {
			t.Errorf("fails=%d: attempts field = %d, want %d", fails, attemptsField(n), want)
		}
	}
	// The budget: three tries, then the last failure is the answer.
	calls := 0
	_, n, err := withRetry(retryIdempotent, nil, func() (int, error) { calls++; return 0, io.EOF })
	if n != fanoutMaxAttempts || calls != fanoutMaxAttempts || !errors.Is(err, io.EOF) {
		t.Errorf("exhausted: n=%d calls=%d err=%v", n, calls, err)
	}
}

func TestWithRetryNeverRetriesADaemonAnswer(t *testing.T) {
	noRetryPause(t)
	calls := 0
	_, n, err := withRetry(retryIdempotent, nil, func() (int, error) {
		calls++
		return 0, fmt.Errorf("guest-list: libvirt: connection reset: EOF") // the daemon's words, not our transport
	})
	if calls != 1 || n != 1 || err == nil {
		t.Errorf("daemon error retried: calls=%d n=%d", calls, n)
	}
}

func TestWithRetryNonIdempotentOnlyBeforeDelivery(t *testing.T) {
	noRetryPause(t)
	calls := 0
	_, n, _ := withRetry(retryUndelivered, nil, func() (int, error) { calls++; return 0, io.EOF })
	if calls != 1 || n != 1 {
		t.Errorf("a delivered non-idempotent request was retried: calls=%d", calls)
	}
	calls = 0
	_, n, err := withRetry(retryUndelivered, nil, func() (int, error) {
		calls++
		if calls == 1 {
			return 0, notDelivered(fmt.Errorf("probe daemon: %w", io.EOF))
		}
		return 1, nil
	})
	if err != nil || calls != 2 || n != 2 {
		t.Errorf("an undelivered failure must be retried: calls=%d n=%d err=%v", calls, n, err)
	}
}

func TestRetryBackoffIsJitteredAndGrows(t *testing.T) {
	saved := retryJitter
	t.Cleanup(func() { retryJitter = saved })
	retryJitter = func(n int64) int64 { return 0 }
	if retryBackoff(1) != 250*time.Millisecond || retryBackoff(2) != 500*time.Millisecond {
		t.Errorf("floors: %v %v", retryBackoff(1), retryBackoff(2))
	}
	retryJitter = func(n int64) int64 { return n - 1 }
	if b := retryBackoff(2); b >= time.Second || b < 999*time.Millisecond {
		t.Errorf("ceiling of retry 2 = %v, want just under 1s", b)
	}
}

// ------------------------------------------------------------ fake transport

// flakyDaemon is a fake daemon whose transport fails on demand:
//
//	dropAccept  close the next N connections right after accept (the local
//	            forward with no channel behind it: EOF before anything is read)
//	dropOn[op]  read the next N requests of op, then close without answering
//	dropAfterAck exec: write the ack, then close (the verdict is lost)
//
// got counts every request of each op the daemon actually READ.
type flakyDaemon struct {
	mu           sync.Mutex
	dropAccept   int
	dropOn       map[string]int
	dropAfterAck int
	execError    string // exec answers this error JSON (a daemon answer, never retried)
	got          map[string]int
	seq          int
}

func (d *flakyDaemon) serve(t *testing.T) string {
	t.Helper()
	dir := testenv.ShortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	if d.dropOn == nil {
		d.dropOn = map[string]int{}
	}
	d.got = map[string]int{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			drop := d.dropAccept > 0
			if drop {
				d.dropAccept--
			}
			d.mu.Unlock()
			if drop {
				c.Close()
				continue
			}
			go d.handle(c)
		}
	}()
	return sock
}

func (d *flakyDaemon) handle(c net.Conn) {
	defer c.Close()
	enc, dec := protocol.NewEncoder(c), protocol.NewDecoder(c)
	for {
		var req protocol.Request
		if dec.Decode(&req) != nil {
			return
		}
		d.mu.Lock()
		d.got[req.Op]++
		if d.dropOn[req.Op] > 0 {
			d.dropOn[req.Op]--
			d.mu.Unlock()
			return
		}
		afterAck := false
		if req.Op == protocol.OpExec && d.dropAfterAck > 0 {
			d.dropAfterAck--
			afterAck = true
		}
		d.seq++
		seq := d.seq
		execErr := d.execError
		d.mu.Unlock()

		rc := 0
		switch req.Op {
		case protocol.OpList:
			enc.Encode(&protocol.Response{Op: protocol.OpSessions, DaemonVersion: "hauntty v0.11.4 (d7d9dd2, 2026-11-30T20:22:59Z)",
				Sessions: []protocol.SessionInfo{{SID: "aaaa1111", Name: "x-node02", Primary: true}}})
		case protocol.OpExec:
			if execErr != "" {
				enc.Encode(&protocol.Response{Op: protocol.OpError, Error: execErr})
				continue
			}
			enc.Encode(&protocol.Response{Op: protocol.OpAck, Seq: seq})
			if afterAck {
				return
			}
			enc.Encode(&protocol.Response{Op: protocol.OpDone, Seq: seq, RC: &rc, StdoutLines: 1})
		case protocol.OpRead:
			enc.Encode(&protocol.Response{Op: protocol.OpData, DataLines: []string{"HAUNTTY_UNTIL met=1 attempts=1 last_rc=0"}})
		case protocol.OpWait:
			enc.Encode(&protocol.Response{Op: protocol.OpDone, Seq: req.Seq, RC: &rc, State: protocol.StateDone})
		case protocol.OpGuestList:
			enc.Encode(&protocol.Response{Op: protocol.OpGuestList, Guests: []protocol.GuestInfo{
				{Name: "web01", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}}}})
		case protocol.OpInventory:
			enc.Encode(&protocol.Response{Op: protocol.OpInventory, Inventory: &protocol.InventoryInfo{Hostname: "node02"}})
		case protocol.OpGuestExec:
			enc.Encode(&protocol.Response{Op: protocol.OpGuestExec, Guest: &protocol.GuestResult{VM: req.VM, RC: 0, Stdout: []string{"ok"}}})
		default:
			enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
		}
	}
}

func (d *flakyDaemon) count(op string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.got[op]
}

func flakyTarget(sock string) eachTarget {
	return eachTarget{Ref: "x-node02", Sock: sock, Info: protocol.SessionInfo{SID: "aaaa1111", Name: "x-node02", Host: "node02"}}
}

// testExecTimeout is the -t of the exec jobs these tests run: short, so
// that a test that went wrong ends.
const testExecTimeout = 10 * time.Second

// exec --each: a forward that drops the connection before the command was
// sent is retried, and the command runs exactly once.
func TestExecEachRetriesBeforeDelivery(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropAccept: 2}
	sock := d.serve(t)
	r := runOnSession(flakyTarget(sock), eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10})
	if !r.ok() || r.Attempts != 3 {
		t.Fatalf("want ok after 3 attempts: %+v", r)
	}
	if got := d.count(protocol.OpExec); got != 1 {
		t.Errorf("the command was sent %d times, want exactly 1", got)
	}
	out := buildEachOutput([]eachResult{r, {Target: "b", RC: new(int)}}, nil, false)
	if out.Summary.Retried != 1 || out.Summary.OK != 2 {
		t.Errorf("summary = %+v", out.Summary)
	}
}

// exec --each: once the daemon acknowledged the command, a lost transport is
// reported — never retried, never run twice.
func TestExecEachNeverRetriedAfterAck(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropAfterAck: 1}
	r := runOnSession(flakyTarget(d.serve(t)), eachJob{Cmd: "touch /x", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10})
	if r.ErrorCode != "transport_lost" || r.Attempts != 0 || r.Seq == 0 {
		t.Fatalf("want transport_lost after one attempt: %+v", r)
	}
	if got := d.count(protocol.OpExec); got != 1 {
		t.Errorf("exec sent %d times after an ack, want 1", got)
	}
}

// exec --each: the request was delivered but no ack came back. The daemon
// starts a command before acking it, so this is NOT retried either.
func TestExecEachNotRetriedWhenSentButUnacknowledged(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropOn: map[string]int{protocol.OpExec: 1}}
	r := runOnSession(flakyTarget(d.serve(t)), eachJob{Cmd: "touch /x", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10})
	if r.ErrorCode != "exec_failed" || r.Attempts != 0 || r.Hint == "" {
		t.Fatalf("want exec_failed with a check-first hint, one attempt: %+v", r)
	}
	if got := d.count(protocol.OpExec); got != 1 {
		t.Errorf("exec sent %d times, want 1", got)
	}
}

// An error the daemon answered is a result.
func TestExecEachDaemonErrorNotRetried(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{execError: "session not found: aaaa1111"}
	r := runOnSession(flakyTarget(d.serve(t)), eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10})
	if r.ErrorCode != "exec_failed" || r.Attempts != 0 || d.count(protocol.OpExec) != 1 {
		t.Fatalf("daemon error must not be retried: %+v (execs %d)", r, d.count(protocol.OpExec))
	}
}

// kernel --guests / wait --until --guests: the guest list and an idempotent
// guest query are retried on EOF; the coverage and the row say so.
func TestGuestSweepRetriesIdempotentQueries(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropOn: map[string]int{protocol.OpGuestList: 1, protocol.OpGuestExec: 2}}
	res, _, cov, _ := guestSweep([]eachTarget{flakyTarget(d.serve(t))}, eachJob{Cmd: "uptime", Idempotent: true, ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10}, unscoped())
	if len(cov) != 1 || cov[0].ListAttempts != 2 || cov[0].ListFailed || cov[0].Ran != 1 {
		t.Fatalf("coverage = %+v", cov)
	}
	if len(res) != 1 || !res[0].ok() || res[0].Attempts != 3 {
		t.Fatalf("guest row = %+v", res)
	}
	if d.count(protocol.OpGuestExec) != 3 {
		t.Errorf("guest-exec sent %d times, want 3", d.count(protocol.OpGuestExec))
	}
}

// exec --each --guests: a guest-exec has no ack, so once sent it is never
// re-sent — only a failure before it went out is retried.
func TestGuestExecNonIdempotentNotResent(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropOn: map[string]int{protocol.OpGuestExec: 1}}
	res, _, _, _ := guestSweep([]eachTarget{flakyTarget(d.serve(t))}, eachJob{Cmd: "systemctl restart app", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10}, unscoped())
	if len(res) != 1 || res[0].ErrorCode != "guest_exec_failed" || res[0].Attempts != 0 {
		t.Fatalf("want one failed attempt: %+v", res)
	}
	if d.count(protocol.OpGuestExec) != 1 {
		t.Errorf("non-idempotent guest-exec sent %d times, want 1", d.count(protocol.OpGuestExec))
	}

	// ...but a connection dropped before the command went out is retried.
	d2 := &flakyDaemon{dropOn: map[string]int{protocol.OpList: 1}}
	sock := d2.serve(t)
	r := runOnGuest("node02", sock, "aaaa1111", "web01", eachJob{Cmd: "systemctl restart app", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10})
	if !r.ok() || r.Attempts != 2 || d2.count(protocol.OpGuestExec) != 1 {
		t.Fatalf("pre-delivery failure must be retried, command sent once: %+v (sent %d)", r, d2.count(protocol.OpGuestExec))
	}
}

// wait --until (idempotent): a verdict lost after the ack is collected: the
// seq is waited for and its output read. The command is never run a second
// time, which would double its -t.
func TestSessionExecRetryCollectsTheLostSeq(t *testing.T) {
	noRetryPause(t)
	d := &flakyDaemon{dropAfterAck: 1}
	sock := d.serve(t)
	rc, out, _, n, err := sessionExecRetry(sock, "aaaa1111", "true", 5*time.Second)
	if err != nil || rc != 0 || n != 1 || len(out) != 1 {
		t.Fatalf("rc=%d out=%v n=%d err=%v", rc, out, n, err)
	}
	if d.count(protocol.OpWait) != 1 || d.count(protocol.OpExec) != 1 || d.count(protocol.OpRead) == 0 {
		t.Errorf("want one wait + read of the lost seq, no re-send: waits=%d execs=%d reads=%d",
			d.count(protocol.OpWait), d.count(protocol.OpExec), d.count(protocol.OpRead))
	}
	// When the seq cannot be collected either (the wait is lost too), the
	// query is re-sent — after the settle wait — within the same budget.
	d2 := &flakyDaemon{dropAfterAck: 1, dropOn: map[string]int{protocol.OpWait: 1}}
	sock2 := d2.serve(t)
	if _, _, _, n, err := sessionExecRetry(sock2, "aaaa1111", "true", 5*time.Second); err != nil || n != 2 || d2.count(protocol.OpExec) != 2 {
		t.Fatalf("uncollectable: n=%d err=%v execs=%d", n, err, d2.count(protocol.OpExec))
	}
}

// Retries must not multiply the caller's -t. No pause or
// try starts once less than minTryBudget of the deadline is left, and each
// try is given only what is left.
func TestWithRetryByHonoursTheDeadline(t *testing.T) {
	noRetryPause(t)
	calls := 0
	_, n, err := withRetryBy(time.Now().Add(500*time.Millisecond), retryIdempotent, nil, func() (int, error) { calls++; return 0, io.EOF })
	if calls != 1 || n != 1 || !errors.Is(err, io.EOF) {
		t.Errorf("a spent budget must stop retries: calls=%d n=%d err=%v", calls, n, err)
	}
	calls = 0
	if _, n, _ := withRetryBy(time.Now().Add(time.Minute), retryIdempotent, nil, func() (int, error) { calls++; return 0, io.EOF }); n != fanoutMaxAttempts {
		t.Errorf("with budget left the normal %d tries run: n=%d", fanoutMaxAttempts, n)
	}
	// The settle hook may use up the budget: no try after it.
	calls = 0
	dl := time.Now().Add(1500 * time.Millisecond)
	withRetryBy(dl, retryIdempotent, func(error) { time.Sleep(time.Until(dl) - 100*time.Millisecond) }, func() (int, error) { calls++; return 0, io.EOF })
	if calls != 1 {
		t.Errorf("no try may start after the hook spent the budget: calls=%d", calls)
	}
	if b := budgetLeft(time.Now().Add(90*time.Second + 400*time.Millisecond)); b != 90*time.Second {
		t.Errorf("budgetLeft = %v, want whole seconds left", b)
	}
	if b := budgetLeft(time.Now()); b != minTryBudget {
		t.Errorf("budgetLeft floor = %v (0 would mean the daemon's 10m default)", b)
	}
}

// inventory --each: the staged path retries inside runStaged and the daemon
// path inside censusFor — the per-target census is not wrapped again, so a
// dead transport costs fanoutMaxAttempts tries, not 3×3.
func TestInventoryEachDoesNotNestRetries(t *testing.T) {
	o := withCensusFlags(t)
	noRetryPause(t)
	d := &flakyDaemon{dropOn: map[string]int{protocol.OpInventory: 10}}
	sock := d.serve(t)
	if _, err := o.censusOfTarget(flakyTarget(sock)); err == nil {
		t.Fatal("a dead transport must fail the target")
	}
	if got := d.count(protocol.OpInventory); got != fanoutMaxAttempts {
		t.Errorf("inventory asked %d times, want %d (one retry layer)", got, fanoutMaxAttempts)
	}
	// ...and a transient drop of the daemon census is still retried.
	d2 := &flakyDaemon{dropOn: map[string]int{protocol.OpInventory: 1}}
	sock2 := d2.serve(t)
	if _, err := o.censusOfTarget(flakyTarget(sock2)); err != nil {
		t.Fatalf("one dropped census must be retried: %v", err)
	}
}

// A staged query (kernel, inventory) is retried inside runStaged, so every
// caller gets it; a transient failure of the version probe is NOT misread as
// "daemon too old".
func TestRunStagedRetriesTransportFailures(t *testing.T) {
	noRetryPause(t)
	withStagedClient(t)
	d := &stagingDaemon{files: map[string]string{}, outputs: map[int][]string{}, runOut: `{"machine":"x"}`}
	sock := d.serve(t)
	calls := 0
	saved := daemonVersionOf
	t.Cleanup(func() { daemonVersionOf = saved })
	daemonVersionOf = func(s string) (string, error) {
		calls++
		if calls == 1 {
			return "", fmt.Errorf("read response: %w", io.EOF)
		}
		return saved(s)
	}
	out, info, n, err := runStagedAttempts(sock, "aaaa1111", "kernel --self --json", 5*time.Second)
	if err != nil || n != 2 || out != `{"machine":"x"}` || info == nil {
		t.Fatalf("out=%q info=%+v n=%d err=%v", out, info, n, err)
	}
}

// withStagedClient makes localBinary answer a fake linux/amd64 build.
func withStagedClient(t *testing.T) {
	t.Helper()
	body := []byte("#!/bin/sh\necho fake\n")
	bin := filepath.Join(t.TempDir(), "hauntty-linux-amd64")
	os.WriteFile(bin, body, 0o755)
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	saved := localBinary
	localBinary = func(goos, goarch string) (string, string, error) { return bin, digest, nil }
	t.Cleanup(func() { localBinary = saved })
}

func TestKernelAndUntilSummariesCountRetries(t *testing.T) {
	ks := summarizeKernel([]protocol.KernelReport{{Machine: "a", Attempts: 2}, {Machine: "b"}, {Machine: "c", ErrorCode: "x", Attempts: 3}})
	if ks.Retried != 2 || ks.Clean != 2 || ks.Unreachable != 1 {
		t.Errorf("kernel summary = %+v", ks)
	}
	us := summarizeUntil([]untilResult{{Met: true, TransportAttempts: 2}, {Met: true}}, nil, untilSummary{})
	if us.Retried != 1 || us.Met != 2 {
		t.Errorf("until summary = %+v", us)
	}
}
