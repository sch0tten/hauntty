package census

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// Agreements: what the operator has declared normal.

const synthAgreement = `# what is normal here
allow port tcp/22
allow port tcp/53
allow  port ctr=*                 # a port one of the machine's own containers publishes
every unit system logship.service state=active
every port tcp/9200
no    unit state=failed
no    pkg zlib1g version<1:1.3.dfsg+really1.3.1-1
`

func mustRules(t *testing.T, text string) []AgreeRule {
	t.Helper()
	rules, err := ParseAgreement("default", text)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func TestAgreementParsing(t *testing.T) {
	if n := len(mustRules(t, synthAgreement)); n != 7 {
		t.Fatalf("%d rules, want 7", n)
	}
	for text, want := range map[string][]string{
		"allow port tcp/22\nalow port tcp/53\n":          {"default line 2: a rule starts with allow, every or no — not \"alow\"", "write instead: allow port tcp/53"},
		"\n\nno unit state=fialed by name\n":             {"default line 3: ", "a rule has nothing to group", "write instead: no unit state=fialed"},
		"no socket tcp/22\n":                             {"default line 1: ", "the line: no socket tcp/22"},
		"every not port tcp/22\n":                        {"default line 1: a rule's query is positive", "write instead: no port tcp/22"},
		"port tcp/22\n":                                  {"default line 1: a rule starts with allow, every or no", "write instead: allow port tcp/22"},
		"# only\nno count ctr>=many # too many\n":        {"default line 2: ", "is a number", "write instead: no count ctr>=1"},
		"allow port tcp/22\nevery unit system x.y z w\n": {"default line 2: "},
	} {
		_, err := ParseAgreement("default", text)
		if err == nil {
			t.Errorf("%q parsed", text)
			continue
		}
		for _, w := range append(want, "nothing was probed") {
			if !strings.Contains(err.Error()+" "+hintOf(err), w) {
				t.Errorf("%q: error lacks %q:\n%v", text, w, err)
			}
		}
	}
	// Every / no rules are also the list of what to collect.
	ask, err := ImpliedFacets(AgreeQueries(mustRules(t, "allow pkg bash\nno pkg openssl version<3.0.13\nevery unit system chronyd.service state=active\nno count kerr>0\n")), Facets{})
	if got := fmt.Sprintf("%+v", ask); err != nil || !strings.Contains(got, "openssl") || !strings.Contains(got, "chronyd.service") || strings.Contains(got, "bash") {
		t.Errorf("implied facets: %v %s", err, got)
	}
}

func TestGoldenAgreementVerdict(t *testing.T) {
	doc := synthDoc(30, false)
	rules := mustRules(t, synthAgreement)
	verdict, err := JudgeAgreements(rules, "default", doc, "")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	o := FactOpts{Preamble: AgreePreamble(verdict, FactOpts{})}
	WriteFactView(&b, AgreedView(doc, rules, "/home/u/.hauntty/census/x/20261201T090000.000Z.flat"), o)
	text := b.String()
	censustest.GoldenFile(t, filepath.Join("testdata", "agree", "digest.txt"), text)
	lines := strings.Split(text, "\n")
	if !strings.HasPrefix(lines[0], "# hauntty census by-fact v2 ") || lines[1] != "# agreements: default (7 rules) at level=guests — 4 hold on all 58 read machines; 3 broken (below); 2 unread not judged" {
		t.Errorf("verdict:\n%s\n%s", lines[0], lines[1])
	}
	censustest.MustContain(t, text,
		"\nbroken: every unit system logship.service state=active\n 2/58 not unit system logship.service state=active   on: ",
		"\nbroken: no unit state=failed\n 3/58 unit system scratch.mount state=failed ",
		"\nbroken: no pkg zlib1g version<1:1.3.dfsg+really1.3.1-1\n 5/58 pkg zlib1g version=1:1.3.dfsg-3.1 mgr=dpkg   on: hv1/vm-{006,019} hv2/vm-{032,045,058}\n",
		"\nunread: 2   hv1/vm-009 hv2/vm-055   (not judged by any rule: say so)\n# not covered by any rule:\n",
		" port tcp/7070 beacon ")
	// What a rule covers is not listed again; what none covers is.
	after := text[strings.Index(text, "# not covered by any rule:"):]
	censustest.MustNotContain(t, after, " port tcp/22 ", " port tcp/53 ", "scratch.mount", " pkg zlib1g version", " unit system logship.service")
	// The summary lines are of the WHOLE census: a rule that listed the
	// failed units does not make the summary say there are none.
	censustest.MustContain(t, after, "# unit failed: 3 of 58 machines have a failed unit")
	// A rule that holds is not printed; an unread machine is in no verdict.
	censustest.MustNotContain(t, text, "broken: every port tcp/9200", "broken: allow")
	for _, v := range verdict.Rules {
		for _, l := range v.Broken {
			for _, m := range l.Machines {
				if m == "hv1/vm-009" || m == "hv2/vm-055" {
					t.Errorf("%s %s judged the unread machine %s", v.Verb, v.Query, m)
				}
			}
		}
	}
}

// For random fleets and rules: every machine that breaks a rule is listed,
// and no machine that holds is. Decided here by brute force over the lines.
func TestAgreementsEqualBruteForce(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("HAUNTTY_PROPERTY_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d (HAUNTTY_PROPERTY_SEED=%d reproduces)", seed, seed)
	pool := []string{"port tcp/22", "port tcp/7070", "port ctr=*", "port user!=root", "unit state=failed", "unit system logship.service state=active",
		"ctr image=*front*", "ctr podman/user:* *", "pkg zlib1g version<1:1.3.dfsg+really1.3.1-1", "port tcp/9200 statsd", "kerr *XFS*", "ctr * extra"}
	judged := 0
	for round := 0; round < 40; round++ {
		doc := randFleet(rng)
		var text strings.Builder
		for n := 2 + rng.Intn(5); n > 0; n-- {
			text.WriteString(agreeVerbs[rng.Intn(3)] + " " + pool[rng.Intn(len(pool))] + "\n")
		}
		rules := mustRules(t, text.String())
		verdict, err := JudgeAgreements(rules, "r", doc, "")
		if err != nil {
			t.Fatal(err)
		}
		es := doc.Entries()
		sc, _ := askLevelOf(es, "")
		for i, r := range rules {
			has := map[string]bool{}
			for _, e := range es {
				if ok, _ := r.q.matches(e); ok && e.Kind == r.q.Kind && sc.Read[e.Path] {
					has[e.Path] = true
				}
			}
			// A machine whose part of the census the rule is about was not
			// read is not judged there (named, not holding, not breaking).
			unjudged := map[string]bool{}
			for _, n := range verdict.Rules[i].NotRead {
				for _, m := range n.Machines {
					unjudged[m] = true
				}
			}
			want := map[string]bool{}
			switch r.Verb {
			case "no":
				want = has
			case "every":
				for m := range sc.Read {
					if !has[m] && !unjudged[m] {
						want[m] = true
					}
				}
			}
			got := map[string]bool{}
			for _, l := range verdict.Rules[i].Broken {
				for _, m := range l.Machines {
					got[m] = true
				}
			}
			a, b := sortedKeys(got), sortedKeys(want)
			sort.Strings(a)
			if strings.Join(a, " ") != strings.Join(b, " ") || verdict.Rules[i].Holds != (len(want) == 0 && len(unjudged) == 0) {
				t.Fatalf("seed %d round %d: %s lists %v (holds=%v), brute force says %v", seed, round, r, a, verdict.Rules[i].Holds, b)
			}
			for m := range got {
				if sc.unread[m] {
					t.Fatalf("seed %d: %s judged the unread machine %s", seed, r, m)
				}
			}
			judged += len(want)
		}
		// The digest of what no rule covers holds no covered line, and every
		// line no rule covers is still in the census it is built from.
		hidden := HideAgreed(doc, rules, "", false).Entries()
		kept := map[string]bool{}
		for _, e := range hidden {
			if sc.Read[e.Path] && agreeCovers(rules, e, false) != nil {
				t.Fatalf("seed %d: a covered line is still listed: %s", seed, e)
			}
			kept[e.String()] = true
		}
		for _, e := range es {
			if (agreeCovers(rules, e, false) == nil || !sc.Read[e.Path]) && !kept[e.String()] {
				t.Fatalf("seed %d: a line no rule covers was dropped: %s", seed, e)
			}
		}
	}
	if judged == 0 {
		t.Error("the property test never saw a broken rule")
	}
}

// Agreements fail closed: a rule about a facet the census did not collect is
// not judged (neither holding nor broken), and a rule whose subject is a pattern covers only the lines it
// matches — never every line of its kind.
func TestAgreementsFailClosed(t *testing.T) {
	doc := synthDoc(4, false)
	rules, err := ParseAgreement("test", "no pkg curl version<8.5.0\n")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := JudgeAgreements(rules, "test", doc, ""); err != nil || !v.Unjudged() || v.Rules[0].Holds || len(v.Rules[0].Broken) > 0 ||
		!strings.Contains(v.Rules[0].NotJudged, `this census did not collect package "curl"`) {
		t.Errorf("a rule about a package the census did not collect: %+v %v", v.Rules, err)
	}
	rules, err = ParseAgreement("test", "no port tcp/* user=nobody\n")
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := JudgeAgreements(rules, "test", doc, "")
	if err != nil {
		t.Fatal(err)
	}
	uncovered := UncoveredFacts(HideAgreed(doc, rules, "", false), verdict.Level)
	found := false
	for _, l := range uncovered {
		found = found || strings.Contains(l.Fact, "port tcp/9200 statsd")
	}
	if !found {
		t.Errorf("a `no port tcp/* …` rule hid every port line from \"not covered\": %+v", uncovered)
	}
}
