package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/spf13/cobra"
)

// Hydration in the output direction (ADR-0010).
//
// Machine names are where the tokens are, and the most expensive place they
// appear is the text an agent WRITES: a report on a fleet is mostly machine
// lists copied from tool output. So an answer has a NAME — a handle, `a3` —
// recorded with the answer as it was printed (handles.go), and `hauntty
// fill` copies a text file replacing each `{{a3}}` with what it names. The
// agent writes a reference; the tool writes the names, all of them, the
// same every time.

// fillRefRE is one reference of a template: {{a3}}, {{a3.2}}, {{a3.u}},
// {{a3.count}}, {{a3.2.line}}, {{ask: <query>}}, {{ask.count: <query>}}.
var fillRefRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// fillNames are the forms a machine list is written in.
var fillNames = []string{"short", "full", "folded"}

// writeNames writes a machine list for a report: comma-separated; `short`
// drops the host part when every machine shares it, `full` never does,
// `folded` is the form the tool prints (space-separated).
func writeNames(machines []string, form string) string {
	switch form {
	case "folded":
		return strings.Join(census.CompressMachines(machines), " ")
	case "short":
		host := ""
		for i, m := range machines {
			h, _, ok := strings.Cut(m, "/")
			if !ok || i > 0 && h != host {
				return strings.Join(machines, ", ")
			}
			host = h
		}
		short := make([]string, len(machines))
		for i, m := range machines {
			short[i] = m[len(host)+1:]
		}
		return strings.Join(short, ", ")
	}
	return strings.Join(machines, ", ")
}

// filler resolves the references of a template: a handle of the caller's
// from the record it names, {{ask: …}} through ask (the census being
// filled from, cut to the targets of the call).
type filler struct {
	names string
	ask   func(query string) (census.AskAnswer, error) // nil: no census to answer {{ask: …}} from
	noAsk string                                       // why there is none
}

// lineOf is what a reference names before it is written out: the answer
// line (the answer as a whole, or its k-th line) or a proof, and the form
// asked for (the rest of the reference after the handle).
func (f *filler) lineOf(ref string) (line census.AskLine, a census.AskAnswer, change *changeRecord, form string, err error) {
	var parts []string
	if head, query, ok := strings.Cut(ref, ":"); ok && (head == "ask" || strings.HasPrefix(head, "ask.")) {
		if f.ask == nil {
			err = fmt.Errorf("{{%s}}: %s", ref, f.noAsk)
			return
		}
		if a, err = f.ask(strings.TrimSpace(query)); err != nil {
			err = fmt.Errorf("{{%s}}: %w", ref, err)
			return
		}
		parts = strings.Split(head, ".")[1:]
	} else {
		parts = strings.Split(ref, ".")
		name := parts[0]
		if !handleNameRE.MatchString(name) {
			err = fmt.Errorf("{{%s}}: not a reference — an answer of yours is {{a1}}, a proof {{c1}}, a question {{ask: <query>}} (a set label such as [S3] belongs to one output and is not kept)", ref)
			return
		}
		rec, herr := myHandle(name)
		switch {
		case herr != nil:
			err = herr
			return
		case rec.Change != nil:
			return line, a, rec.Change, strings.Join(parts[1:], "."), nil
		case rec.Answer == nil:
			err = fmt.Errorf("{{%s}}: the record of %s is empty", ref, name)
			return
		}
		a, parts = *rec.Answer, parts[1:]
		if a.Error != "" {
			err = fmt.Errorf("{{%s}}: %s was not answered (%s)", ref, name, a.Error)
			return
		}
	}
	line = census.AskLine{Fact: a.Query, Of: a.Read}
	switch {
	case a.Total != nil:
		line = *a.Total
	case len(a.Answers) == 1:
		line = a.Answers[0]
	default:
		line.Machines = answerMachines(a)
		line.Count = len(line.Machines)
		if len(a.Answers) > 0 {
			line.Of = a.Answers[0].Of
		}
	}
	if len(parts) > 0 {
		if k, kerr := strconv.Atoi(parts[0]); kerr == nil {
			if k < 1 || k > len(a.Answers) {
				err = fmt.Errorf("{{%s}}: the answer has %d line(s), there is no line %d", ref, len(a.Answers), k)
				return
			}
			line, parts = a.Answers[k-1], parts[1:]
		}
	}
	return line, a, nil, strings.Join(parts, "."), nil
}

