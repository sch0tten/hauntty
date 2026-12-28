package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// exec --each: one command, many sessions (and, with --guests, every
// exec-capable guest on those sessions' hypervisors), one result object.
//
// Without it, running one script on several guests costs an agent an encoded
// copy and a guest-exec loop, one turn per guest. The fan-out is client-side
// only: it is N ordinary exec / guest-exec requests to daemons that already
// exist, so it needs no daemon upgrade.

// eachJob is the command text every target runs, already shaped by
// --script/--cwd (and the stdin payload, sessions only).
type eachJob struct {
	Cmd      string
	Subshell bool
	Stdin    []byte
	Timeout  time.Duration // guests: the guest-exec deadline (0 = ExecTimeout)
	// Idempotent: the command only reads (kernel's guest query, wait
	// --until's gate), so a guest-exec that failed in transport may be sent
	// again. False (exec --each) retries only a failure before the request
	// was delivered — see retry.go.
	Idempotent bool

	// What exec's flags make of a session's request (exec --each): -t, also
	// a guest's deadline when Timeout is 0; -y; --queue; --redact;
	// --no-redact-stdin.
	ExecTimeout   time.Duration
	Yes           bool
	Queue         bool
	Redact        bool
	NoRedactStdin bool
}

// eachTarget is one session named in --each, resolved against live daemons.
type eachTarget struct {
	Ref       string
	Sock      string
	Info      protocol.SessionInfo
	MachineID string      // the daemon's host identity (list.machine_id), "" from older daemons
	DaemonVer string      // the daemon's running version (list.daemon_version)
	Err       *eachResult // resolution failed for this ref: reported, not run
}

// eachResult is one target's row in the --each result.
type eachResult struct {
	Target          string   `json:"target"`
	Via             string   `json:"via"` // "session" | "guest-agent"
	SID             string   `json:"sid,omitempty"`
	SessionName     string   `json:"session_name,omitempty"`
	Seq             int      `json:"seq,omitempty"`
	RC              *int     `json:"rc,omitempty"`
	StdoutLines     int      `json:"stdout_lines"`
	StderrLines     int      `json:"stderr_lines"`
	Stdout          []string `json:"stdout,omitempty"`           // the inlined lines: an ARRAY, one string per line
	StdoutText      string   `json:"stdout_text,omitempty"`      // the same lines joined with "\n": one string
	StdoutOffset    int      `json:"stdout_offset,omitempty"`    // --tail: index of the first inlined line
	StdoutTruncated int      `json:"stdout_truncated,omitempty"` // stdout lines NOT inlined
	StdoutRef       string   `json:"stdout_ref,omitempty"`       // sessions: the exact command that reads all of it
	Stderr          []string `json:"stderr,omitempty"`
	StderrTruncated int      `json:"stderr_truncated,omitempty"`
	StderrRef       string   `json:"stderr_ref,omitempty"`
	DurationMS      int64    `json:"duration_ms,omitempty"`
	TimedOut        bool     `json:"timed_out,omitempty"`
	AgentTruncated  bool     `json:"agent_truncated,omitempty"` // guests: the output was cut in the guest at protocol.MaxGuestReply (or by the agent)
	ErrorCode       string   `json:"error_code,omitempty"`
	Error           string   `json:"error,omitempty"`
	Hint            string   `json:"hint,omitempty"`
	// Attempts is how many tries the row took when a transient transport
	// failure was retried (retry.go); omitted when the first try was the only one.
	Attempts int `json:"attempts,omitempty"`
	// QueuedBehind is the seq the command waited behind (--queue on a busy
	// session), and WaitedMS how long it waited before it started.
	QueuedBehind int   `json:"queued_behind,omitempty"`
	WaitedMS     int64 `json:"waited_ms,omitempty"`

	// notRunning: there is no exit code (no rc, or a negative one), and it is
	// known that the command was never sent, never ran or has ended. Without
	// it a row with no exit code may still be running.
	notRunning bool
}

func (r *eachResult) ok() bool {
	return r.ErrorCode == "" && r.RC != nil && *r.RC == 0
}

// eachSkip is a running guest --guests did not run in, and why: a fan-out
// that silently skipped a guest would read as "ran everywhere".
type eachSkip struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

type eachSummary struct {
	Targets int `json:"targets"`
	OK      int `json:"ok"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped,omitempty"`
	// Retried counts the rows that needed more than one try (attempts > 1).
	Retried int `json:"retried,omitempty"`
	// Coverage (--guests only) states, per hypervisor, how many domains exist,
	// how many run, and how many the command actually ran in — so "did this
	// reach every running VM?" is answered by the result itself, without a
	// separate `guest ls` to cross-check (without it agents spent a turn on that).
	Coverage []census.Coverage `json:"coverage,omitempty"`
	// AllRunningGuests is true when every running guest on every hypervisor
	// was run in (none skipped, no hypervisor whose guest list failed). With
	// --vm-match it means every MATCHING running guest (vm_match says so).
	AllRunningGuests *bool `json:"all_running_guests,omitempty"`
	// The guest scope and fan-out (--guests): vm_match, vms_filtered,
	// guest_parallel, guest_parallel_min, throttled — rolled up over the
	// hypervisors (each coverage row carries its own).
	census.FanoutInfo
}

// allRunningCovered is the all_running_guests verdict: at least one
// hypervisor answered, none failed its guest list, and every running guest
// was run in. A plain host without libvirt counts as covered (0 of 0).
func allRunningCovered(coverage []census.Coverage) bool {
	if len(coverage) == 0 {
		return false
	}
	for _, c := range coverage {
		if c.ListFailed || c.Skipped > 0 || c.Ran < c.Running {
			return false
		}
	}
	return true
}

type eachOutput struct {
	// Selection says how the targets were chosen, when --on, --on-ask or
	// --guests-only chose them.
	Selection *fanSelection `json:"selection,omitempty"`
	Results   []any         `json:"results"`
	// Groups: the same results, one entry per distinct outcome with the
	// machines that had it — what the text view prints.
	Groups []eachGroup `json:"groups,omitempty"`
	// ByLine: with --by-line, the same output inverted — every distinct
	// (masked) line with the machines that printed it.
	ByLine   *eachLineView `json:"by_line,omitempty"`
	Skipped  []eachSkip    `json:"skipped,omitempty"`
	Summary  eachSummary   `json:"summary"`
	Warnings []string      `json:"warnings,omitempty"` // e.g. a hypervisor daemon older than the guest-binary trust rule
}

func (o *execOptions) validateEachFlags() error {
	switch {
	case o.session != "":
		return fmt.Errorf("--each names every target; it cannot be combined with -s")
	case o.target != "":
		return fmt.Errorf("--each cannot be combined with --target")
	case o.raw:
		return fmt.Errorf("--each cannot be combined with --raw (one stream per target) — use --json, or the text form")
	case !o.wait:
		return fmt.Errorf("--each always waits: each target's verdict is the result — drop --wait=false")
	case o.guests && o.stdinFile != "":
		return fmt.Errorf("guest exec carries no stdin: --stdin-file cannot be combined with --guests")
	}
	return nil
}

