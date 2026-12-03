package census

import (
	"bytes"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The keys a query can use are the fields its answers print: a field an
// answer line, a by line, a count line or a by-fact line writes for a kind
// is a key of that kind; a key that is not one says where the fact is, or
// that the census does not hold it.

// printedKeys renders the fixtures as answers to every kind (bare, and by
// each of its keys) and as the by-fact view, and returns per kind the keys
// the rendered lines print (key=value, key>0), each with a line that prints it.
func printedKeys(t *testing.T) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	note := func(text string, by bool) {
		for _, l := range strings.Split(text, "\n") {
			if i := strings.Index(l, "] "); strings.HasPrefix(l, "[") && i > 0 {
				l = l[i+2:] // [a1.2] in front of a line of several
			}
			m := factCountRE.FindStringSubmatch(l)
			if m == nil || m[3] == "" {
				continue
			}
			fact := m[4]
			for _, sep := range []string{"   on: ", "   except: "} {
				if i := strings.LastIndex(fact, sep); i >= 0 {
					fact = fact[:i]
				}
			}
			toks, quoted, err := askTokens(fact)
			if err != nil || len(toks) == 0 {
				continue
			}
			if toks[0] == "not" {
				toks, quoted = toks[1:], quoted[1:]
			}
			if len(toks) == 0 || kindOf(toks[0]) == nil || !contains(AskKinds(), toks[0]) {
				continue
			}
			kind := toks[0]
			for i, tok := range toks[1:] {
				if quoted[i+1] {
					continue
				}
				c := askCondRE.FindStringSubmatch(tok)
				if c == nil {
					continue
				}
				if by && i == len(toks)-2 && c[1] == "facts" {
					// The size of the group: a property of the answer line,
					// counted over the census lines, not a field of one.
					continue
				}
				if out[kind] == nil {
					out[kind] = map[string]string{}
				}
				if out[kind][c[1]] == "" {
					out[kind][c[1]] = l
				}
			}
		}
	}
	for _, doc := range []Doc{contractDocFixture(), synthDoc(30, true)} {
		var view bytes.Buffer
		WriteFactView(&view, FactViewOf(doc, ""), FactOpts{All: true, FullNames: true})
		note(view.String(), false)
		for _, kind := range AskKinds() {
			raws := []string{kind}
			for _, k := range askKeys(kindOf(kind)) {
				raws = append(raws, kind+" by "+k)
			}
			for _, raw := range raws {
				q, err := ParseAsk(raw)
				if err != nil {
					t.Fatalf("%q: %v", raw, err)
				}
				res, err := RunAsks([]*AskQuery{q}, doc, "", "all")
				if err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				WriteAsks(&buf, res, FactOpts{All: true, FullNames: true})
				note(buf.String(), q.by != nil)
			}
		}
	}
	return out
}

// Every field printed on a line of kind K is accepted by the parser as a
// key of K, and compares on the value printed.
func TestEveryPrintedFieldIsAKey(t *testing.T) {
	printed := printedKeys(t)
	if len(printed) < 10 {
		t.Fatalf("the fixtures printed the fields of %d kinds only: %v", len(printed), printed)
	}
	var kinds []string
	for k := range printed {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		for key, line := range printed[kind] {
			if _, err := ParseAsk(kind + " " + key + "=*"); err != nil {
				t.Errorf("%s lines print %s= (%q), and the parser refuses it: %v", kind, key, line, err)
			}
		}
	}
	// bind= is the class of the listening addresses, as printed.
	doc := contractDocFixture()
	for raw, want := range map[string]string{
		"port tcp/4444 bind=any": "qa-n02-003",
		"port bind=lo":           "node02",
		"port by bind":           "port bind=lo",
	} {
		res, text := askOne(t, doc, "all", raw)
		if a := res.Asks[0]; a.Error != "" || a.Facts == 0 || !strings.Contains(text, want) {
			t.Errorf("%s:\n%s", raw, text)
		}
	}
}

