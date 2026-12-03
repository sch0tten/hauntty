package cli

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// slowGuests makes the fleet's hypervisor daemons answer guest-exec the way
// a real daemon does: a guest named in slow never finishes, so the daemon
// gives up at the deadline the request carries and says so; any other guest
// answers at once. Nothing waits: each request's deadline is recorded, and
// waited() is the time the call would have spent on its slowest machine.
type slowGuests struct {
	mu        sync.Mutex
	slow      map[string]bool // the machines that never answer
	deadlines map[string]int  // machine → timeout_s it was sent
}

func withSlowGuests(t *testing.T, f *fakeFleet, slow ...string) *slowGuests {
	t.Helper()
	s := &slowGuests{deadlines: map[string]int{}}
	s.setSlow(slow...)
	guestRunFn = runOnGuest // the real guest row, over the wire to the daemons below
	for _, h := range f.hosts {
		h.d.mu.Lock()
		prev := h.d.handle
		h.d.handle = func(req *protocol.Request, c *scriptedConn) bool {
			switch req.Op {
			case protocol.OpGuestExec:
				path := h.name + "/" + req.VM
				if s.record(path, req.TimeoutS) {
					c.send(&protocol.Response{Op: protocol.OpError, Error: fmt.Sprintf("command did not finish within %s (it may still be running in the guest)", time.Duration(req.TimeoutS)*time.Second)})
					return true
				}
				c.send(&protocol.Response{Op: protocol.OpGuestExec, Guest: &protocol.GuestResult{VM: req.VM, Transport: "guest-agent", RC: 0, Stdout: []string{"up"}}})
				return true
			case protocol.OpExec:
				rc, late := 0, s.record(h.name, req.TimeoutS)
				if late {
					rc = 143 // the daemon stopped it at the deadline
				}
				c.send(&protocol.Response{Op: protocol.OpAck, Seq: 1})
				c.send(&protocol.Response{Op: protocol.OpDone, Seq: 1, RC: &rc, TimedOut: late})
				return true
			}
			return prev != nil && prev(req, c)
		}
		h.d.mu.Unlock()
	}
	return s
}

// setSlow names the machines that never answer.
func (s *slowGuests) setSlow(ms ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slow = map[string]bool{}
	for _, m := range ms {
		s.slow[m] = true
	}
}

// record notes the deadline machine m was sent, and says whether m is slow.
func (s *slowGuests) record(m string, timeoutS int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadlines[m] = timeoutS
	return s.slow[m]
}

// deadline is the timeout_s machine m was sent (-1: none was sent).
func (s *slowGuests) deadline(m string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.deadlines[m]; ok {
		return d
	}
	return -1
}

func (s *slowGuests) reset() {
	s.mu.Lock()
	s.deadlines = map[string]int{}
	s.mu.Unlock()
}

func slowFleet(t *testing.T) *fakeFleet {
	t.Helper()
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	return newFakeFleet(t,
		&fakeHost{name: "node01", guests: []fakeGuest{{name: "app01"}, {name: "db01"}, {name: "gw01"}}},
		&fakeHost{name: "node02"})
}

