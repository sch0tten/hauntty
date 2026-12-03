package cli

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// A guest past -t in a run on several machines is one thing in every view:
// counted with the failures (as a host past -t is, and as --json counts it),
// written timeout=1 with the code guest exec gives it (guest_deadline),
// named by the line about late machines, and exit status 1: the command
// ran there.
func TestAGuestPastItsDeadlineIsOneThingInEveryView(t *testing.T) {
	withAgentOut(t)
	f := slowFleet(t)
	withSlowGuests(t, f, "node01/app01", "node01/db01")
	targets := "@x-node01/{app01,db01,gw01}"

	out, _, err := runCLI(t, "run", targets, "--read-only", "-t", "3", "sleep 30")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != exitRanFailed {
		t.Errorf("exit: %v, want %d (the command ran in the late guests)", err, exitRanFailed)
	}
	censustest.MustContain(t, out,
		" targets=3 ok=1 failed=2 unreachable=0",
		"2/3 timeout=1 error=guest_deadline reason=",
		"# not answered within the -t deadline (3s): 2   node01/app01 node01/db01",
		"1 of 3 machine(s) answered")
	censustest.MustNotContain(t, out, "unreachable error=", "guest_exec_failed", "were not run in")

	// --json: the same count, the same code.
	out, _, _ = runCLI(t, "run", targets, "--read-only", "-t", "3", "--json", "sleep 30")
	var doc struct {
		Results []struct {
			Target    string `json:"target"`
			TimedOut  bool   `json:"timed_out"`
			ErrorCode string `json:"error_code"`
		} `json:"results"`
		Summary struct{ OK, Failed int } `json:"summary"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	if doc.Summary.OK != 1 || doc.Summary.Failed != 2 {
		t.Errorf("--json summary %+v, want ok=1 failed=2", doc.Summary)
	}
	for _, r := range doc.Results {
		late := r.Target != "node01/gw01"
		if r.TimedOut != late || late && r.ErrorCode != "guest_deadline" {
			t.Errorf("--json row %+v", r)
		}
	}

	// By line: the same header.
	out, _, _ = runCLI(t, "run", targets, "--read-only", "-t", "3", "--by-line", "sleep 30")
	censustest.MustContain(t, out, " targets=3 ok=1 failed=2 unreachable=0", "2/3 timeout=1 error=guest_deadline reason=")

	// One guest: the row guest exec would give.
	out, _, _ = runCLI(t, "run", "@x-node01/app01", "--read-only", "-t", "3", "sleep 30")
	censustest.MustContain(t, out, "error=guest_deadline")
}

// The deadline is known by the daemon's code first, by its message from a
// daemon that gives no code, and by this client's own wait running out.
func TestGuestTimedOutReadsTheCodeFirst(t *testing.T) {
	for err, want := range map[error]bool{
		&codedError{Code: "guest_deadline", Msg: "guest-exec: stopped waiting"}:             true,
		errors.New("guest-exec: command did not finish within 3s"):                          true,
		&codedError{Code: "guest_agent_unavailable", Msg: "guest-exec: no agent answering"}: false,
	} {
		if got := guestTimedOut(err); got != want {
			t.Errorf("guestTimedOut(%v) = %v, want %v", err, got, want)
		}
	}
}
