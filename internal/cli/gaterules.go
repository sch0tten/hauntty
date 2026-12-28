package cli

// What the harness gate decides about one command line: which rule of the brief
// the line breaks, and what the gate answers with. A line reaches the gate as
// shell text, so it is split with splitShell and every hauntty call in it is
// found — under an output-condensing wrapper, inside a $(…) or as the program
// xargs runs — and the answer comes from what the call's output is piped or
// redirected into. A refusal quotes a rule of the brief byte for byte, looked up
// in guideBrief and never retyped: what the model reads is the rule it agreed to.
// What the text cannot decide — a loop that calls hauntty once per item, a
// question asked again about machines a fresh answer of the same caller already
// holds — is answered with a note, because the line may still be the right one.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// gateVerdict is what the gate decides about one command line.
type gateVerdict struct {
	Calls     int          // hauntty calls anywhere in the line, judged or not (inside $(…), wrapped, under xargs): > 0 means the line uses hauntty
	GuideOnly bool         // a call outside a substitution prints the brief itself: verb guide or agent-guide, with none of --contract, --full, --keys
	Refusal   *gateRefusal // the refusal, nil when the line is allowed
	Notes     []gateNote   // only when Refusal is nil: at most one per rule, in the order loop-local, loop-guest, ask-again
}

// gateRefusal is a refused line: the rule and the reason the model reads.
type gateRefusal struct {
	Rule   string // "wrap", "json", "filter" or "redirect"
	Reason string // three lines joined by "\n", no trailing newline
}

// gateNote is one note for a line that is allowed.
type gateNote struct {
	Rule string // "loop-local", "loop-guest" or "ask-again"
	Text string // one line, no newline
}

// gateExemptVerbs are the verbs a filter or a redirect of the output is allowed
// for: the documents (guide and its aliases, version, completion, help) and the
// verbs that print remote raw material.
var gateExemptVerbs = map[string]bool{"guide": true, "agent-guide": true, "contract": true, "version": true,
	"completion": true, "help": true, "logs": true, "peek": true, "read": true, "attach": true, "corpus": true}

// gateRulePrefix maps each rule of the gate that quotes the brief to the start of
// its line in the brief's RULES block.
var gateRulePrefix = map[string]string{
	"wrap":       "NEVER CUT OR FILTER hauntty OUTPUT",
	"filter":     "NEVER CUT OR FILTER hauntty OUTPUT",
	"json":       "DO NOT PARSE JSON UNLESS YOU ASKED FOR IT",
	"redirect":   "NEVER REDIRECT hauntty OUTPUT TO A FILE",
	"loop-guest": "NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST",
	"ask-again":  "ALWAYS PUT EVERY QUESTION IN ONE",
}

// gateLoopLocalNote is the note for a loop of the local shell that calls hauntty
// once per item.
const gateLoopLocalNote = "hauntty: note: this loop calls hauntty once per item: name every target in one call (a list, a range `hv1/vm-{001-050}`, a glob or a handle)"

// gateFilterWords are the programs a pipeline stage ends hauntty's output in:
// what reads it partly, or reads it to search or count in it.
var gateFilterWords = map[string]bool{"head": true, "tail": true, "cut": true, "grep": true, "egrep": true,
	"fgrep": true, "rg": true, "awk": true, "sed": true, "wc": true, "sort": true, "uniq": true, "less": true,
	"more": true, "python": true, "python3": true, "perl": true, "node": true, "ruby": true}

// gateJSONReaders are the programs of gateFilterWords that read an output an
// agent asked for as JSON: with --json on the call, piping to one is reading the
// answer, not cutting it.
var gateJSONReaders = map[string]bool{"jq": true, "python": true, "python3": true, "perl": true, "node": true, "ruby": true}

// gateTwoCharOpts are the xargs options whose value is the next word: the scan
// for the program xargs runs reads a word after one of them as that value.
var gateTwoCharOpts = map[string]bool{"-n": true, "-I": true, "-L": true, "-P": true, "-s": true, "-d": true,
	"-a": true, "-E": true}

