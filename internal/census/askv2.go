package census

import (
	"bufio"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The agent profile's answer text, ask v2 (ADR-0010). The same answers as
// v1 (--json, --flat and the saved census do not change), written so that
// every machine is named once where it can be, and a reader recovers every
// machine of every line from the text alone:
//
//	# hauntty census ask v2 …
//	[u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041
//	# [a1] ctr state!=running   18 of 56 read [u1]
//	[a1.1] 1 worker-2 image=registry.test/worker:1.0.3 state=exited   on: hv2/vm-060
//	[a1.2] 17 migrate image=registry.test/migrate:3 state=exited   on: hv1/vm-{003,012,016,018,020,024,028,030} hv2/vm-{032,036,…}
//
// The rules, each one held by reading every machine back from the text alone
// (TestAskV2TextIsTheAnswer) before it was written here:
//   - the machines that were not read, once per call, grouped by reason,
//     and referenced from each question line ([u1]);
//   - no total line repeating the lines' machines: the question line says
//     how many machines match;
//   - machine lists fold runs of numbers into ranges (vm-{0001-0100,0105})
//     and names that end in no number by their first word (web-{a,b});
//   - a line states the kind's identity fields and the fields the question
//     names (askLeanKeys), never its kind word, /of or facts=; a `by K`
//     question writes K=<value>, or K=<v1>,<v2> for the machines that have
//     exactly those values when that is shorter;
//   - blind spots are grouped by cause (the reason up to " — "), and a
//     machine not read at all is on the [u] line only;
//   - `unread (<part>)` only when the question reads that part (AskAreas);
//   - the rarest lines first, no line cap: over the output budget the
//     lines with the most machines lose their lists first, each saying so.
//
// The full v1 line stays reachable: --all prints v1, --json every field.

// askVersionV2 is the version of the agent profile's answer text.
const askVersionV2 = "v2"

// askLeanKeys are, per kind, the keys an ask v2 line states besides the
// ones its question names: what the thing IS. Positional tokens among them
// are written bare, in the kind's order; the rest key=value. A kind that is
// not here states the whole fact (its kind word left out); a kind whose
// facts are per field (machine, count, health) states the fields asked.
var askLeanKeys = map[string][]string{
	"ctr":  {"name", "image"},
	"port": {"port", "process", "user", "bind"},
	"unit": {"unit", "state"},
	"pkg":  {"name", "version", "status", "ctr"},
	"kerr": {"message"},
	"svc":  {"service", "type"},
	"vm":   {"state"},
}

// askAnswerBudgetReserve is what the writer leaves of the output budget for
// what follows the answers: the header's lines= and bytes=, a cut line and
// the next step.
const askAnswerBudgetReserve = 512

// askedKeys are the keys q names, in the order written: its conditions'
// keys (a positional by its name) and its by key.
func (q *AskQuery) askedKeys() []string {
	var out []string
	add := func(k askKey) {
		name := k.Field
		if k.Pos >= 0 && k.Pos < len(q.spec.Pos) {
			name = q.spec.Pos[k.Pos].Name
		}
		if name != "" && !k.Reason && !contains(out, name) {
			out = append(out, name)
		}
	}
	for _, c := range q.conds {
		add(c.Key)
	}
	if q.by != nil {
		add(*q.by)
	}
	return out
}

// leanFact is what a matching line states in ask v2: its identity and what
// the question names (askLeanKeys); for blind, the area and the reason up to
// " — ", so that blind spots of one cause are one line.
func (q *AskQuery) leanFact(e FlatEntry) string {
	spec := q.spec
	if spec.Rest != "" {
		head, _, _ := strings.Cut(FlatNote(e.Note), " — ")
		area := ""
		if len(e.ID) > 0 {
			area = e.ID[0]
		}
		return strings.TrimSpace(area + " " + head)
	}
	if spec.Facts == factsPerField {
		f := q.askFact(e)
		if q.Kind == "vm" && e.Field("state") != "" && !contains(q.askedKeys(), "state") {
			f.fields = spec.orderFields(append(f.fields, FlatField{"state", e.Field("state")}))
		}
		return strings.TrimPrefix(strings.TrimPrefix(f.String(), q.Kind), " ")
	}
	lean, ok := askLeanKeys[q.Kind]
	if !ok {
		if fs := factsOfOpts(e, false); len(fs) == 1 {
			// The whole fact — and a key asked that the by-fact view drops
			// (an address) all the same.
			text := strings.TrimPrefix(strings.TrimPrefix(fs[0].String(), q.Kind), " ")
			for _, k := range q.askedKeys() {
				if !strings.Contains(" "+text, " "+k+"=") {
					text += q.askedField(e, k)
				}
			}
			return strings.TrimSpace(text)
		}
	}
	keys := append([]string{}, lean...)
	for _, k := range q.askedKeys() {
		if !contains(keys, k) {
			keys = append(keys, k)
		}
	}
	var toks []string
	bare := map[string]bool{}
	for i, p := range spec.Pos {
		if contains(lean, p.Name) && i < len(e.ID) && e.ID[i] != "" {
			toks = append(toks, FlatQuote(e.ID[i]))
		}
		bare[p.Name] = contains(lean, p.Name)
	}
	for _, k := range keys {
		if bare[k] {
			continue
		}
		if f := q.askedField(e, k); f != "" {
			toks = append(toks, f[1:])
		}
	}
	return strings.Join(toks, " ")
}

// askedField is " <key>=<value>" of a key on a line ("" when the line has
// no value for it): read from the line itself, so a field the by-fact view
// leaves out (an address) is written when the question names it.
func (q *AskQuery) askedField(e FlatEntry, k string) string {
	key, ok := resolveAskKey(q.spec, k)
	if !ok {
		return ""
	}
	if v := key.Value(e); v != "" {
		return " " + k + "=" + FlatQuote(v)
	}
	return ""
}

// byExtra is what a by line states besides its value: every other key the
// question names, with this line's value — a condition's field is on every
// line of the answer, grouped or not.
func (q *AskQuery) byExtra(e FlatEntry) string {
	var b strings.Builder
	for _, k := range q.askedKeys() {
		if k != q.by.Name && !(q.by.Pos >= 0 && q.by.Pos < len(q.spec.Pos) && k == q.spec.Pos[q.by.Pos].Name) && k != q.by.Field {
			b.WriteString(q.askedField(e, k))
		}
	}
	return b.String()
}

// printedLines are the answer lines ask v2 writes, rarest first: the
// matching lines grouped by their lean fact (leanFact), or by the value of
// the by key. sets is the other way to write a by question on which some
// machine has several values: by the set of values each machine has, every
// machine on one line (nil when there is no such machine); v2Lines picks
// one of the two. skip are machines no line names (blind: the ones not read
// at all, which the [u] line names).
func (q *AskQuery) printedLines(matched []FlatEntry, of int, skip map[string]bool) (lines, sets []AskLine) {
	group := func(key func(FlatEntry) string) []AskLine {
		ms := map[string]map[string]bool{}
		for _, e := range matched {
			m := AskMachine(e)
			if skip[m] {
				continue
			}
			k := key(e)
			if ms[k] == nil {
				ms[k] = map[string]bool{}
			}
			ms[k][m] = true
		}
		out := make([]AskLine, 0, len(ms))
		for k, set := range ms {
			out = append(out, AskLine{Fact: k, Count: len(set), Of: of, Machines: sortedKeys(set)})
		}
		return out
	}
	switch {
	case q.by == nil:
		lines = group(q.leanFact)
	case q.Kind == "pkg":
		// A package inside a container is never one line with the
		// machine's own: the value, and ctr= when the facts are in one.
		ctrs := map[string]map[string]bool{}
		for _, e := range matched {
			v := FlatQuote(q.by.Value(e))
			if c := e.Field("ctr"); c != "" {
				if ctrs[v] == nil {
					ctrs[v] = map[string]bool{}
				}
				ctrs[v][c] = true
			}
		}
		lines = group(func(e FlatEntry) string {
			v := FlatQuote(q.by.Value(e))
			s := q.by.Name + "=" + v + q.byExtra(e)
			if e.Field("ctr") != "" {
				if cs := ctrs[v]; len(cs) == 1 {
					s += " ctr=" + FlatQuote(e.Field("ctr"))
				} else {
					s += fmt.Sprintf(" ctr=*(%d)", len(cs))
				}
			}
			return s
		})
	default:
		lines = group(func(e FlatEntry) string { return q.by.Name + "=" + FlatQuote(q.by.Value(e)) + q.byExtra(e) })
		if alt, ok := q.valueSetLines(matched, of, skip); ok && len(matched) > 0 && q.byExtra(matched[0]) == "" && len(q.askedKeys()) <= 1 {
			sets = alt
			sortAskLinesRarest(sets)
		}
	}
	for i := range lines {
		if lines[i].Fact == "" {
			lines[i].Fact = q.echo() // nothing asked of a per-field kind (machine): the question is the fact
		}
	}
	sortAskLinesRarest(lines)
	return lines, sets
}

// valueSetLines groups the machines of a by question by the set of values
// each one has (state=exited,running): every machine on one line. ok is
// false when no machine has two values, or a value holds a comma.
func (q *AskQuery) valueSetLines(matched []FlatEntry, of int, skip map[string]bool) ([]AskLine, bool) {
	vals := map[string]map[string]bool{}
	multi := false
	for _, e := range matched {
		m := AskMachine(e)
		if skip[m] {
			continue
		}
		v := q.by.Value(e)
		if strings.Contains(v, ",") {
			return nil, false
		}
		if vals[m] == nil {
			vals[m] = map[string]bool{}
		}
		vals[m][v] = true
		multi = multi || len(vals[m]) > 1
	}
	if !multi {
		return nil, false
	}
	bySet := map[string]map[string]bool{}
	for m, vs := range vals {
		list := sortedKeys(vs)
		sort.SliceStable(list, func(i, j int) bool { return naturalCompare(list[i], list[j]) < 0 })
		k := q.by.Name + "=" + FlatQuote(strings.Join(list, ","))
		if bySet[k] == nil {
			bySet[k] = map[string]bool{}
		}
		bySet[k][m] = true
	}
	out := make([]AskLine, 0, len(bySet))
	for k, set := range bySet {
		out = append(out, AskLine{Fact: k, Count: len(set), Of: of, Machines: sortedKeys(set)})
	}
	return out, true
}

// sortAskLinesRarest orders answer lines rarest first: the fewest machines,
// then by fact.
func sortAskLinesRarest(lines []AskLine) {
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].Count != lines[j].Count {
			return lines[i].Count < lines[j].Count
		}
		return lines[i].Fact < lines[j].Fact
	})
}

