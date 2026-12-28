package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sch0tten/hauntty/internal/census"
)

// What the agent profile guarantees about OUTPUT (contract "agent profile
// V1"):
//
//  1. Nothing to parse: every default output is lines in a grammar the
//     contract defines — `rc=<n> lines=<n> …` then the command's own output
//     for exec, the by-output view for a fan-out, one key=value line per
//     session for connect / spawn / kill / wait, ONE line for an error.
//  2. Bounded: no command prints more than the output budget to stdout. What
//     does not fit is cut at a line boundary, and the last line says how to
//     get the rest without re-running anything.
//  3. Whatever stdout is — a terminal, a pipe or a regular file — the
//     output is written to it once. (An agent harness captures stdout and
//     stderr into one file on every call: a file is not a redirect.)
//  4. The last line names the next step (`next: …`).
//
// All of it is presentation. An explicit format flag (--json, --raw, --flat,
// --tree, --summary, --per-machine, …) switches items 1 and 4 off: the
// caller asked for a shape, and gets exactly that shape. The budget (item 2)
// still bounds a text shape — --flat and --per-machine — with its "# cut:"
// line; a machine-read shape (--json, --raw) is never cut.

// outputBudgetDefault is the most the agent profile prints to stdout.
const outputBudgetDefault = 24 << 10

// formatFlags are the flags that name an output shape: with any of them the
// agent profile's defaults stand down.
var formatFlags = map[string]bool{"--json": true, "--raw": true, "--stdout-only": true, "--flat": true, "--tree": true, "--summary": true,
	"--per-machine": true, "--contract": true, "--schema": true, "--help": true, "-h": true, "--full": true, "--version": true, "--keys": true, "--recipes": true}

// boundedFormats are the explicit shapes the budget still bounds in the
// agent profile: text an agent reads, as long as a census.
var boundedFormats = map[string]bool{"--flat": true, "--per-machine": true}

// onlyBoundedFormats says whether every format flag given is a bounded one.
func onlyBoundedFormats(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		name, _, _ := strings.Cut(a, "=")
		if formatFlags[name] && !boundedFormats[name] {
			return false
		}
	}
	return true
}

// plainVerbs print documents or talk to a terminal: never captured.
var plainVerbs = map[string]bool{"guide": true, "agent-guide": true, "contract": true, "version": true, "help": true, "completion": true,
	"fill":   true, // its stdout is the report: never cut, never followed by a hint
	"hook":   true, // its stdout is one JSON answer to an agent harness
	"attach": true, "daemon": true, "lease": true, "__complete": true, "__completeNoDesc": true, "": true}

// Per-invocation output state. A hauntty process runs one command: Execute
// calls beginOutput, which resets every value below, then the command, then
// endOutput, which reads them. A verb, wherever in its call tree it learns
// its next step or what it cut, sets them, and only endOutput turns them
// into the closing lines. They are package variables, not a value passed
// down, because those writers are spread over more than a dozen files of
// verbs that share no call path; carrying one value through all of them
// would change every signature on the way for state that has one reader.
// They are written on a command's printing path, after a fan-out's workers
// have returned, never from those workers. The front-door state
// (frontRetry, frontSource, frontCollected) and fillTemplatePath are the same
// kind: set by the verb that runs, read by its own output step.
var (
	// agentOut: the agent profile's default outputs apply to this invocation
	// (the profile is agent and no format flag was given). Commands ask this.
	agentOut bool

	// What a command leaves for the end of the output (agent profile).
	cutUnit   = "lines" // what "# cut: <n> more …" counts
	cutRemedy string    // how to get the rest
	nextHint  string    // the following step of the known good flow
	// oneShot: the front door runs a one-shot (ask/run --once), the whole
	// interaction, so nothing is offered after it. A verb's own --connect
	// --once says the same through its flag (endOutput).
	oneShot bool

	outVerb string      // the verb of this invocation
	outReal *os.File    // the real stdout while output is captured
	outPipe *os.File    // the write end commands print to
	outDone chan []byte // everything that was printed
)