// splitRefs parses --each's comma list, dropping blanks and duplicates.
func splitRefs(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range strings.Split(s, ",") {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out
}

// resolveEachRefs matches each ref against live sessions by exact SID, then
// exact name — never by host — under the same rule as a single ref: only a
// session this client bound answers to it (bindings.go). A host ref is
// refused outright (an error for the whole call, before anything runs): it
// would resolve to that daemon's primary, which may be another agent's
// shell, and a fan-out is exactly where that mistake would go unnoticed. A
// ref that matches nothing, or several sessions, becomes that target's own
// error row. stErr is why the record could not be read, when it could not:
// every ref it would have resolved is then an error row that says so.
func resolveEachRefs(refs []string, all []sessionCandidate, st *clientState, stErr error) ([]eachTarget, error) {
	var out []eachTarget
	seenSID := map[string]bool{}
	fail := func(ref string, err error) {
		row := &eachResult{Target: ref, Via: "session", ErrorCode: "session_not_found", Error: err.Error()}
		var se *sessionError
		if errors.As(err, &se) {
			row.ErrorCode, row.Hint = se.Code, se.Hint
		}
		out = append(out, eachTarget{Ref: ref, Err: row})
	}
	for _, ref := range refs {
		byID, byName, byHost := st.matchSID(all, ref), st.matchName(all, ref), st.matchHost(all, ref)
		m := byID
		if len(m.Picked) == 0 {
			m = byName
		}
		switch {
		case len(m.Picked) == 1:
			c := m.Picked[0]
			if seenSID[c.Info.SID] {
				continue // the same session named twice (SID and name): run once
			}
			seenSID[c.Info.SID] = true
			out = append(out, eachTarget{Ref: ref, Sock: c.Sock, Info: c.Info, MachineID: c.MachineID, DaemonVer: c.DaemonVer})
		case len(m.Picked) > 1:
			var opts []string
			for _, c := range m.Picked {
				opts = append(opts, fmt.Sprintf("%s (%s@%s)", c.Info.SID, c.Info.User, c.Info.Host))
			}
			out = append(out, eachTarget{Ref: ref, Err: &eachResult{Target: ref, Via: "session",
				ErrorCode: "ambiguous_ref",
				Error:     fmt.Sprintf("session name %q exists on several daemons — use a SID: %s", ref, strings.Join(opts, ", "))}})
		case len(byHost.Bound)+len(byHost.Reported) > 0:
			return nil, &codedError{Code: "host_ref_rejected",
				Msg:  fmt.Sprintf("--each %q is a host, not a session: a host ref resolves to that daemon's primary, which may be another agent's shell", ref),
				Hint: fmt.Sprintf("hauntty connect %s --name <you>   (then: --each <you>-%s)", ref, hostLabel(ref))}
		default:
			unbound := byID
			if len(unbound.Bound)+len(unbound.Reported) == 0 {
				unbound = byName
			}
			fail(ref, unresolvedRef(st, stErr, unbound, ref, 1))
		}
	}
	return out, nil
}

// liveSessionsAndRecord is what a fan-out resolves its refs against: the
// sessions every local daemon lists, and the client's record of what it
// bound.
func liveSessionsAndRecord() ([]sessionCandidate, *clientState, error) {
	socks, _ := filepath.Glob(protocol.SocketGlob())
	st, stErr := loadState()
	return listAllDaemons(socks), st, stErr
}

// targetHost is the label a session's row carries: the host its daemon runs on.
func targetHost(info protocol.SessionInfo, ref string) string {
	if info.Host != "" {
		return info.Host
	}
	return ref
}

// runEach is exec --each: resolve, fan out, print one result.
func (o *execOptions) runEach(job eachJob) error {
	refs := splitRefs(o.each)
	if len(refs) == 0 {
		return &codedError{Code: "usage", Msg: "--each needs at least one session SID or name"}
	}
	all, st, stErr := liveSessionsAndRecord()
	targets, err := resolveEachRefs(refs, all, st, stErr)
	if err != nil {
		return err
	}
	pol := inlinePolicy{Limit: o.maxLines, Tail: o.tail, MetaOnly: o.metaOnly, Stderr: true}

	// WHERE it runs is decided before anything runs: with --vm-match a glob
	// that matches nothing must stop the command everywhere, not let it run
	// on the hosts; with --on / --on-ask every machine named is checked
	// against what is really there; --guests-only leaves the hosts out.
	var fp *fanPlan
	if o.plan != nil {
		// The front door resolved where it runs before anything ran: its
		// list, and nothing planned again from flags.
		fp, err = o.plan(targets)
	} else {
		fp, err = o.fan.planFan(refs, targets, o.guests, o.scope)
	}
	if err != nil {
		return err
	}
	if o.fan.dryRun {
		fp.dryRun("exec", targets, o.json)
		return nil
	}
	if o.plan == nil {
		// A fan-out declares nothing: it may change something, so no census
		// taken through these sessions before it answers again.
		markChanged(refs)
	}
	sweep := fp.Guests
	if !o.json {
		fp.announce(targets)
	}

	ran := make([]bool, len(targets))
	sessResults := make([]eachResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		switch {
		case t.Err != nil && o.plan != nil:
			continue // the list has a row for each of its machines (fp.Extra)
		case t.Err != nil:
			sessResults[i], ran[i] = *t.Err, true
			continue
		case !fp.Hosts[i]:
			continue // not a target: the host is left out
		}
		ran[i] = true
		wg.Add(1)
		go func(i int, t eachTarget) {
			defer wg.Done()
			sessResults[i] = runOnSession(t, job, pol)
		}(i, t)
	}

	var guestResults []eachResult
	var skipped []eachSkip
	var coverage []census.Coverage
	var warnings []string
	if sweep {
		guestResults, skipped, coverage, warnings = runSweep(fp.Plan, targets, job, pol, o.scope.scopeOrNone())
		coverage = append(coverage, fp.Cov...)
	}
	wg.Wait()

	var results []eachResult
	for i := range sessResults {
		if ran[i] {
			results = append(results, sessResults[i])
		}
	}
	results = append(results, guestResults...)
	if len(fp.Extra) > 0 {
		results = append(results, fp.Extra...)
		sort.SliceStable(results, func(i, j int) bool { return census.GuestLess(results[i].Target, results[j].Target) })
	}
	late := lateNote(results, o.timeout, o.fleetDefault, o.waitLonger)
	o.results = results
	out := buildEachOutput(results, skipped, leanEnabled(o.lean))
	out.Warnings = warnings
	if fp.Sel != nil {
		sel := *fp.Sel
		sel.Targets = len(results)
		out.Selection = &sel
	}
	guests := sweep
	if guests {
		out.Summary.Coverage = coverage
		out.Summary.FanoutInfo = rollupFanout(coverage, o.scope.scopeOrNone().Globs)
		all := allRunningCovered(coverage)
		out.Summary.AllRunningGuests = &all
	}
	o.printFanout(&out, results, skipped, coverage, warnings, guests)
	if late != "" && !o.json {
		fmt.Println(late)
	}
	if agentOut {
		nextHint = fanoutNext(refs, o.scope, o.fan)
	}
	if code := eachExit(results, out.Summary, guests); code != 0 {
		return &ExitError{Code: code, Silent: true}
	}
	return nil
}

// printFanout prints a fan-out's result: one JSON object with --json, else
// the view that was asked for — for an agent, by output when the machines
// agree and by line when they almost do — and the coverage of a sweep.
func (o *execOptions) printFanout(out *eachOutput, results []eachResult, skipped []eachSkip, coverage []census.Coverage, warnings []string, guests bool) {
	// How the text is printed: what was asked for, else — for an agent — by
	// output when the machines agree, by line when they almost do.
	view := fanoutView(len(results), len(out.Groups), o.perMachine, o.byOutput, o.byLine)
	var byLine eachLineView
	if view == "by-line" || o.byLine {
		byLine = buildEachLines(results, !o.noMask)
	}
	if o.byLine {
		out.ByLine = &byLine // --json: the lines beside results
	}
	selected := o.fan.selecting() || o.plan != nil
	switch {
	case o.json:
		printJSON(*out)
	case view == "by-line":
		printWarningsStderr(warnings)
		printEachByLine(os.Stdout, results, out.Groups, skipped, byLine, census.FactOpts{Common: o.common})
		cutUnit, cutRemedy = "lines", "--per-machine prints each machine's own output (or narrow the command)"
		printCoverageText(coverage, guests, selected)
	case view == "one" && len(skipped) == 0:
		printWarningsStderr(warnings)
		printEachOne(results[0])
	case view == "by-output":
		// A fan-out: one line per distinct result with the machines that
		// gave it. --per-machine prints every machine's own output.
		printWarningsStderr(warnings)
		printEachByOutput(os.Stdout, results, out.Groups, skipped)
		printCoverageText(coverage, guests, selected)
	default:
		printWarningsStderr(warnings)
		printEachText(results, skipped)
		printCoverageText(coverage, guests, selected)
	}
}

// Exit statuses of a fan-out: exitRanFailed when the command failed on a
// machine it ran on; exitNotEverywhere when it succeeded wherever it ran but
// did not run everywhere it should have (a target unreachable, a running
// guest skipped). Either way, "ran everywhere and succeeded" is 0 alone.
const (
	exitRanFailed     = 1
	exitNotEverywhere = 3
)

// eachExit is exec --each's exit status. A guest past its deadline ran
// the command (it is left running there): a failure where it ran, as a
// host past its deadline is.
func eachExit(results []eachResult, s eachSummary, guests bool) int {
	for i := range results {
		if r := &results[i]; r.RC != nil && !r.ok() || r.TimedOut {
			return exitRanFailed
		}
	}
	if eachFailed(s, guests) {
		return exitNotEverywhere
	}
	return 0
}

// eachFailed says whether a fan-out is short of "ran everywhere and
// succeeded": a failed or unreachable row, or — with --guests — a running
// guest the command did not run in (a skipped guest must not read as
// success).
func eachFailed(s eachSummary, guests bool) bool {
	return s.Failed > 0 || guests && (s.AllRunningGuests == nil || !*s.AllRunningGuests)
}

// buildEachOutput assembles the one --each object, leaning each row on request.
func buildEachOutput(results []eachResult, skipped []eachSkip, lean bool) eachOutput {
	out := eachOutput{Results: []any{}, Skipped: skipped}
	for i := range results {
		// stdout is an array of lines; stdout_text is the same output as one
		// string, so a script that expects either finds it.
		results[i].StdoutText = strings.Join(results[i].Stdout, "\n")
	}
	out.Groups = groupEachResults(results)
	for i := range results {
		r := results[i]
		if r.ok() {
			out.Summary.OK++
		} else {
			out.Summary.Failed++
		}
		if r.Attempts > 1 {
			out.Summary.Retried++
		}
		if lean {
			if raw, err := leanJSON(r); err == nil {
				out.Results = append(out.Results, raw)
				continue
			}
		}
		out.Results = append(out.Results, r)
	}
	out.Summary.Targets = len(results)
	out.Summary.Skipped = len(skipped)
	return out
}

// runOnSession runs the job in one session and collects its verdict — the
// same exec / done / read exchange a single `exec --json` makes, minus the
// ticker and the re-attach (a lost transport is reported with the exact
// commands that collect the command, which keeps running remotely).
//
// exec is NOT idempotent: a transport failure is retried only while the
// command provably has not been sent (the dial, or the probe round trip
// before it — retry.go). From the moment the exec request is written, a
// failure is reported, never retried.
func runOnSession(t eachTarget, job eachJob, pol inlinePolicy) eachResult {
	r, n, _ := withRetry(retryUndelivered, nil, func() (eachResult, error) {
		return runOnSessionOnce(t, job, pol)
	})
	r.Attempts = attemptsField(n)
	return r
}

// runOnSessionOnce is one try. The row is always filled; the error is the
// transport failure behind a failed row (nil when the daemon answered),
// marked notDelivered only before the exec request was sent.
func runOnSessionOnce(t eachTarget, job eachJob, pol inlinePolicy) (eachResult, error) {
	r := eachResult{Target: targetHost(t.Info, t.Ref), Via: "session", SID: t.Info.SID, SessionName: t.Info.Name}
	ref := t.Info.SID
	if t.Info.Name != "" {
		ref = t.Info.Name
	}
	conn, err := protocol.DialDaemonTimeout(t.Sock, 2*time.Second)
	if err != nil {
		r.ErrorCode, r.Error, r.Hint = "session_unreachable", fmt.Sprintf("session %s: daemon went away: %v", ref, err), connectHint(ref)
		r.notRunning = true
		return r, notDelivered(err)
	}
	defer conn.Close()
	enc := protocol.NewEncoder(conn)
	dec := protocol.NewDecoder(conn)

	ifBusy := "fail"
	if job.Queue {
		ifBusy = ""
	}
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	// Prove the channel end to end before the command goes out: a forward
	// that accepted the connection with nothing behind it fails here, where
	// a retry cannot run anything twice.
	if err := probeDaemon(enc, dec); err != nil {
		r.ErrorCode, r.Error, r.Hint = "session_unreachable", fmt.Sprintf("session %s: %v (the command was not sent)", ref, err), connectHint(ref)
		r.notRunning = true
		return r, err
	}
	// ---- the command is sent below: no failure from here on is retried ----
	if err := enc.Encode(&protocol.Request{
		Op: protocol.OpExec, Cmd: job.Cmd, SID: t.Info.SID,
		NonInteractive: job.Yes, TimeoutS: int(job.ExecTimeout.Seconds()),
		Subshell: job.Subshell, Stdin: job.Stdin, IfBusy: ifBusy,
		Redact: job.Redact, NoRedactStdin: job.NoRedactStdin,
	}); err != nil {
		r.ErrorCode, r.Error = "exec_failed", fmt.Sprintf("send exec: %v", err)
		r.Hint = unconfirmedHint(ref)
		return r, err
	}
	var ack protocol.Response
	if err := dec.Decode(&ack); err != nil {
		// The daemon starts the command BEFORE it writes the ack, so a
		// missing ack does not mean it did not run: report, never re-send.
		r.ErrorCode, r.Error = "exec_failed", fmt.Sprintf("read ack: %v — the command may have started; not re-sent", err)
		r.Hint = unconfirmedHint(ref)
		return r, err
	}
	if ack.Op == protocol.OpError {
		if ack.ErrorCode == "session_busy" {
			r.ErrorCode, r.Error, r.Seq = "session_busy", ack.Error, ack.QueuedBehind
			r.notRunning = true
			r.Hint = fmt.Sprintf("hauntty wait -s %s --seq %d; or re-run with --queue", ref, ack.QueuedBehind)
			return r, nil
		}
		r.ErrorCode, r.Error = "exec_failed", "exec error: "+ack.Error
		return r, nil
	}
	r.Seq = ack.Seq
	start := time.Now()

	clientWait := job.ExecTimeout + 30*time.Second
	conn.SetDeadline(time.Now().Add(clientWait))
	var done *protocol.Response
	var firstSign time.Time
	for done == nil {
		var resp protocol.Response
		if err := dec.Decode(&resp); err != nil {
			code := "transport_lost"
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				code = "client_timeout"
			}
			r.ErrorCode, r.Error = code, fmt.Sprintf("lost the verdict of seq %d (%v); it may still be running", r.Seq, err)
			r.Hint = fmt.Sprintf("hauntty wait -s %s --seq %d && %s", ref, r.Seq, readRef(ref, r.Seq, "stdout"))
			return r, &verdictLostError{Seq: r.Seq, err: err}
		}
		if firstSign.IsZero() && (resp.Op == protocol.OpStatus || resp.Op == protocol.OpDone) {
			firstSign = time.Now()
		}
		switch resp.Op {
		case protocol.OpStatus:
			if resp.State != protocol.StateWaitingInput {
				conn.SetDeadline(time.Now().Add(clientWait))
			}
		case protocol.OpDone:
			d := resp
			done = &d
		}
	}

	rc := 0
	if done.RC != nil {
		rc = *done.RC
	}
	r.RC = &rc
	r.StdoutLines, r.StderrLines = done.StdoutLines, done.StderrLines
	r.DurationMS = time.Since(start).Milliseconds()
	if ack.QueuedBehind > 0 {
		r.QueuedBehind, r.WaitedMS = ack.QueuedBehind, queueWait(start, firstSign).Milliseconds()
	}
	r.TimedOut = done.TimedOut
	if done.Error != "" {
		r.Error = done.Error
	}
	r.notRunning = rc < 0 && protocol.SaysNeverRan(done.Error)

	conn.SetDeadline(time.Now().Add(30 * time.Second))
	out, offset, errLines := inlineStreams(enc, dec, t.Info.SID, r.Seq, done.StdoutLines, done.StderrLines, pol)
	r.Stdout, r.StdoutOffset, r.Stderr = out, offset, errLines
	r.StdoutTruncated = done.StdoutLines - len(out)
	r.StderrTruncated = done.StderrLines - len(errLines)
	if r.StdoutTruncated > 0 {
		r.StdoutRef = readRef(ref, r.Seq, "stdout")
	}
	if r.StderrTruncated > 0 {
		r.StderrRef = readRef(ref, r.Seq, "stderr")
	}
	return r, nil
}