// PrintedAnswer is the answer as ask v2 prints it with o: its lines are the
// printed ones, in their order, so that {{a1.2}} names the second line the
// caller read. A handle records it when the text is v2 (cli/handles.go).
func PrintedAnswer(a AskAnswer, o FactOpts) AskAnswer {
	out := a
	out.Answers = v2Lines(a, o)
	return out
}

// v2Lines are the lines ask v2 prints for a: the ones evalAsk grouped, or —
// for an answer made elsewhere — its lines without the kind word, rarest
// first. Of the two ways to write a by question (printedLines), the one
// that leaves fewer lines without their machines within the output budget,
// then the shorter.
func v2Lines(a AskAnswer, o FactOpts) []AskLine {
	if a.printed != nil {
		lines := a.printed
		if a.sets != nil {
			type cost struct{ cut, size int }
			costOf := func(ls []AskLine) cost {
				v := v2AnswerOf(a, ls, 0, "", o)
				fitV2([]*v2Answer{v}, askBudgetLeft(o.Budget, 0))
				c := cost{size: v.size()}
				for _, x := range v.counts {
					if x {
						c.cut++
					}
				}
				return c
			}
			p, s := costOf(lines), costOf(a.sets)
			if s.cut < p.cut || s.cut == p.cut && s.size < p.size {
				lines = a.sets
			}
		}
		return append([]AskLine{}, lines...)
	}
	out := append([]AskLine{}, a.Answers...)
	for i := range out {
		if out[i].Fact != a.Query {
			if _, rest, ok := strings.Cut(out[i].Fact, " "); ok {
				out[i].Fact = rest
			}
		}
	}
	sortAskLinesRarest(out)
	return out
}

