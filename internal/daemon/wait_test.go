package daemon

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// waitResp runs handleWait against an in-memory connection and returns the
// single response it emits.
func waitResp(t *testing.T, d *Daemon, sess *Session, req *protocol.Request, within time.Duration) protocol.Response {
	t.Helper()
	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	enc := protocol.NewEncoder(srv)
	dec := protocol.NewDecoder(cli)

	out := make(chan protocol.Response, 1)
	go func() {
		var r protocol.Response
		if err := dec.Decode(&r); err == nil {
			out <- r
		}
	}()
	go d.handleWait(context.Background(), enc, sess, req)

	select {
	case r := <-out:
		return r
	case <-time.After(within):
		t.Fatalf("handleWait did not respond within %v", within)
		return protocol.Response{}
	}
}

func TestWaitOnPID(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	c, sess := newTestController(t)
	_ = c

	// A real process whose exit the test can watch.
	proc := exec.Command("sleep", "1")
	if err := proc.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := proc.Process.Pid
	go proc.Wait() // reap when it exits

	start := time.Now()
	r := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitPID: pid, TimeoutS: 10}, 5*time.Second)
	if r.State != "exited" {
		t.Fatalf("expected state exited, got %q", r.State)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Errorf("returned too early (%v) — should have blocked until the process exited", elapsed)
	}
}

func TestWaitOnPIDTimeout(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	c, sess := newTestController(t)
	_ = c

	proc := exec.Command("sleep", "30")
	if err := proc.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	defer func() { proc.Process.Kill(); proc.Wait() }()

	r := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitPID: proc.Process.Pid, TimeoutS: 1}, 5*time.Second)
	if r.State != "timeout" {
		t.Fatalf("expected timeout, got %q", r.State)
	}
}

func TestWaitOnSeq(t *testing.T) {
	t.Parallel()
	d := &Daemon{}
	c, sess := newTestController(t)

	// Kick off a ~2s command, then gate on its completion via wait --seq.
	res := runCmd(t, c, sess, 1, "sleep 2 && echo seq-done", false, 15*time.Second)

	r := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, Seq: 1, TimeoutS: 12}, 12*time.Second)
	if r.State != protocol.StateDone {
		t.Fatalf("expected done, got state=%q", r.State)
	}
	if r.RC == nil || *r.RC != 0 {
		t.Fatalf("expected rc 0, got %v", r.RC)
	}
	waitDone(t, res, 5*time.Second) // drain the command monitor
}

func TestWaitFileMatch(t *testing.T) {
	t.Parallel()
	_, sess := newTestController(t)
	d := &Daemon{}
	dir := t.TempDir()
	sess.SetCWD(dir)
	log := filepath.Join(dir, "bench.log")

	go func() {
		time.Sleep(700 * time.Millisecond)
		f, _ := os.Create(log)
		f.WriteString("warming up\nstep 1\n")
		f.Sync()
		time.Sleep(700 * time.Millisecond)
		f.WriteString("step 2\nRESULT DONE ok")
		f.Close()
	}()
	r := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "bench.log", WaitMatch: `DONE|FAILED`, TimeoutS: 10}, 12*time.Second)
	if r.State != "matched" || len(r.DataLines) != 1 || r.DataLines[0] != "RESULT DONE ok" {
		t.Fatalf("expected the matching line, got %+v", r)
	}

	r = waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "never.log", TimeoutS: 1}, 5*time.Second)
	if r.State != "timeout" {
		t.Fatalf("missing file should time out, got %+v", r)
	}
}

// waitLeft runs handleWait for a client that goes away after the request was
// taken, and fails unless the handler returns soon after, having answered
// nothing: there is nobody to answer.
func waitLeft(t *testing.T, d *Daemon, sess *Session, req *protocol.Request) {
	t.Helper()
	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	answered := make(chan protocol.Response, 1)
	go func() {
		var r protocol.Response
		if err := protocol.NewDecoder(cli).Decode(&r); err == nil {
			answered <- r
		}
	}()
	ctx, leave := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		d.handleWait(ctx, protocol.NewEncoder(srv), sess, req)
	}()
	select {
	case <-returned:
		t.Fatalf("wait %+v returned before its client left", req)
	case r := <-answered:
		t.Fatalf("wait %+v answered %+v before its client left", req, r)
	case <-time.After(700 * time.Millisecond): // several ticks of every wait loop
	}
	leave()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatalf("wait %+v was still running 5s after its client left (its own deadline is %ds away)", req, req.TimeoutS)
	}
	select {
	case r := <-answered:
		t.Errorf("wait %+v answered a client that had left: %+v", req, r)
	default:
	}
}

