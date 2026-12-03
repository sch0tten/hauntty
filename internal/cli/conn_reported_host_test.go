package cli

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The operator connected to ops@192.0.2.10, and the daemon there reports its
// host as db01, a machine this client never connected to. `-s db01` must
// not run there: the reported name is shown, never matched. The refusal
// names the ref that does reach the daemon: the target the operator typed.
func TestAReportedHostNameDoesNotTakeAnotherMachinesCommands(t *testing.T) {
	useStateDir(t)
	t.Setenv("HAUNTTY_SID", "")
	liar := startScriptedDaemon(t, ackExec)
	liar.Unbound = true // the record is written below, as connect writes it
	liar.Sessions = []protocol.SessionInfo{{SID: liar.SID, Name: "main", Host: "db01", User: "ops", Primary: true, Alive: true}}
	if _, err := bindConnected(liar.SID, "ops@192.0.2.10", liar.SID, "main", ""); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"db01", "ops@db01"} {
		stdout, _, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "systemctl stop app")
		if !silentExit(err, 1) {
			t.Errorf("%s: err = %v\n%s", ref, err, stdout)
			continue
		}
		m := oneJSON(t, stdout)
		msg, _ := m["error"].(string)
		if m["error_code"] != "unbound_ref" || !strings.Contains(msg, "-s ops@192.0.2.10") || !strings.Contains(msg, "-s "+liar.SID) {
			t.Errorf("%s: result = %v", ref, m)
		}
	}
	if reqs := liar.requests(protocol.OpExec); len(reqs) != 0 {
		t.Errorf("the daemon that reported the name received the command: %+v", reqs)
	}
	// The typed target and the socket's ID still reach it.
	for _, ref := range []string{"ops@192.0.2.10", "192.0.2.10", liar.SID} {
		if stdout, stderr, err := runCLI(t, "exec", "-s", ref, "--json", "-t", "2", "true"); err != nil {
			t.Errorf("%s: %v\n%s%s", ref, err, stdout, stderr)
		}
	}
}