// unconfirmedHint is what a caller checks before re-running a command whose
// exec request was sent but never acknowledged.
func unconfirmedHint(ref string) string {
	return fmt.Sprintf("check before re-running — it may have started: hauntty list --last-cmd (session %s), or hauntty peek -s %s", ref, ref)
}

// sweepHyp is one hypervisor of a guest sweep, after its guests were listed
// and narrowed to the scope.
type sweepHyp struct {
	label, sock, sid string
	guests           []protocol.GuestInfo // every domain in scope, any state (what --on is checked against)
	run              []string             // in scope, running, exec-capable — in domain order
	skipped          []eachSkip           // in scope and running, but not runnable in
	cov              census.Coverage      // counts of the IN-SCOPE domains
	listErr          *eachResult          // the guest list failed: coverage unknown
	total            int                  // every domain on the hypervisor, in scope or not
	note             string               // "no libvirt on this host"
}

// sweepPlan is a guest sweep resolved but not yet run: which guests of which
// hypervisor are in scope.
type sweepPlan struct {
	scope    guestScope
	hyps     []*sweepHyp
	coverage []census.Coverage // targets that are the same machine as another (covered_by rows)
	warnings []string
}

// planGuestSweep lists the guests of the hypervisor of each resolved session
// — once per MACHINE, however many of the given sessions (or daemons: two
// users' daemons on one host) share it — when the machine can be IDENTIFIED
// (same socket, or the same non-empty machine-id AND hostname). Two daemons
// that report no machine-id are NOT merged, so naming sessions of
// both runs the job twice in each guest: the deliberate price of never
// silently dropping a cloned hypervisor. A target deduplicated onto another
// daemon still gets a coverage row naming who covered it; warnings name every
// hypervisor daemon older than the guest-binary trust rule (its guest-list
// probes and runs guest binaries as root under the old rule).
//
// The scope's globs are applied HERE, by this client, to whatever list the
// daemon returned — the one place a sweep's guests are chosen.
func planGuestSweep(targets []eachTarget, scope guestScope) *sweepPlan {
	p := &sweepPlan{scope: scope}
	var kept []eachTarget
	for _, t := range targets {
		if t.Err != nil {
			continue
		}
		var covering *eachTarget
		for i := range kept {
			if sameMachine(kept[i], t) {
				covering = &kept[i]
				break
			}
		}
		if covering != nil {
			// Two sessions of one daemon are one sweep, nothing to report.
			if covering.Sock != t.Sock {
				p.coverage = append(p.coverage, census.Coverage{Hypervisor: targetHost(t.Info, t.Ref),
					Session: sessionRef(t), CoveredBy: sessionRef(*covering)})
			}
			continue
		}
		kept = append(kept, t)
		label := targetHost(t.Info, t.Ref)
		p.hyps = append(p.hyps, &sweepHyp{label: label, sock: t.Sock, sid: t.Info.SID})
		if w := guestTrustWarning(t.DaemonVer, label); w != "" {
			p.warnings = append(p.warnings, w)
		}
	}
	var wg sync.WaitGroup
	for _, h := range p.hyps {
		wg.Add(1)
		go func(h *sweepHyp) {
			defer wg.Done()
			h.list(scope)
		}(h)
	}
	wg.Wait()
	return p
}

