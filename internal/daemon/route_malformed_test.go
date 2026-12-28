package daemon

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// routeRaw opens a connection and writes bytes that are not built by the
// protocol package.
func routeRaw(t *testing.T, h *routeHost, payload string) *routeClient {
	t.Helper()
	c := h.dial(t)
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write: %v", err)
	}
	return c
}

// Bytes that are not a request frame cost the connection that sent them and
// nothing else. No such frame is ever run as a command, however much of it
// reads like one; the daemon answers the next client as before.
func TestRouteMalformedFramesAreNeverRun(t *testing.T) {
	h := routeStart(t, 0)
	marker := filepath.Join(t.TempDir(), "ran")
	exec := `{"op":"exec","cmd":"touch ` + marker + `"`

	cases := map[string]string{
		"not JSON":                         "run touch " + marker + "\n",
		"a JSON string":                    `"exec"` + "\n",
		"a JSON array":                     `["exec","touch ` + marker + `"]` + "\n",
		"op of the wrong type":             `{"op":7,"cmd":"touch ` + marker + `"}` + "\n",
		"seq of the wrong type":            exec + `,"seq":"one"}` + "\n",
		"timeout of the wrong type":        exec + `,"timeout_s":"soon"}` + "\n",
		"stdin that is not base64":         exec + `,"stdin":"***"}` + "\n",
		"an unterminated object":           exec + "\n",
		"an unterminated string":           `{"op":"exec","cmd":"touch ` + marker + "\n",
		"two objects on one line":          exec + `}{"op":"list"}` + "\n",
		"text after the object":            exec + `} and more` + "\n",
		"an empty line":                    "\n",
		"NUL bytes":                        "\x00\x00\x00\x00\n",
		"a number beyond the integer type": exec + `,"seq":99999999999999999999999999}` + "\n",
	}
	for name, payload := range cases {
		c := routeRaw(t, h, payload)
		// The writer keeps its side open: the daemon has to end this itself.
		frames := c.closed(10 * time.Second)
		for _, f := range frames {
			if f.Op != protocol.OpError {
				t.Errorf("%s: the daemon answered %q to a malformed frame: %+v", name, f.Op, f)
			}
		}
		if len(frames) > 1 {
			t.Errorf("%s: %d frames in answer to one malformed frame", name, len(frames))
		}
		if routeExists(marker) {
			t.Fatalf("%s: the frame was run as a command", name)
		}
		if s := h.routeSessions(t)[h.primary]; s.LastSeq != 0 || s.RunningSeq != 0 || !s.Alive {
			t.Fatalf("%s: the session changed: %+v", name, s)
		}
	}

	// A frame cut off by its sender (the connection closes mid-line) is the
	// same: what arrived is not a request.
	half := routeRaw(t, h, `{"op":"exec","cmd":"touch `+marker)
	if uc, ok := half.conn.(*net.UnixConn); ok {
		uc.CloseWrite()
	}
	if frames := half.closed(10 * time.Second); len(frames) != 0 {
		t.Errorf("a half-written frame was answered: %+v", frames)
	}
	if routeExists(marker) {
		t.Fatal("a half-written frame was run as a command")
	}

	// Frames the decoder accepts but that name no operation are answered,
	// and the connection goes on.
	for _, payload := range []string{"null\n", "{}\n", `{"cmd":"touch ` + marker + `"}` + "\n"} {
		c := routeRaw(t, h, payload)
		if r := c.recv(10 * time.Second); r.Op != protocol.OpError || !strings.Contains(r.Error, "unknown op") {
			t.Errorf("%q = %+v, want unknown op", payload, r)
		}
		if r := c.do(&protocol.Request{Op: protocol.OpList}); r.Op != protocol.OpSessions {
			t.Errorf("after %q the connection is not usable: %+v", payload, r)
		}
	}
	if routeExists(marker) {
		t.Fatal("a frame with no op was run as a command")
	}

	// The daemon still runs commands for a well-formed client.
	if _, done := h.dial(t).run("", "touch "+marker); done.RC == nil || *done.RC != 0 || !routeExists(marker) {
		t.Fatalf("after the malformed frames a real command did not run: %+v", done)
	}
}

// A line longer than the largest legal frame ends its connection once the
// limit is reached: the daemon does not keep reading (and holding) what a
// peer sends without a newline. Other connections are served meanwhile.
func TestRouteOverlongLineEndsItsConnection(t *testing.T) {
	t.Parallel()
	h := routeStart(t, 0)
	c := h.dial(t)
	other := h.dial(t)

	chunk := []byte(strings.Repeat("a", 1<<20))
	sent, ended := 0, false
	c.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
	// Twice the limit at most: a daemon that reads for ever accepts all of it.
	for sent < 2*protocol.MaxFrameBytes {
		n, err := c.conn.Write(chunk)
		sent += n
		if err != nil {
			ended = true
			break
		}
		if sent == 8<<20 {
			// Mid-way: the daemon is busy with this line and still answers.
			if r := other.do(&protocol.Request{Op: protocol.OpList}); r.Op != protocol.OpSessions {
				t.Fatalf("list while another connection sends an endless line: %+v", r)
			}
		}
	}
	if !ended {
		// The writes fitted in buffers; the read side tells.
		if frames := c.closed(20 * time.Second); len(frames) != 0 {
			t.Errorf("an over-long line was answered with frames: %+v", frames)
		}
	}
	if sent < protocol.MaxFrameBytes/2 {
		t.Errorf("the connection ended after only %d bytes: a legal frame may be up to %d", sent, protocol.MaxFrameBytes)
	}
	if _, done := other.run("", "echo after-the-long-line"); done.RC == nil || *done.RC != 0 {
		t.Errorf("the daemon does not run commands after an over-long line: %+v", done)
	}
}

// Connections that stop mid-frame and stay open hold nothing but themselves:
// with many of them parked, a new client is served at once.
func TestRouteStalledConnectionsDoNotBlockOthers(t *testing.T) {
	h := routeStart(t, 0)
	for i := 0; i < 40; i++ {
		routeRaw(t, h, `{"op":"exec","cmd":"echo never`)
	}
	start := time.Now()
	c := h.dial(t)
	if _, done := c.run("", "echo served"); done.RC == nil || *done.RC != 0 {
		t.Fatalf("with 40 stalled connections open: %+v", done)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("a command took %v with 40 stalled connections open", took)
	}
	if s := h.routeSessions(t)[h.primary]; s.LastSeq != 1 {
		t.Errorf("last_seq = %d, want 1: a stalled half frame was run", s.LastSeq)
	}
}
