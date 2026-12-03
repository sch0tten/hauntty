package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A `done` frame with no exit code was read as rc 0: `exec --json` said
// state done, rc 0, and `--raw` exited 0, on the word of a daemon that had
// said nothing about how the command ended. It is rc -1 with an error, as
// the fan-out paths already treat it.
func TestExecDoneWithoutAnExitCodeIsNotSuccess(t *testing.T) {
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpExec {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
		c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1})
		return true
	})
	stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
	if err != nil {
		t.Fatalf("exec --json: %v", err)
	}
	m := oneJSON(t, stdout)
	if m["rc"] != float64(-1) || !strings.Contains(strings.ToLower(asString(m["error"])), "without an exit code") {
		t.Errorf("a verdict with no exit code: rc %v, error %v; want rc -1 and the reason", m["rc"], m["error"])
	}
	_, stderr, err := runCLI(t, "exec", "-s", d.SID, "--raw", "-t", "2", "true")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 255 {
		t.Errorf("--raw: err %v; want exit 255 for a verdict with no exit code", err)
	}
	if !strings.Contains(stderr, "without an exit code") {
		t.Errorf("--raw says nothing about the missing exit code on stderr: %q", stderr)
	}
}

// Only an ack with a sequence number starts a command's follow-up. Any other
// frame taken for one would start it wrongly: `{}` gives seq 0, and whatever
// comes next is then read as that command's result.
func TestExecTakesOnlyAnAckForTheAck(t *testing.T) {
	for name, first := range map[string]string{
		"an empty object":       "{}\n",
		"a done frame":          `{"op":"done","rc":0}` + "\n",
		"an ack with no seq":    `{"op":"ack"}` + "\n",
		"an ack with a bad seq": `{"op":"ack","seq":-4}` + "\n",
		"a list answer":         `{"op":"sessions","sessions":[]}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			sent := 0
			d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
				if req.Op != protocol.OpExec {
					return false
				}
				sent++
				c.raw(first)
				rc := 0
				c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: &rc})
				return true
			})
			stdout, _, err := runCLI(t, "exec", "-s", d.SID, "--json", "-t", "2", "true")
			if err == nil {
				t.Fatalf("accepted as an ack; printed %s", stdout)
			}
			if !strings.Contains(err.Error(), "where an ack") {
				t.Errorf("err = %v", err)
			}
			if sent != 1 {
				t.Errorf("the command was sent %d times", sent)
			}
		})
	}
}

// uninstall took the word "done" anywhere in the host's output as its
// confirmation, so a failed removal whose error text contained it (a home
// directory named donegal) was reported as "hauntty removed".
func TestUninstallIsConfirmedByTheLastLineOnly(t *testing.T) {
	useStateDir(t)
	ssh := installFakeSSH(t)
	ssh.reply(2, "rm: cannot remove '/home/donegal/.hauntty/hauntty.log': Permission denied\n", 1)
	stdout, _, err := runCLI(t, "uninstall", "donegal@node01.invalid")
	if err == nil || strings.Contains(stdout, "hauntty removed from") {
		t.Fatalf("a failed removal was reported as done: err %v\n%s", err, stdout)
	}
	if !strings.Contains(err.Error(), "cleanup may have failed") || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("err = %v; want the host's own message", err)
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