func (o FactOpts) answerNames(paths []string) string {
	if o.FullNames {
		return machineList(paths, o)
	}
	return AnswerNames(paths)
}

// ------------------------------------------------------------- unread

// askUnreadWhy says, per machine of the census that was not read, why — in
// the census's own words, from the domain's line on its hypervisor
// (agent=absent, agent=no-exec, state=…) — or nothing when the census does
// not say.
func askUnreadWhy(es []FlatEntry) map[string]string {
	out := map[string]string{}
	for _, e := range es {
		if e.Kind != "vm" || len(e.ID) == 0 {
			continue
		}
		p := e.Path + "/" + e.ID[0]
		switch st, ag := e.Field("state"), e.Field("agent"); {
		case st != "" && st != "running":
			out[p] = "state=" + FlatQuote(st)
		case ag == "absent" || ag == "no-exec":
			out[p] = "agent=" + ag
		}
	}
	return out
}

// askReasonToken writes a reason on the [u] line: bare when it cannot be
// misread there, else quoted.
func askReasonToken(s string) string {
	s = FlatNote(s)
	if s == "" || strings.ContainsAny(s, ":;\"\\") || strings.HasPrefix(s, "#") {
		return strconv.Quote(s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return strconv.Quote(s)
		}
	}
	return s
}