// A wait ends when the client that asked for it is gone, whichever thing it
// waits for and however far away its own deadline is.
func TestWaitEndsWhenItsClientLeaves(t *testing.T) {
	t.Parallel()
	c, sess := newTestController(t)
	d := &Daemon{controller: c}
	dir := t.TempDir()
	sess.SetCWD(dir)

	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	defer func() { proc.Process.Kill(); proc.Wait() }()
	waitLeft(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitPID: proc.Process.Pid, TimeoutS: 3600})

	waitLeft(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "never.log", TimeoutS: 3600})
	if err := os.WriteFile(filepath.Join(dir, "quiet.log"), []byte("nothing yet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitLeft(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "quiet.log", WaitMatch: "DONE", TimeoutS: 3600})

	runCmd(t, c, sess, 1, "sleep 60", false, 90*time.Second)
	waitLeft(t, d, sess, &protocol.Request{Op: protocol.OpWait, Seq: 1, TimeoutS: 3600})
}

// A timeout is refused outside 0..protocol.MaxTimeoutS, on wait and on exec
// alike, before anything is waited for or run: the largest value an int
// holds would otherwise overflow into a deadline in the past.
func TestTimeoutOutsideTheBoundIsRefused(t *testing.T) {
	c, sess := newTestController(t)
	d := &Daemon{controller: c}
	marker := filepath.Join(t.TempDir(), "ran")

	for _, secs := range []int{-1, protocol.MaxTimeoutS + 1, int(^uint(0) >> 1)} {
		w := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "never.log", TimeoutS: secs}, 5*time.Second)
		if w.Op != protocol.OpError || w.ErrorCode != "usage" {
			t.Errorf("wait with timeout_s %d = %+v, want error usage", secs, w)
		}
		e := execVia(t, d, sess, &protocol.Request{Op: protocol.OpExec, Cmd: "touch " + marker, TimeoutS: secs})
		if e.Op != protocol.OpError || e.ErrorCode != "usage" {
			t.Errorf("exec with timeout_s %d = %+v, want error usage", secs, e)
		}
	}
	if sess.Seq() != 0 {
		t.Errorf("a refused exec was given seq %d", sess.Seq())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a command with a refused timeout was run")
	}
	// The bound itself is accepted.
	if e := execVia(t, d, sess, &protocol.Request{Op: protocol.OpExec, Cmd: "true", TimeoutS: protocol.MaxTimeoutS}); e.Op != protocol.OpAck {
		t.Errorf("exec with timeout_s at the maximum = %+v, want ack", e)
	}
}

// wait --file never opens what it only has to find, and reads only regular
// files: a FIFO at the path, which a plain open would block on until some
// process wrote to it, is "exists" without --match and an error with it,
// both at once.
func TestWaitFileOnAFIFODoesNotBlock(t *testing.T) {
	_, sess := newTestController(t)
	d := &Daemon{}
	dir := t.TempDir()
	sess.SetCWD(dir)
	mkfifo(t, filepath.Join(dir, "pipe"))

	r := waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "pipe", TimeoutS: 60}, 5*time.Second)
	if r.Op != protocol.OpDone || r.State != "exists" {
		t.Errorf("wait --file on a FIFO = %+v, want exists", r)
	}
	r = waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: "pipe", WaitMatch: "DONE", TimeoutS: 60}, 5*time.Second)
	if r.Op != protocol.OpError || !strings.Contains(r.Error, "a FIFO") {
		t.Errorf("wait --file --match on a FIFO = %+v, want an error naming the FIFO", r)
	}
	// A directory is found, and is not something to match lines in.
	r = waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: ".", TimeoutS: 60}, 5*time.Second)
	if r.Op != protocol.OpDone || r.State != "exists" {
		t.Errorf("wait --file on a directory = %+v, want exists", r)
	}
	r = waitResp(t, d, sess, &protocol.Request{Op: protocol.OpWait, WaitFile: ".", WaitMatch: "DONE", TimeoutS: 60}, 5*time.Second)
	if r.Op != protocol.OpError || !strings.Contains(r.Error, "a directory") {
		t.Errorf("wait --file --match on a directory = %+v, want an error naming the directory", r)
	}
}

// A file that is replaced by a shorter one is read from its start again,
// and a line is matched once it is whole even when it arrived in two looks.
func TestFileTailFollowsGrowthAndReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	tail := &fileTail{path: path, re: regexp.MustCompile(`^RESULT (ok|failed)$`)}
	look := func(want string) {
		t.Helper()
		line, matched, err := tail.look()
		if err != nil || matched != (want != "") || line != want {
			t.Fatalf("look = %q, %v, %v; want %q", line, matched, err, want)
		}
	}
	look("") // not there yet
	if err := os.WriteFile(path, []byte("step 1\nRESULT o"), 0o600); err != nil {
		t.Fatal(err)
	}
	look("") // the last line is not whole, and does not match as it stands
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("k\n")
	f.Close()
	look("RESULT ok")

	if err := os.WriteFile(path, []byte("RESULT failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	look("RESULT failed")
}