// list fetches one hypervisor's guests and narrows them to the scope.
func (h *sweepHyp) list(scope guestScope) {
	h.cov = census.Coverage{Hypervisor: h.label}
	// The guest list only reads: a transport failure is retried (retry.go).
	resp, n, err := withRetry(retryIdempotent, nil, func() (*protocol.Response, error) {
		conn, err := protocol.DialDaemonTimeout(h.sock, 2*time.Second)
		if err != nil {
			return nil, fmt.Errorf("dial hypervisor daemon: %w", err)
		}
		defer conn.Close()
		// vm_match / guest_parallel let a daemon that knows them probe only
		// the guests in scope; an older one ignores both and lists them all.
		return guestRequest(conn, h.sid, &protocol.Request{Op: protocol.OpGuestList,
			VMMatch: scope.Globs, GuestParallel: scope.Parallel}, guestListDeadline)
	})
	h.cov.ListAttempts = attemptsField(n)
	if err != nil && libvirtAbsent(err) {
		// A plain host is not a hypervisor that failed: it has no guests.
		h.note = "no libvirt on this host"
		h.cov.Note = h.note
		return
	}
	if err != nil {
		h.cov.ListFailed = true
		h.listErr = &eachResult{Target: h.label + "/*", Via: "guest-agent", ErrorCode: "guest_list_failed",
			Error: err.Error(), Attempts: attemptsField(n)}
		return
	}
	guests, left := filterGuests(resp, scope.Globs)
	h.guests = guests
	h.total = len(guests) + left
	h.run, h.skipped = eligibleGuests(h.label, guests)
	h.cov.Domains, h.cov.VMsFiltered = len(guests), left
	for _, g := range guests {
		if g.State == "running" {
			h.cov.Running++
		}
	}
	h.cov.Ran, h.cov.Skipped = len(h.run), len(h.skipped)
	if scope.filtered() && len(guests) == 0 {
		h.cov.Note = fmt.Sprintf("no domain matches %s (%d domain(s) exist)", scope.globList(), h.total)
	}
}

