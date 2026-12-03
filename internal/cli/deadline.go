package cli

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The deadline of a command on several machines.
//
// A fan-out waits for its slowest machine, so the default deadline decides
// how long one machine that does not answer holds every other machine's
// answer. `hauntty run --read-only` on more than one machine therefore has a
// short default (fleetReadTimeout); one machine, a change, and `exec --each`
// keep defaultExecTimeout. An explicit -t always wins.
//
// What a deadline does differs by transport. On a host the daemon stops the
// whole command line (SIGTERM to its processes, SIGKILL after the grace, and
// the session shell interrupted so that nothing after them runs), and the
// row says timed_out with rc 143, 137 or 130; a line that keeps its own
// SIGINT trap goes on instead, and its row's error says so
// (protocol.DeadlineWentOn). In a guest the daemon stops
// waiting for the agent and answers that the command did not finish; nothing
// is sent to stop the command, so it is left running in the guest. Either
// way the row is marked timed_out and the call's text names the machines,
// says what became of the command, and gives the call that waits longer.
//
// A guest that does not answer holds one slot of its hypervisor's
// --guest-parallel window for one deadline; the other slots go on, and the
// hypervisors and hosts run side by side. k such guests on one hypervisor
// whose window is w (as the pressure guard leaves it) hold the call for at
// most ceil(k/w) deadlines beyond the work of the guests that answer. The
// deadline bounds the command; the daemon's agent probe before it has
// bounds of its own, and this client stops waiting for a guest's answer 30
// seconds after the deadline whatever the daemon does (runOnGuestOnce).

// fleetReadTimeout is the default deadline per machine of `hauntty run
// --read-only` on more than one machine. It is the bound the census already
// gives each command it runs in a guest (probeCmdTimeoutS in package
// daemon), so a read that the census could run in a guest fits it too. A
// guest's command is preceded by the daemon's agent probe, whose round trips
// are each bounded on their own (agentTimeoutS) and answer at once on an
// agent that works. A read that legitimately takes longer says so with -t.
const fleetReadTimeout = 20 * time.Second

// deadlineText is a deadline as a line states it and -t reads it back: 20s,
// 10m, 1h30m.
func deadlineText(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// longerDeadline is what the line offers as -t to wait longer than d: twice
// d, and never less than the long default.
func longerDeadline(d time.Duration) time.Duration {
	return max(2*d, defaultExecTimeout)
}

// guestTimedOut says whether a guest row's error is its deadline: the
// daemon's code for it (guest_deadline), its message from a daemon that
// gives no code ("did not finish within"), or this client's wait for the
// daemon running out.
func guestTimedOut(err error) bool {
	var ne net.Error
	var ce *codedError
	return errors.As(err, &ce) && ce.Code == protocol.ErrGuestDeadline ||
		strings.Contains(err.Error(), "did not finish within") || errors.As(err, &ne) && ne.Timeout()
}

// lateNote marks the rows of a fan-out that did not answer within the
// deadline (a hint on each, for --json) and returns the line the text form
// prints about them ("" when every machine answered in time). d is the
// deadline the machines were given; fleetDefault says it was the short
// default; waitLonger is the call that waits longer ("" when there is none
// to offer).
func lateNote(results []eachResult, d time.Duration, fleetDefault bool, waitLonger string) string {
	var late []string
	hosts, guests, answered, wentOn := false, false, 0, 0
	for i := range results {
		r := &results[i]
		if !r.TimedOut {
			if r.RC != nil {
				answered++
			}
			continue
		}
		late = append(late, r.Target)
		if r.Via == "guest-agent" {
			guests = true
		} else {
			hosts = true
			if strings.Contains(r.Error, protocol.DeadlineWentOn) {
				wentOn++
			}
		}
	}
	if len(late) == 0 {
		return ""
	}
	if d <= 0 {
		d = defaultExecTimeout // -t 0: the daemon's own default, the same
	}
	within := "the -t deadline (" + deadlineText(d) + ")"
	if fleetDefault {
		within = "the " + deadlineText(d) + " default deadline of a read-only run on several machines"
	}
	var fate string
	switch {
	case hosts && guests:
		fate = "a host's command was stopped at the deadline; a guest's is left running in the guest: hauntty sends nothing to stop it"
	case guests:
		fate = "left running in the guest: hauntty sends nothing to stop it"
	default:
		fate = "stopped at the deadline"
	}
	if wentOn > 0 {
		// The daemon could not end those lines in place: each set its own
		// SIGINT trap in the session shell (daemon/stop.go).
		fate += fmt.Sprintf("; on %d host(s) the command line went on after the deadline instead: it traps SIGINT in the session shell", wentOn)
	}
	longer := waitLonger
	if longer == "" {
		longer = "the same call with -t " + deadlineText(longerDeadline(d))
	}
	for i := range results {
		if r := &results[i]; r.TimedOut && r.Hint == "" {
			r.Hint = fmt.Sprintf("not answered within %s (%s); to wait longer: %s", within, fate, longer)
		}
	}
	census.SortMachines(late)
	return fmt.Sprintf("# not answered within %s: %d   %s   (%s); %d of %d machine(s) answered; to wait longer: %s",
		within, len(late), strings.Join(census.CompressMachines(late), " "), fate, answered, len(results), longer)
}

// notRunIn is how many machines of a fan-out the command did not run in:
// the rows with no exit code, but for a command that was sent and not
// answered within its deadline (lateNote names those), and the skipped
// guests.
func notRunIn(results []eachResult, skipped []eachSkip) int {
	n := len(skipped)
	for i := range results {
		if results[i].RC == nil && !results[i].TimedOut {
			n++
		}
	}
	return n
}
