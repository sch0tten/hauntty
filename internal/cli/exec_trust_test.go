package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What `exec` does when the daemon at the other end of the socket does not
// follow the protocol: a host the operator does not control, a daemon that
// crashed mid-answer, a forward that died. In every case the caller gets one
// classified result, the command is sent exactly once, and nothing hangs.

// oneJSON parses stdout as the single JSON object a --json command prints.
func oneJSON(t *testing.T, stdout string) map[string]any {
	t.Helper()
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout is not one line of JSON:\n%s", stdout)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(stdout), &m); err != nil {
		t.Fatalf("stdout is not JSON (%v):\n%s", err, stdout)
	}
	return m
}

// silentExit reports whether err is the exit status of a command that has
// already printed its result: main prints nothing more for it.
func silentExit(err error, code int) bool {
	var ee *ExitError
	return errors.As(err, &ee) && ee.Silent && ee.Code == code
}

func intPtr(n int) *int { return &n }

func TestExecAnErrorInPlaceOfTheAck(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpError, Error: "exec: no pty"})
		return true
	})
	stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v, want the silent exit 1 of a result that was printed", err)
	}
	m := oneJSON(t, stdout)
	if m["state"] != "error" || m["error_code"] != "exec_failed" || !strings.Contains(m["error"].(string), "no pty") {
		t.Errorf("result = %v", m)
	}
	if _, has := m["rc"]; has {
		t.Errorf("a command that never started was given an exit code: %v", m)
	}

	// The text form names the daemon's error and prints no result line.
	stdout, _, err = runCLI(t, "exec", "-s", d.SID, "-t", "2", "true")
	if err == nil || !strings.Contains(err.Error(), "no pty") || strings.Contains(stdout, "rc:") {
		t.Errorf("text form: err=%v stdout=%q", err, stdout)
	}
	if n := len(d.requests(protocol.OpExec)); n != 2 {
		t.Errorf("the daemon saw %d exec requests for 2 command lines", n)
	}
}

// A busy session's refusal is a class of its own: the caller is told which
// command holds the session and what to do, and the request is not retried.
func TestExecBusyRefusalIsClassified(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpError, ErrorCode: "session_busy", QueuedBehind: 41, Error: "session main is busy: seq 41"})
		return true
	})
	stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	if m["error_code"] != "session_busy" || m["seq"] != float64(41) || !strings.Contains(m["hint"].(string), "hauntty spawn -s main") {
		t.Errorf("result = %v", m)
	}
	reqs := d.requests(protocol.OpExec)
	if len(reqs) != 1 || reqs[0].IfBusy != "fail" {
		t.Errorf("exec requests = %+v, want one, sent with if_busy=fail", reqs)
	}

	// --queue asks the daemon to queue instead: the field is left out.
	_, _, _ = runCLI(t, "exec", "-s", d.SID, "--json", "--queue", "-t", "2", "true")
	if reqs := d.requests(protocol.OpExec); len(reqs) != 2 || reqs[1].IfBusy != "" {
		t.Errorf("--queue still sent if_busy=%q", reqs[len(reqs)-1].IfBusy)
	}
}

func TestExecFramesThatAreNotTheProtocol(t *testing.T) {
	cases := []struct {
		name string
		ack  string
	}{
		{"not JSON", "this is not a frame\n"},
		{"JSON of another shape", "[1,2,3]\n"},
		{"cut off in the middle of a frame", `{"op":"ack","seq":`},
		{"one line larger than any legal frame", strings.Repeat("x", protocol.MaxFrameBytes+16) + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
				if req.Op != protocol.OpExec {
					return false
				}
				c.raw(tc.ack)
				c.Close()
				return true
			})
			stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
			if !silentExit(err, 1) {
				t.Errorf("err = %v", err)
			}
			m := oneJSON(t, stdout)
			if m["state"] != "error" || m["error_code"] != "exec_failed" || !strings.Contains(m["error"].(string), "read ack") {
				t.Errorf("result = %v", m)
			}
			if _, has := m["rc"]; has {
				t.Errorf("an exit code was reported for a command with no verdict: %v", m)
			}
			// The command was written once. Whether it started is unknown,
			// so it must not be written again.
			if n := len(d.requests(protocol.OpExec)); n != 1 {
				t.Errorf("the daemon saw %d exec requests", n)
			}
		})
	}
}

// The connection dies after the ack: the command runs on. The client
// re-attaches by sequence number on a new connection and reports the real
// verdict. It never sends the command a second time.
func TestExecLostConnectionIsCollectedBySeqNotResent(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpExec:
			c.send(&protocol.Response{Op: protocol.OpAck, Seq: 7})
			c.Close()
			return true
		case protocol.OpWait:
			c.send(&protocol.Response{Op: protocol.OpDone, Seq: req.Seq, RC: intPtr(3), State: protocol.StateDone, CWD: "/srv"})
			return true
		}
		return false
	})
	stdout, stderr, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "systemctl restart app")
	if err != nil {
		t.Fatalf("err = %v, stderr: %s", err, stderr)
	}
	m := oneJSON(t, stdout)
	if m["state"] != "done" || m["rc"] != float64(3) || m["seq"] != float64(7) || m["reattached"] != true || m["cwd"] != "/srv" {
		t.Errorf("result = %v", m)
	}
	if n := len(d.requests(protocol.OpExec)); n != 1 {
		t.Fatalf("the command was sent %d times", n)
	}
	waits := d.requests(protocol.OpWait)
	if len(waits) != 1 || waits[0].Seq != 7 || waits[0].SID != d.SID {
		t.Errorf("re-attach asked for %+v, want one wait on seq 7 of %s", waits, d.SID)
	}
}