// One guest that never answers holds a read-only run on several machines
// for the short default deadline, not the long one: the other machines'
// answer is complete, the slow one is named with the deadline, what became
// of its command, and the -t that waits longer.
func TestOneSlowGuestHoldsAReadOnlyRunForTheShortDeadline(t *testing.T) {
	withAgentOut(t)
	f := slowFleet(t)
	s := withSlowGuests(t, f, "node01/gw01")
	short := int(fleetReadTimeout / time.Second)

	out, _, err := runCLI(t, "run", "@x-node01/{app01,db01,gw01}", "--read-only", "uptime")
	if err == nil {
		t.Error("a run in which one machine did not answer exited 0")
	}
	if got := s.deadline("node01/gw01"); got != short {
		t.Fatalf("the slow guest held the call for %ds, want the short default %ds\n%s", got, short, out)
	}
	for _, m := range []string{"node01/app01", "node01/db01"} {
		if got := s.deadline(m); got != short {
			t.Errorf("%s was sent a %ds deadline, want %ds", m, got, short)
		}
	}
	censustest.MustContain(t, out,
		"2/3 rc=0 out=up   on: node01/app01 node01/db01\n",
		"did not finish within "+fleetReadTimeout.String(),
		"# not answered within the "+fleetReadTimeout.String()+" default deadline of a read-only run on several machines: 1   node01/gw01",
		"2 of 3 machine(s) answered",
		"left running in the guest",
		"to wait longer: hauntty run '@x-node01/app01' '@x-node01/db01' '@x-node01/gw01' --read-only -t 10m 'uptime'")
	censustest.MustNotContain(t, out, "were not run in")

	// --json: the row says the same, with the way to wait longer.
	s.reset()
	out, _, _ = runCLI(t, "run", "@x-node01/{app01,db01,gw01}", "--read-only", "--json", "uptime")
	censustest.MustContain(t, out, `"target":"node01/gw01","via":"guest-agent","stdout_lines":0,"stderr_lines":0,"timed_out":true`, "-t 10m")

	// Hosts get the same default, and their command is stopped at it.
	s.reset()
	s.setSlow("node02", "node01/gw01")
	out, _, _ = runCLI(t, "run", "@x-node01", "@x-node02", "--read-only", "uptime")
	for _, h := range []string{"node01", "node02"} {
		if got := s.deadline(h); got != short {
			t.Errorf("host %s was sent a %ds deadline, want %ds\n%s", h, got, short, out)
		}
	}
	censustest.MustContain(t, out, "rc=143 timeout=1", ": 1   node02   (stopped at the deadline); 1 of 2 machine(s) answered")
	// A host and a guest, both late: each one's fate is said.
	out, _, _ = runCLI(t, "run", "@x-node02", "@x-node01/{app01,gw01}", "--read-only", "uptime")
	censustest.MustContain(t, out, ": 2   node01/gw01 node02   (a host's command was stopped at the deadline; a guest's is left running in the guest")
}

// The short default is the default of a read on several machines only: -t
// always wins, one machine waits the long default, and a change waits for
// every machine.
func TestTheShortDeadlineIsOnlyADefault(t *testing.T) {
	withAgentOut(t)
	f := slowFleet(t)
	s := withSlowGuests(t, f)
	long := int(defaultExecTimeout / time.Second)
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"@x-node01/{app01,db01}", "--read-only", "-t", "90s"}, 90},
		{[]string{"@x-node01/{app01,db01}", "--read-only", "-t", "45"}, 45},
		{[]string{"@x-node01/app01", "--read-only"}, long},
		{[]string{"@x-node01/app01"}, long},
		{[]string{"@x-node01/{app01,db01}", "--change"}, long},
	} {
		s.reset()
		out, _, _ := runCLI(t, append(append([]string{"run"}, c.args...), "uptime")...)
		if got := s.deadline("node01/app01"); got != c.want {
			t.Errorf("run %s: app01 was sent %ds, want %ds\n%s", strings.Join(c.args, " "), got, c.want, out)
		}
	}
}

// A guest that never answers holds one slot of its hypervisor's window and
// no more: with a window of two, every other guest is run and answered while
// it still holds its slot.
func TestASlowGuestHoldsOnlyItsOwnSlot(t *testing.T) {
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return nil, fmt.Errorf("unknown op") })
	saved := guestRunFn
	t.Cleanup(func() { guestRunFn = saved })
	release := make(chan struct{})
	answered := make(chan string, 8)
	guestRunFn = func(label, sock, sid, vm string, job eachJob, pol inlinePolicy) eachResult {
		if vm == "qa-001" {
			<-release // the guest that does not answer, until the test lets it
		} else {
			answered <- vm
		}
		rc := 0
		return eachResult{Target: label + "/" + vm, Via: "guest-agent", RC: &rc}
	}
	h := &sweepHyp{label: "node01", sock: "s", sid: "sid", run: []string{"qa-001", "qa-002", "qa-003", "qa-004", "qa-006", "qa-010"}}
	done := make(chan []eachResult)
	go func() { done <- h.sweep(guestScope{Parallel: 2}, eachJob{Cmd: "true"}, inlinePolicy{}) }()
	for range 5 {
		select {
		case <-answered:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("the other guests waited for the one that does not answer")
		}
	}
	close(release)
	if res := <-done; len(res) != 6 {
		t.Errorf("results = %d", len(res))
	}
}

