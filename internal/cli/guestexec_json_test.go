package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// `guest exec --json`: a failure is one JSON object on stdout, with the
// error_code the daemon gave it (a daemon too old to give one falls back to
// guest_exec_failed), exactly as a success is one object. Text mode keeps
// its stderr line.
func TestGuestExecJSONFailuresAreJSON(t *testing.T) {
	for _, tc := range []struct {
		name, code, msg string
		want            string
	}{
		{"deadline", protocol.ErrGuestDeadline, "command did not finish within 3s (it may still be running in the guest)", protocol.ErrGuestDeadline},
		{"unpack bound", protocol.ErrGuestUnpackBound, "the command ran (exit 0), but its output unpacks to more than 4 MiB", protocol.ErrGuestUnpackBound},
		{"libvirt's message limit", protocol.ErrGuestReplyTooLarge, "guest-agent reply exceeded libvirt's message limit", protocol.ErrGuestReplyTooLarge},
		{"channel broken", protocol.ErrGuestChannelBroken, "libvirt holds this domain's guest-agent channel in an error state", protocol.ErrGuestChannelBroken},
		{"agent down", protocol.ErrGuestAgentUnavailable, "guest web01: the guest agent is not answering", protocol.ErrGuestAgentUnavailable},
		{"a daemon that gives no code", "", "something failed", "guest_exec_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
				if req.Op != protocol.OpGuestExec {
					return false
				}
				c.send(&protocol.Response{Op: protocol.OpError, ErrorCode: tc.code, Error: tc.msg})
				return true
			})
			stdout, _, err := runCLI(t, "guest", "exec", "-s", d.SID, "--vm", "web01", "--json", "-t", "3", "sleep 30")
			if err == nil {
				t.Fatal("a failure exited 0")
			}
			var je jsonError
			if derr := json.Unmarshal([]byte(stdout), &je); derr != nil {
				t.Fatalf("stdout is not one JSON object: %q (%v)", stdout, derr)
			}
			if je.State != "error" || je.ErrorCode != tc.want || !strings.Contains(je.Error, tc.msg) {
				t.Errorf("%+v", je)
			}
			if code, silent := ExitCode(err); code != 1 || !silent {
				t.Errorf("exit %d silent=%v", code, silent)
			}
		})
	}
	t.Run("no --vm", func(t *testing.T) {
		d := startScriptedDaemon(t, nil)
		stdout, _, _ := runCLI(t, "guest", "exec", "-s", d.SID, "--json", "true")
		var je jsonError
		if err := json.Unmarshal([]byte(stdout), &je); err != nil || je.ErrorCode != "usage" {
			t.Errorf("stdout %q: %+v %v", stdout, je, err)
		}
	})
	t.Run("text mode", func(t *testing.T) {
		d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
			if req.Op != protocol.OpGuestExec {
				return false
			}
			c.send(&protocol.Response{Op: protocol.OpError, ErrorCode: protocol.ErrGuestDeadline, Error: "command did not finish within 3s"})
			return true
		})
		stdout, _, err := runCLI(t, "guest", "exec", "-s", d.SID, "--vm", "web01", "sleep 30")
		if err == nil || stdout != "" || !strings.Contains(err.Error(), "did not finish within 3s") {
			t.Errorf("stdout %q err %v", stdout, err)
		}
	})
}

// A result cut in the guest says, in the text form, how much was written
// and how much came back.
func TestGuestExecCutIsSaid(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpGuestExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpGuestExec, Guest: &protocol.GuestResult{VM: "web01", Transport: "guest-agent", RC: 3, Truncated: true,
			Stdout: []string{"x"}, Cut: &protocol.GuestCut{Bound: protocol.MaxGuestReply, StdoutBytes: 8 << 20, StdoutReturned: 2306048, StderrBytes: 0, StderrReturned: 0}}})
		return true
	})
	stdout, _, err := runCLI(t, "guest", "exec", "-s", d.SID, "--vm", "web01", "cat big")
	if err != nil || !strings.Contains(stdout, "stdout 2306048 of 8388608 bytes") || !strings.Contains(stdout, "rc: 3") {
		t.Errorf("%q %v", stdout, err)
	}
}