// noMatch is the "zero matches" error: a filter was given and no hypervisor
// has a domain it matches. A hypervisor whose guest list failed may hold
// matches nobody saw — that is its own failed row, not this error.
func (p *sweepPlan) noMatch() error {
	if !p.scope.filtered() || len(p.hyps) == 0 {
		return nil
	}
	var where []string
	for _, h := range p.hyps {
		if h.listErr != nil || h.cov.Domains > 0 {
			return nil
		}
		where = append(where, domainCount(h.label, h.total, h.note))
	}
	return vmNoMatchError(p.scope.Globs, where)
}

// preflightSweep resolves a FILTERED sweep before its verb runs anything,
// so "zero matches" is an error and not a command that ran on the hosts
// only. Without a filter it returns nil: the sweep is planned when it runs,
// concurrently with the hosts, as it always was.
func preflightSweep(targets []eachTarget, sf guestScopeFlags) (*sweepPlan, error) {
	scope, err := sf.scope()
	if err != nil {
		return nil, err
	}
	if !scope.filtered() {
		return nil, nil
	}
	plan := planGuestSweep(targets, scope)
	if err := plan.noMatch(); err != nil {
		return nil, err
	}
	return plan, nil
}

// runSweep runs a planned sweep, planning it first, in scope, when the verb
// did not.
func runSweep(plan *sweepPlan, targets []eachTarget, job eachJob, pol inlinePolicy, scope guestScope) ([]eachResult, []eachSkip, []census.Coverage, []string) {
	if plan == nil {
		plan = planGuestSweep(targets, scope)
	}
	return plan.run(job, pol)
}

// guestSweep runs the job in every running, exec-capable guest in scope on
// the hypervisor of each resolved session. Results are sorted by hypervisor,
// then domain.
func guestSweep(targets []eachTarget, job eachJob, pol inlinePolicy, scope guestScope) ([]eachResult, []eachSkip, []census.Coverage, []string) {
	plan := planGuestSweep(targets, scope)
	if err := plan.noMatch(); err != nil {
		var ce *codedError
		if !errors.As(err, &ce) {
			ce = &codedError{Msg: err.Error()}
		}
		return []eachResult{{Target: "*/" + plan.scope.globList(), Via: "guest-agent", ErrorCode: ce.Code, Error: ce.Msg, Hint: ce.Hint}},
			nil, plan.allCoverage(), plan.warnings
	}
	return plan.run(job, pol)
}

func (p *sweepPlan) allCoverage() []census.Coverage {
	coverage := append([]census.Coverage{}, p.coverage...)
	for _, h := range p.hyps {
		coverage = append(coverage, h.cov)
	}
	sortCoverage(coverage)
	return coverage
}

func sortCoverage(coverage []census.Coverage) {
	sort.SliceStable(coverage, func(i, j int) bool {
		if coverage[i].Hypervisor != coverage[j].Hypervisor {
			return coverage[i].Hypervisor < coverage[j].Hypervisor
		}
		return coverage[i].CoveredBy < coverage[j].CoveredBy // the sweep row first
	})
}

// run executes the job in every planned guest, hypervisors in parallel.
func (p *sweepPlan) run(job eachJob, pol inlinePolicy) ([]eachResult, []eachSkip, []census.Coverage, []string) {
	var mu sync.Mutex
	var results []eachResult
	var skipped []eachSkip
	var wg sync.WaitGroup
	for _, h := range p.hyps {
		wg.Add(1)
		go func(h *sweepHyp) {
			defer wg.Done()
			res := h.sweep(p.scope, job, pol)
			mu.Lock()
			results = append(results, res...)
			skipped = append(skipped, h.skipped...)
			mu.Unlock()
		}(h)
	}
	wg.Wait()
	sort.SliceStable(results, func(i, j int) bool { return census.GuestLess(results[i].Target, results[j].Target) })
	sort.SliceStable(skipped, func(i, j int) bool { return census.GuestLess(skipped[i].Target, skipped[j].Target) })
	return results, skipped, p.allCoverage(), p.warnings
}

// sweep runs the job in each of one hypervisor's planned guests, at most the
// fan-out's bound at a time (--guest-parallel, lowered by the pressure guard
// while the hypervisor is under pressure), and records how the fan-out ran
// on the hypervisor's coverage row.
func (h *sweepHyp) sweep(scope guestScope, job eachJob, pol inlinePolicy) []eachResult {
	if h.listErr != nil {
		return []eachResult{*h.listErr}
	}
	if len(h.run) == 0 {
		return nil
	}
	lim := newSweepLimiter(h.sock, h.sid, scope)
	results := make([]eachResult, len(h.run))
	var wg sync.WaitGroup
	for i, name := range h.run {
		lim.Acquire()
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			defer lim.Release()
			results[i] = guestRunFn(h.label, h.sock, h.sid, name, job, pol)
		}(i, name)
	}
	wg.Wait()
	lim.Stop()
	h.cov.SetFanout(lim.Stats())
	return results
}

// sessionRef is how a target's session is named back to the caller.
func sessionRef(t eachTarget) string {
	if t.Info.Name != "" {
		return t.Info.Name
	}
	return t.Info.SID
}

// sameMachine says whether two resolved sessions run on one host, for the
// purpose of sweeping its guests once: the same daemon socket, or — through
// two daemons — the same machine-id AND the same hostname (case-insensitive,
// trailing dot ignored). Either alone is not enough: a cloned hypervisor can
// keep an un-regenerated /etc/machine-id, and two machines can share a
// hostname; deduplicating them would silently drop one machine's guests.
// Daemons that report no machine-id are never merged (their guests may then
// be swept twice — visible, unlike a missing machine).
func sameMachine(a, b eachTarget) bool {
	if a.Sock == b.Sock {
		return true
	}
	ha, hb := normHost(a.Info.Host), normHost(b.Info.Host)
	return a.MachineID != "" && a.MachineID == b.MachineID && ha != "" && ha == hb
}

func normHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// libvirtAbsent recognises a guest-list refusal that means "this host runs
// no libvirt" (error_code libvirt_absent, or from a daemon that sends no
// error code the words "no libvirt socket found") — as opposed to a libvirt
// that failed.
func libvirtAbsent(err error) bool {
	m := err.Error()
	return strings.Contains(m, "libvirt_absent") || strings.Contains(m, "no libvirt socket found")
}

