package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
)

// wait --until: a health gate as ONE call. The retry loop runs on the
// remote side as a single exec, so an agent spends one turn — not one per
// poll — waiting for "is it healthy yet". With --each it gates several
// sessions' hosts (and with --guests their running guests) at once.

// untilMarker starts the verdict line the remote loop prints.
const untilMarker = "HAUNTTY_UNTIL "

// untilOutputLines bounds last_output.
const untilOutputLines = 20

// untilResult is one target's verdict.
type untilResult struct {
	Target     string   `json:"target"`
	Via        string   `json:"via"` // session | guest-agent
	Met        bool     `json:"met"`
	Attempts   int      `json:"attempts"`
	ElapsedMS  int64    `json:"elapsed_ms"`
	LastRC     *int     `json:"last_rc,omitempty"`
	LastOutput []string `json:"last_output,omitempty"` // the last attempt's output, last 20 lines, 300 chars each
	ErrorCode  string   `json:"error_code,omitempty"`
	Error      string   `json:"error,omitempty"`
	// TransportAttempts is how many times the gate had to be SENT because a
	// transient transport failure was retried (retry.go) — not the
	// condition's attempts, which `attempts` already counts. Omitted when
	// the first send was the only one.
	TransportAttempts int `json:"transport_attempts,omitempty"`
}

type untilSummary struct {
	Targets           int               `json:"targets"`
	Met               int               `json:"met"`
	NotMet            int               `json:"not_met"` // includes skipped running guests: a gate is not met where it could not be checked
	Failed            int               `json:"failed"`
	Skipped           int               `json:"skipped,omitempty"` // running guests --guests could not run in (also counted in not_met and targets)
	Retried           int               `json:"retried,omitempty"` // targets whose gate was re-sent after a transport failure
	AllRunningGuests  *bool             `json:"all_running_guests,omitempty"`
	Coverage          []census.Coverage `json:"coverage,omitempty"`
	census.FanoutInfo                   // --guests: vm_match, vms_filtered, guest_parallel, guest_parallel_min, throttled (rolled up)
}

type untilOutput struct {
	// Selection: how the targets were chosen, with --on / --on-ask /
	// --guests-only.
	Selection *fanSelection `json:"selection,omitempty"`
	Results   []untilResult `json:"results"`
	Skipped   []eachSkip    `json:"skipped,omitempty"`
	Summary   untilSummary  `json:"summary"`
	Warnings  []string      `json:"warnings,omitempty"`
}