// The verdict cannot be collected either: the result says "detached", with
// the command that picks it up later. It is not an error with rc, and not
// a bare EOF.
func TestExecLostConnectionThatCannotReattachIsDetached(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpExec:
			c.send(&protocol.Response{Op: protocol.OpAck, Seq: 7})
			c.Close()
			return true
		case protocol.OpWait:
			c.send(&protocol.Response{Op: protocol.OpError, Error: "wait: the daemon was restarted"})
			return true
		}
		return false
	})
	stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
	if !silentExit(err, 1) {
		t.Errorf("err = %v", err)
	}
	m := oneJSON(t, stdout)
	if m["state"] != "detached" || m["error_code"] != "transport_lost" || m["seq"] != float64(7) {
		t.Errorf("result = %v", m)
	}
	if hint, _ := m["hint"].(string); !strings.Contains(hint, "hauntty wait -s main --seq 7") || !strings.Contains(hint, "hauntty read -s main --seq 7") {
		t.Errorf("the hint does not say how to collect seq 7: %q", m["hint"])
	}
	if _, has := m["rc"]; has {
		t.Errorf("a detached command was given an exit code: %v", m)
	}
	if n := len(d.requests(protocol.OpExec)); n != 1 {
		t.Errorf("the command was sent %d times", n)
	}

	// Text form: the error says the command is not lost and how to collect it.
	_, _, err = runCLI(t, "exec", "-s", d.SID, "-t", "2", "true")
	if err == nil || !strings.Contains(err.Error(), "the command is not lost") || !strings.Contains(err.Error(), "--seq 7") {
		t.Errorf("text form: %v", err)
	}
}

// A daemon's exit code becomes this process's exit status under --raw. A
// value that is not an exit status must not wrap around into "success".
func TestExecRawClampsAnExitCodeThatIsNotOne(t *testing.T) {
	for _, rc := range []int{256, 512, 70000, -1, -256} {
		d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
			switch req.Op {
			case protocol.OpExec:
				c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
				c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: intPtr(rc), StdoutLines: 1})
				return true
			case protocol.OpRead:
				c.send(&protocol.Response{Op: protocol.OpData, Seq: 1, DataLines: []string{"out"}})
				return true
			}
			return false
		})
		stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--raw", "-t", "2", "true")
		if !silentExit(err, 255) {
			t.Errorf("rc %d from the daemon: err = %v, want exit 255", rc, err)
		}
		if stdout != "out\n" {
			t.Errorf("rc %d: --raw stdout = %q, want the command's output and nothing else", rc, stdout)
		}
	}
}

// The daemon says there is output and then refuses the read. The result
// keeps the count and carries the command that reads the stream; it does
// not present an empty stdout as if that were what the command printed.
func TestExecOutputThatCannotBeInlinedKeepsItsReference(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		switch req.Op {
		case protocol.OpExec:
			c.send(&protocol.Response{Op: protocol.OpAck, Seq: 5})
			c.send(&protocol.Response{Op: protocol.OpStatus, Seq: 5, State: protocol.StateRunning})
			c.send(&protocol.Response{Op: protocol.OpPrompt, Seq: 5, Prompt: "Continue? [y/N]"})
			c.send(&protocol.Response{Op: protocol.OpDone, Seq: 5, RC: intPtr(0), StdoutLines: 2, StderrLines: 1})
			return true
		case protocol.OpRead:
			c.send(&protocol.Response{Op: protocol.OpError, Error: "read: no such record"})
			return true
		}
		return false
	})
	stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
	if err != nil {
		t.Fatal(err)
	}
	m := oneJSON(t, stdout)
	if m["stdout_lines"] != float64(2) || m["stdout"] != nil || m["stdout_ref"] != "hauntty read -s main --seq 5 --stream stdout" {
		t.Errorf("stdout: %v", m)
	}
	if m["stderr"] != nil || m["stderr_ref"] != "hauntty read -s main --seq 5 --stream stderr" {
		t.Errorf("stderr: %v", m)
	}
	if p, _ := m["prompts"].([]any); len(p) != 1 || p[0] != "Continue? [y/N]" {
		t.Errorf("prompts: %v", m["prompts"])
	}
}

// A host ref runs in whatever session is that host's primary, which may be
// another agent's shell. The caller is told so, and the result says how the
// ref was resolved.
func TestExecThroughAHostRefSaysWhoseSessionItIs(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
		c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: intPtr(0)})
		return true
	})
	host := "node-" + d.SID // unique in the socket directory of this test run
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "theirs", Host: host, User: "ops", Primary: true, Alive: true}}

	stdout, stderr, err := runCLI(t, "exec", "-s", host, "-t", "2", "true")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "is a host ref") || !strings.Contains(stderr, `"theirs"`) || !strings.Contains(stderr, "hauntty spawn -s "+d.SID) {
		t.Errorf("no warning that the host's primary may be another agent's: %q", stderr)
	}
	if !strings.Contains(stdout, "rc: 0\n") {
		t.Errorf("stdout = %q", stdout)
	}
	if reqs := d.requests(protocol.OpExec); len(reqs) != 1 || reqs[0].SID != d.SID {
		t.Errorf("exec was routed to %+v, want the primary %s", reqs, d.SID)
	}

	stdout, _, err = runCLI(t, "exec", "-s", host, "--json", "-t", "2", "true")
	if err != nil {
		t.Fatal(err)
	}
	if m := oneJSON(t, stdout); m["resolved_via"] != "host" || m["session_name"] != "theirs" {
		t.Errorf("result = %v", m)
	}
}