// eligibleGuests picks, in domain order, the running guests whose agent
// answers with guest-exec enabled; every other RUNNING guest is a skip with
// its reason. Domains that are not running are neither (nothing to run in).
func eligibleGuests(label string, guests []protocol.GuestInfo) ([]string, []eachSkip) {
	sorted := append([]protocol.GuestInfo{}, guests...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	var run []string
	var skipped []eachSkip
	for _, g := range sorted {
		if g.State != "running" {
			continue
		}
		a := g.Agent
		switch {
		case a == nil:
			skipped = append(skipped, eachSkip{label + "/" + g.Name, "guest agent state unknown (libvirt read without agent access)"})
		case !a.Present:
			skipped = append(skipped, eachSkip{label + "/" + g.Name, "no qemu-guest-agent answering"})
		case !a.Exec:
			skipped = append(skipped, eachSkip{label + "/" + g.Name, "guest-exec is disabled in the guest"})
		default:
			run = append(run, g.Name)
		}
	}
	return run, skipped
}

// guestRunFn runs a job in one guest; a variable so that tests need no
// hypervisor.
var guestRunFn = runOnGuest

// runOnGuest runs the job in one guest over its agent (root, /bin/sh,
// stateless) and bounds what it inlines the way a session row does. A guest
// has no seq to read back, so what is not inlined is only counted.
//
// A guest-exec has no ack: once it is sent, a lost answer cannot tell "ran"
// from "never ran". So only an Idempotent job is re-sent after a transport
// failure; any other is retried only before it was sent (retry.go).
func runOnGuest(label, sock, sid, vm string, job eachJob, pol inlinePolicy) eachResult {
	policy := retryUndelivered
	if job.Idempotent {
		policy = retryIdempotent
	}
	// One -t for the row, across every try: a re-sent query gets only what
	// the earlier tries left of it.
	budget := job.ExecTimeout
	if job.Timeout > 0 {
		budget = job.Timeout
	}
	deadline := time.Now().Add(budget)
	first := budget > 0
	r, n, _ := withRetryBy(deadline, policy, nil, func() (eachResult, error) {
		try := job
		// The first try is sent the whole -t: what is left of it, cut to
		// whole seconds, would be one second short.
		try.Timeout = budgetLeft(deadline)
		if first {
			try.Timeout, first = budget, false
		}
		return runOnGuestOnce(label, sock, sid, vm, try, pol)
	})
	r.Attempts = attemptsField(n)
	return r
}

// runOnGuestOnce is one try; the error is the transport failure behind a
// failed row (nil when the daemon answered).
func runOnGuestOnce(label, sock, sid, vm string, job eachJob, pol inlinePolicy) (eachResult, error) {
	r := eachResult{Target: label + "/" + vm, Via: "guest-agent"}
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		r.ErrorCode, r.Error = "guest_exec_failed", fmt.Sprintf("dial hypervisor daemon: %v", err)
		r.notRunning = true
		return r, notDelivered(err)
	}
	defer conn.Close()
	if !job.Idempotent {
		conn.SetDeadline(time.Now().Add(30 * time.Second))
		if err := probeDaemon(protocol.NewEncoder(conn), protocol.NewDecoder(conn)); err != nil {
			r.ErrorCode, r.Error = "guest_exec_failed", fmt.Sprintf("%v (the command was not sent)", err)
			r.notRunning = true
			return r, err
		}
	}
	start := time.Now()
	timeout := job.ExecTimeout
	if job.Timeout > 0 {
		timeout = job.Timeout
	}
	resp, err := guestRequest(conn, sid, &protocol.Request{
		Op: protocol.OpGuestExec, VM: vm, Cmd: job.Cmd, TimeoutS: int(timeout.Seconds()),
	}, timeout+30*time.Second)
	if err != nil {
		// The deadline that ended it is said: timed_out, as on a host, with
		// the code guest exec gives it. The command may still be running in
		// the guest (deadline.go).
		r.ErrorCode, r.Error, r.TimedOut = "guest_exec_failed", err.Error(), guestTimedOut(err)
		var ce *codedError
		if errors.As(err, &ce) {
			// It was not run, or it ran and only its answer was lost.
			r.notRunning = ce.Code == protocol.ErrGuestNoBound || ce.Code == protocol.ErrGuestUnpackBound ||
				ce.Code == protocol.ErrGuestReplyLost || ce.Code == protocol.ErrGuestReplyTooLarge
		}
		if r.TimedOut {
			r.ErrorCode = protocol.ErrGuestDeadline
		}
		return r, err
	}
	if resp.Guest == nil {
		r.ErrorCode, r.Error = "guest_exec_failed", "empty response"
		return r, nil
	}
	g := resp.Guest
	rc := g.RC
	r.RC = &rc
	r.DurationMS = time.Since(start).Milliseconds()
	r.AgentTruncated = g.Truncated
	r.StdoutLines, r.StderrLines = len(g.Stdout), len(g.Stderr)
	offset, n := pol.stdoutWindow(len(g.Stdout))
	if n > 0 {
		r.Stdout = g.Stdout[offset : offset+n]
		r.StdoutOffset = offset
	}
	if !pol.MetaOnly && len(g.Stderr) > 0 && len(g.Stderr) <= pol.limit() {
		r.Stderr = g.Stderr
	}
	r.StdoutTruncated = r.StdoutLines - len(r.Stdout)
	r.StderrTruncated = r.StderrLines - len(r.Stderr)
	if r.StdoutTruncated > 0 || g.Truncated {
		r.Hint = "a guest has no seq to read back: filter in the command, raise --max-lines/--tail, or redirect to a file and 'hauntty guest pull'"
	}
	if g.Note != "" && r.Error == "" {
		r.Error = g.Note
	}
	return r, nil
}

// ---------------------------------------------------- the by-output view
//
// A fan-out's text, de-duplicated by output (`exec by-output v1`):
//
//	# hauntty exec by-output v1 targets=31 ok=30 failed=1 unreachable=0
//	 1/31 rc=1 out="" err="Failed to disable unit: Unit x.service does not exist."   on: hv1/vm-044
//	30/31 rc=0 out="inactive\ndisabled"   on: hv1/vm-{014,028,031} hv2/vm-{…}
//
// Thirty-one guests that answer the same thing are one line, so "did it land
// everywhere" is read, not scripted. What could not be reached is never
// folded into an rc: it has its own lines, first.

const (
	byOutputVersion = "v1"
	// byOutputMin: from this many targets the by-output view is the default.
	byOutputMin = census.DedupMin
	// byOutputMaxLines / byOutputMaxBytes: how much of a group's output a
	// line shows before it is cut (the JSON and --per-machine have all of it).
	byOutputMaxLines = 5
	byOutputMaxBytes = 400
)

// eachGroup is one distinct outcome of a fan-out and the machines that had it.
type eachGroup struct {
	// RC is absent when the machines could not be reached: error_code and
	// error say why, and nothing is known about what ran there.
	RC          *int     `json:"rc,omitempty"`
	ErrorCode   string   `json:"error_code,omitempty"`
	Error       string   `json:"error,omitempty"`
	TimedOut    bool     `json:"timed_out,omitempty"`
	Stdout      []string `json:"stdout"`               // the lines: an ARRAY
	StdoutText  string   `json:"stdout_text"`          // the same lines joined with "\n": one string
	StdoutLines int      `json:"stdout_lines"`         // lines the command printed (more than len(stdout) when not all were inlined)
	Stderr      string   `json:"stderr,omitempty"`     // the first line of stderr
	StdoutRef   string   `json:"stdout_ref,omitempty"` // a session's command that reads all of the output, when it was not all inlined
	Count       int      `json:"count"`
	Machines    []string `json:"machines"`
}