// unreadBlockV2 is the [u] line of the answers that share an unread list:
// the machines not read, grouped by why, and the ones above the level. It is
// one line, so that a label names one set and "copy the [u1] line" is one
// line: the machines above the level close the line of the machines not read
// ("; and unread above …"), or are the line when no machine below was missed.
func unreadBlockV2(label string, a AskAnswer, why map[string]string, o FactOpts) string {
	var b strings.Builder
	above := ""
	if n := len(a.UnreadAbove); n > 0 {
		under := "them"
		if n == 1 {
			under = "it"
		}
		above = fmt.Sprintf("unread above %d, not read, so the machines under %s are unknown", n, under)
	}
	if len(a.Unread) > 0 {
		reason := map[string]string{}
		for _, n := range a.UnreadWhy {
			for _, m := range n.Machines {
				reason[m] = n.Area
			}
		}
		groups := map[string][]string{}
		var whys []string
		known := false
		for _, m := range a.Unread {
			r := reason[m]
			if r == "" {
				r = why[m]
			}
			known = known || r != ""
			if groups[r] == nil {
				whys = append(whys, r)
			}
			groups[r] = append(groups[r], m)
		}
		fmt.Fprintf(&b, "[%s] unread %d, not checked (say so)", label, len(a.Unread))
		if !known {
			fmt.Fprintf(&b, ": %s", o.answerNames(a.Unread))
		} else {
			sort.Strings(whys)
			var parts []string
			for _, r := range whys {
				parts = append(parts, askReasonToken(firstNonEmpty(r, "not read"))+": "+o.answerNames(groups[r]))
			}
			fmt.Fprintf(&b, " — %s", strings.Join(parts, "; "))
		}
		if above != "" {
			fmt.Fprintf(&b, "; and %s: %s", above, o.answerNames(a.UnreadAbove))
		}
		b.WriteString("\n")
	} else if above != "" {
		fmt.Fprintf(&b, "[%s] %s (say so): %s\n", label, above, o.answerNames(a.UnreadAbove))
	}
	return b.String()
}

// ------------------------------------------------------------- the text

// v2Answer is one answer as ask v2 writes it, before the budget is applied.
type v2Answer struct {
	head   string    // the question line
	lines  []AskLine // the answer lines, rarest first
	facts  []string  // each line's text up to its list
	lists  []string  // each line's folded list ("" = none)
	counts []bool    // the line is written count-only (the budget)
	tail   string    // unread parts, notes
}

