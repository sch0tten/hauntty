package census

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// Agreements: what the operator has declared normal (contract "agreements
// V1").
//
// An agreement is a list of rules in the --ask grammar, one per line:
//
//	allow  <query>   matching lines are normal: never listed
//	every  <query>   normal when a machine has a matching line: list the machines that do not
//	no     <query>   normal when no line matches: list the lines and machines that do
//
// With agreements loaded the digest opens with their verdict, then prints
// only what breaks them and whatever no rule covers. The tool never writes
// or widens an agreement on its own, and "most machines do it" is never an
// agreement: only a line the operator wrote is.

var agreeVerbs = []string{"allow", "every", "no"}

// AgreeRule is one rule of an agreement: its verb, its query, and the file
// and line it was written on.
type AgreeRule struct {
	Verb  string
	Query string
	File  string
	Line  int
	q     *AskQuery // the query as written
	not   *AskQuery // every: "not <query>" — the machines that break it
}

func (r AgreeRule) String() string { return r.Verb + " " + r.Query }

// agreeVerdict is one rule judged against one level of a census.
type agreeVerdict struct {
	Verb   string    `json:"verb"`
	Query  string    `json:"query"`
	Holds  bool      `json:"holds"`
	Broken []AskLine `json:"broken"`            // what breaks it: lines and machines (no), machines (every)
	Left   int       `json:"allowed,omitempty"` // allow: lines left out of the digest
	// NotRead are read machines the rule could not be judged on: the part of
	// the census it is about was not read there. Never counted as holding.
	NotRead []AskNotRead `json:"not_read,omitempty"`
	// NotJudged says why the rule was not judged at all: the census did not
	// collect what it is about. Neither holding nor broken.
	NotJudged string `json:"not_judged,omitempty"`
}

// AgreeResult is the verdict of the agreements on one census.
type AgreeResult struct {
	File      string         `json:"file"`
	Level     string         `json:"level"`
	Read      int            `json:"read"`
	Unread    []string       `json:"unread"` // not judged, by any rule
	Rules     []agreeVerdict `json:"rules"`
	Uncovered []AskLine      `json:"uncovered"` // facts no rule covers

	rules []AgreeRule
}