// secondsArg renders a duration for sleep(1): whole seconds, or a decimal.
func secondsArg(d time.Duration) string {
	if d <= 0 {
		d = time.Second
	}
	if d%time.Second == 0 {
		return strconv.Itoa(int(d / time.Second))
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}

// untilScript is the remote loop, POSIX sh (sessions run it in a bash
// subshell, guests in /bin/sh). The condition runs in a command
// substitution, so its exit or set -e ends only that attempt.
func untilScript(cond string, every, deadline time.Duration) string {
	secs := int(deadline / time.Second)
	if secs < 1 {
		secs = 1
	}
	return fmt.Sprintf(`__hu_try() {
%s
}
__hu_end=$(( $(date +%%s) + %d )); __hu_n=0; __hu_met=0; __hu_rc=0
while :; do
  __hu_n=$((__hu_n + 1))
  __hu_out=$(__hu_try 2>&1 </dev/null); __hu_rc=$?
  if [ "$__hu_rc" -eq 0 ]; then __hu_met=1; break; fi
  [ "$(date +%%s)" -ge "$__hu_end" ] && break
  sleep %s
done
printf '%smet=%%s attempts=%%s last_rc=%%s\n' "$__hu_met" "$__hu_n" "$__hu_rc"
printf '%%s\n' "$__hu_out" | tail -n %d | cut -c1-300
`, cond, secs, secondsArg(every), untilMarker, untilOutputLines)
}

// parseUntil reads the loop's output into a verdict.
func parseUntil(r *untilResult, lines []string) error {
	for i, l := range lines {
		if !strings.HasPrefix(l, untilMarker) {
			continue
		}
		for _, f := range strings.Fields(strings.TrimPrefix(l, untilMarker)) {
			k, v, _ := strings.Cut(f, "=")
			n, _ := strconv.Atoi(v)
			switch k {
			case "met":
				r.Met = n == 1
			case "attempts":
				r.Attempts = n
			case "last_rc":
				r.LastRC = &n
			}
		}
		for _, o := range lines[i+1:] {
			if o != "" {
				r.LastOutput = append(r.LastOutput, o)
			}
		}
		return nil
	}
	return fmt.Errorf("the wait loop printed no verdict: %s", firstNonEmpty(strings.Join(lines, " ")))
}

// runUntil is wait --until over -s or --each.
func runUntil(o *waitOptions) error {
	if o.each != "" && o.session != "" {
		return &codedError{Code: "usage", Msg: "--each names every target; it cannot be combined with -s"}
	}
	connectHostsFirst, planned, cerr := o.connect.plannedSessions(o.each, o.session)
	if cerr != nil {
		return cerr
	}
	if planned != "" {
		o.each = planned
		if err := o.connect.connectFirst(connectHostsFirst); err != nil {
			return err
		}
	}
	refs := sessionRefsOrEnv(o.each, o.session)
	if refs == "" {
		return &codedError{Code: "no_session_ref", Msg: "wait --until needs -s <session>, --each <sessions> or $HAUNTTY_SID", Hint: "hauntty list"}
	}
	if o.pid != 0 || o.seq != 0 || o.file != "" {
		return &codedError{Code: "usage", Msg: "--until is its own gate: drop --pid/--seq/--file"}
	}
	live, st, stErr := liveSessionsAndRecord()
	targets, err := resolveEachRefs(splitRefs(refs), live, st, stErr)
	if err != nil {
		return err
	}
	if err := o.fan.usage(o.each, o.guests, "wait --until 'CMD'"); err != nil {
		return err
	}
	if err := o.scope.needsGuests(o.guests || o.fan.selecting(), "add --guests"); err != nil {
		return err
	}
	// Where the gate runs is decided first: a filtered sweep with zero
	// matches is an error before any gate is sent, and --on / --on-ask /
	// --guests-only narrow the machines.
	fp, err := o.fan.planFan(splitRefs(refs), targets, o.guests, o.scope)
	if err != nil {
		return err
	}
	if o.fan.dryRun {
		fp.dryRun("wait", targets, o.json)
		return nil
	}
	if !o.json {
		fp.announce(targets)
	}
	guests := fp.Guests
	script := untilScript(o.until, o.every, o.timeout)
	execDeadline := o.timeout + o.every + 30*time.Second

	gated := make([]bool, len(targets))
	all := make([]untilResult, len(targets))
	var results []untilResult
	var wg sync.WaitGroup
	for i, t := range targets {
		switch {
		case t.Err != nil:
			all[i], gated[i] = untilResult{Target: t.Ref, Via: "session", ErrorCode: t.Err.ErrorCode, Error: t.Err.Error}, true
			continue
		case !fp.Hosts[i]:
			continue // not a target: the host is left out
		}
		gated[i] = true
		wg.Add(1)
		go func(i int, t eachTarget) {
			defer wg.Done()
			all[i] = gateOnSession(t, script, execDeadline)
		}(i, t)
	}

	out := untilOutput{}
	var guestRes []eachResult
	if guests {
		res, skipped, cov, warns := runSweep(fp.Plan, targets, eachJob{Cmd: script, Timeout: execDeadline, Idempotent: true}, inlinePolicy{Limit: 1 << 16}, o.scope.scopeOrNone())
		out.Skipped, out.Summary.Coverage, out.Warnings = skipped, cov, warns
		out.Summary.FanoutInfo = rollupFanout(cov, o.scope.scopeOrNone().Globs)
		covered := allRunningCovered(cov)
		out.Summary.AllRunningGuests = &covered
		guestRes = res
	}
	wg.Wait()
	// Only the machines that were targets have a row.
	for i := range all {
		if gated[i] {
			results = append(results, all[i])
		}
	}
	if guests {
		results = append(results, untilGuestRows(guestRes)...)
	}
	out.Results = results
	if fp.Sel != nil {
		sel := *fp.Sel
		sel.Targets = len(results)
		out.Selection = &sel
	}
	out.Summary = summarizeUntil(results, out.Skipped, out.Summary)

	if o.json {
		if o.each == "" && !guests && len(results) == 1 {
			printJSON(results[0])
		} else {
			printJSON(out)
		}
	} else if agentOut {
		// One key=value line per target.
		printWarningsStderr(out.Warnings)
		for _, r := range results {
			fmt.Println(agentUntilLine(r))
		}
		for _, s := range out.Skipped {
			fmt.Printf("target=%s skipped=%s\n", census.FlatQuote(s.Target), census.FlatQuote(s.Reason))
		}
	} else {
		printUntilText(out, guests, o.fan.selecting())
	}
	if !untilMet(out.Summary) {
		return &ExitError{Code: 1, Silent: true}
	}
	return nil
}

// gateOnSession runs the gate script in one session and reads its verdict.
func gateOnSession(t eachTarget, script string, deadline time.Duration) untilResult {
	r := untilResult{Target: targetHost(t.Info, t.Ref), Via: "session"}
	start := time.Now()
	rc, out, errLines, n, err := sessionExecRetry(t.Sock, t.Info.SID, script, deadline)
	r.ElapsedMS = time.Since(start).Milliseconds()
	r.TransportAttempts = attemptsField(n)
	switch {
	case err != nil:
		r.ErrorCode, r.Error = "exec_failed", err.Error()
		if ce := (*codedError)(nil); errors.As(err, &ce) {
			r.ErrorCode = ce.Code
		}
	case rc != 0 && len(out) == 0:
		r.ErrorCode, r.Error = "exec_failed", fmt.Sprintf("exit %d: %s", rc, strings.Join(errLines, " "))
	default:
		if perr := parseUntil(&r, out); perr != nil {
			r.ErrorCode, r.Error = "exec_failed", perr.Error()
		}
	}
	return r
}

// untilGuestRows are the verdicts of the gate in the guests a sweep ran it in.
func untilGuestRows(res []eachResult) []untilResult {
	var results []untilResult
	for _, g := range res {
		r := untilResult{Target: g.Target, Via: "guest-agent", ElapsedMS: g.DurationMS, TransportAttempts: g.Attempts}
		if g.RC == nil {
			r.ErrorCode, r.Error = orStr(g.ErrorCode, "guest_exec_failed"), g.Error
		} else if perr := parseUntil(&r, g.Stdout); perr != nil {
			r.ErrorCode, r.Error = "guest_exec_failed", perr.Error()
		}
		results = append(results, r)
	}
	return results
}

// printUntilText is the text form of a gate's result: one line per
// target, the skipped guests, the totals and the coverage.
func printUntilText(out untilOutput, guests, selected bool) {
	results := out.Results
	printWarningsStderr(out.Warnings)
	for _, r := range results {
		switch {
		case r.ErrorCode != "":
			fmt.Printf("%-24s failed %s: %s%s\n", r.Target, r.ErrorCode, r.Error, sendsNote(r.TransportAttempts))
		case r.Met:
			fmt.Printf("%-24s met after %d attempt(s), %.1fs%s\n", r.Target, r.Attempts, float64(r.ElapsedMS)/1000, sendsNote(r.TransportAttempts))
		default:
			rc := 0
			if r.LastRC != nil {
				rc = *r.LastRC
			}
			fmt.Printf("%-24s not met: %d attempt(s), %.1fs, last rc=%d%s\n", r.Target, r.Attempts, float64(r.ElapsedMS)/1000, rc, sendsNote(r.TransportAttempts))
			for _, l := range r.LastOutput {
				fmt.Printf("   %s\n", l)
			}
		}
	}
	for _, s := range out.Skipped {
		fmt.Printf("%-24s skipped: %s\n", s.Target, s.Reason)
	}
	if len(results) > 1 || guests {
		fmt.Printf("-- %d target(s): %d met, %d not met (%d of them skipped guests), %d failed", out.Summary.Targets, out.Summary.Met, out.Summary.NotMet, out.Summary.Skipped, out.Summary.Failed)
		if out.Summary.Retried > 0 {
			fmt.Printf(", %d re-sent after a transport failure", out.Summary.Retried)
		}
		fmt.Println()
	}
	if guests {
		printCoverageText(out.Summary.Coverage, true, selected)
	}
}

// summarizeUntil counts the verdicts. A running guest --guests could not run
// in is a target whose gate was not met: it was never checked, and a health
// gate that skipped a guest must not read as "all healthy".
func summarizeUntil(results []untilResult, skipped []eachSkip, s untilSummary) untilSummary {
	s.Met, s.NotMet, s.Failed, s.Retried = 0, 0, 0, 0
	for _, r := range results {
		if r.TransportAttempts > 1 {
			s.Retried++
		}
		switch {
		case r.ErrorCode != "":
			s.Failed++
		case r.Met:
			s.Met++
		default:
			s.NotMet++
		}
	}
	s.Skipped = len(skipped)
	s.NotMet += len(skipped)
	s.Targets = len(results) + len(skipped)
	return s
}

// untilMet is wait --until's exit verdict: every target met, and with
// --guests every running guest reached.
func untilMet(s untilSummary) bool {
	return s.Met == s.Targets && (s.AllRunningGuests == nil || *s.AllRunningGuests)
}

// sendsNote marks a gate that had to be re-sent after a transport failure.
func sendsNote(n int) string {
	if n > 1 {
		return fmt.Sprintf(" (sent %d times: transport retry)", n)
	}
	return ""
}