func (v *v2Answer) size() int {
	n := len(v.head) + len(v.tail)
	for i := range v.lines {
		n += len(v.facts[i]) + 1
		if !v.counts[i] {
			n += len(v.lists[i])
		}
	}
	return n
}

// askNamesLeftOut ends a line whose machines the output budget left out.
const askNamesLeftOut = "   (names: --json)"

// AskHeaderForm is one form of the first line of an ask answer, as the
// census contract states it (§8.2). TestContractAskHeadersAreThePrintedOnes
// holds each form to the writer that prints it.
type AskHeaderForm struct {
	Verb, Profile, Form string
}

// AskHeaderForms are the headers of an ask answer, by verb and profile. The
// front door's carries counts (the file and the reach are in --json);
// inventory's carries the census header. In the agent profile the output
// states its own size at the end (lines=, bytes=; printSized in the cli).
var AskHeaderForms = []AskHeaderForm{
	{"`hauntty ask`", "agent", "# hauntty ask " + askVersionV2 + " taken=… machines=<n> read=<n> unread=<n> source=collected|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>"},
	{"`hauntty ask --all`", "agent", "# hauntty ask " + askVersion + " taken=… machines=<n> read=<n> unread=<n> source=collected|saved [age=…] [from=…] asks=<n> lines=<n> bytes=<n>"},
	{"`inventory … --ask`", "agent", "# hauntty census ask " + askVersionV2 + " taken=… machines=<n> complete=true|false saved=… reach=… […] asks=<n> lines=<n> bytes=<n>"},
	{"`inventory … --ask --all`", "agent", "# hauntty census ask " + askVersion + " taken=… machines=<n> complete=true|false saved=… reach=… […] asks=<n> lines=<n> bytes=<n>"},
	{"`hauntty ask`, `inventory … --ask`", "script, human", "# hauntty census ask " + askVersion + " taken=… machines=<n> complete=true|false saved=… reach=… […] asks=<n>"},
}

// askHeader is the first line of an ask answer in text, without its
// newline. version is askVersion or askVersionV2. front asks for the front
// door's form (counts only: the file and the reach are in --json); it is
// printed only when r.Front is set, otherwise the census form is.
func askHeader(r AskResult, version string, front bool) string {
	if front && r.Front != nil {
		f := r.Front
		hdr := fmt.Sprintf("# hauntty ask %s taken=%s machines=%d read=%d unread=%d source=%s", version, firstNonEmpty(r.Taken, "-"), f.Machines, f.Machines-f.Unread, f.Unread, firstNonEmpty(f.Source, "collected"))
		hdr += f.headerTail()
		return fmt.Sprintf("%s asks=%d", hdr, len(r.Asks))
	}
	fields := []FlatField{
		{"taken", firstNonEmpty(r.Taken, "-")},
		{"machines", strconv.Itoa(r.Machines)},
		{"complete", strconv.FormatBool(r.Complete)},
		{"saved", firstNonEmpty(r.Saved, "-")},
	}
	hdr := r.hdr
	hdr.Reach = ShortReach(r.Reach)
	fields = append(fields, hdr.extra()...)
	fields = append(fields, FlatField{"asks", strconv.Itoa(len(r.Asks))})
	return headerLine("hauntty", []string{"census", "ask", version}, fields)
}

