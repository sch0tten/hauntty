package census

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --ask (ADR-0010): the questions an agent used to answer
// with grep, awk and Python over a saved census, answered here, in the
// by-fact grammar it already reads.
//
//	[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]
//
// The vocabulary is the flat line's (contract §4): a kind, its positional
// tokens, its fields. A MACHINE matches when at least one of its lines
// matches; `not` is absence — the machines READ that have no such line;
// `by <key>` groups the matching lines by a value. The six general
// operations: filter, join (a port's ctr=), count and threshold (the count
// line), absence, compare (a package version), group.
//
// THE RULE EVERY ANSWER KEEPS: a machine that was not read is never in an
// answer, in either direction — not "has it", not "does not have it" — and
// is named on the answer's `unread:` line.

const askVersion = "v1"

// askFactsMax bounds the distinct-fact lines of one answer. A query that
// matches hundreds of different facts is a query to narrow, and says so.
const askFactsMax = 30

// askOps are the comparison operators, longest first (so "<=" is not read
// as "<" followed by "=…").
var askOps = []string{"!=", "<=", ">=", "=", "<", ">"}

var askCondRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.-]*)(!=|<=|>=|=|<|>)(.*)$`)

// askKey is what a key of a query addresses on a line.
type askKey struct {
	Name   string // as the query wrote it
	Pos    int    // index of a positional token, or -1
	Field  string // a field's name, or ""
	Reason bool   // blind: the free-text reason
}

type askCond struct {
	Key askKey
	Op  string
	Val string
}

// AskQuery is one parsed --ask.
type AskQuery struct {
	Raw   string
	Not   bool
	Kind  string
	Pos   []string // positional patterns (globs), in the flat line's order
	conds []askCond
	by    *askKey

	// Echo is the query as it was READ, when that differs from Raw: a bare
	// port number is read as */<number>, a key by the one it can only mean
	// (askReadAs). Answer lines echo this form, and a note says what was
	// read as what.
	Echo  string
	Notes []string

	spec *kindSpec
	// refusal is set on a query that cannot be answered as written
	// (RefusedAsk): it names no kind, so it collects nothing, and its
	// answer is the refusal.
	refusal *AskError
}

// echo is the query as an answer line states it.
func (q *AskQuery) echo() string { return firstNonEmpty(q.Echo, q.Raw) }

var barePortRE = regexp.MustCompile(`^[0-9*?]*[0-9][0-9*?]*$`)

// readPortNumbers reads a bare port number on a port query as */<number>:
// a port line's token is <tcp|udp>/<port>, so "port 4444" as written matches
// no line at all — and "0 machines" would be read as "nobody listens there".
// The number alone is unambiguous (it is tcp/N and udp/N), so it is accepted,
// and the answer says how it was read.
func (q *AskQuery) readPortNumbers() {
	if q.Kind != "port" {
		return
	}
	read := func(tok string) string {
		if !barePortRE.MatchString(tok) {
			return tok
		}
		fixed := "*/" + tok
		q.Notes = append(q.Notes, fmt.Sprintf("%q was read as %q: a port line names its port as <tcp|udp>/<port>, so this is tcp/%s and udp/%s (write tcp/%s for one of them)", tok, fixed, tok, tok, tok))
		q.Echo = replaceWord(q.echo(), tok, fixed)
		return fixed
	}
	if len(q.Pos) > 0 {
		q.Pos[0] = read(q.Pos[0])
	}
	for i := range q.conds {
		if q.conds[i].Key.Pos == 0 && (q.conds[i].Op == "=" || q.conds[i].Op == "!=") {
			q.conds[i].Val = read(q.conds[i].Val)
		}
	}
}

// replaceWord replaces the first occurrence of old that stands as a whole
// token (or as the value after an operator) in a query's text.
func replaceWord(text, old, new string) string {
	for from := 0; from < len(text); {
		i := strings.Index(text[from:], old)
		if i < 0 {
			break
		}
		i += from
		end := i + len(old)
		startOK := i == 0 || strings.ContainsRune(" =<>", rune(text[i-1]))
		endOK := end == len(text) || text[end] == ' '
		if startOK && endOK {
			return text[:i] + new + text[end:]
		}
		from = end
	}
	return text
}

// AskError is a query that cannot be answered as written: the offending
// token, what would be valid there, and one corrected query. Exit 2.
type AskError struct {
	Query   string
	Problem string
	Valid   string
	Try     string // a query that works in place of this one
	Run     string // or: the whole thing to do instead, when the query itself is fine
	See     string // where every kind and key is listed, for a kind or key that does not exist
}

func (e *AskError) Error() string {
	s := fmt.Sprintf("--ask %s: %s", shellQuote(e.Query), e.Problem)
	if e.Valid != "" {
		s += "\n  valid: " + e.Valid
	}
	if in := e.Instead(); in != "" {
		s += "\n  run instead: " + in
	}
	if e.See != "" {
		s += "\n  " + AskSeeLabel + e.See
	}
	return s
}

// Instead is what to run in place of what failed ("" when nothing is known).
func (e *AskError) Instead() string {
	switch {
	case e.Run != "":
		return e.Run
	case e.Try != "":
		return "--ask " + shellQuote(e.Try)
	}
	return ""
}

// AskKeysCommand prints every kind and its keys (WriteAskCard): what an
// error about a kind or a key that does not exist names last.
const AskKeysCommand = "hauntty ask --keys"

// AskSeeLabel opens the line of an error that names AskKeysCommand.
const AskSeeLabel = "every kind and its keys: "

// SameTargets stands for the targets of the call in a remedy written where
// they are not known; the front door writes them in its place.
const SameTargets = "<the same targets>"

// askRunForm is the remedy for a fact the census does not hold: a command,
// run on the same machines, prints it.
const askRunForm = "hauntty run " + SameTargets + " --read-only '<command>'"

// askReadAs are keys a kind does not have that can only mean one of its
// keys, by kind: the key they are read as, and the note that says so.
var askReadAs = map[string]map[string]struct{ to, why string }{
	"count": {"port": {"port.tcp", "the count line has one port number, the listening TCP ports (UDP listeners are port lines: port udp/*)"}},
}

// askExamples is one working query per kind — what an error offers when it
// has nothing closer.
var askExamples = map[string]string{
	"machine": "machine os=debian*",
	"count":   "count ctr>=3",
	"health":  "health flags=mem-low",
	"gpu":     "gpu placement=unbound",
	"gpu-mig": "gpu-mig profile=*",
	"vm":      "vm state!=running",
	"ctr":     "ctr by image",
	"svc":     "svc type=NodePort",
	"port":    "port tcp/5432",
	"unit":    "unit state=failed by name",
	"pkg":     "pkg curl version<8.5.0",
	"kerr":    "kerr prio=err",
	"bmc":     "bmc cred_bootstrap=on",
	"hw":      "hw memory state=Absent",
	"fw":      "fw BIOS version<2.05",
	"blind":   "blind",
}

// AskKinds are the kinds a query can name, in the contract's order.
func AskKinds() []string {
	var out []string
	for _, k := range kinds {
		if !k.Comment && k.Name != "totals" {
			out = append(out, k.Name)
		}
	}
	return out
}

// askKeys are the keys a query of this kind can use: its positional tokens
// by name (and `name` for the token that names the entity), its fields, and
// for blind the reason.
func askKeys(spec *kindSpec) []string {
	var out []string
	hasName := false
	for _, p := range spec.Pos {
		out = append(out, p.Name)
		hasName = hasName || p.Name == "name"
	}
	if !hasName && len(spec.Pos) > 0 {
		out = append(out, "name")
	}
	for _, f := range spec.Fields {
		out = append(out, f.Name)
	}
	if spec.Rest != "" {
		out = append(out, "reason")
	}
	return out
}

// resolveAskKey finds what a key addresses on a kind.
func resolveAskKey(spec *kindSpec, name string) (askKey, bool) {
	for i, p := range spec.Pos {
		if p.Name == name {
			return askKey{Name: name, Pos: i}, true
		}
	}
	if spec.Field(name) != nil {
		return askKey{Name: name, Pos: -1, Field: name}, true
	}
	if name == "name" && len(spec.Pos) > 0 {
		// The token that names the entity: the last positional that is
		// always there (a unit's unit, a service's service, a port's process).
		fixed, _ := spec.positional()
		return askKey{Name: name, Pos: fixed - 1}, true
	}
	if name == "reason" && spec.Rest != "" {
		return askKey{Name: name, Pos: -1, Reason: true}, true
	}
	return askKey{}, false
}

// nearest is the candidate closest to s (edit distance at most 2, or a
// shared prefix of 3), or "".
func nearest(s string, candidates []string) string {
	best, bestD := "", 3
	for _, c := range candidates {
		d := editDistance(strings.ToLower(s), strings.ToLower(c))
		if d < bestD {
			best, bestD = c, d
		}
	}
	if best == "" && len(s) >= 3 {
		for _, c := range candidates {
			if strings.HasPrefix(c, s[:3]) {
				return c
			}
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// askTokens splits a query on spaces, keeping a double-quoted part (a whole
// token, or the value after an operator) together. quoted[i] says token i
// began with a quote: a quoted token is always a positional.
func askTokens(q string) (toks []string, quoted []bool, err error) {
	rest := strings.TrimSpace(q)
	for rest != "" {
		if rest[0] == '"' {
			lit, qerr := strconv.QuotedPrefix(rest)
			if qerr != nil {
				return nil, nil, fmt.Errorf("unterminated quote at %q", rest)
			}
			v, _ := strconv.Unquote(lit)
			toks, quoted = append(toks, v), append(quoted, true)
			rest = strings.TrimLeft(rest[len(lit):], " ")
			continue
		}
		end := strings.IndexByte(rest, ' ')
		if qi := strings.IndexByte(rest, '"'); qi >= 0 && (end < 0 || qi < end) {
			// key="a value": the quoted part belongs to this token.
			lit, qerr := strconv.QuotedPrefix(rest[qi:])
			if qerr != nil {
				return nil, nil, fmt.Errorf("unterminated quote at %q", rest[qi:])
			}
			v, _ := strconv.Unquote(lit)
			toks, quoted = append(toks, rest[:qi]+v), append(quoted, false)
			rest = strings.TrimLeft(rest[qi+len(lit):], " ")
			continue
		}
		if end < 0 {
			end = len(rest)
		}
		toks, quoted = append(toks, rest[:end]), append(quoted, false)
		rest = strings.TrimLeft(rest[end:], " ")
	}
	return toks, quoted, nil
}

// ParseAsk reads one query against the registry.
func ParseAsk(raw string) (*AskQuery, error) {
	q := &AskQuery{Raw: strings.TrimSpace(raw)}
	toks, quoted, err := askTokens(q.Raw)
	if err != nil {
		return nil, q.fail(err.Error(), `a value with a space is double-quoted: desc="Log shipper"`, "unit state=failed")
	}
	if len(toks) > 0 && toks[0] == "not" && !quoted[0] {
		q.Not, toks, quoted = true, toks[1:], quoted[1:]
	}
	if len(toks) == 0 {
		return nil, q.fail("no kind: a query is [not] <kind> [<positional>…] [<key><op><value>…] [by <key>]", strings.Join(AskKinds(), " "), "port tcp/5432")
	}
	q.Kind = toks[0]
	q.spec = kindOf(q.Kind)
	if q.spec == nil || q.spec.Comment || q.Kind == "totals" {
		problem := fmt.Sprintf("%q is not a kind of the census", q.Kind)
		n := nearest(q.Kind, AskKinds())
		var try string
		switch {
		case n != "":
			try = strings.TrimSpace(strings.Replace(q.Raw, q.Kind, n, 1))
		case q.Kind == "totals":
			// A comment line of the views: its sums are of the count lines.
			problem += ": it is a comment line of the views, and its numbers are sums of the count lines"
			try = askExamples["count"]
		case q.spec != nil:
			problem += ": it is the header line of the views, and each machine has a machine line"
			try = askExamples["machine"]
		default:
			return nil, q.notAFact(problem+", and no kind is near it", strings.Join(AskKinds(), " "))
		}
		return nil, &AskError{Query: q.Raw, Problem: problem, Valid: strings.Join(AskKinds(), " "), Try: try, See: AskKeysCommand}
	}
	toks, quoted = toks[1:], quoted[1:]
	keys := askKeys(q.spec)

	if toks, quoted, err = q.parseBy(toks, quoted, keys); err != nil {
		return nil, err
	}
	if q.Not && q.by != nil {
		return nil, q.fail(`"not" answers with the machines that have NO such line: there is nothing to group`, "",
			strings.TrimSpace(strings.TrimPrefix(q.Raw, "not")))
	}

	for i, t := range toks {
		// A token copied from the digest as it folds values (<n>, <id>,
		// *(5)) is in no line as written: answered, it would be 0, and its
		// `not` every machine. The glob form is what matches.
		if !quoted[i] && digestMaskRE.MatchString(t) {
			glob := digestMaskRE.ReplaceAllString(t, "*")
			return nil, q.fail(fmt.Sprintf("%q holds a placeholder of the digest (%s), which is in no census line as written", t, digestMaskRE.FindString(t)),
				"a value, or a glob with * and ?", strings.Replace(q.Raw, t, glob, 1))
		}
	}
	for i, t := range toks {
		if !quoted[i] {
			if m := askCondRE.FindStringSubmatch(t); m != nil {
				if err := q.parseCond(t, m, keys); err != nil {
					return nil, err
				}
				continue
			}
		}
		if len(q.conds) > 0 {
			return nil, q.fail(fmt.Sprintf("%q comes after a key<op>value: positional tokens go first, as on a flat line", t),
				"<kind> <positional…> key<op>value… — operators "+strings.Join(askOps, " "), askExamples[q.Kind])
		}
		if len(q.Pos) == len(q.spec.Pos) {
			return nil, q.tooManyPositionals(t, keys)
		}
		q.Pos = append(q.Pos, t)
	}
	q.readPortNumbers()
	return q, nil
}

// fail is the refusal of q, naming the problem, what is valid and a query
// to try.
func (q *AskQuery) fail(problem, valid, try string) error {
	return &AskError{Query: q.Raw, Problem: problem, Valid: valid, Try: try}
}

// notAFact is the refusal of a query about a kind or a key the census does
// not have, with nothing near it: no query gets that fact, a command does.
func (q *AskQuery) notAFact(problem, valid string) error {
	return &AskError{Query: q.Raw, Valid: valid, Run: askRunForm, See: AskKeysCommand,
		Problem: problem + ": the census does not hold that fact. A command gets it, with one line per distinct output; the guide need not be searched for it"}
}

// unknownKey is the refusal of a key that is not one of q's kind (where:
// the condition it was found in, or ""). It says which other kinds have that
// key, and the key of this kind whose value holds it, when one does
// (carrierOf); otherwise the nearest key, or that the census does not hold
// that fact. swap writes the query with another key in its place (and, for
// a carrier, a value that matches inside it).
func (q *AskQuery) unknownKey(name, where string, keys []string, swap func(key, inside string) string) error {
	problem := fmt.Sprintf("%q is not a key of a %s line%s", name, q.Kind, where)
	others := kindsWithKey(name, q.Kind)
	if len(others) > 0 {
		problem += ": it is a key of " + joinAnd(others) + " lines"
	}
	e := &AskError{Query: q.Raw, Valid: strings.Join(keys, " "), See: AskKeysCommand}
	near := nearest(name, keys)
	switch carrier, form := carrierOf(q.spec, name); {
	case carrier != "":
		e.Problem = fmt.Sprintf("%s; on a %s line it is part of %s (%s)", problem, q.Kind, carrier, form)
		e.Try = swap(carrier, carrier)
	case len(others) > 0:
		e.Problem = fmt.Sprintf("%s, and a %s line has no such fact", problem, q.Kind)
		e.Try = askExamples[q.Kind]
		if near != "" {
			e.Try = swap(near, "")
		}
	case near != "":
		e.Problem, e.Try = problem, swap(near, "")
	default:
		return q.notAFact(problem+", and no key is near it", e.Valid)
	}
	return e
}

// kindsWithKey are the kinds other than except that have the key, in the
// contract's order.
func kindsWithKey(key, except string) []string {
	var out []string
	for _, k := range AskKinds() {
		if k != except && contains(askKeys(kindOf(k)), key) {
			out = append(out, k)
		}
	}
	return out
}

// carrierOf is the positional token or field of a kind whose form holds
// <key> (a ctr line's scope holds its owner: <runtime>/<scope>[:<owner>]),
// and that form ("" when none does).
func carrierOf(spec *kindSpec, key string) (name, form string) {
	mark := "<" + key + ">"
	for _, p := range spec.Pos {
		if strings.Contains(p.Form, mark) {
			return p.Name, p.Form
		}
	}
	for _, f := range spec.Fields {
		if strings.Contains(f.Form, mark) {
			return f.Name, f.Form
		}
	}
	return "", ""
}

// joinAnd writes a list as "a", "a and b", "a, b and c".
func joinAnd(xs []string) string {
	if len(xs) < 2 {
		return strings.Join(xs, "")
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// readAs resolves a key the kind does not have that askReadAs reads as one
// it has, and notes it ("" and false when there is none).
func (q *AskQuery) readAs(name string) (askKey, string, bool) {
	ra, ok := askReadAs[q.Kind][name]
	if !ok {
		return askKey{}, "", false
	}
	k, ok := resolveAskKey(q.spec, ra.to)
	if !ok {
		return askKey{}, "", false
	}
	q.Notes = append(q.Notes, fmt.Sprintf("%q was read as %q: %s", name, ra.to, ra.why))
	return k, ra.to, true
}

// parseBy reads "by <key>", which closes the query, into q.by and returns
// the tokens before it.
func (q *AskQuery) parseBy(toks []string, quoted []bool, keys []string) ([]string, []bool, error) {
	for i, t := range toks {
		if t != "by" || quoted[i] {
			continue
		}
		if i != len(toks)-2 {
			if i == len(toks)-1 {
				return nil, nil, q.fail(`"by" needs the key to group by`, strings.Join(keys, " "), askExamples[q.Kind])
			}
			continue // a positional that happens to read "by"
		}
		name := toks[i+1]
		k, ok := resolveAskKey(q.spec, name)
		if !ok {
			var to string
			if k, to, ok = q.readAs(name); ok {
				q.Echo = strings.TrimSuffix(q.echo(), " by "+name) + " by " + to
			}
		}
		if !ok {
			return nil, nil, q.unknownKey(name, "", keys, func(key, _ string) string {
				return strings.TrimSpace(strings.TrimSuffix(q.Raw, name) + key)
			})
		}
		q.by = &k
		return toks[:i], quoted[:i], nil
	}
	return toks, quoted, nil
}

// parseCond checks the condition t (m: its askCondRE submatches) against
// the kind's fields and appends it to q.conds.
func (q *AskQuery) parseCond(t string, m []string, keys []string) error {
	k, ok := resolveAskKey(q.spec, m[1])
	if !ok {
		var to string
		if k, to, ok = q.readAs(m[1]); ok {
			q.Echo = strings.Replace(q.echo(), m[1]+m[2], to+m[2], 1)
			m = []string{m[0], to, m[2], m[3]}
		}
	}
	if !ok {
		return q.unknownKey(m[1], fmt.Sprintf(" (in %q)", t), keys, func(key, inside string) string {
			if inside != "" && m[2] == "=" && m[3] != "" && !hasGlob(m[3]) {
				// The value stands inside the carrier's: match it there.
				return strings.Replace(q.Raw, t, key+"=*"+m[3]+"*", 1)
			}
			return strings.Replace(q.Raw, m[1]+m[2], key+m[2], 1)
		})
	}
	switch {
	case strings.ContainsAny(m[3][:min(1, len(m[3]))], "=<>!"):
		// user==root, version<<3: an operator typed twice. Read as
		// a value it matches nothing, and its `not` everything.
		return q.fail(fmt.Sprintf("%q: the value starts with an operator character — one operator per condition", t),
			"key<op>value with <op> one of "+strings.Join(askOps, " "), strings.Replace(q.Raw, t, m[1]+m[2]+strings.TrimLeft(m[3], "=<>!"), 1))
	}
	if m[2] != "=" && m[2] != "!=" {
		// Ordering is for numbers and versions. On a name, a state
		// or a list, "greater than" has no meaning — and an answer
		// computed from one would look like any other.
		f := q.spec.Field(k.Field)
		if f == nil || f.Type != "int" && f.Type != "string" && f.Type != "form" {
			return q.fail(fmt.Sprintf("%q: %s compares numbers and versions, and %s on a %s line is neither", t, m[2], m[1], q.Kind),
				"= and != for names, states and lists (with * and ? globs); < <= > >= for counts and versions",
				strings.Replace(q.Raw, t, m[1]+"="+firstNonEmpty(m[3], "*"), 1))
		}
	}
	// A count is compared with a number. Anything else can match
	// nothing, and "0 machines" would read as an answer.
	if f := q.spec.Field(k.Field); f != nil && f.Type == "int" && !strings.ContainsAny(m[3], "*?") && (m[3] != "" || m[2] != "=" && m[2] != "!=") {
		if _, err := strconv.Atoi(m[3]); err != nil {
			return q.fail(fmt.Sprintf("%q: %s on a %s line is a number, and %q is not one", t, m[1], q.Kind, m[3]),
				m[1]+" "+strings.Join(askOps, " ")+" <number>", strings.Replace(q.Raw, t, m[1]+m[2]+"1", 1))
		}
	}
	if m[3] == "" && m[2] != "=" && m[2] != "!=" {
		return q.fail(fmt.Sprintf("%q: %s needs a value to compare with", t, m[2]),
			"key<op>value; an empty value is only for = and != (the field is absent / present)", strings.Replace(q.Raw, t, m[1]+"=", 1))
	}
	q.conds = append(q.conds, askCond{Key: k, Op: m[2], Val: m[3]})
	return nil
}

// tooManyPositionals is the refusal of a positional token t beyond the
// kind's own.
func (q *AskQuery) tooManyPositionals(t string, keys []string) error {
	maxPos := len(q.spec.Pos)
	valid := "none"
	if maxPos > 0 {
		var names []string
		for _, p := range q.spec.Pos {
			names = append(names, "<"+p.Name+">")
		}
		valid = strings.Join(names, " ")
	}
	try := askExamples[q.Kind]
	if n := nearest(t, keys); n != "" {
		try = strings.Replace(q.Raw, t, n+"=*", 1)
	}
	return q.fail(fmt.Sprintf("%q: a %s line has %d positional token(s) — a condition is key<op>value", t, q.Kind, maxPos),
		"positional "+valid+"; keys "+strings.Join(keys, " ")+"; operators "+strings.Join(askOps, " "), try)
}

// ParseAsksEach parses each query on its own: a query that cannot be read is
// in its place as a refused one (RefusedAsk), so that the others of the
// call are answered and its answer is its refusal.
func ParseAsksEach(raws []string) []*AskQuery {
	out := make([]*AskQuery, len(raws))
	for i, r := range raws {
		q, err := ParseAsk(r)
		if err != nil {
			q = RefusedAsk(r, err)
		}
		out[i] = q
	}
	return out
}

// RefusedAsk is the query raw refused with err. It names no kind, so it asks
// for nothing to be collected; RunAsks answers it with the refusal.
func RefusedAsk(raw string, err error) *AskQuery {
	raw = strings.TrimSpace(raw)
	var ae *AskError
	if !errors.As(err, &ae) {
		ae = &AskError{Query: raw, Problem: strings.TrimPrefix(err.Error(), "--ask: ")}
	}
	return &AskQuery{Raw: raw, refusal: ae}
}

// Refusal is why the query cannot be answered as written (nil when it can).
func (q *AskQuery) Refusal() *AskError { return q.refusal }

// Answerable are the queries that are not refused, in order.
func Answerable(qs []*AskQuery) []*AskQuery {
	var out []*AskQuery
	for _, q := range qs {
		if q.refusal == nil {
			out = append(out, q)
		}
	}
	return out
}

// FirstRefusal is the refusal of the first refused query (nil when none is).
func FirstRefusal(qs []*AskQuery) error {
	for _, q := range qs {
		if q.refusal != nil {
			return q.refusal
		}
	}
	return nil
}

// ParseAsks parses every --ask; the first that fails stops the call.
func ParseAsks(raws []string) ([]*AskQuery, error) {
	var out []*AskQuery
	for _, r := range raws {
		q, err := ParseAsk(r)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// ------------------------------------------------------------- matching

// globMatch matches s against a pattern in which * is any run of characters
// (a slash included) and ? is one. No other character is special.
func globMatch(pattern, s string) bool {
	if !strings.ContainsAny(pattern, "*?") {
		return pattern == s
	}
	p, n := 0, 0
	star, mark := -1, 0
	for n < len(s) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[n]):
			p++
			n++
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, n
			p++
		case star >= 0:
			p = star + 1
			mark++
			n = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// Value is what a key addresses on a line ("" = absent).
func (k askKey) Value(e FlatEntry) string {
	switch {
	case k.Reason:
		return e.Note
	case k.Pos >= 0:
		if k.Pos < len(e.ID) {
			return e.ID[k.Pos]
		}
		return ""
	}
	if f := kindOf(e.Kind).Field(k.Field); f != nil && f.Of != "" {
		return derivedValue(e, f)
	}
	return e.Field(k.Field)
}

// derivedValue is the value of a field computed from another (fieldSpec.Of),
// as the by-fact view and the answers write it.
func derivedValue(e FlatEntry, f *fieldSpec) string {
	switch factRule(e.Kind, f.Of) {
	case factBind:
		return bindClasses(e.Field(f.Of))
	case factPublished:
		// A port is published only while the container is up: a stopped
		// one's ports= is its configuration, and exposes nothing.
		if e.Kind == "ctr" && !ctrUp(e.Field("state")) {
			return ""
		}
		return publishedBind(e.Field(f.Of))
	}
	return ""
}

// digestMaskRE is a placeholder the digest writes in place of a value that
// differs from machine to machine.
var digestMaskRE = regexp.MustCompile(`<(n|id|t)>|\*\(\d+\)`)

// isList says whether the key holds a comma list on this kind.
func (k askKey) isList(spec *kindSpec) bool {
	f := spec.Field(k.Field)
	return f != nil && (f.Type == "list" || f.Type == "flags")
}

func parseNumber(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil
}

// matches evaluates one condition on one line. natural reports that an
// ordering was decided with no package manager's rule behind it.
func (c askCond) matches(spec *kindSpec, e FlatEntry) (ok, natural bool) {
	actual := c.Key.Value(e)
	equal := func() bool {
		switch c.Val {
		case "":
			return actual == "" // key= : the field is absent
		case "*":
			return actual != "" // key=* : the field is present
		}
		if c.Key.Field == "version" {
			// A version is equal by the package rules, never as a number:
			// 1.1 is not 1.10, 3 is not 3.00.
			if !hasGlob(c.Val) {
				return comparePkgVersion(e.Field("mgr"), actual, c.Val) == 0
			}
		} else if a, okA := parseNumber(actual); okA {
			if w, okW := parseNumber(c.Val); okW {
				return a == w
			}
		}
		if globMatch(c.Val, actual) {
			return true
		}
		if c.Key.isList(spec) {
			for _, one := range strings.Split(actual, ",") {
				if globMatch(c.Val, one) {
					return true
				}
			}
		}
		return false
	}
	switch c.Op {
	case "=":
		return equal(), false
	case "!=":
		if actual == "" && c.Val != "" && !hasGlob(c.Val) {
			// A number compared with an absent one: unknown, not
			// different. On a count that was not read (count ctr.restarted
			// where a container's count was not), or a status a container
			// does not have (exit on one that never ran), "!=0" would
			// otherwise match. key= asks for the absence.
			if f := spec.Field(c.Key.Field); f != nil && f.Type == "int" {
				return false, false
			}
		}
		return !equal(), false
	}
	if actual == "" {
		return false, false // nothing to order: an absent value is not "less"
	}
	cmp := 0
	switch a, okA := parseNumber(actual); {
	case c.Key.Field == "version":
		mgr := e.Field("mgr")
		cmp, natural = comparePkgVersion(mgr, actual, c.Val), versionOrder(mgr) == "natural"
	case okA:
		w, okW := parseNumber(c.Val)
		if !okW {
			cmp, natural = naturalCompare(actual, c.Val), true
			break
		}
		switch {
		case a < w:
			cmp = -1
		case a > w:
			cmp = 1
		}
	default:
		cmp, natural = naturalCompare(actual, c.Val), true
	}
	switch c.Op {
	case "<":
		return cmp < 0, natural
	case "<=":
		return cmp <= 0, natural
	case ">":
		return cmp > 0, natural
	}
	return cmp >= 0, natural
}

// matches says whether a line answers the query: its kind, the positional
// patterns — each matched by a positional token, in order, so leading tokens
// may be left out ("unit ssh.service" for "unit system ssh.service") — and
// every condition.
func (q *AskQuery) matches(e FlatEntry) (ok, natural bool) {
	if e.Kind != q.Kind {
		return false, false
	}
	at := 0
	for _, pat := range q.Pos {
		found := false
		for at < len(e.ID) {
			at++
			if globMatch(pat, e.ID[at-1]) {
				found = true
				break
			}
		}
		if !found {
			return false, false
		}
	}
	for _, c := range q.conds {
		m, n := c.matches(q.spec, e)
		natural = natural || n // decided by plain order, whichever way it went
		if !m {
			return false, natural
		}
	}
	return true, natural
}

// ---------------------------------------------------------------- levels

// askScope is the machines one answer is about.
type askScope struct {
	Name    string          // hosts | guests | guests/<n> | all
	depth   int             // -1 = all
	Read    map[string]bool // machines whose contents were read
	unread  map[string]bool // machines that were not
	above   []string        // unread machines ABOVE the level: what is under them is unknown
	Domains map[string]bool // libvirt domains listed at the level (the universe of a vm query)
}

func (s *askScope) has(depth int) bool { return s.depth < 0 || s.depth == depth }

// askLevelOf picks the level: the one asked for, else the deepest that has
// DedupMin or more machines, else every machine together.
func askLevelOf(es []FlatEntry, want string) (*askScope, error) {
	perDepth := map[int]int{}
	for _, e := range es {
		if e.Kind == "machine" {
			perDepth[PathDepth(e.Path)]++
		}
	}
	var names []string
	depthOf := map[string]int{"all": -1}
	for d := range perDepth {
		depthOf[LevelName(d)] = d
	}
	for n := range depthOf {
		names = append(names, n)
	}
	sort.Strings(names)
	s := &askScope{depth: -1, Name: "all", Read: map[string]bool{}, unread: map[string]bool{}, Domains: map[string]bool{}}
	switch {
	case want != "":
		d, ok := depthOf[want]
		if !ok {
			return nil, &Error{Code: "usage", Msg: fmt.Sprintf("--level %s: this census has no such level — it has: %s. Run it again with one of those, or with no --level: the answer then picks the deepest level that has %d or more machines and says which",
				want, strings.Join(names, ", "), DedupMin)}
		}
		s.depth, s.Name = d, want
	default:
		for d, n := range perDepth {
			if n >= DedupMin && d > s.depth {
				s.depth, s.Name = d, LevelName(d)
			}
		}
	}
	// deeper[d]: the census holds machines below depth d.
	deeper := map[int]bool{}
	for d := range perDepth {
		for e := 0; e < d; e++ {
			deeper[e] = true
		}
	}
	for _, e := range es {
		switch e.Kind {
		case "machine":
			d := PathDepth(e.Path)
			unread := e.Field("censused") == "false"
			switch {
			case s.has(d) && unread:
				s.unread[e.Path] = true
			case s.has(d):
				s.Read[e.Path] = true
			case unread && d < s.depth:
				s.above = append(s.above, e.Path)
			}
		case "vm":
			if len(e.ID) > 0 && s.has(PathDepth(e.Path)+1) {
				s.Domains[e.Path+"/"+e.ID[0]] = true
			}
		case "blind":
			// A machine above the level whose guest list could not be read:
			// which guests it has is unknown, so it is named like a machine
			// that was not read at all. At level all, too: its guests are
			// machines of that level, and which ones is not known.
			d := PathDepth(e.Path)
			above := s.depth >= 0 && d < s.depth || s.depth < 0 && deeper[d]
			if above && len(e.ID) > 0 && blindCovers(e.ID[0], "vms") && !contains(s.above, e.Path) {
				s.above = append(s.above, e.Path)
			}
		}
	}
	sort.Strings(s.above)
	return s, nil
}

// ---------------------------------------------------------------- answers

// AskLine is one answer line: a fact (or the query itself) and its machines.
type AskLine struct {
	Fact     string   `json:"fact"`
	Count    int      `json:"count"`           // machines that state it
	Of       int      `json:"of"`              // of this many (the machines read at the level; domains for a vm query)
	Facts    int      `json:"facts,omitempty"` // by: the matching facts (lines) behind the count
	Machines []string `json:"machines"`        // the machines that state it — always these, never "all but"
}

// AskAnswer is one query's answer.
type AskAnswer struct {
	// Handle names this answer for the life of the saved census: a later
	// `hauntty fill` writes {{a1}} out as its machines (cli/fill.go). [a1.k] is
	// its k-th answer line, [a1.u] the machines not read.
	Handle string `json:"handle,omitempty"`
	Query  string `json:"query"`
	// ReadAs is the query as it was read, when that differs from Query (a
	// bare port number is read as */<number>); a note says so too.
	ReadAs string `json:"read_as,omitempty"`
	// Error is set, and Answers empty, when the query matched nothing only
	// because a token is not in the form this census uses — "0 machines"
	// would have been read as "none". Try is the query to run instead.
	Error string `json:"error,omitempty"`
	Try   string `json:"try,omitempty"`
	// Valid, Run and See complete a refusal (a query that cannot be read, or
	// a fact the census was not taken with), whose answer has no level: what
	// is valid where it failed, the whole command to run instead when no
	// query is the remedy, and the command that lists every kind and key.
	Valid string `json:"valid,omitempty"`
	Run   string `json:"run,omitempty"`
	See   string `json:"see,omitempty"`
	Level string `json:"level"`
	// Read is how many machines of the level were read: the denominator.
	Read int `json:"read"`
	// Unread names the machines of the level that were NOT read. They are in
	// no answer line, in either direction.
	Unread []string `json:"unread"`
	// UnreadAbove names unread machines above the level (a hypervisor that
	// could not be censused): whatever is under them is unknown.
	UnreadAbove []string `json:"unread_above,omitempty"`
	// UnreadWhy says why machines of Unread were not read, where that is
	// known (a guest shut off, no agent answering, a census that failed),
	// one entry per reason. Set by the front door, about its targets.
	UnreadWhy []AskNotRead `json:"unread_why,omitempty"`
	// NotRead are machines of the level that were read, but not in the part
	// of the census the query is about (their ports, containers, units …
	// could not be read, or the facet asked was not read on them): in no
	// answer line, in either direction, and not in the denominator.
	NotRead []AskNotRead `json:"not_read,omitempty"`
	// Domains is set for a vm query: the libvirt domains listed at the level,
	// which are its denominator (a vm line is read on the hypervisor, so a
	// domain is "known" whether or not the guest inside was read).
	Domains int `json:"domains,omitempty"`
	// Facts is how many facts (lines) of the census match the query, and
	// FactsOn on how many machines: "total=<facts> on <machines>". With
	// "not", both are the machines that lack it.
	Facts   int `json:"facts"`
	FactsOn int `json:"facts_on"`
	// Total is the machines the query matches as a whole, when the answer is
	// split into several facts (absent when it is a single line).
	Total *AskLine `json:"total,omitempty"`
	// Answers are the answer lines: one per distinct fact, or per value with `by`.
	Answers []AskLine `json:"answers"`
	// Notes say what qualifies the answer (a unit not asked with --unit, an
	// ordering with no package manager's rule).
	Notes []string `json:"notes,omitempty"`

	// printed are the lines the agent profile's text (ask v2) writes, in
	// its order: lean facts, rarest first (askv2.go). Not in --json, which
	// keeps Answers.
	printed []AskLine
	// sets are the lines of a by question written by the set of values each
	// machine has, when some machine has several (nil otherwise): the text
	// writes them instead when that leaves fewer lines without machines, or
	// is shorter.
	sets []AskLine
}

// AskNotRead is the machines a query could not be answered for, and the
// part of the census that was not read on them.
type AskNotRead struct {
	Area     string   `json:"area"`
	Machines []string `json:"machines"`
}

// AskResult is the whole --ask output of one call.
type AskResult struct {
	Taken    string      `json:"taken,omitempty"`
	Saved    string      `json:"saved,omitempty"`
	Reach    string      `json:"reach,omitempty"`
	Machines int         `json:"machines"`
	Complete bool        `json:"complete"`
	Asks     []AskAnswer `json:"asks"`

	hdr   FlatHdr
	Front *AskFront `json:"-"` // the front door's list, for the agent profile's header
	// why says why a machine of the census was not read, in the census's
	// words (askUnreadWhy), for the [u] line of ask v2.
	why map[string]string
}

// AskFront is what the agent profile's ask header says of the front door's
// list: how many machines, how many were read, where the answers came from.
type AskFront struct {
	Machines, Unread int
	Source, Age      string
	// From is the targets of the saved census the answer came from, when
	// they are more than the call's own (the call asked about part of them).
	From string
}

// headerTail is what the header says after source=: the saved census's age,
// and the targets it was taken on when they are more than the call's.
func (f *AskFront) headerTail() string {
	s := ""
	if f.Age != "" {
		s += " age=" + f.Age
	}
	if f.From != "" {
		s += " from=" + FlatQuote(f.From)
	}
	return s
}

// Failed says whether a query could not be answered as written (askAnswer.Error).
func (r AskResult) Failed() bool {
	for _, a := range r.Asks {
		if a.Error != "" {
			return true
		}
	}
	return false
}

// AskMachine is the machine a line counts for in an answer: its path — or,
// for a vm line, the DOMAIN it describes, as the by-fact view counts it.
func AskMachine(e FlatEntry) string {
	if e.Kind == "vm" && len(e.ID) > 0 {
		return e.Path + "/" + e.ID[0]
	}
	return e.Path
}

// askFact is the fact one matching line states in an answer: as the by-fact
// view prints it for a kind that is one fact per line; for a kind whose
// entity is the machine (machine, count, vm, health), the fields the query
// asked about, with the values this line has.
func (q *AskQuery) askFact(e FlatEntry) fact {
	if q.spec.Facts != factsPerField {
		// A port a container publishes folds its number, as in the digest —
		// unless the query named the port.
		fold := q.Kind == "port" && len(q.Pos) == 0
		if fs := factsOfOpts(e, fold); len(fs) == 1 {
			return fs[0]
		}
	}
	f := fact{kind: q.Kind}
	seen := map[string]bool{}
	for _, c := range q.conds {
		if c.Key.Field == "" || seen[c.Key.Field] {
			continue
		}
		seen[c.Key.Field] = true
		if v := e.Field(c.Key.Field); v != "" {
			f.fields = append(f.fields, FlatField{c.Key.Field, v})
		}
	}
	f.fields = q.spec.orderFields(f.fields)
	return f
}

// evalAsk answers one query over the flat entries of a census.
func evalAsk(q *AskQuery, es []FlatEntry, sc *askScope, facets Facets) AskAnswer {
	a := AskAnswer{Query: q.Raw, ReadAs: q.Echo, Level: sc.Name, Read: len(sc.Read), Unread: sortedKeys(sc.unread), UnreadAbove: sc.above, Answers: []AskLine{},
		Notes: append([]string{}, q.Notes...)}
	universe := askUniverse(q, sc, &a)
	maybe := askPartNotRead(q, es, universe, facets)
	matched, hit, natural := askMatches(q, es, universe)
	if len(maybe) > 0 {
		universe = a.setNotRead(universe, maybe, hit)
	}
	of := len(universe)
	line := func(text string, machines map[string]bool) AskLine {
		return AskLine{Fact: text, Count: len(machines), Of: of, Machines: sortedKeys(machines)}
	}
	if len(matched) == 0 {
		// Nothing matched. If that is because a token is not in the form this
		// census writes it (unit ssh for ssh.service), "0" — or, with "not",
		// "every machine" — would be a wrong answer that looks clean.
		if miss := askNearMiss(q, es); miss != nil {
			a.Error, a.Try = miss.Problem, miss.Try
			return a
		}
	}
	switch {
	case q.Not:
		absent := map[string]bool{}
		for m := range universe {
			if !hit[m] {
				absent[m] = true
			}
		}
		a.Answers = append(a.Answers, line(q.echo(), absent))
	case len(matched) == 0:
		a.Answers = append(a.Answers, line(q.echo(), nil))
	case q.by != nil:
		a.Answers = q.byAnswers(matched, of)
	default:
		a.Answers = append(a.Answers, q.factAnswers(matched, line)...)
		if len(a.Answers) != 1 {
			t := line(q.echo(), hit)
			a.Total = &t
		}
	}
	a.printed, a.sets = q.v2Printed(a, matched, sc, of)
	// How many facts match, on how many machines: the one number a reader
	// would otherwise add up from the lines (a machine can be on several).
	a.Facts, a.FactsOn = len(matched), len(hit)
	if q.Not {
		a.Facts, a.FactsOn = a.Answers[0].Count, a.Answers[0].Count
	}
	switch {
	case natural && q.Kind == "fw":
		// A firmware version is a vendor's string (V2.04 (0x01), 0B2QKXJ7):
		// no package manager's rule applies to it.
		a.Notes = append(a.Notes, "firmware versions ordered as plain version numbers (digits as numbers): a vendor's own scheme (letters, build codes) can order otherwise — check each line by hand")
	case natural:
		a.Notes = append(a.Notes, "ordered as plain version numbers (digits as numbers): the dpkg and rpm rules are implemented, no other manager's — check a boundary case by hand")
	}
	a.Notes = append(a.Notes, askFacetNotes(q, facets)...)
	return a
}

// askUniverse is the machines an answer may name: the machines read, the
// domains listed for a vm query (whose counts it sets on a), every machine
// of the level for a blind query.
func askUniverse(q *AskQuery, sc *askScope, a *AskAnswer) map[string]bool {
	universe := sc.Read
	switch q.Kind {
	case "vm":
		universe = sc.Domains
		a.Domains, a.Read, a.Unread, a.UnreadAbove = len(sc.Domains), len(sc.Domains), []string{}, sc.above
	case "blind":
		// A blind line is the statement that something was NOT read: every
		// machine of the level can have one, the unread ones above all.
		universe = map[string]bool{}
		for m := range sc.Read {
			universe[m] = true
		}
		for m := range sc.unread {
			universe[m] = true
		}
	}
	return universe
}

// askPartNotRead maps each machine of the universe whose part of the
// census this query is about could not be read to that part. "Not read"
// is a third state, never zero: such a machine is in an answer only when a
// line it DID report matches (that much is known); otherwise it is in
// neither side of the answer, out of the denominator, and named.
func askPartNotRead(q *AskQuery, es []FlatEntry, universe map[string]bool, facets Facets) map[string]string {
	var maybe map[string]string // machine → the part not read on it
	if q.Kind != "vm" && q.Kind != "blind" {
		for _, n := range notReadFor(q, es, universe, facets) {
			for _, m := range n.Machines {
				if maybe == nil {
					maybe = map[string]string{}
				}
				if maybe[m] == "" {
					maybe[m] = n.Area
				}
			}
		}
	}
	if q.Kind == "vm" && q.asksVMGPU() {
		for _, e := range es {
			if e.Kind != "vm" || len(e.ID) == 0 || vmGPURead(e) {
				continue
			}
			if m := AskMachine(e); universe[m] {
				if maybe == nil {
					maybe = map[string]string{}
				}
				maybe[m] = protocol.GuestGPUArea
			}
		}
	}
	return maybe
}

// asksVMGPU says whether a vm query is about the facet vms/gpu: a condition
// on, or a grouping by, guest_has_gpu or guest_gpu_type.
func (q *AskQuery) asksVMGPU() bool {
	if q.Kind != "vm" {
		return false
	}
	for _, c := range q.conds {
		if vmGPUFields[c.Key.Field] {
			return true
		}
	}
	return q.by != nil && vmGPUFields[q.by.Field]
}

// askMatches is the lines of the universe that match q, the machines they
// are on, and whether a comparison fell back to plain version order.
func askMatches(q *AskQuery, es []FlatEntry, universe map[string]bool) (matched []FlatEntry, hit map[string]bool, natural bool) {
	hit = map[string]bool{}
	for _, e := range es {
		m := AskMachine(e)
		if e.Kind != q.Kind || !universe[m] {
			continue
		}
		ok, n := q.matches(e)
		natural = natural || n
		if ok {
			matched = append(matched, e)
			hit[m] = true
		}
	}
	return matched, hit, natural
}

// setNotRead takes out of the universe the machines whose part was not read
// (maybe) and that no matching line names, lists them on a by part, and
// returns the machines that are left.
func (a *AskAnswer) setNotRead(universe map[string]bool, maybe map[string]string, hit map[string]bool) map[string]bool {
	kept, byArea := map[string]bool{}, map[string][]string{}
	for m := range universe {
		if area := maybe[m]; area != "" && !hit[m] {
			byArea[area] = append(byArea[area], m)
			continue
		}
		kept[m] = true
	}
	areas := make([]string, 0, len(byArea))
	for area := range byArea {
		areas = append(areas, area)
	}
	sort.Strings(areas)
	for _, area := range areas {
		sort.Strings(byArea[area])
		a.NotRead = append(a.NotRead, AskNotRead{Area: area, Machines: byArea[area]})
	}
	return kept
}

// factAnswers is one answer line per distinct fact of the matched lines,
// most machines first.
func (q *AskQuery) factAnswers(matched []FlatEntry, line func(string, map[string]bool) AskLine) []AskLine {
	var out []AskLine
	groups := map[string]*factGroup{}
	for _, e := range matched {
		f := q.askFact(e)
		text := f.String()
		if groups[text] == nil {
			groups[text] = &factGroup{f: f, machines: map[string]bool{}}
		}
		groups[text].machines[AskMachine(e)] = true
	}
	for _, g := range wildcardFacts(groups) {
		out = append(out, line(g.f.String(), g.machines))
	}
	sort.Slice(out, func(i, j int) bool {
		x, y := out[i], out[j]
		if x.Count != y.Count {
			return x.Count > y.Count
		}
		return x.Fact < y.Fact
	})
	return out
}

// whereKeys are, per kind, the keys that say WHERE a fact is rather than
// what it is: inside a container (a package read out of one, a port one
// publishes), or in another user's runtime (a rootless container, a user
// unit). A grouped line never drops them — a line without ctr= is about the
// machine itself — and never mixes facts that have one with facts that do
// not.
var whereKeys = map[string][]string{
	"pkg":  {"ctr", "scope", "owner", "ns", "pod"},
	"port": {"ctr", "owner"},
	"unit": {"scope"},
	"ctr":  {"scope"},
}

func isWhereKey(kind, key string) bool {
	for _, k := range whereKeys[kind] {
		if k == key {
			return true
		}
	}
	return false
}

// byAnswers groups the matching lines by the value of the query's `by` key:
// one line per value, most machines first, with the fields every line of
// the group shares. Lines with a where key (whereKeys) and lines without
// are separate groups of the same value; a where key every line of a group
// has stays on its line, as *(n) when the lines differ in it.
func (q *AskQuery) byAnswers(matched []FlatEntry, of int) []AskLine {
	type group struct {
		value    string
		machines map[string]bool
		lines    [][]FlatField // what each line states, positional tokens by name
	}
	groups := map[string]*group{}
	var order []string
	for _, e := range matched {
		v := q.by.Value(e)
		var mine []FlatField
		if q.spec.Facts != factsPerField {
			for p, id := range e.ID {
				if p < len(q.spec.Pos) && q.by.Pos != p {
					mine = append(mine, FlatField{q.spec.Pos[p].Name, id})
				}
			}
			if fs := factsOfOpts(e, false); len(fs) == 1 {
				for _, fl := range fs[0].fields {
					if fl.K != q.by.Field && fl.V != factSet {
						mine = append(mine, fl)
					}
				}
			}
		}
		key := v + "\x00"
		for _, fl := range mine {
			if isWhereKey(q.Kind, fl.K) {
				key += fl.K + ","
			}
		}
		if groups[key] == nil {
			groups[key] = &group{value: v, machines: map[string]bool{}}
			order = append(order, key)
		}
		groups[key].machines[AskMachine(e)] = true
		groups[key].lines = append(groups[key].lines, mine)
	}
	var out []AskLine
	for _, key := range order {
		g := groups[key]
		f := fact{kind: q.Kind, fields: []FlatField{{q.by.Name, g.value}}}
		// What every line of the group shares, so "which process, which
		// unit, which user" needs no second query: positional tokens by
		// name, then the fields a fact keeps. A where key is shared by
		// name: every line of the group has it.
		var shared []FlatField
		values := map[string]map[string]bool{}
		for i, mine := range g.lines {
			for _, m := range mine {
				if isWhereKey(q.Kind, m.K) {
					if values[m.K] == nil {
						values[m.K] = map[string]bool{}
					}
					values[m.K][m.V] = true
				}
			}
			if i == 0 {
				shared = append([]FlatField{}, mine...)
				continue
			}
			kept := shared[:0]
			for _, s := range shared {
				for _, m := range mine {
					if m == s || m.K == s.K && isWhereKey(q.Kind, s.K) {
						kept = append(kept, s)
						break
					}
				}
			}
			shared = kept
		}
		for i, s := range shared {
			if n := len(values[s.K]); n > 1 {
				shared[i].V = fmt.Sprintf("*(%d)", n)
			}
		}
		f.fields = append(f.fields, shared...)
		f.fields = append(f.fields, FlatField{"facts", strconv.Itoa(len(g.lines))})
		out = append(out, AskLine{Fact: f.String(), Count: len(g.machines), Of: of, Facts: len(g.lines), Machines: sortedKeys(g.machines)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Facts != out[j].Facts {
			return out[i].Facts > out[j].Facts
		}
		return out[i].Fact < out[j].Fact
	})
	return out
}

// ---------------------------------------------------------------- facets

// Facets is what a census was asked to collect beyond the default
// areas — what decides whether an empty answer means "none" or "not asked".
type Facets struct {
	Known bool   // false: the census does not say (an old file): nothing is refused
	Match string // the --vm-match the census was scoped by ("" = none)
	// Collect is the parts a narrowed census collected (nil = every part).
	Collect []string
	Health  bool
	Kernel  bool
	Pkgs    []string
	Units   []string
}

// FacetsOfReach reads the facets back out of a saved census's reach=
// (reachWithAsk wrote them: …+match=…+health+kernel+pkg=a,b+unit=x,y).
func FacetsOfReach(reach string) Facets {
	if reach == "" {
		return Facets{}
	}
	f := Facets{Known: true}
	rest := reach
	if i := strings.Index(rest, "+collect="); i >= 0 {
		f.Collect, rest = strings.Split(rest[i+len("+collect="):], ","), rest[:i]
	}
	if i := strings.Index(rest, "+match="); i >= 0 {
		// The glob list runs to the first facet marker after it (reachWithAsk
		// writes the facets after the filter, in this order).
		m := rest[i+len("+match="):]
		end := len(m)
		for _, mark := range []string{"+health", "+kernel", "+pkg=", "+unit="} {
			if j := strings.Index(m, mark); j >= 0 && j < end {
				end = j
			}
		}
		f.Match, rest = m[:end], rest[:i]+m[end:]
	}
	if i := strings.Index(rest, "+unit="); i >= 0 {
		f.Units, rest = strings.Split(rest[i+len("+unit="):], ","), rest[:i]
	}
	if i := strings.Index(rest, "+pkg="); i >= 0 {
		f.Pkgs, rest = strings.Split(rest[i+len("+pkg="):], ","), rest[:i]
	}
	f.Kernel = strings.HasSuffix(rest, "+kernel")
	rest = strings.TrimSuffix(rest, "+kernel")
	f.Health = strings.HasSuffix(rest, "+health")
	return f
}

// Flags are the census flags that collect these facets again, with one
// more (or one replaced: a --pkg / --unit list is given whole).
func (f Facets) Flags(add string) string {
	out := []string{"--guests"}
	if f.Match != "" {
		// The same scope as the census: never a wider one than was asked.
		out = append(out, "--vm-match "+shellQuote(f.Match))
	}
	name, _, _ := strings.Cut(add, " ")
	if f.Health && name != "--health" {
		out = append(out, "--health")
	}
	if f.Kernel && name != "--kernel" {
		out = append(out, "--kernel")
	}
	if len(f.Pkgs) > 0 && name != "--pkg" {
		out = append(out, "--pkg "+strings.Join(f.Pkgs, ","))
	}
	if len(f.Units) > 0 && name != "--unit" {
		out = append(out, "--unit "+strings.Join(f.Units, ","))
	}
	if add != "" {
		out = append(out, add)
	}
	return strings.Join(out, " ")
}

func hasGlob(s string) bool { return strings.ContainsAny(s, "*?") }

func contains(xs []string, x string) bool {
	for _, a := range xs {
		if a == x {
			return true
		}
	}
	return false
}

// askedName is the entity a query names — the positional token at pos, or
// its name=… condition ("" = none).
func (q *AskQuery) askedName(pos int) string {
	name := ""
	if q.Kind == "unit" && len(q.Pos) > 0 {
		// A unit line is "unit <scope> <unit>": the name is the last pattern
		// that is not a scope.
		if last := q.Pos[len(q.Pos)-1]; last != "system" && !strings.HasPrefix(last, "user:") {
			name = last
		}
	} else if len(q.Pos) > pos {
		name = q.Pos[pos]
	}
	for _, c := range q.conds {
		if c.Key.Pos == pos && c.Op == "=" && c.Val != "" && c.Val != "*" {
			name = c.Val
		}
	}
	return name
}

// ImpliedFacets is what a LIVE census must collect to answer the queries:
// the caller says what it wants to know, not which collection
// flags that takes — as it would over ssh. A pkg query names its package, a
// unit query its unit; kerr (and the kerr of count / machine) is --kernel;
// health and gpu are --health. A package asked by a glob cannot be
// collected (the census reads packages by exact name): that is an error
// naming the form to write — unless --pkg already says which to collect.
func ImpliedFacets(qs []*AskQuery, explicit Facets) (Facets, error) {
	out := explicit
	usesKey := func(q *AskQuery, names ...string) bool {
		for _, c := range q.conds {
			if contains(names, c.Key.Field) {
				return true
			}
		}
		return q.by != nil && contains(names, q.by.Field)
	}
	var pkgs, units []string
	for _, q := range qs {
		switch q.Kind {
		case "pkg":
			name := q.askedName(0)
			switch {
			case name != "" && !hasGlob(name):
				pkgs = append(pkgs, name)
			case len(explicit.Pkgs) == 0:
				problem := "a census reads packages by exact name, and this query names none"
				if name != "" {
					problem = fmt.Sprintf("a census reads packages by exact name, and %q is a pattern", name)
				}
				return out, &AskError{Query: q.Raw, Problem: problem + " — it cannot know which to collect",
					Valid: "pkg <exact name> …   (several packages: one --ask each, or --pkg a,b and then a pattern)",
					Try:   strings.Replace(q.Raw, firstNonEmpty(name, "pkg"), firstNonEmpty(strings.Trim(name, "*?"), "pkg <name>"), 1)}
			}
		case "unit":
			if name := q.askedName(1); name != "" && !hasGlob(name) {
				units = append(units, name)
			}
		case "kerr":
			out.Kernel = true
		case "count", "machine":
			out.Kernel = out.Kernel || usesKey(q, "kerr", "kring")
		case "health", "gpu", "gpu-mig":
			out.Health = true
		}
	}
	if len(pkgs) > 0 {
		merged, err := protocol.CleanPackageNames(append(append([]string{}, explicit.Pkgs...), pkgs...))
		if err != nil {
			return out, &Error{Code: "usage", Msg: "--ask: " + err.Error()}
		}
		out.Pkgs = merged
	}
	for _, u := range units {
		// A name that is not a unit name (unit ssh) is not collected: the
		// answer then says what the census has in its place.
		if merged, err := protocol.CleanUnitNames(append(append([]string{}, out.Units...), u)); err == nil {
			out.Units = merged
		}
	}
	return out, nil
}

// AskFacetError refuses a query about a facet the census did not collect: an
// empty answer there would read as "none", and it means "not asked". The
// error names the flag to add.
func AskFacetError(q *AskQuery, f Facets, live bool) error {
	if !f.Known {
		return nil
	}
	if len(f.Collect) > 0 {
		// A census narrowed to some parts holds nothing of the others: a
		// question about one is a new collection, never an answer of 0.
		for _, area := range q.CensusParts() {
			if !contains(f.Collect, area) {
				return &AskError{Query: q.Raw, Problem: fmt.Sprintf("this census was narrowed to %s, and the query is about its %s — an answer of 0 would mean \"not collected\", not \"none\"", strings.Join(f.Collect, ","), area),
					Run: "hauntty ask <the same targets> " + shellQuote(q.Raw) + "   (it collects what the question needs)"}
			}
		}
	}
	refuse := func(flag, what string) error {
		e := &AskError{Query: q.Raw, Problem: fmt.Sprintf("%s: a census has them only when it is taken with %s, and this one was not — an answer of 0 would mean \"not collected\", not \"none\"", what, flag)}
		if live {
			e.Run = "this same call with " + flag + " added"
		} else {
			// A saved census cannot collect anything; a live one collects
			// What the question needs by itself.
			e.Run = "ask a live census, which collects what a question needs by itself: hauntty inventory --each <your sessions> " + f.Flags("") + " --ask " + shellQuote(q.Raw)
		}
		return e
	}
	usesKey := func(names ...string) bool {
		for _, c := range q.conds {
			if contains(names, c.Key.Field) {
				return true
			}
		}
		return q.by != nil && contains(names, q.by.Field)
	}
	switch q.Kind {
	case "pkg":
		name := ""
		if len(q.Pos) > 0 {
			name = q.Pos[0]
		}
		for _, c := range q.conds {
			if c.Key.Pos == 0 && c.Op == "=" {
				name = c.Val
			}
		}
		switch {
		case hasGlob(name) || strings.ContainsAny(name, "[]"):
			// Packages are collected by name: a pattern cannot say which
			// packages were never asked, so "none match" would be a guess.
			return &AskError{Query: q.Raw, Problem: fmt.Sprintf("package %q is a pattern, and a census collects packages by name — machines without a match would include every machine whose matching package was never asked", name),
				Run: "the query with the package's name, e.g. " + shellQuote(strings.Replace(q.Raw, name, firstNonEmpty(strings.Trim(name, "*?[]"), "openssl"), 1))}
		case len(f.Pkgs) == 0:
			return refuse("--pkg "+firstNonEmpty(strings.Trim(name, "*?"), "<name>"), "pkg lines")
		case name != "" && !hasGlob(name) && !contains(f.Pkgs, name):
			return refuse("--pkg "+strings.Join(append(append([]string{}, f.Pkgs...), name), ","),
				fmt.Sprintf("package %q (this census asked for %s)", name, strings.Join(f.Pkgs, ",")))
		}
	case "kerr":
		if !f.Kernel {
			return refuse("--kernel", "kerr lines")
		}
	case "machine", "count":
		if !f.Kernel && usesKey("kerr", "kring") {
			return refuse("--kernel", "kerr= and kring=")
		}
	case "health", "gpu", "gpu-mig":
		if !f.Health {
			return refuse("--health", q.Kind+" lines")
		}
	}
	return nil
}

// askFacetNotes qualifies an answer the census can only partly give: a unit
// that was not named with --unit is listed only while it runs (and is not
// stock) or has failed, so its absence is not "inactive".
func askFacetNotes(q *AskQuery, f Facets) []string {
	if q.Kind != "unit" || !f.Known {
		return nil
	}
	name := ""
	if len(q.Pos) > 0 {
		name = q.Pos[len(q.Pos)-1]
	}
	for _, c := range q.conds {
		if c.Key.Pos == 1 && c.Op == "=" {
			name = c.Val
		}
	}
	if name == "" || hasGlob(name) || contains(f.Units, name) || name == "system" || strings.HasPrefix(name, "user:") {
		return nil
	}
	return []string{fmt.Sprintf("%s was not asked with --unit: the census lists a unit only while it runs (and is not part of the base system) or has failed — a machine without a line is not known to have it inactive or absent. For that, take the census with --unit %s",
		name, name)}
}

// ------------------------------------------------------------- rendering

// RunAsks answers every query over one census.
func RunAsks(qs []*AskQuery, doc Doc, saved, level string) (AskResult, error) {
	es := doc.Entries()
	sc, err := askLevelOf(es, level)
	if err != nil {
		return AskResult{}, err
	}
	facets := FacetsOfReach(doc.Reach)
	r := AskResult{Taken: doc.Taken(), Saved: saved, Reach: doc.Reach, Complete: true, Asks: []AskAnswer{}, hdr: doc.FlatHdr(saved), why: askUnreadWhy(es)}
	for _, e := range es {
		switch e.Kind {
		case "machine":
			r.Machines++
			if e.Field("censused") == "false" {
				r.Complete = false // a machine that was not read is not complete, blind line or not
			}
		case "blind":
			r.Complete = false
		}
	}
	for _, q := range qs {
		if e := q.refusal; e != nil {
			r.Asks = append(r.Asks, AskAnswer{Query: q.Raw, Error: e.Problem, Valid: e.Valid, Try: e.Try, Run: e.Run, See: e.See,
				Unread: []string{}, Answers: []AskLine{}})
			continue
		}
		r.Asks = append(r.Asks, evalAsk(q, es, sc, facets))
	}
	return r, nil
}

// AskListed is the machine list of an answer line: ALWAYS "   on:" and the
// machines that satisfy it, however many — never "except:". An answer is
// copied into a report, and a list that has to be inverted first is exactly
// the mistake an absence query exists to prevent. (The by-fact digest keeps
// its except: rule: there the majority is the background, here every line is
// the answer.) No list only when no machine matches.
func AskListed(l AskLine, o FactOpts) string {
	if l.Count == 0 {
		return ""
	}
	return "   on: " + machineList(l.Machines, o)
}

// WriteAsks prints the answers:
//
//	# hauntty census ask v1 taken=… machines=… complete=… saved=… reach=… asks=N
//	# ask 1: <query>   level=guests read=388 unread=8
//	200/388 <fact>   on: <machines>
//	unread: 8   <machines>   (not checked: say so)
func WriteAsks(w io.Writer, r AskResult, o FactOpts) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	if AskTextVersion(o) == askVersionV2 {
		writeAsksV2(bw, r, o)
		return
	}
	// The agent profile's front door: a header that is counts only (the
	// file and the reach are in --json), and an unread block shared by
	// several answers printed once, labelled [u1], each answer's header
	// naming it.
	compact := o.Compact && r.Front != nil
	fmt.Fprintln(bw, askHeader(r, askVersion, compact))
	// The unread blocks: each answer's, and the label of one that several
	// answers share (compact only).
	blocks := make([]string, len(r.Asks))
	uses := map[string]int{}
	for i, a := range r.Asks {
		if a.Error == "" {
			blocks[i] = unreadBlock(a, o)
			if blocks[i] != "" {
				uses[blocks[i]]++
			}
		}
	}
	label := map[string]string{}
	if compact {
		for _, b := range blocks {
			if b != "" && uses[b] > 1 && label[b] == "" {
				label[b] = fmt.Sprintf("u%d", len(label)+1)
				fmt.Fprintf(bw, "[%s] %s", label[b], b)
			}
		}
	}
	for i, a := range r.Asks {
		scope := fmt.Sprintf("level=%s read=%d unread=%d", a.Level, a.Read, len(a.Unread))
		if a.Domains > 0 {
			scope = fmt.Sprintf("level=%s domains=%d", a.Level, a.Domains)
			if len(a.Unread) > 0 {
				scope += fmt.Sprintf(" unread=%d", len(a.Unread))
			}
		}
		if compact && a.Level == "all" {
			scope = strings.TrimPrefix(scope, "level=all ")
		}
		if a.ReadAs != "" {
			scope = "read_as=" + FlatQuote(a.ReadAs) + " " + scope
		}
		if l := label[blocks[i]]; l != "" {
			scope += " [" + l + "]"
		}
		if a.Error == "" {
			scope += fmt.Sprintf("   total=%d on %d", a.Facts, a.FactsOn)
		}
		if a.Level == "" {
			scope = "" // refused before it was evaluated: it is about no level
		}
		// The answer's name, and nothing else that numbers it: a position
		// beside a handle would be two numbers for one answer.
		fmt.Fprintln(bw, strings.TrimRight(fmt.Sprintf("# %s %s   %s", askName(a, i), a.Query, scope), " "))
		if a.Error != "" {
			// Not an answer: no count line, so nothing here can be read as "none".
			writeAskError(bw, a, o.Retry, r.Saved)
			continue
		}
		width := 1
		for _, l := range append(a.Answers, AskLine{Count: a.Read, Of: a.Read}) {
			for _, n := range []int{l.Count, l.Of} {
				if d := len(strconv.Itoa(n)); d > width {
					width = d
				}
			}
		}
		put := func(l AskLine) {
			fmt.Fprintf(bw, "%*d/%-*d %s%s\n", width, l.Count, width, l.Of, l.Fact, AskListed(l, o))
		}
		if a.Total != nil {
			put(*a.Total)
			fmt.Fprintln(bw, "# the same machines, by what each one's line says (a machine can be on several lines):")
		}
		head, tail := askShown(len(a.Answers), o.All)
		for k, l := range a.Answers {
			if k >= head && k < len(a.Answers)-tail {
				if k == head {
					_, _ = bw.WriteString(askHiddenLine(a.Answers[head : len(a.Answers)-tail]))
				}
				continue
			}
			if a.Handle != "" && len(a.Answers) > 1 {
				// Several lines: each has its own name, [a1.2].
				fmt.Fprintf(bw, "[%s.%d] ", a.Handle, k+1)
			}
			put(l)
		}
		if blocks[i] != "" && label[blocks[i]] == "" {
			if a.Handle != "" && len(a.Unread) > 0 {
				// Its own name, as fill writes it: {{a1.u}}.
				fmt.Fprintf(bw, "[%s.u] ", a.Handle)
			}
			_, _ = bw.WriteString(blocks[i])
		}
		for _, n := range a.Notes {
			fmt.Fprintln(bw, "# note: "+n)
		}
	}
	// A call that answered some of its questions says so once, last: the
	// answers above stand, and the exit status is not 0.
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

// askName is how an answer's header names it: its handle ([a3]), or its
// position (ask 3:) in a one-shot, which leaves no handle behind.
func askName(a AskAnswer, i int) string {
	if a.Handle != "" {
		return "[" + a.Handle + "]"
	}
	return fmt.Sprintf("ask %d:", i+1)
}

// writeAskError writes an answer that is not one: the problem, what is
// valid there, what to run instead (about the call's targets when there
// are some) and, for a kind or key that does not exist, the command that
// lists them all.
func writeAskError(w io.Writer, a AskAnswer, targets, saved string) {
	fmt.Fprintf(w, "error: %s — not answered\n", FlatNote(a.Error))
	if a.Valid != "" {
		fmt.Fprintf(w, "  valid: %s\n", FlatNote(a.Valid))
	}
	instead := ""
	switch {
	case a.Run != "" && targets != "":
		instead = strings.ReplaceAll(a.Run, SameTargets, targets)
	case a.Run != "":
		instead = a.Run
	case a.Try != "":
		instead = askRetry(targets, saved, a.Try)
	}
	if instead != "" {
		fmt.Fprintf(w, "  run instead: %s\n", FlatNote(instead))
	}
	if a.See != "" {
		fmt.Fprintf(w, "  %s%s\n", AskSeeLabel, FlatNote(a.See))
	}
}

// askShown is how many answer lines of n are printed from the top (most
// machines) and from the bottom (fewest machines). Over askFactsMax, half
// the cap is spent on each end: the most common values are the overview,
// the rarest are what an audit looks for (an outdated image, a stray
// listener). With all, every line is printed.
func askShown(n int, all bool) (head, tail int) {
	if all || n <= askFactsMax {
		return n, 0
	}
	head = askFactsMax / 2
	return head, askFactsMax - head
}

// askHiddenLine is the line printed between the two ends of a capped
// answer: how many lines are not listed, on how many machines, and how to
// get them.
func askHiddenLine(hidden []AskLine) string {
	machines := map[string]bool{}
	for _, l := range hidden {
		for _, m := range l.Machines {
			machines[m] = true
		}
	}
	return fmt.Sprintf("# … +%d more lines on %d machines, between the lines above (the most machines) and below (the fewest): --all lists them, --json has them all\n",
		len(hidden), len(machines))
}

// unreadBlock is the lines that name what an answer could not read: the
// machines not read and why, the ones above the level, the ones whose part
// asked about was not read ("" when it read everything).
func unreadBlock(a AskAnswer, o FactOpts) string {
	var b strings.Builder
	if len(a.Unread) > 0 {
		fmt.Fprintf(&b, "unread: %d   %s   (not checked: say so)\n", len(a.Unread), machineList(a.Unread, o))
	}
	for _, n := range a.UnreadWhy {
		fmt.Fprintf(&b, "  unread reason=%s: %d   %s\n", FlatQuote(FlatNote(n.Area)), len(n.Machines), machineList(n.Machines, o))
	}
	if len(a.UnreadAbove) > 0 {
		fmt.Fprintf(&b, "unread above: %d   %s   (not read, so the machines under it are unknown: say so)\n", len(a.UnreadAbove), machineList(a.UnreadAbove, o))
	}
	for _, n := range a.NotRead {
		fmt.Fprintf(&b, "unread (%s): %d   %s   (read, but not their %s: not checked, say so)\n", n.Area, len(n.Machines), machineList(n.Machines, o), n.Area)
	}
	return b.String()
}

// askRetry is the command that asks a corrected query: about the targets
// of the front-door call being answered when there is one, else offline,
// from the census that was just taken (or loaded).
func askRetry(targets, saved, query string) string {
	if targets != "" {
		return "hauntty ask " + targets + " " + shellQuote(query)
	}
	if saved == "" {
		return "--ask " + shellQuote(query)
	}
	return "hauntty inventory --from " + saved + " --ask " + shellQuote(query)
}

// kindForm is a kind's line as a reader writes it: "port <tcp|udp>/<port> <process>".
func kindForm(spec *kindSpec) string {
	parts := []string{spec.Name}
	for _, p := range spec.Pos {
		form := p.Form
		switch {
		case form == "" || form == "quoted":
			form = "<" + p.Name + ">"
		case strings.Contains(form, " | "):
			form = "(" + form + ")"
		}
		parts = append(parts, form)
	}
	return strings.Join(parts, " ")
}

// askNearMiss explains a query that matched NO line because one of its
// tokens is not in the form this census writes it. For every literal token —
// a positional pattern, or the value of a key=value — it asks: does ANY line
// of the kind, anywhere in the census, have it? If none does, but lines have
// a value this token is a part of, or differs from only in case, the query
// is refused with the token, the form the kind takes and a query that works.
// A token that is simply not there (nothing near it either) is a genuine
// zero, and nil is returned.
func askNearMiss(q *AskQuery, es []FlatEntry) *AskError {
	type slot struct {
		tok    string
		values func(e FlatEntry) []string
		what   string
		fix    func(with string) string
	}
	var slots []slot
	for _, pat := range q.Pos {
		if hasGlob(pat) {
			continue
		}
		slots = append(slots, slot{tok: pat, what: "a " + q.Kind + " line is written: " + kindForm(q.spec),
			values: func(e FlatEntry) []string { return e.ID },
			fix:    func(with string) string { return replaceWord(q.echo(), pat, quoteAskToken(with)) }})
	}
	for _, c := range q.conds {
		if c.Op != "=" || c.Val == "" || hasGlob(c.Val) {
			continue
		}
		if _, numeric := parseNumber(c.Val); numeric {
			continue
		}
		slots = append(slots, slot{tok: c.Val, what: "the values " + c.Key.Name + "= has",
			values: func(e FlatEntry) []string {
				v := c.Key.Value(e)
				if v == "" {
					return nil
				}
				if c.Key.isList(q.spec) {
					return append(strings.Split(v, ","), v)
				}
				return []string{v}
			},
			fix: func(with string) string {
				return replaceWord(q.echo(), c.Val, quoteAskToken(with))
			}})
	}
	for _, sl := range slots {
		exact := false
		near := map[string]bool{}
		low := strings.ToLower(sl.tok)
		for _, e := range es {
			if e.Kind != q.Kind {
				continue
			}
			for _, v := range sl.values(e) {
				switch lv := strings.ToLower(v); {
				case v == sl.tok:
					exact = true
				case lv == low, wholePart(lv, low):
					near[v] = true
				}
			}
		}
		if exact || len(near) == 0 {
			continue // the token exists (the zero is real), or nothing is like it
		}
		have := sortedKeys(near)
		try := sl.fix("*" + sl.tok + "*")
		if len(have) == 1 {
			try = sl.fix(have[0]) // written as a flat token: quoted when it needs to be
		}
		shown := make([]string, 0, len(have))
		for i, v := range have {
			if i == 6 {
				shown = append(shown, fmt.Sprintf("… (%d in all)", len(have)))
				break
			}
			shown = append(shown, untrustedToken(v))
		}
		return &AskError{Query: q.Raw, Try: try,
			Problem: fmt.Sprintf("%q is in no %s line as written, so \"0 machines\" would not mean \"none\" — this census has %s (%s)", sl.tok, q.Kind, strings.Join(shown, ", "), sl.what)}
	}
	return nil
}

// untrustedToken writes a value the machine reported (a guest's OS id, a
// process name) inside a line hauntty prints: quoted as a flat token, so a
// line break or a forged "run instead:" in it stays inside the quotes, and
// cut at 60 bytes.
func untrustedToken(v string) string {
	if len(v) > 60 {
		v = v[:60] + "…"
	}
	return FlatQuote(v)
}

// wholePart says whether part stands in s as a whole piece: delimited on
// both sides by the string's end or by a character that is not a letter or
// a digit. "ssh" is a whole part of "ssh.service", "4444" of "tcp/4444",
// "redis" of "docker.io/library/redis:7" — but "tcp/80" is not one of
// "tcp/8080", nor "web" of "web1": those are different names, and a query
// for them that finds nothing has found nothing.
func wholePart(s, part string) bool {
	alnum := func(c byte) bool { return isDigit(c) || isAlpha(c) }
	for from := 0; from < len(s) && part != ""; {
		i := strings.Index(s[from:], part)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(part)
		if (i == 0 || !alnum(s[i-1])) && (end == len(s) || !alnum(s[end])) {
			return true
		}
		from = i + 1
	}
	return false
}

// quoteAskToken writes a token so that a query reads it back as one token.
func quoteAskToken(s string) string {
	if strings.ContainsAny(s, " \"") {
		return strconv.Quote(s)
	}
	return s
}

// ------------------------------------------------------ not read, per kind

// AskAreas are the parts of a census a query reads: the blind-line areas
// that, when a machine has one, mean its answer is not known there.
func (q *AskQuery) AskAreas() []string {
	fieldArea := func(f string) string {
		switch {
		case f == "ctr.restarted":
			return protocol.ContainerStateArea
		case f == "ctr" || strings.HasPrefix(f, "ctr."):
			return "containers"
		case f == "port.tcp":
			return "ports"
		case f == "unit.failed":
			return "units"
		case f == "kerr" || f == "kring":
			return "kernel"
		case f == "vm":
			return "vms"
		}
		return ""
	}
	var keys []string
	for _, c := range q.conds {
		keys = append(keys, c.Key.Field)
	}
	if q.by != nil {
		keys = append(keys, q.by.Field)
	}
	var out []string
	add := func(a string) {
		if a != "" && !contains(out, a) {
			out = append(out, a)
		}
	}
	switch q.Kind {
	case "bmc", "hw", "fw":
		add(BMCArea) // a report joined to the machine, or nothing known
	case "port":
		add("ports")
		for _, k := range keys {
			if k == "ctr" || k == "owner" {
				add("containers") // the join is only as good as the container list
			}
		}
	case "ctr":
		add("containers")
		for _, k := range keys {
			if k == "os" || k == "pkg" {
				add("containers/os") // read out of each container's root
			}
			if ctrStateFields[k] {
				add(protocol.ContainerStateArea) // the runtime's inspect
			}
		}
	case "unit":
		add("units")
	case "pkg":
		// A pkg line is about the machine itself, or (ctr=) about one of
		// its containers: the query needs whichever kind of line it can
		// match.
		host, inCtr := q.pkgLinesAsked()
		if host {
			add("packages")
		}
		if inCtr {
			add("packages/containers")
		}
	case "kerr":
		add("kernel")
	case "health":
		add("health")
	case "gpu", "gpu-mig":
		add("gpus")
	case "svc":
		add("k8s")
	case "count":
		if len(keys) == 0 {
			for _, a := range []string{"containers", "ports", "units", "vms"} {
				add(a)
			}
		}
		for _, k := range keys {
			add(fieldArea(k))
		}
	case "machine":
		for _, k := range keys {
			if a := fieldArea(k); a == "kernel" {
				add(a)
			}
		}
	}
	return out
}

// facetOf maps a blind area that is a FACET of other lines to the part
// those lines are read from. containers/os is the OS and package manager of
// containers that are listed (the os= and pkg= of their ctr lines);
// packages/containers is the packages read inside them (pkg lines with
// ctr=). A blind line over a facet leaves the part's own lines read; a
// blind line over the part leaves its facets unread.
var facetOf = map[string]string{
	"containers/os":       "containers",
	"packages/containers": "containers/os",
	// containers/state is the restart count and policy, the exit status,
	// the addresses and networks of listed containers (ctrStateFields),
	// read by the same call per scope as the list.
	protocol.ContainerStateArea: "containers",
	// vms/gpu is which domains a GPU is given to (guest_has_gpu=,
	// guest_gpu_type= of the vm lines), read from each domain's definition
	// with the GPU census: a blind line over it leaves the vm lines read.
	protocol.GuestGPUArea: "vms",
}

// ctrStateFields are the fields of a ctr line the containers/state facet
// states. restarts= is on every line whose facet was read; the others only
// where the source gives them (ctrStateRead).
var ctrStateFields = map[string]bool{"restarts": true, "restart": true, "exit": true, "ip": true, "net": true}

// vmGPUFields are the fields of a vm line the vms/gpu facet states
// (protocol.GuestGPUArea): which domains a GPU is given to. guest_has_gpu=
// is on every vm line whose facet was read (vmGPURead), yes or no.
var vmGPUFields = map[string]bool{"guest_has_gpu": true, "guest_gpu_type": true}

// vmGPURead says whether a vm line's GPU facet was read: a line without
// guest_has_gpu= (a census without --health, a definition libvirt would
// not give) cannot answer a question about it. Absent there is "not read",
// never "no".
func vmGPURead(e FlatEntry) bool { return e.Field("guest_has_gpu") != "" }

// ctrStateRead says whether a ctr line's state facet was read as far as a
// question needs it: its restart count (restarts=) for a question about the
// count; with the policy beside it (restart=, which every source that
// reads the rest also gives) for a question about the policy, the exit
// status, the addresses or the networks. A line read without them (from a
// container store, by an older census; crictl gives the count alone)
// cannot answer: absent there is "not read", never "none".
func ctrStateRead(e FlatEntry, full bool) bool {
	return e.Field("restarts") != "" && (!full || e.Field("restart") != "")
}

// pkgLinesAsked says which pkg lines a pkg query can match: the machine's
// own (no ctr=), and those of its containers (ctr=<name>). A condition on a
// where key that a line without one fails (ctr=*, scope=podman/*) rules out
// the machine's own; ctr= (or ctr!=*) rules out the containers'.
func (q *AskQuery) pkgLinesAsked() (host, inCtr bool) {
	host, inCtr = true, true
	for _, c := range q.conds {
		if !isWhereKey("pkg", c.Key.Field) {
			continue
		}
		if ok, _ := c.matches(q.spec, FlatEntry{Kind: "pkg"}); !ok {
			host = false
		}
		if c.Key.Field == "ctr" && (c.Op == "=" && c.Val == "" || c.Op == "!=" && c.Val == "*") {
			inCtr = false
		}
	}
	return host, inCtr
}

// CensusParts are the parts of a census (protocol.CensusAreas) a query
// reads: its areas, and every part each is read through (facetOf). A
// container's OS is a part of its own, read through the containers; a
// package inside a container is read with that OS, so it needs both.
func (q *AskQuery) CensusParts() []string {
	var out []string
	for _, a := range q.AskAreas() {
		for ; a != ""; a = facetOf[a] {
			if contains(protocol.CensusAreas, a) && !contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// FacetArea says whether a blind area is a facet of other lines (facetOf):
// a blind line over it leaves those lines read.
func FacetArea(area string) bool { return facetOf[area] != "" }

// blindCovers says whether a blind line's area (one or several, comma-
// joined; "census" is all of it) covers a part of the census. A part covers
// the collectors under it (containers/podman-system is a part of
// containers) but not its facets (facetOf); a facet is covered by whatever
// covers the part it is read through.
func blindCovers(blindArea, area string) bool {
	for _, b := range strings.Split(blindArea, ",") {
		for part := area; part != ""; part = facetOf[part] {
			if b == part || b == "census" || strings.HasPrefix(b, part+"/") && facetOf[b] == "" || part == "containers" && b == "cri" {
				return true
			}
		}
	}
	return false
}

// notReadFor lists, per part of the census, the machines of the universe
// for which a query cannot be answered: a blind line over that part, or a
// facet that was collected for the census and is missing on that machine
// (no kerr= on its machine line, no line for the package asked, no health
// line). Ordered by area.
func notReadFor(q *AskQuery, es []FlatEntry, universe map[string]bool, facets Facets) []AskNotRead {
	areas := q.AskAreas()
	if len(areas) == 0 {
		return nil
	}
	pkgName := ""
	if q.Kind == "pkg" {
		pkgName = q.askedName(0)
	}
	blind := map[string]map[string]bool{} // area → machines
	hasKerr, hasPkg, hasHealth, hasBMC := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	// A question about a container's policy, exit status, addresses or
	// networks needs more of the state facet than one about its count.
	stateFull := false
	for _, c := range q.conds {
		stateFull = stateFull || q.Kind == "ctr" && ctrStateFields[c.Key.Field] && c.Key.Field != "restarts"
	}
	if q.by != nil && q.Kind == "ctr" && ctrStateFields[q.by.Field] && q.by.Field != "restarts" {
		stateFull = true
	}
	for _, e := range es {
		m := e.Path
		if !universe[m] {
			continue
		}
		switch e.Kind {
		case "machine":
			// A machine whose own census was narrowed without a part (or a
			// part it is read through) did not read it, whatever the census
			// as a whole collected: a hypervisor that is not a target reads
			// only its domain list.
			if parts := e.Field("collected"); parts != "" {
				have := strings.Split(parts, ",")
				for _, a := range areas {
					for part := a; part != ""; part = facetOf[part] {
						if contains(protocol.CensusAreas, part) && !contains(have, part) {
							if blind[a] == nil {
								blind[a] = map[string]bool{}
							}
							blind[a][m] = true
							break
						}
					}
				}
			}
			if e.Field("kerr") != "" {
				hasKerr[m] = true
			}
		case "blind":
			if len(e.ID) == 0 {
				continue
			}
			for _, a := range areas {
				if blindCovers(e.ID[0], a) {
					if blind[a] == nil {
						blind[a] = map[string]bool{}
					}
					blind[a][m] = true
				}
			}
		case "pkg":
			if e.Field("ctr") == "" && len(e.ID) > 0 && (pkgName == "" || hasGlob(pkgName) || e.ID[0] == pkgName) {
				hasPkg[m] = true
			}
		case "health":
			hasHealth[m] = true
		case "bmc":
			hasBMC[m] = true
		case "ctr":
			if contains(areas, protocol.ContainerStateArea) && !ctrStateRead(e, stateFull) {
				if blind[protocol.ContainerStateArea] == nil {
					blind[protocol.ContainerStateArea] = map[string]bool{}
				}
				blind[protocol.ContainerStateArea][m] = true
			}
		}
	}
	missing := func(area string, have map[string]bool) {
		for m := range universe {
			if !have[m] {
				if blind[area] == nil {
					blind[area] = map[string]bool{}
				}
				blind[area][m] = true
			}
		}
	}
	for _, a := range areas {
		switch {
		case a == "kernel" && facets.Known && facets.Kernel:
			missing(a, hasKerr)
		case a == "packages" && facets.Known && len(facets.Pkgs) > 0 && (pkgName == "" || hasGlob(pkgName) || contains(facets.Pkgs, pkgName)):
			// A package the census asked for, with no line on a machine: its
			// packages were not read there (an asked package that is not
			// installed has its own line, status=absent).
			missing(a, hasPkg)
		case a == "health" && facets.Known && facets.Health:
			missing(a, hasHealth)
		case a == BMCArea:
			// No report joined: nothing is known of its hardware, which is
			// not the same as none (a guest has no BMC of its own).
			missing(a, hasBMC)
		}
	}
	var out []AskNotRead
	for _, a := range areas {
		if len(blind[a]) > 0 {
			out = append(out, AskNotRead{Area: a, Machines: sortedKeys(blind[a])})
		}
	}
	return out
}

// AskOperators are the comparison operators a condition may use, longest
// first.
func AskOperators() []string { return append([]string(nil), askOps...) }

// MachineReading is what one query reads on one machine of a list.
type MachineReading struct {
	Read    bool     // the machine was read (for a vm query: its domain was listed)
	NotRead string   // why the part of it the query is about was not read ("" = it was)
	Facts   []string // the lines that match, as an answer states them, in census order
}

// ReadEach evaluates a query machine by machine over the lines of a census,
// every level together: what it reads on each machine of paths.
func ReadEach(q *AskQuery, es []FlatEntry, facets Facets, paths []string) (map[string]MachineReading, error) {
	sc, err := askLevelOf(es, "all")
	if err != nil {
		return nil, err
	}
	a := evalAsk(q, es, sc, facets)
	out := make(map[string]MachineReading, len(paths))
	for _, p := range paths {
		r := MachineReading{Read: sc.Read[p]}
		if q.Kind == "vm" {
			r.Read = sc.Domains[p]
		}
		out[p] = r
	}
	for _, n := range a.NotRead {
		for _, m := range n.Machines {
			if r, ok := out[m]; ok {
				r.NotRead = "its " + n.Area + " were not read"
				out[m] = r
			}
		}
	}
	for _, e := range es {
		if e.Kind != q.Kind {
			continue
		}
		if ok, _ := q.matches(e); ok {
			m := AskMachine(e)
			if r, ok := out[m]; ok {
				r.Facts = append(r.Facts, q.askFact(e).String())
				out[m] = r
			}
		}
	}
	return out, nil
}

// CardBudget is the most bytes the card (WriteAskCard) may print, held by
// its tests. It was 1,023 until the container-state keys (restarts restart
// exit ip net bind, ctr.restarted) took the card to 1,062; the texts that
// name the card say "about 1 KiB". The BMC kinds (bmc, hw, fw) took it to
// 1,313.
const CardBudget = 1344

// WriteAskCard writes every kind of the census and its keys, the operators
// and the grammar, from the registry: enough to write any query without the
// contract, in about 1 KiB (CardBudget). A kind's positional tokens come
// first, in their order (a query may give them bare); each is also a key by
// its name, and "name" is the one that names the thing.
func WriteAskCard(w io.Writer) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	fmt.Fprintln(bw, "# [not] <kind> [<pos>...] [<key><op><value>...] [by <key>]")
	fmt.Fprintf(bw, "# ops %s; globs * ?; key= absent, key=* present; <pos> are keys too, name is the naming one\n", strings.Join(askOps, " "))
	for _, kind := range AskKinds() {
		spec := kindOf(kind)
		line := kind
		pos := map[string]bool{"name": len(spec.Pos) > 0}
		for _, p := range spec.Pos {
			line += " <" + p.Name + ">"
			pos[p.Name] = true
		}
		var rest []string
		for _, k := range askKeys(spec) {
			if !pos[k] {
				rest = append(rest, k)
			}
		}
		fmt.Fprintf(bw, "%s: %s\n", line, strings.Join(rest, " "))
	}
	fmt.Fprintf(bw, "# no such fact: %s\n", strings.Replace(askRunForm, SameTargets, "<targets>", 1))
}