// unreadTagRE is the handle in front of an unread line ([a1.u]).
var unreadTagRE = regexp.MustCompile(`^\[(a\d+\.u|u\d+)\] `)

// handleNameRE is a handle's name: an answer (a…) or a proof (c…).
var handleNameRE = regexp.MustCompile(`^[ac]\d+$`)

// resolve turns the inside of one {{…}} into its text.
func (f *filler) resolve(ref string) (string, error) {
	line, a, change, form, err := f.lineOf(ref)
	if err != nil {
		return "", err
	}
	if change != nil {
		return changeForm(ref, *change, form, f.names)
	}
	unread := answerUnread(a)
	switch form {
	case "":
		return writeNames(line.Machines, f.names), nil
	case "count":
		return strconv.Itoa(line.Count), nil
	case "of":
		return strconv.Itoa(line.Of), nil
	case "line":
		return fmt.Sprintf("%d/%d %s%s", line.Count, line.Of, line.Fact, census.AskListed(line, census.FactOpts{})), nil
	case "u":
		return writeNames(unread, f.names), nil
	case "u.count":
		return strconv.Itoa(len(unread)), nil
	case "md":
		return mdAnswer(a, line, f.names), nil
	}
	return "", fmt.Errorf("{{%s}}: %q is not a form — a reference is {{a1}} (the machines), {{a1.count}}, {{a1.of}}, {{a1.line}}, {{a1.u}} (the machines not read, for any reason), {{a1.md}} (a ready Markdown block), {{a1.2}} (its 2nd line), or {{ask: <query>}}", ref, form)
}

// fillTemplate replaces every reference of a template. It fails closed: one
// reference that cannot be resolved fails the whole fill, with its line
// number, and nothing is returned — never a half-filled report.
func fillTemplate(text string, f *filler) (out string, refs int, err error) {
	var problems []string
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = fillRefRE.ReplaceAllStringFunc(l, func(m string) string {
			refs++
			v, rerr := f.resolve(strings.TrimSpace(fillRefRE.FindStringSubmatch(m)[1]))
			if rerr != nil {
				problems = append(problems, fmt.Sprintf("line %d: %s", i+1, strings.Join(strings.Fields(rerr.Error()), " ")))
				return m
			}
			return v
		})
	}
	if len(problems) > 0 {
		return "", refs, &codedError{Code: "fill_failed", Msg: fmt.Sprintf("%d of %d references cannot be filled, so nothing was written:\n  %s", len(problems), refs, strings.Join(problems, "\n  ")),
			Hint: "fix those lines and run it again (hauntty fill --check validates without writing)"}
	}
	return strings.Join(lines, "\n"), refs, nil
}

// mdFoldAbove: a Markdown block lists more machines than this folded, as
// the tool prints them; up to it, by name (--names).
const mdFoldAbove = 12

// mdMachines is a machine list as a Markdown paragraph: the count, the
// machines, and the not-checked line when there are machines that were not
// read — ready to paste.
func mdMachines(machines []string, count, of int, unread []string, names string) string {
	var b strings.Builder
	list := strings.Join(strings.Fields(writeNames(machines, names)), " ")
	if len(machines) > mdFoldAbove {
		list = strings.Join(census.CompressMachines(machines), " ")
	}
	switch {
	case of > 0:
		fmt.Fprintf(&b, "**%d of %d**", count, of)
	default:
		fmt.Fprintf(&b, "**%d**", count)
	}
	if len(machines) > 0 {
		fmt.Fprintf(&b, ": %s", fillCode(list))
	}
	if len(unread) > 0 {
		u := strings.Join(strings.Fields(writeNames(unread, names)), " ")
		if len(unread) > mdFoldAbove {
			u = strings.Join(census.CompressMachines(unread), " ")
		}
		fmt.Fprintf(&b, "\n\nNot checked (not read, so not known to be clean): **%d**: %s", len(unread), fillCode(u))
	}
	return b.String()
}