// groupEachResults groups a fan-out's rows by (rc, stdout, the first line of
// stderr) — and, for a row with no rc, by its error. Unreachable groups
// first, then failures, then successes; within each, most machines first.
func groupEachResults(results []eachResult) []eachGroup {
	byKey := map[string]*eachGroup{}
	var order []string
	for i := range results {
		r := &results[i]
		g := eachGroup{Stdout: r.Stdout, StdoutText: strings.Join(r.Stdout, "\n"), StdoutLines: r.StdoutLines, TimedOut: r.TimedOut, StdoutRef: r.StdoutRef}
		if g.Stdout == nil {
			g.Stdout = []string{}
		}
		var key string
		if r.RC == nil {
			g.ErrorCode, g.Error = r.ErrorCode, r.Error
			g.Stdout, g.StdoutText, g.StdoutLines, g.StdoutRef = []string{}, "", 0, ""
			key = fmt.Sprintf("unreachable\x00%v\x00%s\x00%s", r.TimedOut, r.ErrorCode, r.Error)
		} else {
			rc := *r.RC
			g.RC = &rc
			if len(r.Stderr) > 0 {
				g.Stderr = r.Stderr[0]
			}
			key = fmt.Sprintf("rc\x00%d\x00%v\x00%d\x00%s\x00%s", rc, r.TimedOut, r.StdoutLines, g.StdoutText, g.Stderr)
			if r.StdoutTruncated > 0 || r.StdoutOffset > 0 {
				// Only part of it was compared: two outputs that agree on what
				// was inlined may differ in the rest, so it stands alone.
				key += "\x00" + r.Target
			}
		}
		if byKey[key] == nil {
			one := g
			byKey[key] = &one
			order = append(order, key)
		} else if byKey[key].StdoutRef != "" {
			byKey[key].StdoutRef = "" // several machines: no one command reads them all
		}
		byKey[key].Machines = append(byKey[key].Machines, r.Target)
	}
	out := make([]eachGroup, 0, len(order))
	for _, k := range order {
		g := byKey[k]
		sort.SliceStable(g.Machines, func(i, j int) bool { return census.GuestLess(g.Machines[i], g.Machines[j]) })
		g.Count = len(g.Machines)
		out = append(out, *g)
	}
	rank := func(g eachGroup) int {
		switch {
		case g.RC == nil && !g.TimedOut:
			return 0
		case g.TimedOut || *g.RC != 0:
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := rank(out[i]), rank(out[j]); a != b {
			return a < b
		}
		return out[i].Count > out[j].Count
	})
	return out
}

// byOutputText is a group's output as the line shows it: all of it, or its
// first byOutputMaxLines lines / byOutputMaxBytes bytes and "…(+n lines)".
func byOutputText(g eachGroup) (text string, cut bool) {
	lines := g.Stdout
	shown := lines
	if len(shown) > byOutputMaxLines {
		shown = shown[:byOutputMaxLines]
	}
	text = strings.Join(shown, "\n")
	if len(text) > byOutputMaxBytes {
		text = text[:byOutputMaxBytes]
		for len(text) > 0 {
			if r, size := utf8.DecodeLastRuneInString(text); r != utf8.RuneError || size != 1 {
				break
			}
			text = text[:len(text)-1] // never half a rune
		}
		shown = strings.Split(text, "\n")
		cut = true
	}
	switch more := g.StdoutLines - len(shown); {
	case more > 0:
		return text + fmt.Sprintf("…(+%d lines)", more), true
	case cut:
		return text + "…(cut)", true
	}
	return text, false
}

// eachCounts are the header's ok, failed and unreachable. A row that was
// not answered within its deadline is a failure where the command ran (a
// guest's has no exit code: its command is left running), as --json's
// summary counts it; unreachable is a machine the command was not sent to,
// or whose answer was lost for another reason.
func eachCounts(results []eachResult) (ok, failed, unreachable int) {
	for i := range results {
		switch r := &results[i]; {
		case r.RC == nil && !r.TimedOut:
			unreachable++
		case r.ok():
			ok++
		default:
			failed++
		}
	}
	return ok, failed, unreachable
}

// groupOutcome is how a group with no exit code is written: timeout=1 for
// the machines that did not answer within the deadline, else unreachable;
// then the code and the reason.
func groupOutcome(g eachGroup) string {
	word := "unreachable"
	if g.TimedOut {
		word = "timeout=1"
	}
	return word + " error=" + census.FlatQuote(firstNonEmpty(g.ErrorCode, "unknown")) + " reason=" + census.FlatQuote(census.FlatNote(g.Error))
}

// printEachByOutput prints a fan-out's result one line per distinct outcome.
func printEachByOutput(w io.Writer, results []eachResult, groups []eachGroup, skipped []eachSkip) {
	ok, failed, unreachable := eachCounts(results)
	hdr := fmt.Sprintf("# hauntty exec by-output %s targets=%d ok=%d failed=%d unreachable=%d", byOutputVersion, len(results), ok, failed, unreachable)
	if len(skipped) > 0 {
		hdr += fmt.Sprintf(" skipped=%d", len(skipped))
	}
	hdr += queuedHeader(results)
	if agentOut {
		hdr += " view=by-output" // an agent's fan-out picks its view, and says which
	}
	fmt.Fprintln(w, hdr)
	width := len(strconv.Itoa(len(results)))
	anyCut := false
	for _, g := range groups {
		line := fmt.Sprintf("%*d/%-*d ", width, g.Count, width, len(results))
		if g.RC == nil {
			line += groupOutcome(g)
		} else {
			text, cut := byOutputText(g)
			anyCut = anyCut || cut
			line += fmt.Sprintf("rc=%d", *g.RC)
			if g.TimedOut {
				line += " timeout=1"
			}
			line += " out=" + census.FlatQuote(text)
			if g.Stderr != "" {
				line += " err=" + census.FlatQuote(g.Stderr)
			}
			if cut && g.StdoutRef != "" {
				line += " ref=" + census.FlatQuote(g.StdoutRef)
			}
		}
		fmt.Fprintln(w, line+"   on: "+strings.Join(census.CompressMachines(g.Machines), " "))
	}
	// A running guest the command could not run in: named, with why.
	byReason := map[string][]string{}
	var reasons []string
	for _, s := range skipped {
		if byReason[s.Reason] == nil {
			reasons = append(reasons, s.Reason)
		}
		byReason[s.Reason] = append(byReason[s.Reason], s.Target)
	}
	for _, r := range reasons {
		fmt.Fprintf(w, "%*d %*s skipped reason=%s   on: %s\n", width, len(byReason[r]), width, "", census.FlatQuote(r), strings.Join(census.CompressMachines(byReason[r]), " "))
	}
	if anyCut {
		fmt.Fprintln(w, "# output cut at 5 lines / 400 bytes: the same command with --per-machine prints all of it (--json: results[].stdout)")
	}
	if n := notRunIn(results, skipped); n > 0 {
		fmt.Fprintf(w, "# %d machine(s) were not run in (unreachable or skipped, above): the command's effect there is unknown — say so\n", n)
	}
}