// outputBudget is the stdout budget in bytes (0 = unbounded).
func outputBudget() int {
	if v := strings.TrimSpace(os.Getenv("HAUNTTY_OUTPUT_BUDGET")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return outputBudgetDefault
}

// verbOf is the first argument that is not a flag (the command), skipping
// the value of --profile.
func verbOf(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--profile":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// explicitFormat says whether the arguments name an output shape.
func explicitFormat(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		name, _, _ := strings.Cut(a, "=")
		if formatFlags[name] {
			return true
		}
	}
	return false
}

// beginOutput decides whether the agent profile's output rules apply to this
// invocation and, when they do, starts capturing stdout so that it can be
// bounded and closed with one "next:" line.
func beginOutput(args []string) {
	outVerb = verbOf(args)
	agentOut = agentProfile() && !plainVerbs[outVerb] && !explicitFormat(args)
	cutUnit, cutRemedy, nextHint, oneShot = "lines", "", "", false
	if !agentOut && !(agentProfile() && !plainVerbs[outVerb] && onlyBoundedFormats(args)) {
		return
	}
	r, w, err := os.Pipe()
	if err != nil {
		return // no capture: the output is printed as it comes, unbounded
	}
	outReal, outPipe, outDone = os.Stdout, w, make(chan []byte, 1)
	os.Stdout = w
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r) // a read error ends the capture: what was read is still printed
		r.Close()
		outDone <- b.Bytes()
	}()
}

// endOutput writes what was captured: bounded, with the cut line and the
// next step — or, when stdout is a file, all of it there and a summary on
// stderr. c is the command that ran (nil: none): its --no-hints, and its
// --once beside --connect, are read from its flags.
func endOutput(c *cobra.Command) {
	if outPipe == nil {
		return
	}
	outPipe.Close()
	data := <-outDone
	os.Stdout = outReal
	outPipe, outDone = nil, nil
	hint := ""
	if !flagOn(c, "no-hints") && agentOut {
		// One line, never more: the guide, when this user has not read it in
		// the last hour, else the next step of the flow.
		once := oneShot || flagOn(c, "once") && hasFlag(c, "connect")
		if offer := guideOffer(time.Now()); offer != "" && !once {
			nextHint = offer // a one-shot is the whole interaction: nothing follows it
		}
		if nextHint = noBreaks(nextHint); nextHint != "" {
			hint = "next: " + nextHint + "\n" // one line, whatever went into it
		}
	}
	// Whatever stdout is — a terminal, a pipe, or a regular file (an agent
	// harness captures stdout and stderr into the same file on every call)
	// — the output is written to it once, bounded.
	writeAgentOutput(outReal, data, hint, outputBudget())
}

// flagOn says whether c has the boolean flag name, set to true.
func flagOn(c *cobra.Command, name string) bool {
	if c == nil {
		return false
	}
	f := c.Flags().Lookup(name)
	return f != nil && f.Value.String() == "true"
}

// hasFlag says whether c has a flag of that name.
func hasFlag(c *cobra.Command, name string) bool {
	return c != nil && c.Flags().Lookup(name) != nil
}

// headLines is the longest prefix of data that ends at a line boundary and
// is at most max bytes; rest is how many lines were left out.
func headLines(data []byte, max int) (head []byte, rest int) {
	if len(data) <= max {
		return data, 0
	}
	cut := bytes.LastIndexByte(data[:max], '\n') + 1
	head = data[:cut]
	rest = bytes.Count(data[cut:], []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		rest++
	}
	return head, rest
}

// writeAgentOutput is endOutput's decision, on its inputs: the output,
// bounded, with the cut line and the next step.
// (A write to stdout that fails has nowhere left to be reported.)
func writeAgentOutput(stdout io.Writer, data []byte, hint string, budget int) {
	if budget > 0 && len(data) > budget {
		reserve := 256 // the cut line and the next line fit inside the budget
		if budget <= reserve*2 {
			reserve = 0
		}
		head, rest := headLines(data, budget-reserve)
		_, _ = stdout.Write(head)
		fmt.Fprintf(stdout, "# cut: %d more %s — %s\n", rest, cutUnit, firstNonEmpty(cutRemedy, "ask for less: a filter in the command, --tail N, or a narrower query"))
	} else {
		_, _ = stdout.Write(data)
	}
	_, _ = io.WriteString(stdout, hint)
}