// "count port": the count line has one port number, port.tcp. The query
// is read as that key, and the answer says so in its header and a note.
func TestCountPortIsReadAsPortTCP(t *testing.T) {
	q, err := ParseAsk("count port<=3")
	if err != nil {
		t.Fatalf("count port<=3: %v", err)
	}
	if q.conds[0].Key.Field != "port.tcp" || q.echo() != "count port.tcp<=3" {
		t.Errorf("read as %+v, echo %q", q.conds[0].Key, q.echo())
	}
	_, text := askOne(t, synthDoc(30, true), "", "count port<=3", "count by port")
	censustest.MustContain(t, text,
		`# ask 1: count port<=3   read_as="count port.tcp<=3" level=guests `,
		`# note: "port" was read as "port.tcp"`,
		`# ask 2: count by port   read_as="count by port.tcp" level=guests `,
		"count port.tcp=")
	// A key the count line does not have keeps the refusal, and its nearest
	// key is the one suggested.
	_, err = ParseAsk("count ports>=3")
	if err == nil || !strings.Contains(err.Error(), "run instead: --ask 'count port.tcp>=3'") {
		t.Errorf("count ports>=3: %v", err)
	}
}

// A key of another kind's lines: the refusal says whose it is, and which key
// of this kind holds the same information when one does.
func TestAKeyOfAnotherKindIsNamed(t *testing.T) {
	for raw, wants := range map[string][]string{
		"ctr by owner":      {`"owner" is not a key of a ctr line: it is a key of port and pkg lines`, "on a ctr line it is part of scope (<runtime>/<scope>[:<owner>])", "run instead: --ask 'ctr by scope'"},
		"ctr owner=ops":     {"it is a key of port and pkg lines", "part of scope", "run instead: --ask 'ctr scope=*ops*'"},
		"ctr by addrs":      {`"addrs" is not a key of a ctr line: it is a key of port lines, and a ctr line has no such fact`},
		"unit owner=ops":    {"on a unit line it is part of scope (system | user:<owner>)"},
		"port by placement": {"it is a key of gpu lines, and a port line has no such fact"},
	} {
		_, err := ParseAsk(raw)
		if err == nil {
			t.Errorf("%q parses", raw)
			continue
		}
		msg := err.Error()
		for _, w := range append(wants, "hauntty ask --keys") {
			if !strings.Contains(msg, w) {
				t.Errorf("%q: the refusal lacks %q:\n%s", raw, w, msg)
			}
		}
		if !strings.HasSuffix(msg, "hauntty ask --keys") {
			t.Errorf("%q: the refusal does not end by naming the card:\n%s", raw, msg)
		}
	}
}

// A kind or a key the census does not have, with nothing near it: the
// refusal says the census does not hold that fact and gives the command
// form that gets it. A near match keeps its correction.
func TestNotACensusFact(t *testing.T) {
	for raw, run := range map[string]string{
		"cron daily":          "run instead: hauntty run <the same targets> --read-only '<command>'",
		"port weather=sunny":  "run instead: hauntty run <the same targets> --read-only '<command>'",
		"unit by temperature": "run instead: hauntty run <the same targets> --read-only '<command>'",
		"prot tcp/22":         "run instead: --ask 'port tcp/22'",
		"port tcp/22 usr=ops": "run instead: --ask 'port tcp/22 user=ops'",
	} {
		_, err := ParseAsk(raw)
		var ae *AskError
		if !errors.As(err, &ae) {
			t.Errorf("%q: %v", raw, err)
			continue
		}
		msg := err.Error()
		censustest.MustContain(t, msg, run, "hauntty ask --keys")
		if strings.Contains(run, "hauntty run") {
			censustest.MustContain(t, msg, "the census does not hold that fact", "one line per distinct output", "the guide need not be searched")
		} else if strings.Contains(msg, "does not hold") {
			t.Errorf("%q has a near match, and is called no fact of the census:\n%s", raw, msg)
		}
	}
}

