package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// FuzzServeFrames drives the daemon's request loop with arbitrary frames, as
// a peer on its socket can send them: a daemon started in this process
// (Start, a primary session on a real bash, its socket in the test run's
// private root), one connection per input, the input's lines written as
// frames, then the write side closed. The properties:
//
//   - no panic: a request that panics is recovered by the daemon and costs
//     the connection, so the count of recovered panics must not move;
//   - every frame is answered or the connection is closed: each request up
//     to the first one that holds the connection (lease, watch, wait) or
//     that is not a frame gets at least one answer, and the daemon closes
//     the connection once the client has closed its side;
//   - the daemon is still serving afterwards, with its primary session.
//
// Frames whose op would reach outside the test's directory are not sent:
// see fuzzWithheld. Everything a delivered op can write is in the daemon's
// state directory, which is in the run's private root, and the package
// directory is checked not to have changed.
//
//	go test ./internal/daemon -run '^$' -fuzz FuzzServeFrames -fuzztime 30s
func FuzzServeFrames(f *testing.F) {
	for _, seed := range []string{
		`{"op":"list"}`,
		`{"op":"read","seq":1,"stream":"stdout","offset":0,"limit":10}` + "\n" + `{"op":"read","seq":-1,"stream":"../../x","offset":-1}`,
		`{"op":"poll","seq":0}` + "\n" + `{"op":"peek","lines":-5}` + "\n" + `{"op":"read","seq":99999999999,"stream":"cmdline"}`,
		`{"op":"health"}` + "\n" + `{"op":"capabilities"}` + "\n" + `{"op":"nope"}`,
		`{"op":"wait","seq":7,"timeout_s":1}`,
		`{"op":"wait","wait_pid":1,"timeout_s":-1}`,
		`{"op":"lease","client":"x"}` + "\n" + `{"op":"list"}`,
		`{"op":"watch","sid":"0a1b2c3d"}`,
		`{"op":"read","sid":"no-such-session"}` + "\n" + `{"op":"poll","sid":"../.."}`,
		`{"op":"exec","cmd":"touch /tmp/never"}` + "\n" + `{"op":"list"}`,
		`{"op":1}`, `[]`, `null`, `{`, "\n\n", "\x00\xff", `{"op":"list"}` + "\r\n" + `{"op":"list"}`,
	} {
		f.Add([]byte(seed))
	}

	sock := fuzzDaemon(f)
	pkgBefore := fuzzDirNames(f, ".")

	f.Fuzz(func(t *testing.T, data []byte) {
		frames, answered := fuzzFrames(data)
		panics := recoveredPanics.Load()

		conn, err := protocol.DialDaemonTimeout(sock, 5*time.Second)
		if err != nil {
			t.Fatalf("dial the daemon: %v", err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(30 * time.Second))
		if _, err := conn.Write(frames); err != nil && !errors.Is(err, net.ErrClosed) && !isPeerGone(err) {
			t.Fatalf("write the frames: %v", err)
		}
		if err := conn.(*net.UnixConn).CloseWrite(); err != nil && !isPeerGone(err) {
			t.Fatalf("close the write side: %v", err)
		}
		replies, err := io.ReadAll(conn)
		if err != nil && !isPeerGone(err) {
			t.Fatalf("the daemon did not close the connection after the client closed its side: %v (frames %q)", err, frames)
		}
		if got := countResponses(replies); got < answered {
			t.Fatalf("%d of the %d frames that must be answered were answered (frames %q, replies %q)", got, answered, frames, replies)
		}
		if n := recoveredPanics.Load(); n != panics {
			t.Fatalf("a request panicked the handler (frames %q)", frames)
		}

		c, err := protocol.DialDaemonTimeout(sock, 5*time.Second)
		if err != nil {
			t.Fatalf("the daemon stopped serving: %v", err)
		}
		c.SetDeadline(time.Now().Add(10 * time.Second))
		resp, err := protocol.SendRequest(c, &protocol.Request{Op: protocol.OpList})
		c.Close()
		if err != nil || resp.Op != protocol.OpSessions || len(resp.Sessions) != 1 {
			t.Fatalf("the daemon after the frames: %+v, %v", resp, err)
		}
		if after := fuzzDirNames(t, "."); !slices.Equal(after, pkgBefore) {
			t.Fatalf("the package directory changed: %q, was %q", after, pkgBefore)
		}
	})
}

// fuzzWithheld are the ops whose frames are not sent, because serving them
// would reach outside the test's directory: running a command in the
// session's shell (exec, input), writing a file where the request says
// (push), reading one as root (pull --sudo, so pull), starting or ending
// shells (spawn, kill), a census that probes the machine (inventory), and
// every guest op (on a hypervisor the machine's libvirt is real).
var fuzzWithheld = map[string]bool{
	protocol.OpExec: true, protocol.OpInput: true, protocol.OpPush: true, protocol.OpPull: true,
	protocol.OpSpawn: true, protocol.OpKill: true, protocol.OpInventory: true,
	protocol.OpGuestList: true, protocol.OpGuestExec: true, protocol.OpGuestDeploy: true,
	protocol.OpGuestPush: true, protocol.OpGuestPull: true, protocol.OpGuestSSHKeys: true,
}

// fuzzHolding are the ops that may hold the connection: after one of them
// the frames that follow are not sent, and it need not be answered (a wait
// ends without an answer when its client leaves, a watch answers with the
// terminal's bytes).
var fuzzHolding = map[string]bool{protocol.OpLease: true, protocol.OpWatch: true, protocol.OpWait: true}

// Every op the daemon routes is either sent or withheld on purpose: a new op
// is not fuzzed, or withheld, by accident.
func TestEveryRouteIsClassifiedForTheFuzzer(t *testing.T) {
	sent := map[string]bool{protocol.OpList: true, protocol.OpPoll: true, protocol.OpRead: true, protocol.OpPeek: true,
		protocol.OpHealth: true, protocol.OpCaps: true, protocol.OpLease: true, protocol.OpWatch: true, protocol.OpWait: true}
	for op := range routes {
		if sent[op] == fuzzWithheld[op] {
			t.Errorf("op %q is %s", op, map[bool]string{true: "both sent and withheld", false: "neither sent nor withheld"}[sent[op]])
		}
	}
}

// fuzzFrames returns the frames to send for one input, and how many of them
// must be answered. Lines are cut the way the daemon's decoder cuts them
// (bufio.ScanLines), and each is decoded the way it does: a withheld op is
// dropped; the first line that does not decode ends the input, since the
// daemon closes the connection there; an op that may hold the connection is
// the last frame sent.
func fuzzFrames(data []byte) (frames []byte, answered int) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), protocol.MaxFrameBytes)
	var out bytes.Buffer
	for sc.Scan() {
		line := sc.Bytes()
		var req protocol.Request
		if err := json.Unmarshal(line, &req); err != nil {
			out.Write(line)
			out.WriteByte('\n')
			break
		}
		if fuzzWithheld[req.Op] {
			continue
		}
		out.Write(line)
		out.WriteByte('\n')
		if fuzzHolding[req.Op] {
			break
		}
		answered++
	}
	return out.Bytes(), answered
}