// ErrorLine is what main prints for a failed command. In the agent profile
// it is ONE line — `error: <code>: <what happened> — next: <the command
// that works>` — so a failure is read like any other line and names what to
// do. In the other profiles it is the error's own text, as before.
func ErrorLine(err error) string {
	if !agentProfile() {
		return err.Error()
	}
	code, msg, next := "failed", err.Error(), ""
	var se *sessionError
	var ae *census.AskError
	ce, coded := asCodedError(err)
	switch {
	case errors.As(err, &ae):
		code, msg, next = "ask_invalid", fmt.Sprintf("--ask %s: %s", shellQuote(ae.Query), ae.Problem), ae.Instead()
		if ae.Valid != "" {
			msg += " (valid: " + ae.Valid + ")"
		}
	case coded:
		code, msg, next = ce.Code, ce.Msg, ce.Hint
	case errors.As(err, &se):
		code, msg, next = se.Code, se.Msg, se.Hint
	}
	oneLine := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	msg = oneLine(msg)
	if next == "" {
		// Many refusals carry their remedy in the text: "… run instead: X",
		// "… run it again with: X".
		for _, sep := range []string{" run instead: ", " run it again with: "} {
			if i := strings.LastIndex(msg, sep); i >= 0 {
				msg, next = strings.TrimRight(msg[:i], " —"), msg[i+len(sep):]
				break
			}
		}
	}
	line := "error: " + firstNonEmpty(code, "failed") + ": " + msg
	if next = oneLine(next); next != "" {
		line += " — next: " + next
	}
	return line
}

// ------------------------------------------------- lines for single verbs

// agentExecHeader is the first line of an exec in the agent profile:
// `rc=<n> lines=<n> [stderr=<n>] [timeout=1] [bg=<pid,pid>] [cwd=<dir>]
// [ref=<read command>]`. The command's own stdout follows, as it printed it.
func agentExecHeader(rc, stdoutLines, stderrLines int, timedOut bool, bg []int, cwd, ref string, extra ...string) string {
	line := fmt.Sprintf("rc=%d lines=%d", rc, stdoutLines)
	if stderrLines > 0 {
		line += fmt.Sprintf(" stderr=%d", stderrLines)
	}
	if timedOut {
		line += " timeout=1"
	}
	if len(bg) > 0 {
		pids := make([]string, len(bg))
		for i, p := range bg {
			pids[i] = strconv.Itoa(p)
		}
		line += " bg=" + strings.Join(pids, ",")
	}
	if cwd != "" {
		line += " cwd=" + census.FlatQuote(cwd)
	}
	if ref != "" {
		line += " ref=" + census.FlatQuote(ref)
	}
	for _, x := range extra {
		if x != "" {
			line += " " + x
		}
	}
	return line
}

// agentSessionLine is one session, as connect and spawn report it.
func agentSessionLine(name, sid, host, status string) string {
	line := ""
	if name != "" {
		line = "HAUNTTY_NAME=" + name + " "
	}
	line += "HAUNTTY_SID=" + sid
	if host != "" {
		line += " host=" + census.FlatQuote(host)
	}
	return line + " status=" + status
}

// byOutputFrom is how many targets make a fan-out print by output: two for
// an agent (two blocks to compare by eye is already one too many), three
// otherwise.
func byOutputFrom() int {
	if agentOut {
		return 2
	}
	return byOutputMin
}

// agentKillLine is one killed session.
func agentKillLine(name, sid, where string, primary bool, others int) string {
	line := "killed=" + shown(firstNonEmpty(name, sid)) + " sid=" + shown(sid) + " host=" + census.FlatQuote(where)
	if primary {
		return line + fmt.Sprintf(" kind=primary daemon=stopped others_ended=%d", others)
	}
	return line + fmt.Sprintf(" kind=spawned daemon=running others=%d", others)
}

// agentWaitLine is the verdict of a wait.
func agentWaitLine(state string, rc *int, seqDone bool, stdoutLines, stderrLines int, file, match string, data []string, note string) string {
	line := "state=" + census.FlatQuote(state)
	if rc != nil {
		line += fmt.Sprintf(" rc=%d", *rc)
	}
	if seqDone {
		line += fmt.Sprintf(" lines=%d stderr=%d", stdoutLines, stderrLines)
	}
	if file != "" && len(data) > 0 {
		if match != "" {
			line += " line=" + census.FlatQuote(data[0])
		} else {
			line += " path=" + census.FlatQuote(data[0])
		}
	}
	if note != "" {
		line += " note=" + census.FlatQuote(census.FlatNote(note))
	}
	return line
}

// agentUntilLine is one target of a wait --until.
func agentUntilLine(r untilResult) string {
	line := "target=" + census.FlatQuote(r.Target)
	switch {
	case r.ErrorCode != "":
		return line + " met=unknown error=" + census.FlatQuote(r.ErrorCode) + " reason=" + census.FlatQuote(census.FlatNote(r.Error))
	case r.Met:
		return line + fmt.Sprintf(" met=true attempts=%d elapsed=%.1fs", r.Attempts, float64(r.ElapsedMS)/1000)
	}
	rc := 0
	if r.LastRC != nil {
		rc = *r.LastRC
	}
	line += fmt.Sprintf(" met=false attempts=%d elapsed=%.1fs last_rc=%d", r.Attempts, float64(r.ElapsedMS)/1000, rc)
	if len(r.LastOutput) > 0 {
		line += " last=" + census.FlatQuote(strings.Join(r.LastOutput, "\n"))
	}
	return line
}