// ParseAgreement reads one agreement file. A rule that does not parse fails
// the whole call — before any probe — with its line number and the
// corrected form.
func ParseAgreement(file, text string) ([]AgreeRule, error) {
	var rules []AgreeRule
	for i, raw := range strings.Split(text, "\n") {
		line := raw
		if at := strings.Index(line, "#"); at == 0 || at > 0 && (line[at-1] == ' ' || line[at-1] == '\t') {
			line = line[:at]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		bad := func(problem, try string) error {
			msg := fmt.Sprintf("%s line %d: %s\n  the line: %s", file, i+1, problem, strings.TrimSpace(raw))
			if try != "" {
				msg += "\n  write instead: " + try
			}
			return &Error{Code: "agreement_invalid", Msg: msg, Hint: "nothing was probed: fix the line (or run with --no-agree)"}
		}
		verb, query, _ := strings.Cut(line, " ")
		query = strings.TrimSpace(query)
		if !contains(agreeVerbs, verb) {
			try := ""
			if n := nearest(verb, agreeVerbs); n != "" {
				try = n + " " + query
			} else if _, err := ParseAsk(line); err == nil {
				try = "allow " + line + "   (or: every … / no …)"
			}
			return nil, bad(fmt.Sprintf("a rule starts with allow, every or no — not %q", verb), try)
		}
		q, err := ParseAsk(query)
		if err != nil {
			var ae *AskError
			if errors.As(err, &ae) {
				try := ""
				if ae.Try != "" {
					try = verb + " " + ae.Try
				}
				return nil, bad(ae.Problem, try)
			}
			return nil, bad(err.Error(), "")
		}
		switch {
		case q.Not:
			other := map[string]string{"allow": "no", "every": "no", "no": "every"}[verb]
			return nil, bad(`a rule's query is positive: the verb says which way it cuts`, other+" "+strings.TrimSpace(strings.TrimPrefix(query, "not")))
		case q.by != nil:
			return nil, bad(`"by" groups an answer; a rule has nothing to group`, verb+" "+strings.TrimSpace(query[:strings.LastIndex(query, " by ")]))
		}
		r := AgreeRule{Verb: verb, Query: query, File: file, Line: i + 1, q: q}
		if verb == "every" {
			if r.not, err = ParseAsk("not " + query); err != nil {
				return nil, bad(err.Error(), "")
			}
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// AgreeQueries are the queries whose facets a live census must collect:
// every and no rules judge machines, so what they name has to be read.
func AgreeQueries(rules []AgreeRule) []*AskQuery {
	var qs []*AskQuery
	for _, r := range rules {
		if r.Verb != "allow" {
			qs = append(qs, r.q)
		}
	}
	return qs
}

// covered reports whether a rule of the given verbs ("" = any) names the line.
func agreeCovers(rules []AgreeRule, e FlatEntry, onlyAllow bool) *AgreeRule {
	for i := range rules {
		r := &rules[i]
		if onlyAllow && r.Verb != "allow" || r.q.Kind != e.Kind {
			continue
		}
		if ok, _ := r.q.matches(e); ok {
			return r
		}
		// A judging rule that NAMES its subject (every unit system x.service
		// state=active) speaks about every line of that subject: the ones
		// that satisfy it are normal, the ones that do not are its verdict.
		if r.Verb != "allow" && len(r.q.Pos) > 0 && !anyGlob(r.q.Pos) {
			subject := *r.q
			subject.conds = nil
			if ok, _ := subject.matches(e); ok {
				return r
			}
		}
	}
	return nil
}

// anyGlob says whether a pattern is among the positional tokens: a rule
// whose subject is a pattern (port tcp/*) names no one subject, so it covers
// only the lines it matches.
func anyGlob(pos []string) bool {
	for _, p := range pos {
		if strings.ContainsAny(p, "*?[") {
			return true
		}
	}
	return false
}

// JudgeAgreements evaluates the rules at one level of a census. An unread
// machine is never judged: it is in no verdict, and is named.
func JudgeAgreements(rules []AgreeRule, name string, doc Doc, level string) (AgreeResult, error) {
	es := doc.Entries()
	sc, err := askLevelOf(es, level)
	if err != nil {
		return AgreeResult{}, err
	}
	facets := FacetsOfReach(doc.Reach)
	res := AgreeResult{File: name, Level: sc.Name, Read: len(sc.Read), Unread: sortedMachines(sc.unread), Rules: []agreeVerdict{}, Uncovered: []AskLine{}, rules: rules}
	left := map[int]int{}
	for _, e := range es {
		if !sc.Read[e.Path] {
			continue
		}
		for i := range rules {
			if rules[i].Verb == "allow" && rules[i].q.Kind == e.Kind {
				if ok, _ := rules[i].q.matches(e); ok {
					left[i]++
					break
				}
			}
		}
	}
	for i, r := range rules {
		v := agreeVerdict{Verb: r.Verb, Query: r.Query, Holds: true, Broken: []AskLine{}, Left: left[i]}
		if r.Verb != "allow" {
			// A rule about a facet this census did not collect can neither
			// hold nor break: it is not judged, and says what is missing.
			what, err := uncollectedFacet(r.q, facets)
			if err != nil {
				return res, &Error{Code: "agreement_invalid", Msg: fmt.Sprintf("%s line %d (%s): %v", r.File, r.Line, r, err),
					Hint: "write the rule with a package's name, or remove it"}
			}
			if what != "" {
				v.Holds, v.NotJudged = false, "this census did not collect "+what
				res.Rules = append(res.Rules, v)
				continue
			}
		}
		switch r.Verb {
		case "no":
			a := evalAsk(r.q, es, sc, facets)
			v.NotRead = a.NotRead
			if a.Error != "" {
				return res, &Error{Code: "agreement_invalid", Msg: fmt.Sprintf("%s line %d (%s): %s", r.File, r.Line, r, a.Error)}
			}
			for _, l := range a.Answers {
				if l.Count > 0 {
					v.Broken = append(v.Broken, l)
				}
			}
		case "every":
			a := evalAsk(r.not, es, sc, facets)
			v.NotRead = a.NotRead
			if a.Error != "" {
				return res, &Error{Code: "agreement_invalid", Msg: fmt.Sprintf("%s line %d (%s): %s", r.File, r.Line, r, a.Error)}
			}
			for _, l := range a.Answers {
				if l.Count > 0 {
					v.Broken = append(v.Broken, l)
				}
			}
		}
		v.Holds = len(v.Broken) == 0 && len(v.NotRead) == 0
		res.Rules = append(res.Rules, v)
	}
	return res, nil
}

// uncollectedFacet is what a census did not collect that a query is about
// ("" when it has it): an answer from it would read "not collected" as
// "none".
func uncollectedFacet(q *AskQuery, f Facets) (string, error) {
	if err := AskFacetError(q, f, false); err != nil {
		var ae *AskError
		switch {
		case !errors.As(err, &ae):
			return "", err
		case strings.Contains(ae.Problem, ": a census has them only"):
			what, _, _ := strings.Cut(ae.Problem, ": a census has them only")
			return what, nil
		case strings.HasPrefix(ae.Problem, "this census was narrowed"):
			what, _, _ := strings.Cut(ae.Problem, " — ")
			return strings.TrimPrefix(what, "this census was "), nil
		}
		return "", err // not a facet: the rule itself cannot be answered (a package pattern)
	}
	if notes := askFacetNotes(q, f); len(notes) > 0 {
		name, _, _ := strings.Cut(notes[0], " was not asked")
		return "unit " + name + " (it is collected with --unit " + name + ")", nil
	}
	return "", nil
}

// Unjudged says whether a rule could not be judged on this census at all.
func (r AgreeResult) Unjudged() bool {
	for _, v := range r.Rules {
		if v.NotJudged != "" {
			return true
		}
	}
	return false
}

// HideAgreed returns the census without the lines a rule covers at the
// judged level: what is left is what no rule speaks about. With onlyAllow,
// only the lines an `allow` rule names are left out (an --ask answer).
func HideAgreed(doc Doc, rules []AgreeRule, level string, onlyAllow bool) Doc {
	sc, err := askLevelOf(doc.Entries(), level)
	if err != nil || len(rules) == 0 {
		return doc
	}
	prev := doc.Hide // a census already cut to a call's targets stays cut
	doc.Hide = func(e FlatEntry) bool {
		return prev != nil && prev(e) || sc.Read[e.Path] && agreeCovers(rules, e, onlyAllow) != nil
	}
	return doc
}

// AgreePreamble is the verdict block the digest opens with.
func AgreePreamble(r AgreeResult, o FactOpts) string {
	var b strings.Builder
	broken, unjudged := 0, 0
	for _, v := range r.Rules {
		switch {
		case len(v.Broken) > 0:
			broken++
		case !v.Holds:
			unjudged++
		}
	}
	fmt.Fprintf(&b, "# agreements: %s (%d rules) at level=%s — %d hold on all %d read machines", r.File, len(r.Rules), r.Level, len(r.Rules)-broken-unjudged, r.Read)
	if broken > 0 {
		fmt.Fprintf(&b, "; %d broken (below)", broken)
	}
	if unjudged > 0 {
		fmt.Fprintf(&b, "; %d not judged everywhere (below)", unjudged)
	}
	if len(r.Unread) > 0 {
		fmt.Fprintf(&b, "; %d unread not judged", len(r.Unread))
	}
	b.WriteString("\n")
	for _, v := range r.Rules {
		if v.Holds {
			continue
		}
		if len(v.Broken) > 0 {
			fmt.Fprintf(&b, "broken: %s %s\n", v.Verb, v.Query)
			for _, l := range v.Broken {
				fmt.Fprintf(&b, " %d/%d %s%s\n", l.Count, l.Of, l.Fact, AskListed(l, o))
			}
		}
		if v.NotJudged != "" {
			fmt.Fprintf(&b, "not judged: %s %s — %s\n", v.Verb, v.Query, v.NotJudged)
		}
		for _, n := range v.NotRead {
			fmt.Fprintf(&b, "not judged: %s %s — unread (%s): %d   %s   (not checked: say so)\n", v.Verb, v.Query, n.Area, len(n.Machines), machineList(n.Machines, o))
		}
	}
	if len(r.Unread) > 0 {
		fmt.Fprintf(&b, "unread: %d   %s   (not judged by any rule: say so)\n", len(r.Unread), machineList(r.Unread, o))
	}
	b.WriteString("# not covered by any rule:\n")
	return b.String()
}

// AllowedOut is, per query, the note that says how many matching lines an
// allow rule left out of its answer, and which rule.
func AllowedOut(qs []*AskQuery, rules []AgreeRule, doc Doc, level string) [][]string {
	es := doc.Entries()
	sc, err := askLevelOf(es, level)
	if err != nil {
		return nil
	}
	out := make([][]string, len(qs))
	for i, q := range qs {
		by := map[*AgreeRule]int{}
		var order []*AgreeRule
		for _, e := range es {
			if e.Kind != q.Kind || !sc.Read[e.Path] {
				continue
			}
			pos := *q
			pos.Not = false
			if ok, _ := pos.matches(e); !ok {
				continue
			}
			if r := agreeCovers(rules, e, true); r != nil {
				if by[r] == 0 {
					order = append(order, r)
				}
				by[r]++
			}
		}
		for _, r := range order {
			out[i] = append(out[i], fmt.Sprintf("%d matching line(s) left out: allowed by %s line %d (%s) — --no-agree lists them", by[r], filepath.Base(r.File), r.Line, r))
		}
	}
	return out
}

// UncoveredFacts is the facts of one level that no rule covers (--json),
// each with the machines that state it.
func UncoveredFacts(doc Doc, level string) []AskLine {
	out := []AskLine{}
	es := doc.Entries()
	sc, err := askLevelOf(es, level)
	if err != nil {
		return out
	}
	for _, l := range buildFactView(es).Levels {
		if l.Name != level {
			continue
		}
		for _, f := range l.Facts {
			machines := f.On
			if len(machines) == 0 && !f.Blind {
				not := map[string]bool{}
				for _, m := range f.Except {
					not[m] = true
				}
				for _, m := range sortedMachines(sc.Read) {
					if !not[m] {
						machines = append(machines, m)
					}
				}
			}
			out = append(out, AskLine{Fact: f.Fact, Count: f.Count, Of: f.Of, Machines: machines})
		}
	}
	return out
}

// AgreedView is the digest of what no rule covers. Its facts come from the
// census without the covered lines; its totals and its summary lines come
// from the WHOLE census — a summary computed after leaving lines out would
// say "0 machines have a failed unit" under a rule that had just listed them.
func AgreedView(doc Doc, rules []AgreeRule, saved string) FactView {
	whole := FactViewOf(doc, saved)
	v := FactViewOf(HideAgreed(doc, rules, "", false), saved)
	carry := func(to, from []FactLevel) {
		for i := range to {
			for j := range from {
				if from[j].Name == to[i].Name {
					to[i].summaries, to[i].totals = from[j].summaries, from[j].totals
				}
			}
		}
	}
	carry(v.Levels, whole.Levels)
	carry(v.folded, whole.folded)
	// Only the level that was judged: lines of a level no rule was judged
	// at are not "not covered", they were not looked at.
	if sc, err := askLevelOf(doc.Entries(), ""); err == nil && sc.Name != "all" {
		only := func(ls []FactLevel) []FactLevel {
			var out []FactLevel
			for _, l := range ls {
				if l.Name == sc.Name {
					out = append(out, l)
				}
			}
			return out
		}
		v.Levels, v.folded = only(v.Levels), only(v.folded)
	}
	return v
}

// AgreementDraft is the text of a starting agreement from a census: one
// `allow` per line identity that EVERY read machine of the level has, each
// commented out, and how many it proposes.
func AgreementDraft(doc Doc, level string) (string, int, error) {
	es := doc.Entries()
	sc, err := askLevelOf(es, level)
	if err != nil {
		return "", 0, err
	}
	on := map[string]map[string]bool{}
	for _, e := range es {
		if !sc.Read[e.Path] {
			continue
		}
		var rule string
		switch e.Kind {
		case "port":
			if len(e.ID) >= 2 && e.Field("ctr") == "" {
				rule = "port " + quoteAskToken(e.ID[0]) + " " + quoteAskToken(e.ID[1])
			}
		case "unit":
			if len(e.ID) >= 2 && e.Field("state") != "failed" {
				rule = "unit " + quoteAskToken(e.ID[0]) + " " + quoteAskToken(e.ID[1]) + " state=" + quoteAskToken(e.Field("state"))
			}
		case "ctr":
			if len(e.ID) >= 2 {
				rule = "ctr " + quoteAskToken(e.ID[0]) + " " + quoteAskToken(e.ID[1])
			}
		}
		if rule == "" {
			continue
		}
		if _, err := ParseAsk(rule); err != nil {
			continue // not expressible as a rule: left to the operator
		}
		if on[rule] == nil {
			on[rule] = map[string]bool{}
		}
		on[rule][e.Path] = true
	}
	var rules []string
	for rule, ms := range on {
		if len(ms) == len(sc.Read) && len(sc.Read) > 0 {
			rules = append(rules, rule)
		}
	}
	sort.Strings(rules)
	var b strings.Builder
	fmt.Fprintf(&b, "# hauntty agreement — what is normal on this fleet. One rule per line, in the --ask grammar:\n")
	fmt.Fprintf(&b, "#   allow <query>   matching lines are normal: not listed in the digest\n")
	fmt.Fprintf(&b, "#   every <query>   every machine must have a matching line: the ones that do not are listed\n")
	fmt.Fprintf(&b, "#   no    <query>   no machine may have a matching line: the ones that do are listed\n")
	fmt.Fprintf(&b, "# Written once by --agree-init from the census of %s (level %s): one proposed allow per line that\n", firstNonEmpty(doc.Taken(), "-"), sc.Name)
	fmt.Fprintf(&b, "# all %d read machines had. Every proposal is commented out: nothing here is in force until you remove\n", len(sc.Read))
	fmt.Fprintf(&b, "# the \"# \" in front of a rule you mean. That all machines have something does not make it normal.\n")
	fmt.Fprintf(&b, "# The tool never edits this file again.\n\n")
	for _, r := range rules {
		fmt.Fprintf(&b, "# allow %s   # on all %d\n", r, len(sc.Read))
	}
	fmt.Fprintf(&b, "\n# examples of the other two verbs:\n# no    unit state=failed\n# every unit system chronyd.service state=active\n")
	return b.String(), len(rules), nil
}