// writeAsksV2 prints the answers in the ask v2 text (the agent profile).
func writeAsksV2(bw *bufio.Writer, r AskResult, o FactOpts) {
	fmt.Fprintln(bw, askHeader(r, askVersionV2, r.Front != nil))
	// The [u] blocks: one per distinct list of machines not read, printed
	// once, before the answers; each answer names its own.
	label := make([]string, len(r.Asks))
	byKey := map[string]string{}
	var blocks strings.Builder
	for i, a := range r.Asks {
		if a.Error != "" || len(a.Unread) == 0 && len(a.UnreadAbove) == 0 {
			continue
		}
		key := strings.Join(a.Unread, " ") + "\x00" + strings.Join(a.UnreadAbove, " ") + "\x00" + fmt.Sprint(a.UnreadWhy)
		if byKey[key] == "" {
			byKey[key] = fmt.Sprintf("u%d", len(byKey)+1)
			blocks.WriteString(unreadBlockV2(byKey[key], a, r.why, o))
		}
		label[i] = byKey[key]
	}
	_, _ = bw.WriteString(blocks.String())
	answers := make([]*v2Answer, len(r.Asks))
	for i, a := range r.Asks {
		if a.Error != "" {
			continue
		}
		answers[i] = v2AnswerOf(a, v2Lines(a, o), i, label[i], o)
	}
	if !fitV2(answers, askBudgetLeft(o.Budget, len(blocks.String()))) {
		fmt.Fprintln(bw, askBudgetTooSmall)
	}
	cut := false
	for i, a := range r.Asks {
		if a.Error != "" {
			fmt.Fprintln(bw, strings.TrimRight(fmt.Sprintf("# %s %s", askName(a, i), a.Query), " "))
			writeAskError(bw, a, o.Retry, r.Saved)
			continue
		}
		v := answers[i]
		_, _ = bw.WriteString(v.head)
		for k := range v.lines {
			_, _ = bw.WriteString(v.facts[k])
			switch {
			case v.counts[k]:
				_, _ = bw.WriteString(askNamesLeftOut)
				cut = true
			default:
				_, _ = bw.WriteString(v.lists[k])
			}
			_ = bw.WriteByte('\n')
		}
		_, _ = bw.WriteString(v.tail)
	}
	if cut {
		fmt.Fprintln(bw, "# note: a line that ends (names: --json) has more machines than fit in the output budget: --json lists them, {{a<k>.<n>}} writes them into a report (hauntty fill), or narrow the question")
	}
	var failed []string
	for i, a := range r.Asks {
		if a.Error != "" {
			failed = append(failed, strings.TrimSuffix(askName(a, i), ":"))
		}
	}
	if len(failed) > 0 && len(failed) < len(r.Asks) {
		fmt.Fprintf(bw, "# answered %d of %d questions; not answered: %s (exit status 2)\n", len(r.Asks)-len(failed), len(r.Asks), strings.Join(failed, " "))
	}
}

// v2AnswerOf lays out one answer: the question line, its lines, and what
// follows them.
func v2AnswerOf(a AskAnswer, lines []AskLine, i int, label string, o FactOpts) *v2Answer {
	v := &v2Answer{lines: lines}
	named := map[string]bool{}
	for _, l := range v.lines {
		for _, m := range l.Machines {
			named[m] = true
		}
	}
	of, unit := a.Read, "read"
	if a.Domains > 0 {
		of, unit = a.Domains, "domains"
	}
	if len(v.lines) > 0 {
		of = v.lines[0].Of // the machines whose part asked about was read
	}
	head := fmt.Sprintf("# %s %s", askName(a, i), a.Query)
	if a.ReadAs != "" {
		head += "   read_as=" + FlatQuote(a.ReadAs)
	}
	head += fmt.Sprintf("   %d of %d %s", len(named), of, unit)
	if a.Level != "" && a.Level != "guests" && a.Level != "all" {
		head += " level=" + a.Level
	}
	if label != "" {
		head += " [" + label + "]"
	}
	v.head = head + "\n"
	one := len(v.lines) == 1
	for k, l := range v.lines {
		prefix := ""
		if a.Handle != "" && !one {
			prefix = fmt.Sprintf("[%s.%d] ", a.Handle, k+1)
		}
		fact := prefix + strconv.Itoa(l.Count)
		if l.Fact != "" {
			fact += " " + l.Fact
		}
		v.facts = append(v.facts, fact)
		list := ""
		if l.Count > 0 {
			list = "   on: " + o.answerNames(l.Machines)
		}
		v.lists = append(v.lists, list)
		v.counts = append(v.counts, false)
	}
	var t strings.Builder
	for _, n := range a.NotRead {
		fmt.Fprintf(&t, "unread (%s): %d   %s   (read, but not their %s: not checked, say so)\n", n.Area, len(n.Machines), o.answerNames(n.Machines), n.Area)
	}
	for _, n := range a.Notes {
		fmt.Fprintln(&t, "# note: "+n)
	}
	v.tail = t.String()
	return v
}