// mdAnswer is an answer as Markdown: the machines of the line asked for, or
// — for an answer with several lines (a `by` query, a split fact) — a table,
// one row per line. The not-checked line follows whenever machines were not
// read.
func mdAnswer(a census.AskAnswer, line census.AskLine, names string) string {
	unread := answerUnread(a)
	whole := line.Fact == a.Query || a.Total != nil && line.Fact == a.Total.Fact
	if len(a.Answers) < 2 || !whole {
		return mdMachines(line.Machines, line.Count, line.Of, unread, names)
	}
	var b strings.Builder
	b.WriteString("| fact | machines | of | which |\n|---|---:|---:|---|\n")
	for _, l := range a.Answers {
		list := writeNames(l.Machines, names)
		if len(l.Machines) > mdFoldAbove {
			list = strings.Join(census.CompressMachines(l.Machines), " ")
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %s |\n", fillCell(l.Fact), l.Count, l.Of, fillCell(list))
	}
	if len(unread) > 0 {
		u := writeNames(unread, names)
		if len(unread) > mdFoldAbove {
			u = strings.Join(census.CompressMachines(unread), " ")
		}
		fmt.Fprintf(&b, "\nNot checked (not read, so not known to be clean): **%d**: %s", len(unread), fillCode(u))
	}
	return strings.TrimRight(b.String(), "\n")
}

// fillCode is text as Markdown inline code, with a fence that its own
// backquotes cannot close.
func fillCode(s string) string {
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

// fillCell is text in a Markdown table cell: inline code, its pipes escaped,
// on one line.
func fillCell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return fillCode(strings.ReplaceAll(s, "|", `\|`))
}

// writeReport writes a filled report atomically: a temporary file beside
// it, then a rename — so a failed write never leaves half a report, and a
// symlink at the destination is replaced, not followed.
func writeReport(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = osguard.Remove(tmp.Name()) }() // after the rename there is nothing left to remove
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return osguard.Rename(tmp.Name(), path)
}

// changeForm writes a form of a proof ([c1]) or a changed result ([d1]).
func changeForm(ref string, rec changeRecord, form, names string) (string, error) {
	list := func(ms []string) string { return writeNames(ms, names) }
	if ms, ok := rec.list(form); ok {
		return list(ms), nil
	}
	switch form {
	case "count":
		return strconv.Itoa(len(rec.Changed)), nil
	case "proof":
		return strings.Join(rec.Proof, "\n"), nil
	case "md":
		return mdMachines(rec.Changed, len(rec.Changed), 0, append(append([]string{}, rec.Unread...), rec.Failed...), names), nil
	}
	return "", fmt.Errorf("{{%s}}: %q is not a form of a change — {{c1}} (the machines changed), {{c1.count}}, {{c1.proof}}, {{c1.failed}}, {{c1.unchanged}}, {{c1.u}} (not read), {{c1.md}}", ref, form)
}

// fillOptions are the flags of `hauntty fill`.
type fillOptions struct {
	from  string
	out   string
	check bool
	form  string
}