// gateAssignmentRE is a word that only gives the command an environment
// variable: it is not the command's name.
var gateAssignmentRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// briefRule is the line of the brief's RULES block that starts with prefix,
// without its leading "- "; "" if none.
func briefRule(prefix string) string {
	_, rules, ok := strings.Cut(guideBrief, "\nRULES\n")
	if !ok {
		return ""
	}
	rules, _, _ = strings.Cut(rules, "\n\n")
	for _, l := range strings.Split(rules, "\n") {
		if rule := strings.TrimPrefix(l, "- "); strings.HasPrefix(rule, prefix) {
			return rule
		}
	}
	return ""
}

// judgeCommand reads one command line. askedBefore, when not nil, says whether
// this caller asked about the targets with that canonical key recently; it is
// called only for an ask call that is judged and whose targets parse.
// An error (the line does not split, or a rule line is missing from the brief)
// means: answer nothing.
func judgeCommand(src string, askedBefore func(key string) bool) (gateVerdict, error) {
	cmds, pipes, err := splitShell(src)
	if err != nil {
		return gateVerdict{}, err
	}
	calls := gateCallsOf(cmds)
	v := gateVerdict{Calls: len(calls)}
	for _, c := range calls {
		if !c.cmd.Subst && (c.verb == "guide" || c.verb == "agent-guide") && !c.hasAny("--contract", "--full", "--keys") {
			v.GuideOnly = true
		}
	}
	// One rule at a time over every call that is judged: the first break is the
	// refusal, so the model is told the rule highest on the list rather than
	// every one a long line happened to break.
	judged := gateJudged(calls)
	for _, rule := range []string{"wrap", "json", "filter", "redirect"} {
		for _, c := range judged {
			if !gateBreaks(rule, c, cmds) {
				continue
			}
			line := briefRule(gateRulePrefix[rule])
			if line == "" {
				return gateVerdict{}, gateNoBriefRule(rule)
			}
			v.Refusal = &gateRefusal{Rule: rule, Reason: strings.Join([]string{
				line,
				"refused: " + gatePipelineText(src, pipes, c.cmd),
				"run: " + c.runText(),
			}, "\n")}
			return v, nil
		}
	}
	notes, err := gateNotes(calls, askedBefore)
	if err != nil {
		return gateVerdict{}, err
	}
	v.Notes = notes
	return v, nil
}

// gateNoBriefRule is the error for a rule the gate is meant to quote and the
// brief no longer states.
func gateNoBriefRule(rule string) error {
	return fmt.Errorf("judgeCommand: the brief has no rule starting %q", gateRulePrefix[rule])
}

// askedRecently is the askedBefore of the caller with that id: true when one of
// its saved-census records has Verb "ask", is not Stale, has that Key, and was
// Taken less than fanMaxAgeDefault before now. nil when caller is "". The records
// are read once, on the first call of the returned function.
func askedRecently(caller string, now time.Time) func(key string) bool {
	if caller == "" {
		return nil
	}
	var (
		once    sync.Once
		records []frontRecord
	)
	return func(key string) bool {
		once.Do(func() { records = loadFrontRecordsOf(caller) })
		for _, r := range records {
			if r.Key != key || r.Verb != "ask" || r.Stale {
				continue
			}
			taken, err := time.Parse(time.RFC3339, r.Taken)
			if err != nil {
				continue
			}
			if now.Sub(taken) < fanMaxAgeDefault {
				return true
			}
		}
		return false
	}
}

// gateCall is one hauntty call of the line: the command it is in, the words from
// the word that names hauntty on, and what they say.
type gateCall struct {
	cmd     shellCmd
	from    int         // index in cmd.Words of the word naming hauntty
	wrapped bool        // an output-condensing wrapper runs it
	xargs   bool        // xargs runs it, once per line it is piped
	words   []shellWord // the call's words, the hauntty word first
	args    []string    // the words after it, quotes removed
	verb    string      // verbOf(args)
}

// judged says whether the call is one the gate answers for: written as a command
// of this shell, not as the value of a substitution the shell only reads, and not
// run by xargs, whose arguments the line does not hold.
func (c gateCall) judged() bool { return !c.xargs && !c.cmd.Subst }

