package cli

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/census"
)

// A fan-out's output, deduplicated line by line (view
// `exec by-line v1`).
//
// The by-output view folds machines whose WHOLE output is identical. On a
// real fleet outputs are almost identical and rarely equal — the same
// services everywhere, a few that differ, pids and timestamps — so
// whole-output grouping shatters into one group per machine and the reader
// has 400 results again. The census solved this for facts; this is the same
// transformation for command output: every distinct output LINE is one line
// of the result, with the machines that printed it, rare first, and what
// every machine printed is counted, not listed.
//
//	# hauntty exec by-line v1 targets=388 ok=388 failed=0 unreachable=0 view=by-line order=not-preserved masked=n,s,t lines=41
//	# common: 37 lines on all 388 (--common lists them)
//	  2/388 backup.service loaded failed failed   on: hv1/vm-044 hv2/vm-301
//	386/388 backup.service loaded active running  except: hv1/vm-044 hv2/vm-301
//
// Order within a machine is lost: the view is a SET of lines per machine,
// and its header says so. Volatile tokens are masked before comparing
// (--no-mask turns that off). The unmasked output of any machine is
// --per-machine, or one `hauntty read` away.

const byLineVersion = "v1"

// byOutputAutoMax: in the agent profile a fan-out is shown by output when
// that gives at most this many groups, and by line otherwise.
const byOutputAutoMax = 8