// newFillCmd is `hauntty fill`, its flags bound to o.
func newFillCmd(o *fillOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fill [<targets>] <template> [-o <out>]",
		Short: "Write a report by reference: copy a text file, replacing {{a3}} with the machines that answer names — with targets, collect what its {{ask: …}} need first",
		Long: `Copy a text file, replacing each reference with what it names — so that a
report on a fleet is written by reference, and the names, all of them, are
written by the tool.

  {{a1}}              the machines of your answer [a1]
  {{a1.count}}        how many      {{a1.of}}   out of how many read
  {{a1.line}}         the answer line as printed
  {{a1.u}}            the machines not read, for any reason (never part of the answer)
  {{a1.2}}            the 2nd line of an answer that has several ({{a1.2.count}}, …)
  {{a1.md}}           a ready Markdown block: the count, the machines, the not-checked line
  {{ask: <query>}}    evaluated right here ({{ask.count: <query>}}, {{ask.u: <query>}}, {{ask.md: <query>}})
  {{c1}}, {{c1.proof}}, {{c1.failed}}, {{c1.unchanged}}, {{c1.u}}, {{c1.md}}   a proof of run --change --verify

  hauntty fill 'hv1/*' hv2 report.tpl -o report.md   collect what its {{ask: …}} need on these targets, then fill
  hauntty fill report.tpl -o report.md               {{ask: …}} from your newest saved census (--from <file>: that one)
  hauntty fill --check report.tpl                    validate, write nothing

Handles are yours: {{a1}} resolves only for the caller whose output printed
[a1], and names exactly what that output printed. With targets, every
{{ask: <query>}} is answered about the targets only; the collection's header
and its unread lines are printed once (on stderr when the report goes to
stdout).

--names short (default: the host part dropped when every machine shares it),
full, or folded (as the tool prints them). A reference that cannot be
resolved fails the whole fill, with its line number, and nothing is written.
Your handles: hauntty inventory --handles.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !slices.Contains(fillNames, o.form) {
				return &codedError{Code: "usage", Msg: fmt.Sprintf("--names %q: one of %s", o.form, strings.Join(fillNames, ", "))}
			}
			template := args[len(args)-1]
			fillTemplatePath = template
			text, err := os.ReadFile(template)
			if err != nil {
				return err
			}
			f := &filler{names: o.form}
			if len(args) > 1 {
				if o.from != "" {
					return &codedError{Code: "usage", Msg: "fill with targets collects what the template needs; --from reads a saved census instead: one or the other"}
				}
				if err := fillCollect(o, f, args[:len(args)-1], string(text)); err != nil {
					return err
				}
			} else {
				fillFromCensus(o, f)
			}
			out, refs, err := fillTemplate(string(text), f)
			if err != nil {
				return err
			}
			switch {
			case o.check:
				fmt.Printf("checked %d references: all resolve (nothing written)\n", refs)
			case o.out == "" || o.out == "-":
				fmt.Print(out)
				fmt.Fprintf(os.Stderr, "filled %d references, %d bytes → stdout\n", refs, len(out))
			default:
				if err := writeReport(o.out, []byte(out)); err != nil {
					return err
				}
				fmt.Printf("filled %d references, %d bytes → %s\n", refs, len(out), o.out)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&o.from, "from", "", "The saved census {{ask: …}} is answered from: a file, or \"last\" (default: your newest saved census)")
	cmd.Flags().StringVarP(&o.out, "out", "o", "", "Write the filled text to this file (default: stdout)")
	cmd.Flags().BoolVar(&o.check, "check", false, "Validate every reference and write nothing")
	cmd.Flags().StringVar(&o.form, "names", "short", "How machine lists are written: short (host part dropped when all share it), full, folded")
	return cmd
}

var fillCmd = newFillCmd(&fillOptions{})

func init() {
	rootCmd.AddCommand(fillCmd)
}

// fillTemplatePath is the template of this fill (what a remedy repeats).
// Per-invocation state, like the output state in agentout.go.
var fillTemplatePath string

// fillFromCensus answers {{ask: …}} from a saved census: --from FILE, else
// the newest one the caller saved.
func fillFromCensus(o *fillOptions, f *filler) {
	file := o.from
	if file == "" || file == "last" {
		l, err := findLastCensus()
		switch {
		case err != nil:
			f.noAsk = "no census is saved to answer it from — fill with targets collects it: hauntty fill <targets> <template>"
			return
		case o.from == "" && l.Caller != autoPrefix():
			f.noAsk = "the newest saved census was not taken by you — fill with targets collects one: hauntty fill <targets> <template>"
			return
		}
		file = l.JSON
	}
	if ref, at, stale := censusStale(file); stale {
		f.noAsk = fmt.Sprintf("your saved census was taken before a command that may change something ran through %s (at %s), so it no longer says what is there — fill with targets collects it again: hauntty fill <targets> <template> -o <report>", ref, at)
		return
	}
	doc, err := loadCensusDoc(file)
	if err != nil {
		f.noAsk = "the census cannot be read: " + err.Error()
		return
	}
	asked := false
	f.ask = func(query string) (census.AskAnswer, error) {
		if !asked {
			// Where the answers come from, once: a saved census, and how old.
			asked = true
			age := "unknown"
			if t, err := time.Parse(time.RFC3339, doc.Taken()); err == nil {
				age = ageText(time.Since(t))
			}
			fmt.Fprintf(os.Stderr, "# fill: {{ask: …}} from your saved census source=saved taken=%s age=%s\n", firstNonEmpty(doc.Taken(), "-"), age)
		}
		q, err := census.ParseAsk(query)
		if err != nil {
			return census.AskAnswer{}, err
		}
		if err := census.AskFacetError(q, census.FacetsOfReach(doc.Reach), false); err != nil {
			return census.AskAnswer{}, err
		}
		res, err := census.RunAsks([]*census.AskQuery{q}, headed(doc), file, "")
		if err != nil {
			return census.AskAnswer{}, err
		}
		if a := res.Asks[0]; a.Error != "" {
			return a, &census.AskError{Query: query, Problem: a.Error, Try: a.Try}
		}
		return res.Asks[0], nil
	}
}

// templateQueries are the queries a template's {{ask: …}} references hold.
func templateQueries(text string) []string {
	var qs []string
	for _, m := range fillRefRE.FindAllStringSubmatch(text, -1) {
		ref := strings.TrimSpace(m[1])
		if head, q, ok := strings.Cut(ref, ":"); ok && (head == "ask" || strings.HasPrefix(head, "ask.")) {
			if q = strings.TrimSpace(q); q != "" && !slices.Contains(qs, q) {
				qs = append(qs, q)
			}
		}
	}
	return qs
}

// fillCollect is fill's front door: the template's questions, collected on
// the list of the targets (or answered from the caller's saved census of the
// same targets). The collection's header and its unread lines are printed,
// once — on stderr when the report itself goes to stdout.
func fillCollect(o *fillOptions, f *filler, targets []string, text string) error {
	queries := templateQueries(text)
	if len(queries) == 0 {
		return &codedError{Code: "usage", Msg: "fill with targets collects what the template's {{ask: <query>}} references need, and this template has none",
			Hint: "write the questions into the template ({{ask: port tcp/22}}), or fill without targets"}
	}
	qs, err := census.ParseAsks(queries)
	if err != nil {
		return askExit(err, false)
	}
	frontRetry = func(ts []string) string {
		l := "hauntty fill " + quoteAll(ts) + " " + shellQuote(fillTemplatePath)
		if o.out != "" {
			l += " -o " + shellQuote(o.out)
		}
		return l
	}
	// The front door, with none of its flags: fill takes no --once, --idle,
	// --hosts-file or --max-age.
	fo := &frontOptions{}
	ft, err := fo.frontBegin(targets, fanMaxAgeDefault)
	if err != nil {
		return err
	}
	defer func() { frontSource, frontCollected, frontFrom = "", "", "" }()
	var doc census.Doc
	var rs *resolved
	var saved string
	if r, d, ok := savedFor(ft, qs, frontMaxAgeDefault, time.Now()); ok {
		doc, rs, saved = d, resolvedOf(ft, r), strings.TrimSuffix(r.JSON, ".json")+".flat"
		frontSource = "saved"
		if r.Key != ft.key() {
			frontFrom = r.Key // a census of more than these targets: the header says which
		}
	} else {
		if rs, err = fo.frontResolve(ft); err != nil {
			return err
		}
		frontSource = "collected"
		if doc, saved, err = fo.frontCollect(rs, queries, collectModeOf(baselineOf(ft.key()) == nil), census.Facets{}); err != nil {
			return err
		}
	}
	res, err := frontAnswers(doc, rs, rs.paths(), qs, saved, "")
	if err != nil {
		return err
	}
	var buf strings.Builder
	census.WriteAsks(&buf, res, census.FactOpts{Compact: agentOut})
	w := io.Writer(os.Stdout)
	if o.out == "" || o.out == "-" {
		w = os.Stderr
	}
	var said []string
	for i, l := range strings.Split(buf.String(), "\n") {
		// Once each: every answer of one call names the same machines not
		// read; a part not read on some machines is its own line.
		if i == 0 {
			fmt.Fprintln(w, l)
			continue
		}
		trimmed := strings.TrimSpace(unreadTagRE.ReplaceAllString(l, ""))
		if strings.HasPrefix(trimmed, "unread") && !slices.Contains(said, trimmed) {
			said = append(said, trimmed)
			fmt.Fprintln(w, trimmed)
		}
	}
	answers := map[string]census.AskAnswer{}
	for i, q := range queries {
		answers[q] = res.Asks[i]
	}
	f.ask = func(query string) (census.AskAnswer, error) {
		if a, ok := answers[query]; ok {
			if a.Error != "" {
				return a, &census.AskError{Query: query, Problem: a.Error, Try: a.Try}
			}
			return a, nil
		}
		q, err := census.ParseAsk(query)
		if err != nil {
			return census.AskAnswer{}, err
		}
		r, err := frontAnswers(doc, rs, rs.paths(), []*census.AskQuery{q}, saved, "")
		if err != nil {
			return census.AskAnswer{}, err
		}
		return r.Asks[0], nil
	}
	return nil
}