// hasAny says whether one of the call's arguments is one of those flags, with or
// without a value written into the same word.
func (c gateCall) hasAny(names ...string) bool {
	for _, a := range c.args {
		for _, name := range names {
			if a == name || strings.HasPrefix(a, name+"=") {
				return true
			}
		}
	}
	return false
}

// hasJSON says whether the call asked for JSON: an answer it is allowed to read
// with a JSON reader.
func (c gateCall) hasJSON() bool {
	for _, a := range c.args {
		if a == "--json" || (strings.HasPrefix(a, "--json=") && a != "--json=false") {
			return true
		}
	}
	return false
}

// exempt says whether the call prints something other than an answer: one of the
// documents, the raw material of a machine, or its own help.
func (c gateCall) exempt() bool {
	if gateExemptVerbs[c.verb] {
		return true
	}
	return c.hasAny("--help", "-h")
}

// runText is the line the gate tells the model to run instead: the call as it was
// written, wrapper and xargs left out, so the assignments it needs stay in it.
func (c gateCall) runText() string {
	start := c.from
	if !c.wrapped && !c.xargs {
		start = 0 // a direct call keeps the assignments written before it
	}
	words := make([]string, 0, len(c.cmd.Words)-start)
	for _, w := range c.cmd.Words[start:] {
		words = append(words, w.Raw)
	}
	return strings.Join(words, " ")
}

