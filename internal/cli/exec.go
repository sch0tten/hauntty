package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// execOptions are the flags of `hauntty exec`, and what the call sets and
// reports beyond them. The command binds its own value (newExecCmd); `run`
// takes one from defaultExecOptions, binds the flags it shares with exec,
// and runs the command through it (runOnList).
type execOptions struct {
	session       string
	target        string
	wait          bool
	timeout       time.Duration
	yes           bool
	json          bool
	raw           bool
	script        string
	inline        bool
	stdinFile     string
	cwd           string
	queue         bool
	redact        bool
	noRedactStdin bool
	maxLines      int
	tail          int
	metaOnly      bool
	lean          bool
	each          string
	guests        bool
	perMachine    bool // --per-machine: a fan-out prints every machine's own output
	schema        bool // --schema: print the JSON Schema of exec --json and exit
	byLine        bool // --by-line: a fan-out's output deduplicated line by line
	byOutput      bool // --by-output: …grouped by whole output
	noMask        bool // --no-mask: compare lines as printed
	mask          bool // --mask: the default for --by-line (accepted for symmetry)
	common        bool // --common: also list the lines every machine printed

	scope   guestScopeFlags
	fan     fanTargetFlags
	connect connectFlags

	// argsAtDash is cobra's ArgsLenAtDash for this invocation: the number of
	// positional args before a literal "--" (-1 when there was none). With
	// --script, args after "--" are the script's own arguments ($1, $2, …).
	argsAtDash int
	// declare is a declaration recorded WITH the command (hauntty run
	// --read-only / --change): a no-op first line of the command text, so
	// the session's record of the command (cmdline, session.log) carries it.
	declare string
	// plan, when set, is where the front door resolved the fan-out to run
	// before anything ran (runOnList): its list, and nothing planned again
	// from flags.
	plan func(targets []eachTarget) (*fanPlan, error)
	// fleetDefault: timeout is the short default of a read on several
	// machines (deadline.go), and the result says so. waitLonger is the call
	// a fan-out offers to wait longer ("" = the same call with a longer -t).
	fleetDefault bool
	waitLonger   string

	// What the call reports to the front door: the exit status of a
	// one-target exec, and the rows of a fan-out.
	lastRC       *int
	lastTimedOut bool
	results      []eachResult
}

// defaultInlineLimit is how many lines of stdout (and of stderr) are inlined
// unless --max-lines says otherwise.
const defaultInlineLimit = 100

// defaultExecTimeout is the hard deadline of a command unless -t says
// otherwise (exec and run).
const defaultExecTimeout = 10 * time.Minute

// defaultExecOptions are the options of an exec call that sets no flag:
// the defaults exec's flags state.
func defaultExecOptions() *execOptions {
	o := &execOptions{argsAtDash: -1}
	o.bindFlags(pflag.NewFlagSet("exec", pflag.ContinueOnError))
	return o
}

// execResult is the single machine-readable object --json emits: everything
// the daemon reported about the command, plus stdout and stderr inlined when
// they are small enough to save the follow-up read round-trip. Agents parse
// this instead of scraping the text format.
type execResult struct {
	SID            string   `json:"sid"`
	SessionName    string   `json:"session_name,omitempty"`
	ResolvedVia    string   `json:"resolved_via,omitempty"` // sid | name | host — "host" means you got that host's PRIMARY session, whoever it belongs to
	Seq            int      `json:"seq"`
	State          string   `json:"state"` // "started" (fire-and-forget), "done", or "detached" (transport lost; still running remotely)
	RC             *int     `json:"rc,omitempty"`
	StdoutLines    int      `json:"stdout_lines"`
	StderrLines    int      `json:"stderr_lines"`
	CWD            string   `json:"cwd,omitempty"`
	BackgroundPIDs []int    `json:"background_pids,omitempty"`
	ElapsedS       float64  `json:"elapsed_s"`
	DurationMS     int64    `json:"duration_ms"`
	QueuedBehind   int      `json:"queued_behind,omitempty"` // --queue: this command waited behind that seq
	Prompts        []string `json:"prompts,omitempty"`
	Stdout         []string `json:"stdout,omitempty"`
	StdoutOffset   int      `json:"stdout_offset,omitempty"` // --tail: index of the first inlined line (stdout holds the LAST lines)
	StdoutRef      string   `json:"stdout_ref,omitempty"`    // set when stdout is not (fully) inlined: the exact command that reads it
	Stderr         []string `json:"stderr,omitempty"`
	StderrRef      string   `json:"stderr_ref,omitempty"`
	StdinBytes     int      `json:"stdin_bytes,omitempty"` // size of the stdin payload sent; the payload itself is never recorded
	Redactions     int      `json:"redactions,omitempty"`  // credential occurrences masked in the recorded output
	TimedOut       bool     `json:"timed_out,omitempty"`
	Reattached     bool     `json:"reattached,omitempty"` // the client lost its connection mid-command and re-attached by seq
	ErrorCode      string   `json:"error_code,omitempty"`
	Error          string   `json:"error,omitempty"`
	Hint           string   `json:"hint,omitempty"`
}

// isTTY reports whether f is a character device (a live terminal).
func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// summarizeCmd compresses the command echo: the sender already knows the full
// text, and a multi-line command echoed verbatim buries the result fields —
// which has misled agents into reporting phantom heredoc corruption.
func summarizeCmd(cmd string) string {
	first, rest, multi := strings.Cut(cmd, "\n")
	if len(first) > 160 {
		first = first[:157] + "..."
	}
	if multi {
		n := strings.Count(strings.TrimSuffix(rest, "\n"), "\n") + 1
		return fmt.Sprintf("%s  … (+%d more lines)", first, n)
	}
	return first
}

