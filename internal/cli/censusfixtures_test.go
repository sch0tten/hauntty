package cli

import (
	"bytes"
	"regexp"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
)

func mustAsk(t *testing.T, raw string) *census.AskQuery {
	t.Helper()
	q, err := census.ParseAsk(raw)
	if err != nil {
		t.Fatalf("parseAsk(%q): %v", raw, err)
	}
	return q
}

// askOne answers one query over a census and returns the answer and its text.
// askOne answers the queries from doc at the level.
func askOne(t *testing.T, doc census.Doc, level string, raws ...string) census.AskResult {
	t.Helper()
	var qs []*census.AskQuery
	for _, r := range raws {
		qs = append(qs, mustAsk(t, r))
	}
	res, err := census.RunAsks(qs, doc, "", level)
	if err != nil {
		t.Fatalf("runAsks(%q): %v", raws, err)
	}
	return res
}

// factLinesOf is the by-fact text of v, every fact and every name.
func factLinesOf(t *testing.T, v census.FactView) string {
	t.Helper()
	var buf bytes.Buffer
	census.WriteFactView(&buf, v, census.FactOpts{All: true, FullNames: true})
	return buf.String()
}

const synthAgreement = `# what is normal here
allow port tcp/22
allow port tcp/53
allow  port ctr=*                 # a port one of the machine's own containers publishes
every unit system logship.service state=active
every port tcp/9200
no    unit state=failed
no    pkg zlib1g version<1:1.3.dfsg+really1.3.1-1
`

func mustRules(t *testing.T, text string) []census.AgreeRule {
	t.Helper()
	rules, err := census.ParseAgreement("default", text)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func classText(t *testing.T, doc census.Doc, o census.ClassOpts) (string, census.ClassView) {
	t.Helper()
	v, err := census.BuildClassView(doc.Entries(), o)
	if err != nil {
		t.Fatal(err)
	}
	v.Taken, v.Saved = doc.Taken(), ""
	var b bytes.Buffer
	census.WriteClassView(&b, v, o)
	return b.String(), v
}

func byFactText(doc census.Doc, o census.FactOpts) string {
	var buf bytes.Buffer
	census.WriteFactView(&buf, census.FactViewOf(doc, ""), o)
	return buf.String()
}

var factCountRE = regexp.MustCompile(`^ *(\d+)(/(\d+) *| +)(.*)$`)
