package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func readVia(t *testing.T, d *Daemon, sess *Session, seq int, stream string) protocol.Response {
	t.Helper()
	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	go d.handleRead(protocol.NewEncoder(srv), sess, &protocol.Request{Op: protocol.OpRead, Seq: seq, Stream: stream})
	var r protocol.Response
	if err := protocol.NewDecoder(cli).Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

// The masks are written when the command completes. Until then the record on
// disk holds what the command printed, secret included, so read refuses it.
func TestMaskedOutputIsNotReadableBeforeItIsMasked(t *testing.T) {
	d, _ := newTestDaemon(t, 0)
	sess, err := NewSession(d.BaseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Kill() })
	d.controller.AddSession(sess)
	d.controller.PrimarySID = sess.SID

	const secret = "hunter2-SUPER-SECRET-TOKEN"
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	res := &cmdResult{done: make(chan protocol.Response, 1)}
	dec := protocol.NewDecoder(cli)
	go func() {
		for {
			var r protocol.Response
			if err := dec.Decode(&r); err != nil {
				return
			}
			if r.Op == protocol.OpDone {
				res.done <- r
			}
		}
	}()
	hold, release := held(t)
	cmd := "cat; " + hold
	if err := sess.ExecWith(1, cmd, ExecOptions{Stdin: []byte(secret + "\n"), Quiet: true}); err != nil {
		t.Fatal(err)
	}
	d.controller.ExecCommandRedacted(sess, 1, cmd, protocol.NewEncoder(srv), false, 20*time.Second,
		RedactOptions{Secrets: stdinSecrets([]byte(secret + "\n"))})

	// Wait until the secret really is on disk, unmasked, mid-command.
	stdout := filepath.Join(sess.Dir, "cmd.1", "stdout")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, _ := os.ReadFile(stdout); strings.Contains(string(b), secret) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never wrote its output")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, stream := range []string{"stdout", "stderr"} {
		r := readVia(t, d, sess, 1, stream)
		if r.Op != protocol.OpError || strings.Contains(strings.Join(r.DataLines, "\n"), secret) {
			t.Fatalf("read of %s while unmasked: op=%s lines=%q", stream, r.Op, r.DataLines)
		}
	}
	if r := readVia(t, d, sess, 1, "cmdline"); r.Op != protocol.OpData {
		t.Errorf("cmdline should stay readable: %+v", r)
	}

	release()
	done := waitDone(t, res, 15*time.Second)
	if done.Redactions == 0 {
		t.Fatalf("nothing was masked: %+v", done)
	}
	r := readVia(t, d, sess, 1, "stdout")
	if r.Op != protocol.OpData {
		t.Fatalf("read after completion: %+v", r)
	}
	if out := strings.Join(r.DataLines, "\n"); strings.Contains(out, secret) || out == "" {
		t.Errorf("after completion the output should be served, masked: %q", out)
	}
}

// When the masks cannot be written the record is withheld, not served as is.
func TestFailedMaskingWithholdsTheRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write a read-only file")
	}
	dir := t.TempDir()
	rec := filepath.Join(dir, "stdout")
	if err := os.WriteFile(rec, []byte("token=hunter2secret\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if n, err := redactFile(rec, []string{"hunter2secret"}, false); err == nil {
		t.Fatalf("a rewrite that cannot happen reported success (n=%d)", n)
	}
	if n, err := redactFile(filepath.Join(dir, "absent"), []string{"x"}, false); n != 0 || err != nil {
		t.Errorf("a stream the command never wrote: n=%d err=%v", n, err)
	}
}