// shellQuote is protocol.ShellQuote, the module's one quoting rule.
var shellQuote = protocol.ShellQuote

// withCwd prefixes a command so it runs in dir without moving the session:
// the command is forced into the wrapper's subshell, so neither the cd nor
// anything else it does to the shell persists.
func withCwd(dir, cmd string) string {
	return "cd -- " + shellQuote(dir) + " || exit 1\n" + cmd
}

// linesWithin is how many of these lines fit in budget bytes (all of them
// when budget is 0 or less).
func linesWithin(lines []string, budget int) int {
	if budget <= 0 {
		return len(lines)
	}
	size := 0
	for i, l := range lines {
		if size += len(l) + 1; size > budget {
			return i
		}
	}
	return len(lines)
}

// declaredCommand puts a declaration on the first line of a command as a
// no-op (`: '<declaration>'`), so that it is recorded with the command and
// changes neither its output nor its exit status. A `#` comment would do the
// same in a script, but `:` does not depend on the shell treating comments
// as comments in an interactive session.
func declaredCommand(decl, cmd string) string {
	return ": " + shellQuote(decl) + "\n" + cmd
}

// readRef is the command that reads a stream of seq the caller did not get inline.
func readRef(ref string, seq int, stream string) string {
	return fmt.Sprintf("hauntty read -s %s --seq %d --stream %s", ref, seq, stream)
}