// printSized prints what render writes. In the agent profile a view that
// opens with a `# hauntty …` header states its own size there (`lines=<n>
// bytes=<n>`): the reader knows what it is about to read, and that it is
// bounded.
func printSized(w io.Writer, render func(io.Writer)) {
	var b bytes.Buffer
	render(&b)
	out := b.Bytes()
	nl := bytes.IndexByte(out, '\n')
	if !agentOut || nl < 0 || !bytes.HasPrefix(out, []byte("# hauntty ")) {
		_, _ = w.Write(out)
		return
	}
	lines, size := bytes.Count(out, []byte("\n")), len(out)
	var add string
	for {
		add = fmt.Sprintf(" lines=%d bytes=%d", lines, size)
		if n := len(out) + len(add); n != size {
			size = n
			continue
		}
		break
	}
	_, _ = w.Write(out[:nl])
	_, _ = io.WriteString(w, add)
	_, _ = w.Write(out[nl:])
}

// ------------------------------------------------------------- next steps
//
// Every output of the known good flow names the step that follows it, filled
// in with this run's sessions: connect → the census with the questions in
// it → the change on the machines an answer names → the same census with
// --diff → the answer. One line, the last one; --no-hints omits it.

// censusNext is the step after a census call.
func censusNext(o *inventoryOptions) string {
	asked := o.asks
	switch {
	case o.diff:
		return "write the answer from the lines above — every unread / unreadable line is part of it"
	case len(asked) > 0:
		// A change on the machines of that answer: through the sessions that
		// took this census, at the level --on-ask answers at, with nothing an
		// agreement left out — or no step at all.
		if o.each == "" || o.level != "" || len(o.rules) > 0 || o.connect.once || o.noSave {
			return ""
		}
		return "hauntty exec --each " + o.each + " --on-ask " + shellQuote(asked[0]) + ` --dry-run "<command>"   (where a change on the machines of that answer would run; then the same without --dry-run)`
	}
	return "hauntty inventory --ask '<query>' [--ask '<query>' …]   (asks this census: no file name, nothing is re-run)"
}

// fanoutNext is the step after a change: the census again, with --diff —
// the call that took the newest census, when it was these sessions'.
func fanoutNext(refs []string, scope guestScopeFlags, fan fanTargetFlags) string {
	// Only when there is a census of these sessions to compare with: a
	// --diff with none takes a baseline and shows nothing.
	l, err := findLastCensus()
	if err != nil || len(l.Sessions) == 0 || !strings.EqualFold(strings.Join(l.Sessions, ","), strings.Join(refs, ",")) {
		return ""
	}
	f, guests := census.FacetsOfReach(l.Reach), l.Guests
	// The scope of the call that printed this, never a wider one: its own
	// --vm-match. Guests chosen by --on or --on-ask are machines of their
	// own hosts, which no --vm-match can say: no step is offered then.
	switch s, err := scope.scope(); {
	case fan.onAsk != "":
		return ""
	case err == nil && s.filtered():
		if f.Match != s.globList() {
			return "" // the newest census looked at other guests: nothing to diff with
		}
	case fan.on != "":
		if onGuestNames(fan.on) != "" {
			return ""
		}
		guests = false // only hosts were named
	}
	call := "hauntty inventory --each " + strings.Join(refs, ",") + " " + f.Flags("")
	if !guests {
		call = strings.Replace(call, " --guests", "", 1)
	}
	return call + " --diff   (what changed, and whether it landed everywhere)"
}

// onGuestNames is the guest names of an --on list, as a --vm-match value
// ("" when it names hosts only).
func onGuestNames(on string) string {
	ms, err := census.ExpandMachines(on)
	if err != nil {
		return ""
	}
	var names []string
	for _, m := range ms {
		if _, name, ok := strings.Cut(m, "/"); ok && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return strings.Join(names, ",")
}

// noBreaks makes text one line: every control character (a line break
// above all) becomes a space. What goes into a `next:` line may carry a
// value from the other side; it can never start a line of its own.
func noBreaks(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
			return ' '
		}
		return r
	}, s))
}