// countResponses counts the leading lines of replies that are response
// frames; a watch's terminal bytes, if any, come after them.
func countResponses(replies []byte) int {
	n := 0
	for _, line := range bytes.Split(replies, []byte("\n")) {
		var r protocol.Response
		if len(line) == 0 || json.Unmarshal(line, &r) != nil || r.Op == "" {
			break
		}
		n++
	}
	return n
}

// isPeerGone is the end of a connection the daemon closed first. A
// deadline is not: it is the daemon not closing it.
func isPeerGone(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENOTCONN)
}

// fuzzDaemon starts the daemon the fuzzer talks to, with no orphan grace (a
// lease frame must not start a countdown), and returns its own socket.
func fuzzDaemon(tb testing.TB) string {
	tb.Helper()
	base := testenv.ShortDir(tb)
	d := New(base)
	d.OrphanGrace = 0
	started := make(chan error, 1)
	go func() { started <- d.Start() }()
	tb.Cleanup(func() {
		d.Shutdown()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			tb.Error("the fuzzed daemon did not stop within 10s")
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-started:
			tb.Fatalf("the daemon did not start: %v", err)
		default:
		}
		if socks, _ := filepath.Glob(filepath.Join(base, "*", protocol.DaemonSocketName)); len(socks) == 1 {
			if c, err := protocol.DialDaemonTimeout(socks[0], time.Second); err == nil {
				c.Close()
				return socks[0]
			}
		}
		if time.Now().After(deadline) {
			tb.Fatal("the daemon did not listen within 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func fuzzDirNames(tb testing.TB, dir string) []string {
	tb.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != "testdata" { // go test writes a failing input there
			names = append(names, e.Name())
		}
	}
	return names
}