// The card is generated from the registry: about 1 KiB (held under
// CardBudget), every kind on a
// line of its own with every key the parser accepts for it, and nothing
// the parser refuses.
func TestAskCardNamesEveryKindAndKey(t *testing.T) {
	var b bytes.Buffer
	WriteAskCard(&b)
	card := b.String()
	if b.Len() > CardBudget {
		t.Errorf("the card is %d bytes, the budget %d:\n%s", b.Len(), CardBudget, card)
	}
	lines := map[string]string{}
	for _, l := range strings.Split(strings.TrimRight(card, "\n"), "\n") {
		if strings.HasPrefix(l, "# ") {
			continue
		}
		head, keys, ok := strings.Cut(l, ": ")
		kind, _, _ := strings.Cut(head, " ")
		if !ok || lines[kind] != "" {
			t.Errorf("not a kind line: %q", l)
			continue
		}
		lines[kind] = l
		for _, k := range strings.Fields(keys) {
			if _, err := ParseAsk(kind + " " + k + "=*"); err != nil {
				t.Errorf("the card lists %s for %s, and the parser refuses it: %v", k, kind, err)
			}
		}
	}
	for _, kind := range AskKinds() {
		l := lines[kind]
		if l == "" {
			t.Errorf("the card has no line for %s", kind)
			continue
		}
		for _, k := range askKeys(kindOf(kind)) {
			if k != "name" && !strings.Contains(" "+l+" ", " "+k+" ") && !strings.Contains(l, "<"+k+">") {
				t.Errorf("the card's %s line does not name %s: %q", kind, k, l)
			}
		}
		if len(kindOf(kind).Pos) > 0 && !strings.Contains(card, "name is the naming one") {
			t.Error("the card does not say what name is")
		}
	}
	for kind, keys := range askReadAs {
		for _, ra := range keys {
			if !strings.Contains(lines[kind], " "+ra.to) {
				t.Errorf("%s reads a key as %s, which its card line does not name", kind, ra.to)
			}
		}
	}
	censustest.MustContain(t, card, "# [not] <kind> ", "# ops "+strings.Join(AskOperators(), " "), "hauntty run <targets> --read-only '<command>'")
}

// A query that cannot be read is answered by its refusal, in its place: the
// others of the call are answered, it asks for nothing to be collected, and
// the text says once, last, which were not answered.
func TestARefusedQueryIsAnsweredInItsPlace(t *testing.T) {
	qs := ParseAsksEach([]string{"count ctr>=3", "ctr by owner", "cron daily", "pkg zlib1g"})
	if qs[1].Refusal() == nil || qs[2].Refusal() == nil || qs[0].Refusal() != nil || len(Answerable(qs)) != 2 {
		t.Fatalf("refusals: %v %v %v", qs[0].Refusal(), qs[1].Refusal(), qs[2].Refusal())
	}
	if f, err := ImpliedFacets(qs, Facets{}); err != nil || len(f.Pkgs) != 1 || f.Kernel || f.Health {
		t.Errorf("a refused query implied facets: %+v %v", f, err)
	}
	if parts := qs[1].CensusParts(); len(parts) != 0 {
		t.Errorf("a refused query reads %v", parts)
	}
	res, err := RunAsks(qs, synthDoc(30, true), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range res.Asks {
		res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
	}
	if a := res.Asks[1]; a.Error == "" || a.Try != "ctr by scope" || a.Valid == "" || a.See != AskKeysCommand || a.Level != "" || len(a.Answers) != 0 {
		t.Errorf("the refused answer: %+v", a)
	}
	if a := res.Asks[2]; a.Run != askRunForm || a.Try != "" {
		t.Errorf("not a census fact: %+v", a)
	}
	if !res.Failed() || res.Asks[0].Error != "" || len(res.Asks[0].Answers) != 1 || len(res.Asks[3].Answers) == 0 {
		t.Errorf("the answers: %+v", res.Asks)
	}
	var buf bytes.Buffer
	WriteAsks(&buf, res, FactOpts{})
	censustest.MustContain(t, buf.String(),
		"# [a2] ctr by owner\nerror: \"owner\" is not a key of a ctr line: ",
		"  run instead: --ask 'ctr by scope'\n  every kind and its keys: hauntty ask --keys\n# [a3] cron daily\n",
		"  run instead: hauntty run <the same targets> --read-only '<command>'\n",
		"# answered 2 of 4 questions; not answered: [a2] [a3] (exit status 2)\n")
	WriteAsks(&buf, res, FactOpts{Retry: "'hv1/*'"})
	censustest.MustContain(t, buf.String(), "  run instead: hauntty ask 'hv1/*' 'ctr by scope'\n", "  run instead: hauntty run 'hv1/*' --read-only '<command>'\n")
	censustest.ValidateJSON(t, mustSchema(t, "ask"), res, "--ask --json with refused queries")
}