// newExecCmd is `hauntty exec`, its flags bound to o.
func newExecCmd(o *execOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "exec [command...]",
		Short: "Execute a command in a session",
		Long: `Execute a command in a persistent hauntty session.

By targets      hauntty run <targets> "cmd"      (your sessions opened for you; hauntty run --help)
One session     hauntty exec -s X-hv1 "cmd"      → rc=<n> lines=<n> …, then the output (agent
                profile; --json: one object)
Many machines   hauntty exec --each X-hv1,X-hv2 <where> "cmd"     <where> is one of:
                (--connect a,b --name X in place of --each: connect first, same call)
  (nothing)                       the hosts of those sessions
  --guests                        the hosts and every running guest (root, /bin/sh)
  --guests --guests-only          every running guest, not the hosts
  --guests --vm-match 'web-*'     the guests whose domain name matches (+ the hosts,
                                  unless --guests-only)
  --on 'hv1/vm-{008,024} hv2/vm-031'
                                  exactly these machines: paste what an inventory answer
                                  prints after "on:". A host only if its path is listed
  --on-ask 'unit x.service state=active'
                                  exactly the machines the saved census answers that with
                                  (inventory --ask grammar; --from <file>, --max-age 15m)
  --dry-run                       print where it would run, and stop
A change meant for some guests: use --on or --on-ask. --guests alone also runs it
on the hypervisors.
The result of a fan-out (3+ machines): one line per distinct result —
  31/31 rc=0 out="inactive\ndisabled"   on: hv1/vm-{014,028} hv2/vm-{…}
  so "did it land everywhere" is one line; a machine that could not be reached has
  its own line, first. --per-machine: each machine's output. --json: results[] (one
  per machine; "stdout" is an array of lines, "stdout_text" the same as one string,
  each row keyed "target") plus groups[] (the same, per distinct result).

Without --each, exec returns the sequence number of the command it started.

Progress (the live status ticker) goes to stderr and only when stderr is a
terminal; results go to stdout — so captured output stays clean. With --json,
a single JSON object is printed when the command completes — failures too
(state "error" with an error_code), never a bare line on stderr. With --raw,
only the command's own stdout is printed (stderr goes to stderr) and hauntty
exits with the command's rc.

--script runs a local file's contents in the session with no shell-quoting
surface (--script - reads it from stdin). Scripts run in a subshell by default,
so a script's 'exit' (including the trailing 'exit 0' most scripts end with)
or a 'set -e' failure cannot kill the session shell; pass --inline if you need
the script's cd/export to persist into the session.

A session runs one command at a time. exec on a session whose earlier command
is still running is refused with error_code session_busy (naming that seq and
how long it has run) — spawn a session of your own, or pass --queue to run
after it.

-t/--timeout takes a duration (90s, 15m, 2h) or bare seconds (650): 10
minutes by default, at most 7 days (refused with error_code usage beyond).

--each <ref>[,<ref>...] runs the same command (or --script) concurrently in
each named session — refs are exact SIDs or session names only; a host ref is
refused, because it resolves to that daemon's primary, which may be another
agent's shell. --guests also runs it in every running guest (qemu-guest-agent
with exec enabled) on the hypervisor of each given session — as root, stateless,
under /bin/sh. With --json the result is one object:
{"results":[...],"summary":{"targets":N,"ok":N,"failed":N}}. Exit 1 if the
command failed (rc != 0, or a timeout) on a machine it ran on; exit 3 if it
succeeded wherever it ran but did not run everywhere: a target unreachable, or
with --guests a running guest skipped (summary.all_running_guests false).

--on / --on-ask decide where it runs before anything runs: every machine named
is checked against the sessions' hosts and their running guests, and one named
by name that is not there (shut off, no agent, no such domain) stops the whole
call with the list that can be run on; a pattern runs where it can and lists
every guest it matched and could not run in. --on-ask answers from a saved
census (--from <file>, else the newest saved for exactly these sessions) and
refuses one older than --max-age, or taken before a change ran through these
sessions: take the census first. Machines that census could not read are
not targets, and the result names them ("not checked"). The result opens with
"targets=<n> [from=<file> taken=<t>]"; --json carries it as "selection".

--lean (or HAUNTTY_LEAN=1) drops what an agent never needs from the --json
result: elapsed_s, sid when session_name is present, resolved_via unless it is
"host", and every zero/empty value. rc, state, seq, stdout_lines and error
fields are always kept.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.schema {
				text, err := schemaText("exec")
				if err != nil {
					return err
				}
				fmt.Print(text)
				return nil
			}
			o.argsAtDash = cmd.ArgsLenAtDash()
			return o.execute(args)
		},
	}
	o.bindFlags(cmd.Flags())
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	o.connect.bind(cmd)
	return cmd
}

var execCmd = newExecCmd(&execOptions{argsAtDash: -1})

// execute runs the command and, with --json, reports a failure as JSON
// too: what `exec` does after --schema, and what `run` hands its command
// to.
func (o *execOptions) execute(args []string) error {
	err := o.run(args)
	if err != nil && o.json {
		var ee *ExitError
		if errors.As(err, &ee) && ee.Silent {
			return err
		}
		return emitJSONError(err, "exec_failed")
	}
	return err
}

// run runs the command: in one session, or with --each in several and
// their guests (runEach).
func (o *execOptions) run(args []string) error {
	// --connect: the sessions are named now and connected once the call has
	// been checked as a whole (below, before the fan-out).
	connectHostsFirst, planned, err := o.connect.plannedSessions(o.each, o.session)
	if err != nil {
		return err
	}
	if planned != "" {
		o.each = planned
	}
	// --on-ask with no --each: the sessions are the ones the newest census
	// Was taken through, and that census is the one asked.
	if err := o.fan.implicitCensus(&o.each); err != nil {
		return err
	}
	if err := o.checkFlags(); err != nil {
		return err
	}
	in, err := o.readInput(args)
	if err != nil {
		return err
	}

	if o.each != "" {
		if err := o.connect.connectFirst(connectHostsFirst); err != nil {
			return err
		}
		return o.runEach(eachJob{Cmd: in.Cmd, Subshell: in.Subshell, Stdin: in.Stdin,
			ExecTimeout: o.timeout, Yes: o.yes, Queue: o.queue, Redact: o.redact, NoRedactStdin: o.noRedactStdin})
	}

	return o.runOne(in)
}

// runOne runs the command in one session and follows it to its verdict.
func (o *execOptions) runOne(in execInput) error {
	conn, resolved, res, err := resolveSessionDetail(o.session)
	if err != nil {
		return err
	}
	defer func() { conn.Close() }()

	// An explicit --target wins; otherwise route to whatever session -s
	// resolved to (handles names, hosts, and spawned SIDs transparently).
	target := o.target
	if target == "" {
		target = resolved
	}
	ref := target
	if res.Name != "" && o.target == "" {
		ref = res.Name
	}
	if res.Via == "host" && !o.json {
		fmt.Fprintf(os.Stderr, "note: -s %s is a host ref; running in that host's primary session \"%s\" (%s), which may be another agent's — spawn your own: hauntty spawn -s %s --name <yours>\n",
			o.session, shown(res.Name), shown(target), shown(target))
	}

	wire := newExecWire(conn)
	ack, err := o.sendExec(wire, in, target, ref)
	if err != nil {
		return err
	}

	seq := ack.Seq
	start := time.Now()
	// The agent profile's exec is `rc=… lines=…` and the output: no preamble
	// before it.
	agentLines := agentOut && !o.json && !o.raw
	text := !o.json && !o.raw && !agentLines
	o.printExecStarted(in, ack, ref, text)

	base := execResult{SID: target, SessionName: res.Name, ResolvedVia: res.Via, Seq: seq,
		StdinBytes: len(in.Stdin), QueuedBehind: ack.QueuedBehind}

	if !o.wait {
		if o.json {
			base.State = "started"
			printResultJSON(base, leanEnabled(o.lean))
		} else if agentLines {
			fmt.Printf("started seq=%d session=%s\n", seq, ref)
			nextHint = fmt.Sprintf("hauntty wait -s %s --seq %d", ref, seq)
		}
		return nil
	}

	v, err := o.followExec(wire, base, target, ref, res.Sock, seq, start, text)
	conn = wire.conn // a re-attach replaced it: the deferred Close is for the live one
	if err != nil {
		return err
	}

	// A verdict with no exit code is not a success. A daemon always sends
	// one; a reply without it is a daemon that does not follow the protocol,
	// and reading it as rc 0 would report a command as having succeeded on
	// that daemon's silence.
	rc := -1
	if v.done.RC != nil {
		rc = *v.done.RC
	} else if v.done.Error == "" {
		v.done.Error = "the daemon reported the command done without an exit code; rc -1"
	}
	elapsed := time.Since(start)
	o.lastRC, o.lastTimedOut = &rc, v.done.TimedOut

	if o.raw {
		return printExecRaw(wire, v.done, target, seq, rc)
	}
	if agentLines {
		queued := ""
		if ack.QueuedBehind > 0 {
			// A busy session of the caller's own was waited on (--queue): the
			// header says behind what, and for how long.
			queued = fmt.Sprintf("queued_behind=%d waited=%s", ack.QueuedBehind, queueWait(start, v.firstSign))
		}
		printExecAgent(wire, v.done, target, ref, seq, rc, queued)
		return nil
	}

	// Inline small streams on the same connection. --max-lines moves the cap,
	// --tail N inlines the LAST N lines of a stdout too big for it (with
	// stdout_offset saying where they start), --meta-only inlines nothing.
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	inlined, stdoutOffset, inlinedErr := inlineStreams(wire.enc, wire.dec, target, seq, v.done.StdoutLines, v.done.StderrLines,
		inlinePolicy{Limit: o.maxLines, Tail: o.tail, MetaOnly: o.metaOnly, Stderr: o.json})

	if o.json {
		o.printExecJSON(base, v, rc, elapsed, inlined, stdoutOffset, inlinedErr, ref)
		return nil
	}
	printExecText(v, rc, elapsed, inlined, stdoutOffset, ref, seq)
	return nil
}

// checkExecFlags refuses the flag combinations that make no sense, before
// anything is read or dialed.
func (o *execOptions) checkFlags() error {
	if o.json && o.raw {
		return fmt.Errorf("--json and --raw are mutually exclusive")
	}
	if o.each != "" {
		if err := o.validateEachFlags(); err != nil {
			return &codedError{Code: "usage", Msg: err.Error()}
		}
	} else if o.guests {
		return &codedError{Code: "usage", Msg: "--guests fans out from the hypervisors of --each sessions; pass --each <session>[,<session>...]"}
	}
	if err := o.fan.usage(o.each, o.guests, "exec"); err != nil {
		return err
	}
	views := 0
	for _, on := range []bool{o.byLine, o.byOutput, o.perMachine} {
		if on {
			views++
		}
	}
	switch {
	case views > 1:
		return &codedError{Code: "usage", Msg: "--by-line, --by-output and --per-machine are three views of one fan-out: pick one"}
	case o.each == "" && (o.byLine || o.byOutput || o.perMachine):
		return &codedError{Code: "usage", Msg: "--by-line, --by-output and --per-machine shape the result of a fan-out: add --each <session>[,<session>…]"}
	case o.mask && o.noMask:
		return &codedError{Code: "usage", Msg: "--mask and --no-mask: pick one (masking is the default with --by-line)"}
	}
	if err := o.scope.needsGuests(o.guests || o.fan.selecting(), "add --each <sessions> --guests"); err != nil {
		return err
	}
	if _, err := o.scope.scope(); err != nil {
		return err
	}
	return nil
}

// execInput is what one exec sends: the command text as the session will
// run it, the stdin payload, and whether it runs in a subshell.
type execInput struct {
	Cmd         string
	ScriptLabel string // how the text output names the script ("" = an inline command)
	Stdin       []byte
	Subshell    bool
}

// readExecInput assembles the command from the arguments or --script, reads
// the --stdin-file payload, and applies --cwd.
func (o *execOptions) readInput(args []string) (execInput, error) {
	// Exactly one source of command text: inline args or --script.
	if o.script == "" && len(args) == 0 {
		return execInput{}, fmt.Errorf("provide a command, or --script <file> (--script - reads stdin)")
	}
	var scriptArgs []string
	if o.script != "" && len(args) > 0 {
		// Only args after a literal "--" are script arguments, so a stray inline
		// command next to --script is still refused rather than silently
		// becoming $1.
		if o.argsAtDash != 0 {
			return execInput{}, fmt.Errorf("--script and an inline command are mutually exclusive (script arguments go after --: --script f.sh -- arg1 arg2)")
		}
		scriptArgs, args = args, nil
	}
	fullCmd := strings.Join(args, " ")
	scriptLabel := o.script
	if o.script == "-" {
		if o.stdinFile == "-" {
			return execInput{}, fmt.Errorf("--script - and --stdin-file - cannot both read stdin")
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return execInput{}, fmt.Errorf("read script from stdin: %w", err)
		}
		fullCmd, scriptLabel = string(b), "(stdin)"
	} else if o.script != "" {
		b, err := os.ReadFile(o.script)
		if err != nil {
			return execInput{}, fmt.Errorf("read script: %w", err)
		}
		fullCmd = string(b)
	}
	if strings.TrimSpace(fullCmd) == "" {
		return execInput{}, fmt.Errorf("empty command")
	}
	fullCmd = withScriptArgs(fullCmd, scriptArgs)

	// Stdin payload: read locally, sent for the process only. It is never
	// echoed, logged, or recorded — see --stdin-file's help.
	var stdinBytes []byte
	if o.stdinFile != "" {
		var b []byte
		var err error
		if o.stdinFile == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(o.stdinFile)
		}
		if err != nil {
			return execInput{}, fmt.Errorf("read stdin file: %w", err)
		}
		stdinBytes = b
	}

	// A script runs in a subshell by default: scripts routinely end with
	// `exit 0` and use `set -e`, both of which would otherwise kill the
	// session's own shell. --inline opts back into shared-shell semantics
	// when the script's cd/export are meant to persist. --cwd always runs in a
	// subshell: a per-call directory must not move the session.
	subshell := o.script != "" && !o.inline
	if o.cwd != "" {
		if o.inline {
			return execInput{}, fmt.Errorf("--cwd runs the command in a subshell; it cannot be combined with --inline")
		}
		fullCmd = withCwd(o.cwd, fullCmd)
		subshell = true
	}
	if o.declare != "" {
		fullCmd = declaredCommand(o.declare, fullCmd)
	}
	return execInput{Cmd: fullCmd, ScriptLabel: scriptLabel, Stdin: stdinBytes, Subshell: subshell}, nil
}

// execWire is the connection an exec is followed on. A re-attach replaces
// all three.
type execWire struct {
	conn net.Conn
	enc  *protocol.Encoder
	dec  *protocol.Decoder
}

// newExecWire frames requests and responses on conn.
func newExecWire(conn net.Conn) *execWire {
	return &execWire{conn: conn, enc: protocol.NewEncoder(conn), dec: protocol.NewDecoder(conn)}
}

// replace closes the connection and continues on conn.
func (w *execWire) replace(conn net.Conn) {
	w.conn.Close()
	w.conn = conn
	w.enc = protocol.NewEncoder(conn)
	w.dec = protocol.NewDecoder(conn)
}

// sendExec sends the command to session target and returns the daemon's
// ack. A busy session's refusal comes back as session_busy with the way out.
func (o *execOptions) sendExec(w *execWire, in execInput, target, ref string) (protocol.Response, error) {
	var ack protocol.Response
	ifBusy := "fail"
	if o.queue {
		ifBusy = ""
	}
	if err := w.enc.Encode(&protocol.Request{
		Op:             protocol.OpExec,
		Cmd:            in.Cmd,
		SID:            target,
		NonInteractive: o.yes,
		TimeoutS:       int(o.timeout.Seconds()),
		Subshell:       in.Subshell,
		Stdin:          in.Stdin,
		IfBusy:         ifBusy,
		Redact:         o.redact,
		NoRedactStdin:  o.noRedactStdin,
	}); err != nil {
		return ack, fmt.Errorf("send exec: %w", err)
	}

	if err := w.dec.Decode(&ack); err != nil {
		return ack, fmt.Errorf("read ack: %w", err)
	}
	if ack.Op == protocol.OpError {
		if ack.ErrorCode == "session_busy" {
			return ack, &codedError{Code: "session_busy", Msg: ack.Error, SID: target, Seq: ack.QueuedBehind,
				Hint: fmt.Sprintf("hauntty spawn -s %s --name <new>   (or: hauntty wait -s %s --seq %d; or re-run with --queue)", ref, ref, ack.QueuedBehind)}
		}
		return ack, fmt.Errorf("exec error: %s", ack.Error)
	}
	if ack.Op != protocol.OpAck || ack.Seq < 1 {
		// Not an answer to an exec: there is no sequence number to follow,
		// and nothing says whether the command was started.
		return ack, fmt.Errorf("exec: the daemon answered %q (seq %d) where an ack with a sequence number was expected; the command may have been started: check session %s with hauntty list --last-cmd before running it again", ack.Op, ack.Seq, ref)
	}
	return ack, nil
}

// printExecStarted says what was accepted: the queue note on stderr, and in
// text mode the header lines of the result.
func (o *execOptions) printExecStarted(in execInput, ack protocol.Response, ref string, text bool) {
	if ack.QueuedBehind > 0 && !o.json {
		fmt.Fprintf(os.Stderr, "queued: seq %d waits behind seq %d (running for %.0fs) on session %s\n", ack.Seq, ack.QueuedBehind, ack.BusyForS, ref)
	}
	if text {
		fmt.Printf("seq: %d\n", ack.Seq)
		if in.ScriptLabel != "" {
			fmt.Printf("script: %s\n", in.ScriptLabel)
		}
		if len(in.Stdin) > 0 {
			fmt.Printf("stdin: %d bytes from %s (redacted — not recorded)\n", len(in.Stdin), o.stdinFile)
		}
		fmt.Printf("cmd: %s\n", summarizeCmd(in.Cmd))
	}
}

// execVerdict is how a followed command ended.
type execVerdict struct {
	done       *protocol.Response
	firstSign  time.Time // the first status or verdict for seq: the command had started by then
	prompts    []string
	reattached bool // the connection dropped mid-command and was re-established by seq
}

// followExec reads the daemon's messages for seq until its verdict: status
// ticks (shown on a terminal), prompts, and done. If the connection breaks
// while the command still runs, it re-attaches by seq; if that fails, or no
// verdict comes in time, the result is "detached", never a bare EOF.
func (o *execOptions) followExec(w *execWire, base execResult, target, ref, sock string, seq int, start time.Time, text bool) (execVerdict, error) {
	var v execVerdict

	// The daemon enforces the hard deadline (o.timeout) and will kill a
	// runaway command and send a done. The client must wait *longer* than
	// that so it reliably receives the daemon's verdict instead of racing
	// it — otherwise a command killed exactly at the deadline looks like a
	// client-side i/o timeout.
	clientWait := o.timeout + 30*time.Second
	w.conn.SetReadDeadline(time.Now().Add(clientWait))

	// The live ticker is progress, not a result: it goes to stderr, and
	// only when stderr is a terminal — captured output must never contain
	// \r-overwritten lines or ANSI erase sequences.
	tickerTTY := isTTY(os.Stderr) && text
	tickerLive := false
	clearTicker := func() {
		if tickerLive {
			fmt.Fprint(os.Stderr, "\r\033[K")
			tickerLive = false
		}
	}

	for v.done == nil {
		var resp protocol.Response
		if err := w.dec.Decode(&resp); err != nil {
			clearTicker()
			// The connection broke while the command still runs remotely
			// (forward died, laptop slept, ssh dropped). The command is not
			// lost: re-attach by seq instead of reporting a bare EOF.
			deadline := start.Add(clientWait)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return v, o.detached(base, ref, seq, "client_timeout",
					fmt.Sprintf("no verdict from the daemon within %s (the -t deadline plus 30s); command %d may still be running", clientWait, seq))
			}
			fmt.Fprintf(os.Stderr, "connection to the daemon lost during seq %d (%v); re-attaching...\n", seq, err)
			nconn, r, rerr := reattach(target, sock, seq, deadline)
			if rerr != nil {
				return v, o.detached(base, ref, seq, "transport_lost",
					fmt.Sprintf("connection lost during seq %d (%v) and could not re-attach: %v", seq, err, rerr))
			}
			w.replace(nconn)
			v.reattached = true
			v.done = r
			break
		}
		if v.firstSign.IsZero() && (resp.Op == protocol.OpStatus || resp.Op == protocol.OpDone) {
			v.firstSign = time.Now()
		}
		switch resp.Op {
		case protocol.OpStatus:
			if tickerTTY {
				fmt.Fprintf(os.Stderr, "\rstatus: %s  cpu=%.0f%%  io=%d  elapsed=%.0fs  pid=%d",
					shown(resp.State), resp.CPU, resp.IOBytes, resp.Elapsed, resp.ChildPID)
				tickerLive = true
			}
			// Reset deadline on active states — command is making progress
			if resp.State != protocol.StateWaitingInput {
				w.conn.SetReadDeadline(time.Now().Add(clientWait))
			}
		case protocol.OpPrompt:
			v.prompts = append(v.prompts, resp.Prompt)
			if text {
				clearTicker()
				fmt.Printf("prompt_detected: %s\n", shown(resp.Prompt))
				if o.yes {
					fmt.Println("auto_response: yes (--yes mode)")
				} else {
					fmt.Println("hint: command is waiting for input; re-run with --yes to auto-answer, or use 'hauntty attach' for interactive access")
				}
			}
		case protocol.OpDone:
			clearTicker()
			r := resp
			v.done = &r
		}
	}
	return v, nil
}

// printExecRaw is --raw: the command's own output and nothing else, with the
// command's exit code as the exit status.
func printExecRaw(w *execWire, done *protocol.Response, target string, seq, rc int) error {
	w.conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	if done.StdoutLines > 0 {
		if lines, err := fetchStream(w.enc, w.dec, target, seq, "stdout", 0, 0); err == nil {
			for _, l := range lines {
				fmt.Println(l)
			}
		} else {
			fmt.Fprintf(os.Stderr, "hauntty: read stdout of seq %d: %v\n", seq, err)
		}
	}
	if done.StderrLines > 0 {
		if lines, err := fetchStream(w.enc, w.dec, target, seq, "stderr", 0, 0); err == nil {
			for _, l := range lines {
				fmt.Fprintln(os.Stderr, l)
			}
		}
	}
	if done.Error != "" {
		fmt.Fprintf(os.Stderr, "hauntty: %s\n", shown(done.Error))
	}
	if rc < 0 || rc > 255 {
		rc = 255
	}
	if rc != 0 {
		return &ExitError{Code: rc, Silent: true}
	}
	return nil
}

// printExecAgent prints a finished command for the agent profile: one line
// that says how it went, then the command's own output as it printed it —
// nothing to parse, and no envelope. The output budget bounds it
// (agentout.go); the cut line names the read. The command's stderr goes to
// stderr, bounded the same way.
func printExecAgent(w *execWire, done *protocol.Response, target, ref string, seq, rc int, queued string) {
	w.conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	var lines []string
	if done.StdoutLines > 0 {
		var ferr error
		if lines, ferr = fetchStream(w.enc, w.dec, target, seq, "stdout", 0, 0); ferr != nil {
			fmt.Fprintf(os.Stderr, "hauntty: read stdout of seq %d: %v\n", seq, ferr)
		}
	}
	size := 0
	for _, l := range lines {
		size += len(l) + 1
	}
	readStdout := ""
	if b := outputBudget(); b > 0 && size > b-512 {
		readStdout = readRef(ref, seq, "stdout")
	}
	fmt.Println(agentExecHeader(rc, done.StdoutLines, done.StderrLines, done.TimedOut, done.BackgroundPIDs, done.CWD, readStdout, queued))
	for _, l := range lines {
		fmt.Println(l)
	}
	// The rest starts where what fits the budget ends: the remedy reads on
	// from there, not the same lines again.
	cutUnit, cutRemedy = "lines", readRef(ref, seq, "stdout")+" --offset "+strconv.Itoa(linesWithin(lines, outputBudget()-512))
	if done.StderrLines > 0 {
		if errLines, ferr := fetchStream(w.enc, w.dec, target, seq, "stderr", 0, 0); ferr == nil {
			for i, l := range errLines {
				if i == 50 {
					fmt.Fprintf(os.Stderr, "# cut: %d more lines — %s\n", len(errLines)-i, readRef(ref, seq, "stderr"))
					break
				}
				fmt.Fprintln(os.Stderr, l)
			}
		}
	}
	if done.Error != "" {
		fmt.Fprintf(os.Stderr, "note: %s\n", done.Error)
	}
}

// printExecJSON prints the result of a finished command as the one --json
// object (docs/protocol.md).
func (o *execOptions) printExecJSON(base execResult, v execVerdict, rc int, elapsed time.Duration, inlined []string, stdoutOffset int, inlinedErr []string, ref string) {
	seq := base.Seq
	out := base
	out.State = "done"
	out.RC = &rc
	out.StdoutLines = v.done.StdoutLines
	out.StderrLines = v.done.StderrLines
	out.CWD = v.done.CWD
	out.BackgroundPIDs = v.done.BackgroundPIDs
	out.ElapsedS = float64(int(elapsed.Seconds()*10)) / 10
	out.DurationMS = elapsed.Milliseconds()
	out.Prompts = v.prompts
	out.Stdout = inlined
	out.StdoutOffset = stdoutOffset
	out.Stderr = inlinedErr
	out.Redactions = v.done.Redactions
	out.TimedOut = v.done.TimedOut
	out.Reattached = v.reattached
	out.Error = v.done.Error
	if v.done.StdoutLines > 0 && (inlined == nil || stdoutOffset > 0) {
		out.StdoutRef = readRef(ref, seq, "stdout")
	}
	if v.done.StderrLines > 0 && inlinedErr == nil {
		out.StderrRef = readRef(ref, seq, "stderr")
	}
	printResultJSON(out, leanEnabled(o.lean))
}

// printExecText prints the result of a finished command as key: value
// lines, then the inlined stdout after a "---" line.
func printExecText(v execVerdict, rc int, elapsed time.Duration, inlined []string, stdoutOffset int, ref string, seq int) {
	fmt.Printf("rc: %d\n", rc)
	fmt.Printf("stdout_lines: %d\n", v.done.StdoutLines)
	fmt.Printf("stderr_lines: %d\n", v.done.StderrLines)
	fmt.Printf("cwd: %s\n", shown(v.done.CWD))
	fmt.Printf("elapsed: %.1fs\n", elapsed.Seconds())
	if len(v.done.BackgroundPIDs) > 0 {
		fmt.Printf("background_pids: %v  (still running; foreground command returned)\n", v.done.BackgroundPIDs)
	}
	if v.done.Redactions > 0 {
		fmt.Printf("redactions: %d (masked in the recorded output)\n", v.done.Redactions)
	}
	if v.reattached {
		fmt.Println("note: the connection dropped mid-command; re-attached by seq")
	}
	if v.done.Error != "" {
		fmt.Printf("error: %s\n", shown(v.done.Error))
	}
	if stdoutOffset > 0 {
		fmt.Printf("stdout: last %d of %d lines below — all of it: %s\n", len(inlined), v.done.StdoutLines, readRef(ref, seq, "stdout"))
	} else if v.done.StdoutLines > 0 && inlined == nil {
		fmt.Printf("stdout: not inlined (%d lines) — %s\n", v.done.StdoutLines, readRef(ref, seq, "stdout"))
	}
	if v.done.StderrLines > 0 {
		fmt.Printf("stderr: %s\n", readRef(ref, seq, "stderr"))
	}
	if len(inlined) > 0 {
		fmt.Println("---")
		for _, line := range inlined {
			fmt.Println(line)
		}
	}
}

// inlinePolicy is what a result inlines of a finished command's streams:
// up to Limit lines of each (0 = defaultInlineLimit); a stdout over Limit
// inlines its LAST Tail lines when Tail > 0, else none; MetaOnly inlines
// nothing; Stderr says whether stderr is inlined at all.
type inlinePolicy struct {
	Limit    int
	Tail     int
	MetaOnly bool
	Stderr   bool
}

func (p inlinePolicy) limit() int {
	if p.Limit <= 0 {
		return defaultInlineLimit
	}
	return p.Limit
}

// stdoutWindow is the [offset, offset+n) slice of a stdout of total lines that
// the policy inlines; n == 0 means none.
func (p inlinePolicy) stdoutWindow(total int) (offset, n int) {
	lim := p.limit()
	switch {
	case p.MetaOnly || total <= 0:
		return 0, 0
	case total <= lim:
		return 0, total
	case p.Tail > 0:
		n = p.Tail
		if n > total {
			n = total
		}
		return total - n, n
	}
	return 0, 0
}

// inlineStreams fetches, on an open connection, what the policy inlines of
// command seq. Fetch errors leave the stream un-inlined (the caller then
// reports its read reference instead).
func inlineStreams(enc *protocol.Encoder, dec *protocol.Decoder, sid string, seq, stdoutLines, stderrLines int, p inlinePolicy) ([]string, int, []string) {
	var out, errLines []string
	offset, n := p.stdoutWindow(stdoutLines)
	if n > 0 {
		out, _ = fetchStream(enc, dec, sid, seq, "stdout", offset, n)
		if out == nil {
			offset = 0
		}
	}
	if !p.MetaOnly && p.Stderr && stderrLines > 0 && stderrLines <= p.limit() {
		errLines, _ = fetchStream(enc, dec, sid, seq, "stderr", 0, p.limit())
	}
	return out, offset, errLines
}

// fetchStream reads a command's stream over an open connection (limit 0 =
// all), across as many responses as the daemon splits it into.
func fetchStream(enc *protocol.Encoder, dec *protocol.Decoder, sid string, seq int, stream string, offset, limit int) ([]string, error) {
	var lines []string
	err := readFollowing(enc, dec, protocol.Request{Op: protocol.OpRead, Seq: seq, SID: sid, Stream: stream, Offset: offset, Limit: limit},
		func(part []string) { lines = append(lines, part...) })
	if err != nil {
		return nil, err
	}
	return lines, nil
}

// detached reports a command whose verdict this client could not collect. It
// is still running (or finished) remotely; the result says exactly how to pick
// it up. Exit code 1 — the caller did not get an rc.
func (o *execOptions) detached(base execResult, ref string, seq int, code, msg string) error {
	hint := fmt.Sprintf("hauntty wait -s %s --seq %d && %s", ref, seq, readRef(ref, seq, "stdout"))
	if o.json {
		out := base
		out.State = "detached"
		out.ErrorCode = code
		out.Error = msg
		out.Hint = hint
		printResultJSON(out, leanEnabled(o.lean))
		return &ExitError{Code: 1, Silent: true}
	}
	return fmt.Errorf("%s\n  the command is not lost — collect it with: %s", msg, hint)
}

// reattach re-establishes a connection after the exec connection broke and
// waits for seq by number. If the local forward itself is dead it re-creates
// it from the cached ssh target (what `connect --sid` would do), so a dropped
// ssh link mid-command costs a few seconds instead of the result.
func reattach(target, sock string, seq int, deadline time.Time) (net.Conn, *protocol.Response, error) {
	primary := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(sock), "hauntty-"), ".sock")
	var lastErr error
	reforwarded := false
	for attempt := 0; attempt < 30; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}
		conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
		if err == nil {
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			_, perr := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
			if perr != nil {
				conn.Close()
				err = perr
			} else {
				remaining := time.Until(deadline)
				if remaining < 30*time.Second {
					remaining = 30 * time.Second
				}
				conn.SetDeadline(time.Now().Add(remaining + 15*time.Second))
				resp, werr := protocol.SendRequest(conn, &protocol.Request{
					Op: protocol.OpWait, SID: target, Seq: seq, TimeoutS: int(remaining.Seconds()),
				})
				if werr != nil {
					conn.Close()
					lastErr = werr
					continue
				}
				if resp.Op == protocol.OpError {
					conn.Close()
					return nil, nil, daemonError(resp)
				}
				if resp.Op != protocol.OpDone {
					conn.Close()
					return nil, nil, fmt.Errorf("command %d still running at the deadline", seq)
				}
				conn.SetDeadline(time.Time{})
				return conn, resp, nil
			}
		}
		lastErr = err
		// Dead forward: rebuild it once from the cached target.
		if !reforwarded && looksLikeSIDRef(primary) {
			if host := targetFor(primary); host != "" {
				reforwarded = true
				fmt.Fprintf(os.Stderr, "re-forwarding %s to %s...\n", primary, host)
				if _, ferr := sshx.Forward(host, primary); ferr != nil {
					lastErr = ferr
				}
			}
		}
	}
	return nil, nil, lastErr
}

// bindFlags binds the flags of an exec call to o, but for the --connect
// group, which wraps the command (connectFlags.bind): the defaults they
// state are o's values until a command line sets them.
func (o *execOptions) bindFlags(fs *pflag.FlagSet) {
	fs.StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	fs.StringVar(&o.target, "target", "", "Target session ID within daemon (default: primary)")
	fs.BoolVarP(&o.wait, "wait", "w", true, "Wait for command to complete")
	fs.VarP(newSecondsDuration(&o.timeout, defaultExecTimeout), "timeout", "t", "Hard deadline for the command: a duration (15m, 2h) or bare seconds (650); runaway killed by process group")
	fs.BoolVarP(&o.yes, "yes", "y", false, "Non-interactive mode: auto-answer prompts with 'yes'")
	fs.BoolVar(&o.json, "json", false, "Emit one JSON result object (for agents; implies no ticker). Errors are JSON too")
	fs.BoolVar(&o.raw, "raw", false, "Print only the command's stdout (all of it; its stderr to stderr) and exit with its rc")
	fs.BoolVar(&o.raw, "stdout-only", false, "Alias of --raw")
	fs.StringVar(&o.script, "script", "", "Run this local script file's contents in the session (instead of an inline command); - reads it from stdin. Script arguments go after --: --script f.sh -- 31 40")
	fs.BoolVar(&o.inline, "inline", false, "With --script: run in the session shell instead of a subshell (cd/export persist, but the script's exit/set -e will kill the session)")
	fs.StringVar(&o.stdinFile, "stdin-file", "", "Feed this local file (- = stdin) to the command's stdin. The payload is never recorded (not in cmdline, session.log, the PTY, or the corpus), and is masked wherever the command echoes it into its recorded output")
	fs.IntVar(&o.maxLines, "max-lines", defaultInlineLimit, "Inline stdout/stderr when they have at most this many lines")
	fs.IntVar(&o.tail, "tail", 0, "When stdout is over --max-lines, inline its last N lines instead of none (stdout_offset says where they start)")
	fs.BoolVar(&o.metaOnly, "meta-only", false, "Inline no output at all: rc, counts and refs only")
	fs.StringVar(&o.cwd, "cwd", "", "Run the command in this directory (a subshell; the session's own cwd does not move)")
	fs.BoolVar(&o.queue, "queue", false, "If the session is busy, queue behind its running command instead of failing with session_busy")
	fs.BoolVar(&o.redact, "redact", false, "Mask credentials in the recorded output: URL user:password@, password=/token=/api_key= params, --api-key/--password flags, Authorization / X-Api-Key style headers, and private keys in PEM armour (from the begin line to the end line of the key; with no end line, to the end of the output). Not masked: a bare key with no label or armour around it")
	fs.BoolVar(&o.lean, "lean", false, "With --json: omit elapsed_s, sid when session_name is set, resolved_via unless \"host\", and zero/empty fields (env HAUNTTY_LEAN=1)")
	fs.StringVar(&o.each, "each", "", "Run the command concurrently in each of these sessions (comma-separated SIDs or session names; host refs are refused)")
	fs.BoolVar(&o.guests, "guests", false, "With --each: also run it in every running guest (agent with exec) on each session's hypervisor — as root, stateless, /bin/sh")
	fs.BoolVar(&o.perMachine, "per-machine", false, "With --each: print every machine's own output, one block per machine (the default from 3 machines is one line per distinct result with the machines that gave it)")
	fs.BoolVar(&o.byLine, "by-line", false, "With --each: one line per distinct output line with the machines that printed it, fewest first; what every machine printed is counted, not listed (--common). For output that is almost the same everywhere. Order within a machine is not kept")
	fs.BoolVar(&o.byOutput, "by-output", false, "With --each: one line per distinct whole output with the machines that gave it (the default from 3 machines, from 2 for an agent; an agent gets --by-line instead when there are more than 8 distinct outputs)")
	fs.BoolVar(&o.mask, "mask", false, "With --by-line: before comparing, a full timestamp reads <t> and a number in a process-id position (pid=123, sshd[123]) <n> (the default)")
	fs.BoolVar(&o.noMask, "no-mask", false, "With --by-line: compare the lines exactly as printed")
	fs.BoolVar(&o.common, "common", false, "With --by-line: also list the lines every machine printed")
	fs.BoolVar(&o.schema, "schema", false, "Print the JSON Schema of exec --json (one result, and the --each fan-out object) and exit")
	o.scope.bind(fs)
	o.fan.bind(fs, "run")
	fs.BoolVar(&o.noRedactStdin, "no-redact-stdin", false, "Do not mask the --stdin-file payload where it appears in the recorded output")
}

// withScriptArgs prefixes a script with `set -- 'a' 'b'` so its positional
// parameters are the given arguments, each single-quoted (no expansion, no
// word splitting) — the same quoting every other user string sent to a remote
// shell gets. No args → the script unchanged.
func withScriptArgs(script string, args []string) string {
	if len(args) == 0 {
		return script
	}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return "set -- " + strings.Join(q, " ") + "\n" + script
}