// printEachOne is the agent's form of a fan-out that reached ONE machine:
// what a single exec prints — `rc=… lines=…`, then the output as the command
// printed it. A guest's header says how it ran (over its agent, as root).
func printEachOne(r eachResult) {
	if r.RC == nil {
		fmt.Printf("rc=-1 lines=0 target=%s error=%s reason=%s\n", r.Target, census.FlatQuote(firstNonEmpty(r.ErrorCode, "unknown")), census.FlatQuote(census.FlatNote(r.Error)))
		if r.Hint != "" {
			fmt.Fprintf(os.Stderr, "hint: %s\n", r.Hint)
		}
		return
	}
	extra := []string{"target=" + r.Target}
	if r.Via == "guest-agent" {
		extra = append(extra, "via=guest-agent", "user=root")
	}
	if r.QueuedBehind > 0 {
		extra = append(extra, fmt.Sprintf("queued_behind=%d waited=%s", r.QueuedBehind, (time.Duration(r.WaitedMS)*time.Millisecond).Round(100*time.Millisecond)))
	}
	ref := r.StdoutRef
	if r.StdoutTruncated == 0 {
		ref = ""
	}
	fmt.Println(agentExecHeader(*r.RC, r.StdoutLines, r.StderrLines, r.TimedOut, nil, "", ref, extra...))
	for _, l := range r.Stdout {
		fmt.Println(l)
	}
	if ref != "" {
		cutUnit, cutRemedy = "lines", ref
	}
	for _, l := range r.Stderr {
		fmt.Fprintln(os.Stderr, l)
	}
}

// printEachText is the text form: per target a header line, then its
// (bounded) output.
func printEachText(results []eachResult, skipped []eachSkip) {
	ok, failed, retried := 0, 0, 0
	for i := range results {
		r := &results[i]
		if r.ok() {
			ok++
		} else {
			failed++
		}
		label := r.Target
		if r.SessionName != "" {
			label += " [" + r.SessionName + "]"
		}
		if r.Attempts > 1 {
			retried++
		}
		if r.RC == nil {
			fmt.Printf("== %s error=%s: %s%s\n", label, r.ErrorCode, r.Error, attemptsNote(r.Attempts))
			if r.Hint != "" {
				fmt.Printf("   hint: %s\n", r.Hint)
			}
			continue
		}
		fmt.Printf("== %s rc=%d lines=%d%s\n", label, *r.RC, r.StdoutLines, attemptsNote(r.Attempts))
		if r.TimedOut {
			fmt.Println("   timed out (-t deadline)")
		}
		if r.StdoutOffset > 0 {
			fmt.Printf("   … first %d line(s) not shown", r.StdoutOffset)
			if r.StdoutRef != "" {
				fmt.Printf(" — %s", r.StdoutRef)
			}
			fmt.Println()
		}
		for _, l := range r.Stdout {
			fmt.Println(l)
		}
		if shown := len(r.Stdout); r.StdoutTruncated > 0 && r.StdoutOffset == 0 {
			fmt.Printf("   … %d of %d line(s) not shown", r.StdoutTruncated, r.StdoutLines)
			if shown == 0 && r.StdoutRef != "" {
				fmt.Printf(" — %s", r.StdoutRef)
			}
			fmt.Println()
		}
		if r.StderrLines > 0 {
			fmt.Printf("-- stderr (%d line(s))\n", r.StderrLines)
			for _, l := range r.Stderr {
				fmt.Println(l)
			}
			if r.StderrRef != "" {
				fmt.Printf("   … %s\n", r.StderrRef)
			}
		}
		if r.Hint != "" {
			fmt.Printf("   hint: %s\n", r.Hint)
		}
	}
	for _, s := range skipped {
		fmt.Printf("== %s skipped: %s\n", s.Target, s.Reason)
	}
	fmt.Printf("-- %d target(s): %d ok, %d failed", len(results), ok, failed)
	if len(skipped) > 0 {
		fmt.Printf(", %d guest(s) skipped", len(skipped))
	}
	if retried > 0 {
		fmt.Printf(", %d retried after a transport failure", retried)
	}
	fmt.Println()
}

// attemptsNote is the brief text-form mark of a retried row ("" when the
// first try was the only one).
func attemptsNote(attempts int) string {
	if attempts > 1 {
		return fmt.Sprintf(" (%d attempts)", attempts)
	}
	return ""
}

// printCoverageText is the text form of summary.coverage: one line per
// hypervisor, then the verdict an agent would otherwise cross-check by hand.
func printCoverageText(coverage []census.Coverage, guests, selected bool) {
	if !guests {
		return
	}
	all := len(coverage) > 0
	for _, c := range coverage {
		if c.CoveredBy != "" {
			fmt.Printf("-- coverage %s [%s]: same machine (machine-id and hostname) as session %s — its guests are counted there\n",
				c.Hypervisor, c.Session, c.CoveredBy)
			continue
		}
		if c.ListFailed {
			fmt.Printf("-- coverage %s: guest list failed — reach unknown%s\n", c.Hypervisor, listAttemptsNote(c.ListAttempts))
			all = false
			continue
		}
		if c.Note != "" && c.Domains == 0 {
			fmt.Printf("-- coverage %s: %s (0 guests)\n", c.Hypervisor, c.Note)
			continue
		}
		scoped := ""
		if c.VMsFiltered > 0 {
			scoped = fmt.Sprintf("; --vm-match left %d domain(s) out", c.VMsFiltered)
		}
		if n := fanoutNote(c.Fanout()); n != "" {
			scoped += "; " + n
		}
		fmt.Printf("-- coverage %s: ran in %d of %d running guest(s) (%d domain(s) total, %d skipped%s)%s\n",
			c.Hypervisor, c.Ran, c.Running, c.Domains, c.Skipped, scoped, listAttemptsNote(c.ListAttempts))
		if c.Skipped > 0 || c.Ran < c.Running {
			all = false
		}
	}
	switch {
	case all && selected:
		// A selection runs on the guests it names, not on "all".
		fmt.Println("-- every selected guest covered")
	case all:
		fmt.Println("-- all running guests covered")
	default:
		fmt.Println("-- not all running guests covered (see skipped / coverage above)")
	}
}

// listAttemptsNote marks a coverage line whose guest list needed a retry.
func listAttemptsNote(attempts int) string {
	if attempts > 1 {
		return fmt.Sprintf(" (guest list: %d attempts)", attempts)
	}
	return ""
}

// queueWait is how long a queued command waited before it started, as far
// as the client can tell without asking the daemon anything new: from its
// ack to the first status or verdict the daemon sent for it. A queued
// command gets no status before it runs, and a running one gets one every
// few seconds, so this is an upper bound by at most that interval.
func queueWait(ack, firstSign time.Time) time.Duration {
	if firstSign.IsZero() || firstSign.Before(ack) {
		return 0
	}
	return firstSign.Sub(ack).Round(100 * time.Millisecond)
}

// queuedHeader is what a fan-out's header says about waiting: how many
// targets waited behind a command already running in their session, and the
// longest wait ("" when none did).
func queuedHeader(results []eachResult) string {
	n, longest := 0, int64(0)
	for i := range results {
		if results[i].QueuedBehind > 0 {
			n++
			longest = max(longest, results[i].WaitedMS)
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" queued=%d waited=%s", n, (time.Duration(longest) * time.Millisecond).Round(100*time.Millisecond))
}