// gateCallsOf finds the hauntty calls of a split line, in the order they start.
func gateCallsOf(cmds []shellCmd) []gateCall {
	var calls []gateCall
	for _, c := range cmds {
		if call, ok := gateCallOf(c); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

// gateCallOf is the call a simple command is, if it is one: hauntty itself,
// hauntty under an output-condensing wrapper, or hauntty as the program xargs
// runs. The command's own arguments say which; a word whose base name is not
// hauntty is another binary.
func gateCallOf(c shellCmd) (gateCall, bool) {
	if c.Keyword != "" {
		return gateCall{}, false
	}
	i := 0
	for i < len(c.Words) && gateAssignmentRE.MatchString(c.Words[i].Text) {
		i++
	}
	if i >= len(c.Words) {
		return gateCall{}, false
	}
	switch filepath.Base(c.Words[i].Text) {
	case "hauntty":
		return newGateCall(c, i, false, false), true
	case "rtk":
		if i+1 >= len(c.Words) {
			return gateCall{}, false
		}
		if filepath.Base(c.Words[i+1].Text) == "hauntty" {
			return newGateCall(c, i+1, true, false), true
		}
		if gateRtkMode(c.Words[i+1].Text) && i+2 < len(c.Words) && filepath.Base(c.Words[i+2].Text) == "hauntty" {
			return newGateCall(c, i+2, true, false), true
		}
	case "xargs":
		if j, ok := gateXargsProgram(c.Words, i); ok {
			return newGateCall(c, j, false, true), true
		}
	}
	return gateCall{}, false
}

// newGateCall reads the call a word of its command starts: its words, and the verb
// of the arguments after it.
func newGateCall(c shellCmd, from int, wrapped, xargs bool) gateCall {
	g := gateCall{cmd: c, from: from, wrapped: wrapped, xargs: xargs}
	g.words = c.Words[from:]
	for _, w := range g.words[1:] {
		g.args = append(g.args, w.Text)
	}
	g.verb = verbOf(g.args)
	return g
}

// gateRtkMode is a mode of an output-condensing wrapper that runs a command of
// the caller's own and reports what it says: the mode word, then the command.
func gateRtkMode(word string) bool {
	switch word {
	case "err", "test", "summary", "bypass":
		return true
	}
	return false
}

// gateXargsProgram is the index of the word xargs runs: past its options and the
// values of the ones that take a separate one. Any other word before the program
// (a file, the shell the line means to run) says this is not a hauntty call.
func gateXargsProgram(words []shellWord, at int) (int, bool) {
	for i := at + 1; i < len(words); i++ {
		word := words[i].Text
		switch {
		case strings.HasPrefix(word, "-"):
			if gateTwoCharOpts[word] {
				i++ // the option's value is the next word
			}
		case filepath.Base(word) == "hauntty":
			return i, true
		default:
			return 0, false
		}
	}
	return 0, false
}

// gateJudged is the calls the gate answers for, in the order they start.
func gateJudged(calls []gateCall) []gateCall {
	var out []gateCall
	for _, c := range calls {
		if c.judged() {
			out = append(out, c)
		}
	}
	return out
}

// gateStageName is the program a later stage of a pipeline runs: the base name of
// its first word after the assignments, and its arguments. A compound stage — a
// loop, a group — runs none the gate can name.
func gateStageName(c shellCmd) (string, []string) {
	if c.Keyword != "" || len(c.Words) == 0 {
		return "", nil
	}
	i := 0
	for i < len(c.Words) && gateAssignmentRE.MatchString(c.Words[i].Text) {
		i++
	}
	if i >= len(c.Words) {
		return "", nil
	}
	var args []string
	for _, w := range c.Words[i+1:] {
		args = append(args, w.Text)
	}
	return filepath.Base(c.Words[i].Text), args
}

// gateLaterStages are the stages of the call's pipeline that come after it, in the
// order they run: where its output goes.
func gateLaterStages(c gateCall, cmds []shellCmd) []shellCmd {
	var out []shellCmd
	for _, s := range cmds {
		if s.Pipe == c.cmd.Pipe && s.Stage > c.cmd.Stage {
			out = append(out, s)
		}
	}
	return out
}

// gateBreaks says whether a call breaks one rule of the gate: the wrapper over the
// output, a parser over an answer that was not asked for as JSON, a cut of an
// output that is bounded already, and an output sent to a file.
func gateBreaks(rule string, c gateCall, cmds []shellCmd) bool {
	stages := gateLaterStages(c, cmds)
	switch rule {
	case "wrap":
		return c.wrapped
	case "json":
		if c.hasJSON() {
			return false
		}
		for _, s := range stages {
			if name, args := gateStageName(s); gateParsesJSON(name, args) {
				return true
			}
		}
	case "filter":
		if c.exempt() {
			return false
		}
		for _, s := range stages {
			name, _ := gateStageName(s)
			if gateFilterWords[name] && !(c.hasJSON() && gateJSONReaders[name]) {
				return true
			}
		}
	case "redirect":
		if c.exempt() {
			return false
		}
		for _, r := range c.cmd.Redirs {
			if gateOutputRedirect(r) {
				return true
			}
		}
		for _, s := range stages {
			if name, _ := gateStageName(s); name == "tee" {
				return true
			}
		}
	}
	return false
}

// gateParsesJSON says whether a stage is Python's own JSON pretty-printer: the one
// reader of an answer that needs no --json to be named here rather than under the
// rule against a parser.
func gateParsesJSON(name string, args []string) bool {
	if name == "jq" {
		return true
	}
	if name != "python" && name != "python3" {
		return false
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-m" && args[i+1] == "json.tool" {
			return true
		}
	}
	return false
}

// gateOutputRedirect says whether a redirection sends standard output away: what
// was written without a descriptor number or with 1, and not to /dev/null. A
// redirection of another descriptor, and the one that throws the output out, are
// not an answer kept in a file.
func gateOutputRedirect(r shellRedir) bool {
	if r.Target == "/dev/null" {
		return false
	}
	switch r.Op {
	case "&>", "&>>":
		return true
	case ">", ">>", ">|":
		return r.Fd == -1 || r.Fd == 1
	}
	return false
}

// gatePipelineText is the pipeline the call is a stage of, as it was written.
func gatePipelineText(src string, pipes []shellPipe, c shellCmd) string {
	if c.Pipe < 0 || c.Pipe >= len(pipes) {
		return ""
	}
	return src[pipes[c.Pipe].Start:pipes[c.Pipe].End]
}

// gateNotes is what the gate cannot decide from the text and so only notes, in the
// order loop-local, loop-guest, ask-again, each rule at most once.
func gateNotes(calls []gateCall, askedBefore func(key string) bool) ([]gateNote, error) {
	var notes []gateNote
	briefNote := func(rule string) (gateNote, error) {
		line := briefRule(gateRulePrefix[rule])
		if line == "" {
			return gateNote{}, gateNoBriefRule(rule)
		}
		return gateNote{Rule: rule, Text: "hauntty: note: " + line}, nil
	}
	for _, c := range calls {
		if c.cmd.Subst {
			continue // a call inside a substitution is not judged: it gets no note either
		}
		if c.cmd.Loop || c.xargs {
			notes = append(notes, gateNote{Rule: "loop-local", Text: gateLoopLocalNote})
			break
		}
	}
	for _, c := range calls {
		if !c.judged() || (c.verb != "run" && c.verb != "exec") {
			continue
		}
		command := gateRemoteCommand(c)
		if command == "" || !guestLoopRE.MatchString(command) {
			continue
		}
		n, err := briefNote("loop-guest")
		if err != nil {
			return nil, err
		}
		notes = append(notes, n)
		break
	}
	if askedBefore != nil {
		for _, c := range calls {
			if !c.judged() || c.verb != "ask" || c.hasAny("--hosts-file") {
				continue
			}
			targets, _ := splitTargetsAndQueries(gatePositional(c.verb, c.args))
			if len(targets) == 0 {
				continue
			}
			ft, err := parseTargets(targets, nil)
			if err != nil || !askedBefore(ft.key()) {
				continue
			}
			n, err := briefNote("ask-again")
			if err != nil {
				return nil, err
			}
			notes = append(notes, n)
			break
		}
	}
	return notes, nil
}

// gateRemoteCommand is the command line a run or an exec sends into every target:
// the last positional argument of a run, whose targets come first, and the
// positional arguments of an exec, which are the command.
func gateRemoteCommand(c gateCall) string {
	pos := gatePositional(c.verb, c.args)
	if c.verb == "exec" {
		return strings.Join(pos, " ")
	}
	if len(pos) < 2 {
		return ""
	}
	return pos[len(pos)-1]
}

// gatePositional is the arguments of a call that are neither a flag nor the value
// of one: the words after the verb, with everything a flag takes out. The flags
// are only looked up, never parsed: the line is the model's, and parsing it would
// fill in defaults and could refuse what the gate is meant to read.
func gatePositional(verb string, args []string) []string {
	c := gateVerbCommand(verb)
	rest := args
	for i, a := range args {
		if a == verb {
			rest = append(args[:i:i], args[i+1:]...)
			break
		}
	}
	pos := make([]string, 0, len(rest))
	flagsDone := false
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case flagsDone:
			pos = append(pos, a)
		case a == "--":
			flagsDone = true
		case len(a) > 1 && strings.HasPrefix(a, "-"):
			if gateFlagTakesValue(c, a) {
				i++ // the next word is its value, not an argument
			}
		default:
			pos = append(pos, a)
		}
	}
	return pos
}