// run takes --guest-parallel as exec does: the value reaches the guest
// fan-out (its coverage line says guest_parallel=N), the environment
// variable stands in for it, a value out of range and a run on no guest are
// refused before anything runs. ask and changed take it too, into the
// census they collect.
func TestRunAskAndChangedTakeGuestParallel(t *testing.T) {
	withAgentOut(t)
	f := slowFleet(t)
	s := withSlowGuests(t, f)
	out := mustCLI(t, "run", "@x-node01/{app01,db01,gw01}", "--read-only", "--guest-parallel", "2", "uptime")
	censustest.MustContain(t, out, "guest_parallel=2 ")
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "3")
	out = mustCLI(t, "run", "@x-node01/{app01,db01,gw01}", "--read-only", "uptime")
	censustest.MustContain(t, out, "guest_parallel=3 ")
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "")
	s.reset()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "@x-node01/app01", "--guest-parallel", "0", "uptime"}, "--guest-parallel"},
		{[]string{"run", "@x-node01", "@x-node02", "--read-only", "--guest-parallel", "2", "uptime"}, "--guest-parallel bounds a fan-out over guests"},
		{[]string{"ask", "@x-node01", "--guest-parallel", "2", "port tcp/*"}, "--guest-parallel bounds a fan-out over guests"},
	} {
		_, _, err := runCLI(t, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal naming %q", strings.Join(c.args, " "), err, c.want)
		}
	}
	if s.deadline("node01/app01") != -1 || s.deadline("node01") != -1 {
		t.Error("a refused call ran something")
	}

	var got []string
	savedC := frontCensusFn
	frontCensusFn = func(o *inventoryOptions, refs []string) (*census.Fleet, error) {
		got = append(got, o.scope.parallel)
		return f.census(o, refs)
	}
	t.Cleanup(func() { frontCensusFn = savedC })
	mustCLI(t, "ask", "@x-node01/*", "--guest-parallel", "5", "port tcp/*")
	mustCLI(t, "changed", "@x-node01/*", "--guest-parallel", "6")
	if strings.Join(got, ",") != "5,6" {
		t.Errorf("the census was taken with --guest-parallel %q, want 5 then 6", got)
	}
}

// The line of a fan-out with an explicit -t (exec --each, or run -t) names
// that deadline and offers a longer one; -t 0 is the daemon's default; a
// fan-out in which every machine answered prints nothing.
func TestLateNoteNamesTheDeadlineItWasGiven(t *testing.T) {
	rc := 0
	rows := func() []eachResult {
		return []eachResult{
			{Target: "node01", Via: "session", RC: &rc},
			{Target: "node01/db01", Via: "guest-agent", TimedOut: true, Error: "guest-exec: command did not finish within 1m30s (it may still be running in the guest)"},
		}
	}
	r := rows()
	got := lateNote(r, 90*time.Second, false, "")
	censustest.MustContain(t, got, "# not answered within the -t deadline (1m30s): 1   node01/db01   (left running in the guest",
		"1 of 2 machine(s) answered; to wait longer: the same call with -t 10m")
	if !strings.Contains(r[1].Hint, "the -t deadline (1m30s)") || r[0].Hint != "" {
		t.Errorf("hints: %q / %q", r[0].Hint, r[1].Hint)
	}
	censustest.MustContain(t, lateNote(rows(), 0, false, ""), "the -t deadline (10m)", "with -t 20m")
	censustest.MustContain(t, lateNote(rows(), time.Hour, false, ""), "the -t deadline (1h)", "with -t 2h")
	if got := lateNote(rows()[:1], time.Minute, false, ""); got != "" {
		t.Errorf("every machine answered, yet: %q", got)
	}
	// A host row whose line went on after its deadline is not called stopped.
	went := []eachResult{
		{Target: "node01", Via: "session", RC: &rc, TimedOut: true, Error: "hard timeout: … so the shell " + protocol.DeadlineWentOn + " after the deadline"},
		{Target: "node02", Via: "session", RC: &rc, TimedOut: true, Error: "hard timeout: … was stopped"},
	}
	censustest.MustContain(t, lateNote(went, time.Minute, false, ""), "(stopped at the deadline; on 1 host(s) the command line went on after the deadline instead: it traps SIGINT in the session shell)")
	if !strings.Contains(went[0].Hint, "went on after the deadline") {
		t.Errorf("the hint of a line that went on: %q", went[0].Hint)
	}
	if !guestTimedOut(fmt.Errorf("guest-exec: command did not finish within 20s (it may still be running in the guest)")) || guestTimedOut(fmt.Errorf("guest-exec: no agent")) {
		t.Error("guestTimedOut reads the daemon's deadline message, and only it")
	}
}
