package census

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

// askHeaderRE reads a header form of the contract (AskHeaderForms) as a
// pattern: `k=…` any value, `k=<n>` a number, `k=a|b` one of them, `[k=…]`
// optional, `[…]` any further header fields; every other word is literal.
func askHeaderRE(t *testing.T, form string) *regexp.Regexp {
	t.Helper()
	var re strings.Builder
	re.WriteString("^")
	for i, tok := range strings.Fields(form) {
		sep := " "
		if i == 0 {
			sep = ""
		}
		switch {
		case tok == "[…]":
			re.WriteString(`(?: [a-z_]+=\S+)*`)
		case strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "=…]"):
			re.WriteString(`(?: ` + regexp.QuoteMeta(strings.TrimSuffix(tok[1:], "…]")) + `\S+)?`)
		case strings.HasSuffix(tok, "=…"):
			re.WriteString(sep + regexp.QuoteMeta(strings.TrimSuffix(tok, "…")) + `\S+`)
		case strings.HasSuffix(tok, "=<n>"):
			re.WriteString(sep + regexp.QuoteMeta(strings.TrimSuffix(tok, "<n>")) + `\d+`)
		case strings.Contains(tok, "=") && strings.Contains(tok, "|"):
			k, v, _ := strings.Cut(tok, "=")
			alts := strings.Split(v, "|")
			for j := range alts {
				alts[j] = regexp.QuoteMeta(alts[j])
			}
			re.WriteString(sep + regexp.QuoteMeta(k) + "=(?:" + strings.Join(alts, "|") + ")")
		case strings.ContainsAny(tok, "[]<>…|"):
			t.Fatalf("header form %q: token %q has no reading", form, tok)
		default:
			re.WriteString(sep + regexp.QuoteMeta(tok))
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String())
}

// The census contract states every header an ask answer opens with, by verb
// and profile, and each is the one its writer prints: the front door's
// (counts, `source=`) and inventory's (the census header) in v2 and in v1,
// and the script and human profiles' census header. A writer that changes
// its header, or a contract that states one no writer prints, fails here.
func TestContractAskHeadersAreThePrintedOnes(t *testing.T) {
	res, err := RunAsks(ParseAsksEach([]string{"ctr by scope", "vm state!=running"}), contractDocFixture(), contractSaved, "")
	if err != nil {
		t.Fatal(err)
	}
	header := func(r AskResult, o FactOpts, agent bool) string {
		var b bytes.Buffer
		WriteAsks(&b, r, o)
		h, _, _ := strings.Cut(b.String(), "\n")
		if agent { // what printSized adds in the agent profile
			h += " lines=9 bytes=901"
		}
		return h
	}
	front := func(f AskFront) AskResult {
		r := res
		r.Front = &f
		return r
	}
	fronts := []AskResult{
		front(AskFront{Machines: 7, Unread: 1, Source: "collected"}),
		front(AskFront{Machines: 7, Unread: 0, Source: "saved", Age: "2m", From: "hv1+hv2"}),
	}
	printed := map[string][]string{ // form (by its row) -> headers the writers print
		AskHeaderForms[0].Form: {header(fronts[0], FactOpts{Compact: true}, true), header(fronts[1], FactOpts{Compact: true}, true)},
		AskHeaderForms[1].Form: {header(fronts[0], FactOpts{Compact: true, All: true}, true), header(fronts[1], FactOpts{Compact: true, All: true}, true)},
		AskHeaderForms[2].Form: {header(res, FactOpts{Compact: true}, true)},
		AskHeaderForms[3].Form: {header(res, FactOpts{Compact: true, All: true}, true)},
		AskHeaderForms[4].Form: {header(res, FactOpts{}, false), header(fronts[0], FactOpts{}, false), header(fronts[1], FactOpts{All: true}, false)},
	}
	if len(printed) != len(AskHeaderForms) {
		t.Fatalf("%d header forms in the contract, %d checked", len(AskHeaderForms), len(printed))
	}
	for _, h := range AskHeaderForms {
		re := askHeaderRE(t, h.Form)
		for _, got := range printed[h.Form] {
			if !re.MatchString(got) {
				t.Errorf("%s (%s profile): the contract states\n  %s\nthe writer prints\n  %s", h.Verb, h.Profile, h.Form, got)
			}
		}
	}
	// The two v2 headers are not one: a parser told one form gets the other.
	for _, pair := range [][2]int{{0, 2}, {1, 3}} {
		if askHeaderRE(t, AskHeaderForms[pair[0]].Form).MatchString(printed[AskHeaderForms[pair[1]].Form][0]) {
			t.Errorf("forms %d and %d both match one header: the table does not tell them apart", pair[0], pair[1])
		}
	}
	// And the generated contract carries every form, in §2.3 and §8.2.
	doc := ContractDoc(ContractParams{})
	for _, h := range AskHeaderForms {
		if !strings.Contains(doc, "`"+strings.ReplaceAll(h.Form, "|", `\|`)+"`") {
			t.Errorf("the contract does not state %q", h.Form)
		}
	}
}