var (
	// An ISO 8601 date-time (T or a space between date and time, optional
	// fraction and zone), or a syslog one (Dec  1 09:00:00).
	maskTimeRE = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?|(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [ \d]\d \d{2}:\d{2}:\d{2}`)
	// A number in a process-id position, and only there: pid=123, PID: 123,
	// sshd[123]. A size, a duration, a count, a port, an address or a
	// version is never masked: 120M and 9000M, 2 days and 400 days, are
	// exactly what tells two machines apart.
	maskPIDRE = regexp.MustCompile(`(?i)\b(pid|tid|main pid)( ?[=:] ?| )\d+\b|[a-z_-]\[\d+\]`)
	// A run of blanks: column padding, which differs with the longest name
	// on each machine, never tells two machines apart.
	blankRunRE = regexp.MustCompile(`[ \t]+`)
	maskDigits = regexp.MustCompile(`\d+`)
)

// maskLine replaces what is volatile by its FORM and nothing else: a full
// timestamp becomes <t>, a number in a process-id position becomes <n>. Two
// lines that differ anywhere else — a size, a duration, a count, a port, an
// address, a version — stay two lines.
func maskLine(s string) string {
	s = maskTimeRE.ReplaceAllString(s, "<t>")
	return maskPIDRE.ReplaceAllStringFunc(s, func(m string) string { return maskDigits.ReplaceAllString(m, "<n>") })
}

// eachLine is one distinct output line of a fan-out and the machines that
// printed it.
type eachLine struct {
	Line     string   `json:"line"`
	Count    int      `json:"count"`
	Of       int      `json:"of"`       // the machines the command ran in
	Machines []string `json:"machines"` // the machines that printed it — always these, never "all but"
}

// eachLineView is the by-line view of a fan-out.
type eachLineView struct {
	Lines   []eachLine `json:"lines"`             // the lines NOT every machine printed, fewest machines first
	Common  int        `json:"common"`            // distinct lines every machine printed
	Masked  []string   `json:"masked,omitempty"`  // what was masked before comparing: "n" (digits), "s" (blank runs), "t" (timestamps)
	Partial []string   `json:"partial,omitempty"` // machines whose output was longer than what was compared (--max-lines)

	common  []eachLine      // the lines every machine printed (--common)
	reached map[string]bool // the machines the command ran in
}

// machineLines is the SET of lines one result contributes: its exit code as
// `rc=<n>`, every non-empty stdout line, every stderr line behind `err: `.
func machineLines(r *eachResult, mask bool) map[string]bool {
	set := map[string]bool{}
	add := func(l string) {
		if l = strings.TrimRight(l, " \t\r"); l == "" {
			return
		}
		if mask {
			l = blankRunRE.ReplaceAllString(maskLine(l), " ")
		}
		set[l] = true
	}
	for _, l := range r.Stdout {
		add(l)
	}
	for _, l := range r.Stderr {
		add("err: " + l)
	}
	rc := fmt.Sprintf("rc=%d", *r.RC)
	if r.TimedOut {
		rc += " timeout=1"
	}
	set[rc] = true
	return set
}

// buildEachLines inverts a fan-out's rows into lines. A machine that could
// not be reached printed nothing and is in no line: it stays what the caller
// is told first (the unreachable lines of the by-output view).
func buildEachLines(results []eachResult, mask bool) eachLineView {
	v := eachLineView{Lines: []eachLine{}, reached: map[string]bool{}}
	if mask {
		v.Masked = []string{"n", "s", "t"}
	}
	on := map[string]map[string]bool{}
	for i := range results {
		r := &results[i]
		if r.RC == nil {
			continue
		}
		v.reached[r.Target] = true
		if r.StdoutTruncated > 0 || r.StderrTruncated > 0 || r.AgentTruncated {
			v.Partial = append(v.Partial, r.Target)
		}
		for l := range machineLines(r, mask) {
			if on[l] == nil {
				on[l] = map[string]bool{}
			}
			on[l][r.Target] = true
		}
	}
	for l, ms := range on {
		line := eachLine{Line: l, Count: len(ms), Of: len(v.reached), Machines: sortedKeys(ms)}
		sort.SliceStable(line.Machines, func(i, j int) bool { return census.GuestLess(line.Machines[i], line.Machines[j]) })
		if line.Count == line.Of {
			v.common = append(v.common, line)
		} else {
			v.Lines = append(v.Lines, line)
		}
	}
	byRarity := func(ls []eachLine) {
		sort.Slice(ls, func(i, j int) bool {
			if ls[i].Count != ls[j].Count {
				return ls[i].Count < ls[j].Count
			}
			return ls[i].Line < ls[j].Line
		})
	}
	byRarity(v.Lines)
	byRarity(v.common)
	for _, l := range v.common {
		if !strings.HasPrefix(l.Line, "rc=") {
			v.Common++ // the exit code is a line of the view, not of the output
		}
	}
	sort.Strings(v.Partial)
	return v
}

// printEachByLine prints the by-line view: the header, what could not be
// reached (as in the by-output view: never folded into anything), then the
// lines — fewest machines first — with on: for a minority, except: for a
// majority and no list for a line every machine printed (--common), a
// machine set written once (the labels of the census digest).
func printEachByLine(w io.Writer, results []eachResult, groups []eachGroup, skipped []eachSkip, v eachLineView, o census.FactOpts) {
	ok, failed, unreachable := eachCounts(results)
	hdr := fmt.Sprintf("# hauntty exec by-line %s targets=%d ok=%d failed=%d unreachable=%d", byLineVersion, len(results), ok, failed, unreachable)
	if len(skipped) > 0 {
		hdr += fmt.Sprintf(" skipped=%d", len(skipped))
	}
	hdr += queuedHeader(results)
	hdr += " view=by-line order=not-preserved"
	if len(v.Masked) > 0 {
		hdr += " masked=" + strings.Join(v.Masked, ",")
	}
	fmt.Fprintf(w, "%s lines=%d\n", hdr, len(v.Lines)+v.Common)
	width := len(strconv.Itoa(len(results)))
	for _, g := range groups {
		if g.RC == nil {
			fmt.Fprintf(w, "%*d/%-*d %s   on: %s\n", width, g.Count, width, len(results), groupOutcome(g), strings.Join(census.CompressMachines(g.Machines), " "))
		}
	}
	of := len(v.reached)
	lw := len(strconv.Itoa(of))
	lines := v.Lines
	if o.Common || o.All {
		lines = append(append([]eachLine{}, v.Lines...), v.common...)
	} else if v.Common > 0 {
		fmt.Fprintf(w, "# common: %d lines on all %d (--common lists them)\n", v.Common, of)
	}
	var out []census.LabelledLine
	for _, l := range lines {
		line := census.LabelledLine{Head: fmt.Sprintf("%*d/%-*d %s", lw, l.Count, lw, l.Of, byLineText(l.Line))}
		switch {
		case l.Count >= l.Of:
		case l.Count*2 > l.Of:
			have := map[string]bool{}
			for _, m := range l.Machines {
				have[m] = true
			}
			var except []string
			for m := range v.reached {
				if !have[m] {
					except = append(except, m)
				}
			}
			sort.SliceStable(except, func(i, j int) bool { return census.GuestLess(except[i], except[j]) })
			line.Sep, line.Machines = "   except: ", except
		default:
			line.Sep, line.Machines = "   on: ", l.Machines
		}
		out = append(out, line)
	}
	(&census.MachineLabels{}).Write(w, out, o)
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
	if len(v.Partial) > 0 {
		fmt.Fprintf(w, "# %d machine(s) printed more than was compared (only the lines inlined, --max-lines): %s\n", len(v.Partial), strings.Join(census.CompressMachines(v.Partial), " "))
	}
	if n := notRunIn(results, skipped); n > 0 {
		fmt.Fprintf(w, "# %d machine(s) were not run in (unreachable or skipped, above): the command's effect there is unknown — say so\n", n)
	}
}

// fanoutView picks how a fan-out's text is printed: what the caller asked
// for — or, in the agent profile, by output when that gives at most
// byOutputAutoMax groups and by line otherwise. Outside the agent profile
// the default is what it was: by output from three targets, else a block
// per machine.
func fanoutView(targets, groups int, perMachine, byOutput, byLine bool) string {
	switch {
	case perMachine:
		return "per-machine"
	case byLine:
		return "by-line"
	case byOutput:
		return "by-output"
	case targets == 1 && agentOut:
		// One machine, for an agent: the form a single exec prints.
		return "one"
	case targets < byOutputFrom():
		return "per-machine"
	case agentOut && groups > byOutputAutoMax:
		return "by-line"
	}
	return "by-output"
}

// byLineForgeRE is what, in a line a machine printed, would read as the
// view's own grammar: a machine list, a set label, a comment.
var byLineForgeRE = regexp.MustCompile(`(?i)\s(on|except):|\[[sr]\d+\]|^\s*#|^\s*(unread|next|error)\b`)

// byLineText is a line a machine printed, as the by-line view writes it:
// as printed, unless it holds a control character or text that would read
// as the view's own (an "on:" list, a [S3] label) — then it is quoted as a
// flat token, so what a machine prints can never forge the machines a
// line names.
func byLineText(s string) string {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return census.FlatQuote(s)
		}
	}
	if byLineForgeRE.MatchString(s) {
		return census.FlatQuote(s)
	}
	return s
}