// fitV2 keeps the answers within budget bytes (budget <= 0: no bound): the
// lines with the most machines lose their lists first, so that the rarest
// lines — what an audit looks for — are always named, and a line that lost
// its list says so. The rarest are the lines with the fewest machines of
// the call: they keep their lists whatever the budget. It returns false
// when the budget is too small for the answers even so; the writer says
// that before the answers, as the output's own bound then cuts lines at
// its end.
func fitV2(answers []*v2Answer, budget int) (fits bool) {
	if budget <= 0 {
		return true
	}
	total := 0
	type ref struct{ a, k int }
	var refs []ref
	least := 0 // the fewest machines a line with a list has
	for i, v := range answers {
		if v == nil {
			continue
		}
		total += v.size()
		for k, l := range v.lines {
			if len(v.lists[k]) > len(askNamesLeftOut) { // a list no longer than the mark stays
				refs = append(refs, ref{i, k})
				if least == 0 || l.Count < least {
					least = l.Count
				}
			}
		}
	}
	if total <= budget {
		return true
	}
	sort.SliceStable(refs, func(x, y int) bool {
		a, b := answers[refs[x].a], answers[refs[y].a]
		ca, cb := a.lines[refs[x].k].Count, b.lines[refs[y].k].Count
		if ca != cb {
			return ca > cb
		}
		return len(a.lists[refs[x].k]) > len(b.lists[refs[y].k])
	})
	for _, r := range refs {
		if total <= budget {
			return true
		}
		v := answers[r.a]
		if v.lines[r.k].Count <= least {
			break // the rarest: named whatever the budget
		}
		total += len(askNamesLeftOut) - len(v.lists[r.k])
		v.counts[r.k] = true
	}
	return total <= budget
}

// askBudgetLeft is what an output budget leaves for the answers once the
// writer's reserve and what precedes them are taken: at least one byte, so
// that a budget smaller than those still bounds them (0 is no bound).
func askBudgetLeft(budget, before int) int {
	if budget <= 0 {
		return 0
	}
	return max(budget-askAnswerBudgetReserve-before, 1)
}

// askBudgetTooSmall is said before the answers when the output budget
// cannot hold them even with only their rarest lines named.
const askBudgetTooSmall = "# note: the output budget is too small for these answers even with only their rarest lines named: the lines that do not fit are cut at the end — ask fewer questions in one call, narrow them, or --json"

// AskTextVersion is the version of the text WriteAsks prints with o.
func AskTextVersion(o FactOpts) string {
	if o.Compact && !o.All {
		return askVersionV2
	}
	return askVersion
}

// v2Printed are the lines ask v2 writes for the answer a that evalAsk
// built from matched: the one line of an absence or of no match, else the
// matching lines grouped (printedLines). A blind answer leaves out the
// machines not read at all, which the [u] line names, from its lines and
// from its denominator alike, whether a line matched or not.
func (q *AskQuery) v2Printed(a AskAnswer, matched []FlatEntry, sc *askScope, of int) (lines, sets []AskLine) {
	var skip map[string]bool
	if q.Kind == "blind" {
		skip, of = sc.unread, len(sc.Read)
	}
	if q.Not || len(matched) == 0 {
		lines = append([]AskLine{}, a.Answers...)
		if skip != nil {
			for i := range lines {
				lines[i].Of, lines[i].Machines = of, withoutMachines(lines[i].Machines, skip)
				lines[i].Count = len(lines[i].Machines)
			}
		}
		return lines, nil
	}
	lines, sets = q.printedLines(matched, of, skip)
	if len(lines) == 0 {
		lines = []AskLine{{Fact: q.echo(), Of: of}}
	}
	return lines, sets
}

// withoutMachines is ms without the machines in skip, in order.
func withoutMachines(ms []string, skip map[string]bool) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if !skip[m] {
			out = append(out, m)
		}
	}
	return out
}