// gateVerbCommand is the cobra command of a verb, or nil when the line names no
// verb this binary knows; it is found to be read and never run.
func gateVerbCommand(verb string) *cobra.Command {
	if verb == "" {
		return nil
	}
	c, _, err := rootCmd.Find([]string{verb})
	if err != nil {
		return nil
	}
	return c
}

// gateFlagTakesValue says whether a flag word carries its value in the next word:
// a flag of that verb, written with no value of its own, that is neither a switch
// nor a flag with a default of its own.
func gateFlagTakesValue(c *cobra.Command, arg string) bool {
	if c == nil || strings.Contains(arg, "=") {
		return false
	}
	f := gateLookupFlag(c, arg)
	return f != nil && f.Value.Type() != "bool" && f.NoOptDefVal == ""
}

// gateLookupFlag finds a flag of a verb read-only: by its long name in the flags
// the verb declares and the ones every verb shares, by its short name in their
// shorthands.
func gateLookupFlag(c *cobra.Command, arg string) *pflag.Flag {
	switch name := strings.TrimPrefix(arg, "--"); {
	case name != arg: // a long flag
		if f := c.Flags().Lookup(name); f != nil {
			return f
		}
		return rootCmd.PersistentFlags().Lookup(name)
	case len(arg) == 2: // a short flag
		if f := c.Flags().ShorthandLookup(arg[1:]); f != nil {
			return f
		}
		return rootCmd.PersistentFlags().ShorthandLookup(arg[1:])
	}
	return nil
}
