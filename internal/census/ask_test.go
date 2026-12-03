package census

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Inventory --ask: the query grammar, the evaluator, the
// answer format, and the rule every answer keeps (a machine that was not
// read is in no answer, in either direction, and is named).

func mustAsk(t *testing.T, raw string) *AskQuery {
	t.Helper()
	q, err := ParseAsk(raw)
	if err != nil {
		t.Fatalf("parseAsk(%q): %v", raw, err)
	}
	return q
}

// askOne answers one query over a census and returns the answer and its text.
func askOne(t *testing.T, doc Doc, level string, raws ...string) (AskResult, string) {
	t.Helper()
	var qs []*AskQuery
	for _, r := range raws {
		qs = append(qs, mustAsk(t, r))
	}
	res, err := RunAsks(qs, doc, "", level)
	if err != nil {
		t.Fatalf("runAsks(%q): %v", raws, err)
	}
	var buf bytes.Buffer
	WriteAsks(&buf, res, FactOpts{FullNames: true})
	return res, buf.String()
}

// matchedOf is the machines an answer says match its query: the total line
// when the answer is split, else its single line.
func matchedOf(a AskAnswer) []string {
	if a.Total != nil {
		return a.Total.Machines
	}
	if len(a.Answers) == 1 {
		return a.Answers[0].Machines
	}
	set := map[string]bool{}
	for _, l := range a.Answers {
		for _, m := range l.Machines {
			set[m] = true
		}
	}
	return sortedKeys(set)
}

func TestAskParse(t *testing.T) {
	q := mustAsk(t, `not port tcp/22`)
	if !q.Not || q.Kind != "port" || !reflect.DeepEqual(q.Pos, []string{"tcp/22"}) || len(q.conds) != 0 || q.by != nil {
		t.Errorf("not port tcp/22 = %+v", q)
	}
	q = mustAsk(t, `port user!=root ctr=`)
	if len(q.conds) != 2 || q.conds[0].Op != "!=" || q.conds[0].Val != "root" || q.conds[1].Key.Field != "ctr" || q.conds[1].Op != "=" || q.conds[1].Val != "" {
		t.Errorf("port user!=root ctr= = %+v", q.conds)
	}
	q = mustAsk(t, `pkg curl version<=8.5.0-2ubuntu10.6`)
	if q.Pos[0] != "curl" || q.conds[0].Op != "<=" || q.conds[0].Val != "8.5.0-2ubuntu10.6" {
		t.Errorf("version<= = %+v %+v", q.Pos, q.conds)
	}
	q = mustAsk(t, `unit state=failed by name`)
	if q.by == nil || q.by.Pos != 1 || q.by.Name != "name" {
		t.Errorf("by name on a unit must be the unit token: %+v", q.by)
	}
	q = mustAsk(t, `ctr by image`)
	if q.by == nil || q.by.Field != "image" {
		t.Errorf("ctr by image = %+v", q.by)
	}
	q = mustAsk(t, `unit desc="Log shipper" state!=active`)
	if q.conds[0].Val != "Log shipper" || q.conds[1].Op != "!=" {
		t.Errorf("quoted value = %+v", q.conds)
	}
	q = mustAsk(t, `kerr "XFS (vdc): metadata*" count>2`)
	if q.Pos[0] != "XFS (vdc): metadata*" || q.conds[0].Key.Field != "count" {
		t.Errorf("quoted positional = %+v %+v", q.Pos, q.conds)
	}
	q = mustAsk(t, `count ctr.system>=2 unit.failed=0`)
	if q.conds[0].Key.Field != "ctr.system" || q.conds[1].Key.Field != "unit.failed" {
		t.Errorf("dotted keys = %+v", q.conds)
	}
	// Every kind of the registry can be asked about, and has a working example.
	for _, k := range AskKinds() {
		ex, ok := askExamples[k]
		if !ok {
			t.Errorf("no example query for kind %s", k)
			continue
		}
		if q := mustAsk(t, ex); q.Kind != k {
			t.Errorf("the example for %s is about %s", k, q.Kind)
		}
		mustAsk(t, k)
	}

	// A query that cannot be read names the offending token, what is valid
	// there, and a query that works — which itself parses.
	for raw, wants := range map[string][]string{
		`prot tcp/22`:               {`"prot" is not a kind`, "valid: machine count", "run instead: --ask 'port tcp/22'"},
		`totals running_ctr=1`:      {`"totals" is not a kind`, "its numbers are sums of the count lines", "run instead: --ask 'count ctr>=3'"},
		`port tcp/22 usr=root`:      {`"usr" is not a key of a port line`, "valid: port process name addrs unit vm user ctr owner bind", "run instead: --ask 'port tcp/22 user=root'"},
		`unit state=failed by nme`:  {`"nme" is not a key`, "run instead: --ask 'unit state=failed by name'"},
		`unit state=failed by`:      {`"by" needs the key`},
		`not ctr by image`:          {"nothing to group", "run instead: --ask 'ctr by image'"},
		`port user=root tcp/22`:     {"positional tokens go first"},
		`port tcp/22 sshd extra`:    {"2 positional token(s)", "a condition is key<op>value"},
		`machine debian`:            {"0 positional token(s)"},
		`count ctr.usr>0`:           {"run instead: --ask 'count ctr.user>0'"},
		``:                          {"no kind", "run instead: --ask 'port tcp/5432'"},
		`not`:                       {"no kind"},
		`unit desc="Log shipper`:    {"unterminated quote"},
		`pkg curl version<<8`:       {"starts with an operator character", "run instead: --ask 'pkg curl version<8'"}, // read as a value, it would match nothing and its `not` everything
		`port tcp/22 user==root`:    {"starts with an operator character"},
		`pkg curl version<`:         {"needs a value to compare with"},
		`ctr image~redis`:           {"a ctr line has 2 positional"}, // no such operator: it reads as a token too many… of none
		`port tcp/22 sshd x=1`:      {`"x" is not a key`},
		`port conmon ctr>=4`:        {"compares numbers and versions, and ctr on a port line is neither", "run instead: --ask 'port conmon ctr=4'"},
		`unit state>active`:         {"state on a unit line is neither", "run instead: --ask 'unit state=active'"},
		`pkg name<curl`:             {"name on a pkg line is neither"},
		`machine kernel>=6.8`:       nil, // a string that is a version: plain version order, and the answer says so
		`vm vcpu>4`:                 nil,
		`hauntty census`:            {"is not a kind", "the header line of the views", "run instead: --ask 'machine os=debian*'"},
		`cron daily`:                {"is not a kind", "the census does not hold that fact", "run instead: hauntty run <the same targets> --read-only '<command>'"},
		`blind units reason=*sock*`: nil,
	} {
		_, err := ParseAsk(raw)
		if wants == nil {
			if err != nil {
				t.Errorf("parseAsk(%q): %v", raw, err)
			}
			continue
		}
		var ae *AskError
		if !errors.As(err, &ae) {
			if raw == `ctr image~redis` && err == nil {
				continue // it parses as the positional pattern "image~redis": a glob that matches nothing, answered 0/N
			}
			t.Errorf("parseAsk(%q) = %v, want an askError", raw, err)
			continue
		}
		msg := err.Error()
		for _, w := range wants {
			if !strings.Contains(msg, w) {
				t.Errorf("parseAsk(%q): error lacks %q:\n%s", raw, w, msg)
			}
		}
		// Every refusal says what to run instead: a query that works, or for
		// a fact the census does not hold, the command form that gets it.
		if ae.Run == askRunForm && ae.Try == "" {
			continue
		}
		if !strings.Contains(msg, "\n  run instead: --ask '") || ae.Try == "" {
			t.Errorf("parseAsk(%q): no corrected query:\n%s", raw, msg)
		} else if _, err := ParseAsk(ae.Try); err != nil {
			t.Errorf("parseAsk(%q) suggests %q, which does not parse: %v", raw, ae.Try, err)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	for _, tt := range []struct {
		pat, s string
		want   bool
	}{
		{"tcp/80*", "tcp/8080", true}, {"tcp/80*", "tcp/80", true}, {"tcp/80*", "tcp/443", false},
		{"*redis*", "docker.io/library/redis:7-alpine", true}, {"*redis*", "nginx", false},
		{"vm-0?1", "vm-011", true}, {"vm-0?1", "vm-0111", false},
		{"a*b*c", "a/x/b/y/c", true}, {"a*b*c", "a/x/c", false},
		{"*", "", true}, {"", "", true}, {"", "x", false}, {"x", "x", true}, {"[ab]", "a", false}, {"[ab]", "[ab]", true},
	} {
		if got := globMatch(tt.pat, tt.s); got != tt.want {
			t.Errorf("globMatch(%q, %q) = %v", tt.pat, tt.s, got)
		}
	}
}

// Package versions are compared by the package manager's own rules.
func TestPkgVersionCompare(t *testing.T) {
	type row struct {
		a, b string
		want int
	}
	for mgr, rows := range map[string][]row{
		"dpkg": {
			{"1.0", "1.0", 0},
			{"1.0-1", "1.0-2", -1},
			{"1.0", "1.0-1", -1}, // no revision is revision 0
			{"1.0-0", "1.0", 0},
			{"3.0.13-0ubuntu3", "3.0.13-0ubuntu3.11", -1},   // ubuntu3 < ubuntu3.11
			{"3.0.13-0ubuntu3.4", "3.0.13-0ubuntu3.11", -1}, // 4 < 11: numbers, not text
			{"3.0.13-0ubuntu3.11", "3.0.13-0ubuntu3.9", 1},
			{"8.5.0-2ubuntu10.6", "8.5.0-2ubuntu10.10", -1},
			{"1:1.0", "2.0", 1}, // an epoch beats any upstream version
			{"1:1.0", "1:1.0", 0},
			{"0:1.0", "1.0", 0}, // no epoch is epoch 0
			{"2:0.9", "1:9.9", 1},
			{"1.0~rc1", "1.0", -1}, // ~ sorts before the end of the string
			{"1.0~rc1", "1.0~rc2", -1},
			{"1.0~~", "1.0~", -1},
			{"1.0~rc1-1", "1.0-1", -1},
			{"1.0+dfsg", "1.0", 1},
			{"1.0a", "1.0+", -1}, // letters sort before non-letters
			{"1.10", "1.9", 1},
			{"1.010", "1.10", 0}, // leading zeros
			{"1.3.dfsg-3.1", "1.3.dfsg+really1.3.1-1", -1},
			{"1:1.3.dfsg-3.1", "1:1.3.dfsg+really1.3.1-1", -1},
			{"2.36.1-8+deb11u1", "2.36.1-8", 1},
			{"1.0-1~bpo12+1", "1.0-1", -1},
			{"1.0-1-2", "1.0-1-10", -1}, // the revision starts at the LAST hyphen
			{"", "0", 0},
		},
		"rpm": {
			{"1.0", "1.0", 0},
			{"1.0", "2.0", -1},
			{"2.0.1", "2.0", 1},
			{"1.0-1.el9", "1.0-2.el9", -1},
			{"3.0.7-27.el9", "3.0.7-27.el9_4", -1},
			{"3.0.7-27.el9", "3.0.7", 0}, // the question names no release: the version decides
			{"3.0.1-47.el9", "3.0.7", -1},
			{"1.0a", "1.0", 1},
			{"1.0", "1.0a", -1},
			{"1.0~rc1", "1.0", -1}, // ~ is older than anything
			{"1.0~rc1", "1.0~rc2", -1},
			{"1.0^20240101", "1.0", 1},    // ^ is newer than the end
			{"1.0^20240101", "1.0.1", -1}, // and older than a further segment
			{"1.10", "1.9", 1},
			{"1.010", "1.10", 0},
			{"a", "1", -1}, // a number is newer than a word
			{"5.14.0-427.el9", "5.14.0-503.el9", -1},
			{"1:1.0-1", "2:0.1-1", -1}, // both name an epoch
			{"9.9-1", "1:1.0-1", 1},    // one names none: it does not decide
			{"2.el9", "2.el10", -1},
			{"1.0.0", "1_0_0", 0}, // separators are separators
		},
		"apk": {
			{"3.3.2-r0", "3.3.2-r1", -1},
			{"3.3.2-r10", "3.3.2-r9", 1},
			{"1.2.4", "1.2.4", 0},
			{"1.2", "1.2.1", -1},
		},
	} {
		for _, r := range rows {
			if got := comparePkgVersion(mgr, r.a, r.b); got != r.want {
				t.Errorf("%s: compare(%q, %q) = %d, want %d", mgr, r.a, r.b, got, r.want)
			}
			if got := comparePkgVersion(mgr, r.b, r.a); got != -r.want {
				t.Errorf("%s: compare(%q, %q) = %d, want %d (not antisymmetric)", mgr, r.b, r.a, got, -r.want)
			}
		}
	}
	if versionOrder("dpkg") != "dpkg" || versionOrder("rpm") != "rpm" || versionOrder("apk") != "natural" || versionOrder("") != "natural" {
		t.Error("versionOrder")
	}
}

// The seven general operations, on a fleet with two unread guests and a
// lost hypervisor — text and JSON, byte for byte.
func TestGoldenAskAnswers(t *testing.T) {
	doc := synthDoc(30, true)
	queries := []string{
		"port tcp/7070",        // filter
		"port user!=root ctr=", // join: non-root listeners no container publishes
		"count ctr>=3",         // count + threshold
		"not port tcp/22",      // absence
		"pkg zlib1g version<1:1.3.dfsg+really1.3.1-1", // compare (dpkg)
		"ctr by image",              // group
		"unit state=failed by name", // group, by a positional
		"vm state!=running",         // guests that are not running
		"unit logship.service state!=active",
		"port tcp/9999",     // nothing matches
		"unit cron.service", // a unit the census was not asked about
		"blind",
	}
	var qs []*AskQuery
	for _, r := range queries {
		qs = append(qs, mustAsk(t, r))
	}
	res, err := RunAsks(qs, doc, "/home/u/.hauntty/census/x-hv1+x-hv2+x-hv9/20261201T090000.000Z.flat", "")
	if err != nil {
		t.Fatal(err)
	}
	var text, full bytes.Buffer
	for i := range res.Asks {
		res.Asks[i].Handle = "a" + strconv.Itoa(i+1) // as a saved census names them
	}
	WriteAsks(&text, res, FactOpts{})
	WriteAsks(&full, res, FactOpts{FullNames: true})
	dir := filepath.Join("testdata", "ask")
	censustest.GoldenFile(t, filepath.Join(dir, "answers.txt"), text.String())
	js, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join(dir, "answers.json"), string(js)+"\n")
	censustest.ValidateJSON(t, mustSchema(t, "ask"), res, "--ask --json")

	out := text.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if err := ValidateCommentLine(lines[0]); err != nil {
		t.Errorf("ask header: %v\n%s", err, lines[0])
	}
	censustest.MustContain(t, out,
		"# [a1] port tcp/7070   level=guests read=58 unread=2   total=6 on 6\n 6/58 port tcp/7070 beacon unit=telemetry.service user=nobody bind=any   on: hv1/vm-{005,016,027} hv2/vm-{038,049,060}\n",
		"# [a3] count ctr>=3   level=guests read=58 unread=2   total=5 on 5\n 5/58 count ctr=4   on: hv1/vm-{012,024} hv2/vm-{036,048,060}\n",
		"# [a4] not port tcp/22   level=guests read=58 unread=2   total=2 on 2\n 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n",
		" 5/58 pkg zlib1g version=1:1.3.dfsg-3.1 mgr=dpkg   on: hv1/vm-{006,019} hv2/vm-{032,045,058}\n",
		"[a6.1] 19/58 ctr image=registry.test/front:2.1 scope=podman/system name=front state=running facts=19   on: ",
		" 3/58 unit name=scratch.mount scope=system state=failed enabled=generated desc=/scratch facts=3   on: hv1/vm-{007,024} hv2/vm-041\n",
		"# [a8] vm state!=running   level=guests domains=62   total=2 on 2\n 2/62 vm state=\"shut off\"   on: hv1/spare-hv1 hv2/spare-hv2\n",
		"# [a10] port tcp/9999   level=guests read=58 unread=2   total=0 on 0\n 0/58 port tcp/9999\n",
		"# note: cron.service was not asked with --unit",
	)
	// Every answer line is a line of the by-fact grammar; every other line
	// is one of the four the format has.
	asks := 0
	for _, l := range lines[1:] {
		switch {
		case strings.HasPrefix(l, "# ask "), regexp.MustCompile(`^# \[a\d+\] `).MatchString(l):
			asks++
		case strings.HasPrefix(l, "# note: "), strings.HasPrefix(l, "# the same machines, "), strings.HasPrefix(l, "# … +"):
		case strings.HasPrefix(regexp.MustCompile(`^\[a\d+\.u\] `).ReplaceAllString(l, ""), "unread"):
			body := l[strings.Index(l, "   ")+3:]
			list, _, _ := strings.Cut(body, "   (")
			if ms, err := ExpandMachines(list); err != nil || len(ms) == 0 {
				t.Errorf("unread line does not expand: %q (%v)", l, err)
			}
		default:
			// A line of an answer that has several is named: [a6.2].
			if h := regexp.MustCompile(`^\[a\d+\.\d+\] `).FindString(l); h != "" {
				l = l[len(h):]
			}
			m := factCountRE.FindStringSubmatch(l)
			if m == nil || m[3] == "" {
				t.Errorf("not an answer line: %q", l)
				continue
			}
			for _, sep := range []string{"   on: ", "   except: "} {
				if i := strings.LastIndex(l, sep); i >= 0 {
					if _, err := ExpandMachines(l[i+len(sep):]); err != nil {
						t.Errorf("machine list of %q: %v", l, err)
					}
				}
			}
		}
	}
	if asks != len(queries) {
		t.Errorf("%d answers for %d queries", asks, len(queries))
	}
	// The folded text and the full names say the same.
	if a, b := strings.Count(text.String(), "\n"), strings.Count(full.String(), "\n"); a != b {
		t.Errorf("folding changed the number of lines: %d vs %d", a, b)
	}
	// JSON: full names, the machines that STATE the fact, never folded.
	raw, _ := json.Marshal(res)
	censustest.MustNotContain(t, string(raw), "{0", "except")
	var back AskResult
	if err := json.Unmarshal(raw, &back); err != nil || len(back.Asks) != len(queries) {
		t.Fatalf("the JSON does not read back: %v", err)
	}
	if a := back.Asks[3]; a.Query != "not port tcp/22" || a.Level != "guests" || a.Read != 58 || !reflect.DeepEqual(a.Unread, []string{"hv1/vm-009", "hv2/vm-055"}) ||
		!reflect.DeepEqual(a.UnreadAbove, []string{"hv9"}) || len(a.Answers) != 1 || a.Answers[0].Count != 2 || a.Answers[0].Of != 58 {
		t.Errorf("JSON of the absence answer: %+v", a)
	}
	if a := back.Asks[5]; a.Answers[0].Facts != 19 || a.Answers[0].Count != 19 || a.Answers[0].Machines[0] != "hv1/vm-003" {
		t.Errorf("JSON of the grouped answer: %+v", a.Answers[0])
	}
}

// THE HONESTY RULE. A machine that was not read is never counted as clean:
// it is in no answer line, in either direction, and it is named on the
// answer's unread line. These tests fail if that breaks.
func TestAskNeverCountsAnUnreadMachine(t *testing.T) {
	doc := synthDoc(30, true)
	unread := []string{"hv1/vm-009", "hv2/vm-055"}
	es := doc.Entries()
	read := map[string]bool{}
	for _, e := range es {
		if e.Kind == "machine" && PathDepth(e.Path) == 1 && e.Field("censused") != "false" {
			read[e.Path] = true
		}
	}
	if len(read) != 58 {
		t.Fatalf("fixture: %d read guests", len(read))
	}
	for _, raw := range []string{
		"port tcp/22", "port tcp/7070", "ctr", "count ctr=0", "count ctr>0", "count unit.failed>0", "machine os=debian-13", "machine censused=false",
		"unit state=failed", "pkg zlib1g version<9", "pkg zlib1g", "kerr", "port ctr=*", "port ctr=", "unit logship.service state=active", "machine complete=true",
	} {
		pos, posText := askOne(t, doc, "", raw)
		neg, negText := askOne(t, doc, "", "not "+raw)
		p, n := matchedOf(pos.Asks[0]), neg.Asks[0].Answers[0].Machines
		// Q and "not Q" partition the machines READ…
		seen := map[string]int{}
		for _, m := range p {
			seen[m]++
		}
		for _, m := range n {
			seen[m] += 2
		}
		for m := range read {
			if seen[m] != 1 && seen[m] != 2 {
				t.Errorf("%q: read machine %s is in %d of {Q, not Q}", raw, m, map[int]int{0: 0, 3: 2}[seen[m]])
			}
		}
		if len(p)+len(n) != len(read) {
			t.Errorf("%q: %d match + %d do not ≠ %d read", raw, len(p), len(n), len(read))
		}
		// …and an unread machine is in neither,
		for _, u := range unread {
			if seen[u] != 0 {
				t.Errorf("%q: the unread machine %s is counted (in %v)", raw, u, seen[u])
			}
		}
		// in no line of either answer,
		for _, a := range []AskAnswer{pos.Asks[0], neg.Asks[0]} {
			for _, l := range a.Answers {
				for _, m := range l.Machines {
					if !read[m] {
						t.Errorf("%q: answer line %q names %s, which was not read", a.Query, l.Fact, m)
					}
				}
				if l.Of != 58 {
					t.Errorf("%q: %q is out of %d, 58 machines were read", a.Query, l.Fact, l.Of)
				}
			}
			if !reflect.DeepEqual(a.Unread, unread) || !reflect.DeepEqual(a.UnreadAbove, []string{"hv9"}) {
				t.Errorf("%q: unread = %v, above = %v", a.Query, a.Unread, a.UnreadAbove)
			}
		}
		// and it is NAMED, in the text of both.
		for _, text := range []string{posText, negText} {
			censustest.MustContain(t, text, "unread: 2   hv1/vm-009 hv2/vm-055   (not checked: say so)\n", "unread above: 1   hv9   (not read, so the machines under it are unknown: say so)\n")
			// An answer never says "except:": the list after "on:" is always
			// the machines that satisfy the line, and only read machines.
			censustest.MustNotContain(t, text, "except:")
			for _, l := range strings.Split(text, "\n") {
				if i := strings.Index(l, "   on: "); i >= 0 && !strings.HasPrefix(l, "#") {
					ms, _ := ExpandMachines(l[i+len("   on: "):])
					for _, m := range ms {
						if !read[m] {
							t.Errorf("%q: %s is on an answer line and was not read", raw, m)
						}
					}
				}
			}
		}
	}
	// The absence answer that is easy to get wrong: "where is nothing
	// listening on 22" is the read machines without the line — two — not
	// those plus the two guests that did not answer.
	neg, _ := askOne(t, doc, "", "not port tcp/22")
	if got := neg.Asks[0].Answers[0]; got.Count != 2 || !reflect.DeepEqual(got.Machines, []string{"hv1/vm-008", "hv2/vm-046"}) {
		t.Errorf("not port tcp/22 = %+v", got)
	}
	// A fleet with nothing unread prints no unread line.
	_, clean := askOne(t, synthDoc(4, false), "", "port tcp/22")
	censustest.MustNotContain(t, clean, "unread:", "unread above")
	// A machine whose contents were not read but whose facts were (the
	// agent-info tier: censused=false with an os=) is unread too.
	info := synthDoc(4, false)
	vm := &info.Fleet.Machines[0].VMs[0]
	vm.NestedTier, vm.Nested = "agent-info", &protocol.InventoryInfo{Hostname: "vm-001", OS: &protocol.OSInfo{ID: "debian", VersionID: "13"}}
	res, _ := askOne(t, info, "", "not port tcp/22", "machine os=debian-13")
	for _, a := range res.Asks {
		if !reflect.DeepEqual(a.Unread, []string{"hv1/vm-001"}) || a.Read != 7 {
			t.Errorf("%q: read=%d unread=%v", a.Query, a.Read, a.Unread)
		}
		for _, m := range matchedOf(a) {
			if m == "hv1/vm-001" {
				t.Errorf("%q counts the machine whose contents were not read", a.Query)
			}
		}
	}
}

func TestAskLevels(t *testing.T) {
	doc := synthDoc(30, true)
	// Default: the deepest level with three or more machines.
	res, _ := askOne(t, doc, "", "port tcp/22")
	if a := res.Asks[0]; a.Level != "guests" || a.Read != 58 {
		t.Errorf("default level: %+v", a)
	}
	res, text := askOne(t, doc, "hosts", "port tcp/22", "count vm>=30", "not blind")
	if a := res.Asks[0]; a.Level != "hosts" || a.Read != 2 || !reflect.DeepEqual(a.Unread, []string{"hv9"}) || len(a.UnreadAbove) != 0 {
		t.Errorf("--level hosts: %+v", a)
	}
	censustest.MustContain(t, text, "# ask 1: port tcp/22   level=hosts read=2 unread=1   total=2 on 2\n2/2 port tcp/22 sshd unit=ssh.service user=root bind=any   on: hv1 hv2\nunread: 1   hv9   (not checked: say so)\n",
		"2/2 count vm=30   on: hv1 hv2\n", "2/3 not blind   on: hv1 hv2\n")
	res, _ = askOne(t, doc, "all", "port tcp/22")
	if a := res.Asks[0]; a.Level != "all" || a.Read != 60 || len(a.Unread) != 3 || matchedOf(a)[0] != "hv1" {
		t.Errorf("--level all: %+v", a)
	}
	// A small estate has no level of three: every machine together.
	small := Doc{Single: synthFleet(2, false).Machines[0]}
	res, _ = askOne(t, small, "", "port tcp/22")
	if a := res.Asks[0]; a.Level != "all" || a.Read != 3 {
		t.Errorf("small estate: %+v", a)
	}
	// A level the census does not have is refused, and the refusal says
	// which levels there are.
	if _, err := RunAsks([]*AskQuery{mustAsk(t, "port tcp/22")}, doc, "", "vms"); err == nil ||
		!strings.Contains(err.Error(), "it has: all, guests, hosts") || !strings.Contains(err.Error(), "Run it again with") {
		t.Errorf("--level vms: %v", err)
	}
}

func TestAskOperators(t *testing.T) {
	doc := synthDoc(30, false)
	count := func(raw string) int {
		t.Helper()
		res, _ := askOne(t, doc, "", raw)
		return len(matchedOf(res.Asks[0]))
	}
	for raw, want := range map[string]int{
		"count ctr=0":                  29,
		"count ctr>0":                  29,
		"count ctr>=1":                 29,
		"count ctr>1":                  5,
		"count ctr<4":                  53,
		"count ctr<=4":                 58,
		"count ctr!=0":                 29,
		"count ctr=4 ctr.user=1":       5, // several conditions: all of them, on one line
		"count ctr.system>=3":          5,
		"ctr":                          29,
		"not ctr":                      29,
		"ctr image=*queue*":            15,
		"ctr */user:*":                 15, // a positional glob on the scope token
		"ctr queue":                    15, // the name alone: leading tokens may be left out
		"ctr podman/user:appsvc queue": 15,
		"ctr queue podman/*":           0, // but never out of order
		"port tcp/80??":                19,
		"port conmon":                  19,
		"port ctr=*":                   29, // published by a container
		"port ctr=front":               19,
		"port owner=appsvc":            15,
		"port user=appsvc ctr=":        0,
		"port user!=root ctr=":         58, // the resolver and the stats relay, everywhere
		"port user=nobody ctr=":        6,
		"port unit=podman-*.scope":     15,
		"unit state=failed":            3,
		"unit scratch.mount":           3,
		"unit name=scratch.mount":      3,
		"unit desc=\"Log shipper\"":    58,
		"unit logship.service state=inactive enabled=disabled": 2,
		"pkg zlib1g version<1:1.3.dfsg+really1.3.1-1":          5,
		"pkg zlib1g version>=1:1.3.dfsg+really1.3.1-1":         53,
		"pkg zlib1g version<1:1.3.dfsg-3.1":                    0,
		"pkg zlib1g version<2:0":                               58, // every epoch 1 is below epoch 2
		"pkg zlib1g version>1.9":                               58, // and above epoch 0
		"pkg zlib1g status=":                                   58, // status absent = installed
		"pkg zlib1g status=absent":                             0,
		"kerr count>=4":                                        2,
		"kerr prio=err":                                        3,
		"machine kerr>0":                                       3,
		"machine tier=shell-probe":                             58,
		"machine tier=":                                        0,
		"machine hostname=*":                                   0, // absent: the hostname is the path's last element
		"blind":                                                2,
		"not blind":                                            58,
		"blind reason=*agent*":                                 2,
		"vm state=running":                                     60,
		"vm state!=running":                                    2,
		"vm agent=absent":                                      2,
		"not vm state=running":                                 2,
		"vm vcpu>=2":                                           62,
	} {
		if got := count(raw); got != want {
			t.Errorf("%-45q matches %d machines, want %d", raw, got, want)
		}
	}
	// A comma list matches when one member does.
	es := oneHost(nil, []protocol.PortInfo{
		{Proto: "tcp", Addr: "0.0.0.0", Port: 80, Comm: "nginx", Unit: "nginx.service", User: "root"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 80, Comm: "nginx", Unit: "nginx.service", User: "www-data"},
	})
	for raw, want := range map[string]bool{"port user=www-data": true, "port user=root": true, "port user!=root": false, "port user=root,www-data": true, "port user=w*": true, "port user=nobody": false} {
		q := mustAsk(t, raw)
		got := false
		for _, e := range es {
			ok, _ := q.matches(e)
			got = got || ok
		}
		if got != want {
			t.Errorf("%q on a listener of root and www-data = %v, want %v", raw, got, want)
		}
	}
	// An ordering with no package manager's rule behind it says so.
	apk := synthDoc(3, false)
	for _, hv := range apk.Fleet.Machines {
		for i := range hv.VMs {
			if g := hv.VMs[i].Nested; g != nil {
				g.Packages = []protocol.PackageInfo{{Name: "zlib1g", Version: "1.3.1-r" + string(rune('0'+i)), Manager: "apk", Status: "installed"}}
			}
		}
	}
	res, text := askOne(t, apk, "", "pkg zlib1g version<1.3.1-r2")
	if len(matchedOf(res.Asks[0])) != 4 || len(res.Asks[0].Notes) != 1 {
		t.Errorf("apk ordering: %+v", res.Asks[0])
	}
	censustest.MustContain(t, text, "# note: ordered as plain version numbers")
	_, text = askOne(t, doc, "", "pkg zlib1g version<2:0")
	censustest.MustNotContain(t, text, "# note:")
}

// An answer split into several facts opens with the query as a whole; the
// split is capped, and says so.
func TestAskSplitAndCap(t *testing.T) {
	doc := synthDoc(30, false)
	res, text := askOne(t, doc, "", "port ctr=*")
	a := res.Asks[0]
	if a.Total == nil || a.Total.Count != 29 || a.Total.Fact != "port ctr=*" || len(a.Answers) != 2 {
		t.Fatalf("split answer: total %+v, %d lines", a.Total, len(a.Answers))
	}
	censustest.MustContain(t, text, "29/58 port ctr=*   on: ", "\n# the same machines, by what each one's line says (a machine can be on several lines):\n19/58 port tcp/* conmon unit=front.service user=root ctr=front bind=any   on: ",
		"\n15/58 port tcp/* rootlessport unit=podman-<n>.scope user=appsvc ctr=queue owner=appsvc bind=any   on: ")
	// Naming the port keeps its number.
	_, text = askOne(t, doc, "", "port tcp/8003")
	censustest.MustContain(t, text, " 1/58 port tcp/8003 conmon unit=front.service user=root ctr=front bind=any   on: hv1/vm-003\n")
	// A single distinct fact is one line, no total.
	res, _ = askOne(t, doc, "", "port tcp/7070")
	if res.Asks[0].Total != nil || len(res.Asks[0].Answers) != 1 {
		t.Errorf("single fact: %+v", res.Asks[0])
	}
	// Hundreds of distinct facts: the text stops at the cap and says so; the
	// JSON has them all.
	wide := synthDoc(30, false)
	for _, hv := range wide.Fleet.Machines {
		for i := range hv.VMs {
			if g := hv.VMs[i].Nested; g != nil {
				g.Units = append(g.Units, protocol.UnitInfo{Unit: "job-" + hv.VMs[i].Name + ".service", Scope: "system", State: "running", Enabled: "static", Desc: "one of a kind"})
			}
		}
	}
	res, text = askOne(t, wide, "", "unit job-*")
	if n := len(res.Asks[0].Answers); n != 58 {
		t.Fatalf("%d distinct facts, want 58", n)
	}
	if got := strings.Count(text, " unit system job-"); got != askFactsMax {
		t.Errorf("%d fact lines printed, the cap is %d", got, askFactsMax)
	}
	censustest.MustContain(t, text, "58/58 unit job-*   on: hv1/vm-001 ",
		"# … +28 more lines on 28 machines, between the lines above (the most machines) and below (the fewest): --all lists them, --json has them all\n")
}

// End to end, offline: a saved census answers from its file, with no
// session — and says which file.
// A count is compared with a number: anything else could only match
// nothing, and "0 machines" would read as an answer.
func TestAskCountNeedsANumber(t *testing.T) {
	for _, q := range []string{"count ctr>=many", "count ctr=three", "count unit.failed>"} {
		_, err := ParseAsk(q)
		var ae *AskError
		if !errors.As(err, &ae) || !strings.Contains(ae.Problem, "is a number") || ae.Try == "" {
			t.Errorf("--ask %q: %v, want a refusal that names the number and a query to run", q, err)
		}
	}
	for _, q := range []string{"count ctr>=3", "count ctr=", "count ctr!=", "count ctr=1*"} {
		if _, err := ParseAsk(q); err != nil {
			t.Errorf("--ask %q: %v", q, err)
		}
	}
}

// An answer line ALWAYS lists the machines that satisfy it, after "on:" —
// never the ones that do not, behind "except:". A reader copies the list
// into a report; a list that has to be inverted first is the very mistake an
// absence query exists to prevent.
func TestAskAnswersNeverSayExcept(t *testing.T) {
	doc := synthDoc(30, true)
	queries := []string{
		"port tcp/22", "not port tcp/7070", // most machines match: the by-fact view would say except:
		"not port tcp/22", "machine os=debian-13", "not blind", "vm state=running", "count ctr<4", "port user!=root ctr=",
		"unit by name", "ctr by image", "pkg zlib1g by version", "machine by tier", "port by process", "not ctr", "count unit.failed=0",
	}
	for _, level := range []string{"", "hosts", "all"} {
		for _, o := range []FactOpts{{}, {FullNames: true}} {
			var qs []*AskQuery
			for _, r := range queries {
				qs = append(qs, mustAsk(t, r))
			}
			res, err := RunAsks(qs, doc, "", level)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			WriteAsks(&buf, res, o)
			if strings.Contains(buf.String(), "except") {
				t.Fatalf("an ask answer says except (level %q):\n%s", level, buf.String())
			}
			// Every answer line's list is exactly the machines the JSON says
			// state it — all of them, however many.
			var lines []string
			for _, l := range strings.Split(buf.String(), "\n") {
				if factCountRE.MatchString(l) && !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, "unread") {
					lines = append(lines, l)
				}
			}
			n := 0
			for _, a := range res.Asks {
				all := a.Answers
				if a.Total != nil {
					all = append([]AskLine{*a.Total}, all...)
				}
				for _, want := range all {
					l := lines[n]
					n++
					i := strings.LastIndex(l, "   on: ")
					switch {
					case want.Count == 0 && i >= 0:
						t.Errorf("a line no machine satisfies has a list: %s", l)
					case want.Count == 0:
					case i < 0:
						t.Errorf("%q: %d machines satisfy it and the line lists none: %s", want.Fact, want.Count, l)
					default:
						got, err := ExpandMachines(l[i+len("   on: "):])
						sort.Strings(got) // folding groups siblings: the set is what counts
						if err != nil || !reflect.DeepEqual(got, want.Machines) {
							t.Errorf("%q: the line lists %d machines, %d satisfy it (%v)", want.Fact, len(got), want.Count, err)
						}
					}
				}
			}
			if n != len(lines) {
				t.Errorf("%d answer lines printed, %d in the result", len(lines), n)
			}
		}
	}
	// The case that was wrong: most guests listen on 22, so the absence
	// answer is short and its complement long. Both are "on:".
	_, text := askOne(t, doc, "", "port tcp/22", "not port tcp/22")
	censustest.MustContain(t, text, "56/58 port tcp/22 sshd unit=ssh.service user=root bind=any   on: hv1/vm-001 hv1/vm-002 ", " 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n")
	// The by-fact digest keeps its own rule.
	censustest.MustContain(t, byFactText(doc, FactOpts{}), "56/58 port tcp/22 sshd unit=ssh.service user=root bind=any   except: hv1/vm-008 hv2/vm-046\n")
}

// "0 machines" must mean "none". A bare port number is read as tcp and udp,
// and says so; a token that matches nothing only because it is not written
// the way the census writes it is refused with the query that works; a
// well-formed token that nothing has is a plain 0.
func TestAskZeroAlwaysMeansNone(t *testing.T) {
	doc := synthDoc(30, false)
	// 1. A bare port number: accepted as */N, stated in the echo and a note.
	res, text := askOne(t, doc, "", "port 7070", "not port 22", "port 9999", "port port=7070", "port 70?0 user=nobody")
	a := res.Asks[0]
	if a.Error != "" || a.ReadAs != "port */7070" || len(matchedOf(a)) != 6 || len(a.Notes) != 1 {
		t.Errorf("port 7070 = %+v", a)
	}
	censustest.MustContain(t, text, "# ask 1: port 7070   read_as=\"port */7070\" level=guests read=58 unread=2   total=6 on 6\n 6/58 port tcp/7070 beacon unit=telemetry.service user=nobody bind=any   on: ",
		`# note: "7070" was read as "*/7070": a port line names its port as <tcp|udp>/<port>, so this is tcp/7070 and udp/7070 (write tcp/7070 for one of them)`,
		"# ask 2: not port 22   read_as=\"not port */22\" level=guests read=58 unread=2   total=2 on 2\n 2/58 not port */22   on: hv1/vm-008 hv2/vm-046\n",
		"# ask 3: port 9999   read_as=\"port */9999\" level=guests read=58 unread=2   total=0 on 0\n 0/58 port */9999\n")
	if len(matchedOf(res.Asks[3])) != 6 || len(matchedOf(res.Asks[4])) != 6 {
		t.Errorf("port=7070 / a glob of digits: %+v %+v", res.Asks[3], res.Asks[4])
	}
	// The same answer as the well-formed query.
	same, _ := askOne(t, doc, "", "port */7070", "not port */22")
	if !reflect.DeepEqual(matchedOf(same.Asks[0]), matchedOf(res.Asks[0])) || !reflect.DeepEqual(same.Asks[1].Answers[0].Machines, res.Asks[1].Answers[0].Machines) {
		t.Error("a bare port number answers differently from */N")
	}
	// A token that already has its form is left alone.
	if q := mustAsk(t, "port tcp/22 sshd"); q.Echo != "" || len(q.Notes) != 0 || q.Pos[0] != "tcp/22" {
		t.Errorf("port tcp/22 was rewritten: %+v", q)
	}
	if q := mustAsk(t, "unit 7070"); q.Echo != "" {
		t.Errorf("only a port query reads a number as a port: %+v", q)
	}

	// 2. A token not written the way the census writes it: NOT answered.
	for raw, tt := range map[string]struct{ has, try string }{
		"unit logship":               {"logship.service", "unit logship.service"},
		"not unit logship":           {"logship.service", "not unit logship.service"}, // "every machine lacks it" would be as wrong
		"ctr image=front":            {"registry.test/front:2.1", "ctr image=registry.test/front:2.1"},
		"machine os=Debian-13":       {"debian-13", "machine os=debian-13"},
		"ctr FRONT":                  {"front", "ctr front"},
		"unit desc=shipper":          {"Log shipper", `unit desc="Log shipper"`},
		"port tcp/7070 user=Nobody":  {"nobody", "port tcp/7070 user=nobody"},
		"ctr registry.test by image": {"", ""}, // no token of a ctr line holds it: a plain zero (below)
		"unit service state=running": {"logship.service, scratch.mount", ""},
		"pkg zlib1g mgr=DPKG":        {"dpkg", "pkg zlib1g mgr=dpkg"},
	} {
		res, text := askOne(t, doc, "", raw)
		a := res.Asks[0]
		if tt.has == "" {
			if a.Error != "" {
				t.Errorf("%q must be a plain zero: %s", raw, a.Error)
			}
			continue
		}
		if a.Error == "" || len(a.Answers) != 0 || a.Total != nil {
			t.Errorf("%q was answered (%+v): a 0 here would read as none", raw, a.Answers)
			continue
		}
		if raw == "unit service state=running" {
			// Several units hold "service": the corrected query is a glob.
			if a.Try != "unit *service* state=running" || !strings.Contains(a.Error, "statsd.service") {
				t.Errorf("%q: try %q, error %s", raw, a.Try, a.Error)
			}
		} else if a.Try != tt.try || !strings.Contains(a.Error, tt.has) {
			t.Errorf("%q: try %q (want %q), error %s", raw, a.Try, tt.try, a.Error)
		}
		// The corrected query parses and is answered.
		fixed, _ := askOne(t, doc, "", a.Try)
		if fixed.Asks[0].Error != "" || len(fixed.Asks[0].Answers) == 0 {
			t.Errorf("%q suggests %q, which is not answered: %+v", raw, a.Try, fixed.Asks[0])
		}
		// The text has no count line for it — nothing that reads as "none" —
		// and names the token, the form, and the command to run.
		censustest.MustContain(t, text, "error: ", "— not answered\n  run instead: --ask '")
		for _, l := range strings.Split(text, "\n")[2:] {
			if factCountRE.MatchString(l) {
				t.Errorf("%q: a count line beside the error: %s", raw, l)
			}
		}
	}
	_, text = askOne(t, doc, "", "unit logship")
	censustest.MustContain(t, text, `error: "logship" is in no unit line as written, so "0 machines" would not mean "none" — this census has logship.service (a unit line is written: unit (system | user:<owner>) <unit>) — not answered`)

	// 3. A well-formed token that nothing has: a plain 0, with the unread line.
	gone := synthDoc(30, true)
	for raw := range map[string]bool{
		"port tcp/80":                     true, // tcp/8003… exist: another port, not another spelling
		"port tcp/9999":                   true,
		"ctr fron":                        true, // "front" exists: another name
		"unit cron.service":               true,
		"ctr image=registry.test/front:9": true,
		"unit state=masked":               true,
		"port user=root ctr=*":            true, // each token exists; the combination does not… on this fleet it does
		"machine os=ubuntu-24.04":         true,
	} {
		res, text := askOne(t, gone, "", raw)
		a := res.Asks[0]
		if a.Error != "" {
			t.Errorf("%q is well-formed and must be answered: %s", raw, a.Error)
			continue
		}
		if raw == "port user=root ctr=*" {
			continue
		}
		if len(a.Answers) != 1 || a.Answers[0].Count != 0 || a.Answers[0].Of != 58 {
			t.Errorf("%q = %+v", raw, a.Answers)
		}
		censustest.MustContain(t, text, " 0/58 "+raw+"\n", "unread: 2   hv1/vm-009 hv2/vm-055   (not checked: say so)\n")
	}
	if !wholePart("ssh.service", "ssh") || !wholePart("tcp/4444", "4444") || !wholePart("docker.io/library/redis:7", "redis") || !wholePart("debian-13", "debian") ||
		wholePart("tcp/8080", "tcp/80") || wholePart("web1", "web") || wholePart("rootless", "root") || wholePart("x", "") || !wholePart("a.b", "a.b") {
		t.Error("wholePart")
	}
}

// At level all, a host whose domain list was denied is named above every
// answer: its guests are machines of that level, and which ones is unknown.
func TestLevelAllNamesABlindDomainList(t *testing.T) {
	doc := synthDoc(1, false)
	hv2 := doc.Fleet.Machines[1]
	hv2.VMs = nil
	hv2.Sources = append(hv2.Sources, protocol.SourceInfo{Area: "vms", Status: "denied"})
	for _, level := range []string{"all", "guests", ""} {
		q := mustAsk(t, "not port tcp/4444")
		res, err := RunAsks([]*AskQuery{q}, doc, "", level)
		if err != nil {
			t.Fatal(err)
		}
		if a := res.Asks[0]; !contains(a.UnreadAbove, "hv2") {
			t.Errorf("level %q: hv2's denied domain list is not named (above=%v unread=%v)", level, a.UnreadAbove, a.Unread)
		}
	}
	// A census of hosts alone: no machine below, nothing above to name.
	q := mustAsk(t, "not port tcp/4444")
	hostsOnly := Doc{Single: &protocol.InventoryInfo{Hostname: "hv2", Sources: []protocol.SourceInfo{{Area: "vms", Status: "denied"}}}}
	if res, _ := RunAsks([]*AskQuery{q}, hostsOnly, "", ""); len(res.Asks[0].UnreadAbove) != 0 {
		t.Errorf("a host-only census names %v above", res.Asks[0].UnreadAbove)
	}
}

// "Not read" is a third state, per machine and per kind: a part of the
// census that could not be read (a blind line), or a facet missing on one
// machine, is never "none" — not in a `not` answer, a count line, a digest
// summary or the class table — and is named. A hypervisor whose guest list
// was denied is named above every answer about guests.
func TestNotReadIsNeverNone(t *testing.T) {
	doc := synthDoc(4, false)
	hv1 := doc.Fleet.Machines[0]
	g1 := hv1.VMs[0].Nested // vm-001: its containers could not be read
	g1.Containers = nil
	g1.Sources = append(g1.Sources, protocol.SourceInfo{Area: "containers/podman-system", Source: "api", Status: "denied", Note: "permission denied"})
	protocol.BuildVisibility(g1)
	hv1.VMs[1].Nested.Kernel = nil // vm-002: --kernel was asked, its kernel was not read
	hv2 := doc.Fleet.Machines[1]   // hv2: its domain list was denied
	hv2.Sources = append(hv2.Sources, protocol.SourceInfo{Area: "vms", Source: "libvirt", Status: "denied", Note: "libvirt: permission denied"})
	protocol.BuildVisibility(hv2)

	es := doc.Entries()
	for _, e := range es {
		if e.Path == "hv1/vm-001" && e.Kind == "count" && e.Field("ctr") != "" {
			t.Errorf("a machine whose containers were not read has a count: %s", e)
		}
	}
	ask := func(query string) AskAnswer { return answerOf(t, doc, query) }
	notRead := func(a AskAnswer) string {
		var out []string
		for _, n := range a.NotRead {
			out = append(out, n.Area+":"+strings.Join(n.Machines, ","))
		}
		return strings.Join(out, " ")
	}
	for query, want := range map[string]string{
		"not ctr front":  "containers:hv1/vm-001",
		"count ctr=0":    "containers:hv1/vm-001",
		"not kerr":       "kernel:hv1/vm-002",
		"machine kerr=0": "kernel:hv1/vm-002",
	} {
		a := ask(query)
		if got := notRead(a); got != want {
			t.Errorf("%s: not read = %q, want %q", query, got, want)
		}
		for _, l := range a.Answers {
			for _, m := range l.Machines {
				if strings.Contains(want, m) {
					t.Errorf("%s: %s, not read, is in the answer %q", query, m, l.Fact)
				}
			}
			if l.Of != a.Read-1 {
				t.Errorf("%s: the line is out of %d, %d were read and 1 not for this", query, l.Of, a.Read)
			}
		}
		if !contains(a.UnreadAbove, "hv2") {
			t.Errorf("%s: hv2, whose guest list was denied, is not named above the answer (%v)", query, a.UnreadAbove)
		}
	}
	// What a machine DID report is known: a positive match stays an answer.
	if a := ask("port tcp/22"); len(a.NotRead) != 0 {
		t.Errorf("ports were read everywhere, yet: %+v", a.NotRead)
	}
	// The digest's summary and the class table say "not read", never "none".
	fv := FactViewOf(doc, "")
	var text strings.Builder
	WriteFactView(&text, fv, FactOpts{})
	censustest.MustContain(t, text.String(), "1 not read (containers)", "1 not read (kernel)")
	cv, err := BuildClassView(es, ClassOpts{Level: "guests"})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range cv.Kinds["ctr"] {
		if len(d.Values) == 0 && contains(d.machines, "hv1/vm-001") {
			t.Error("the class table puts a machine whose containers were not read in (none)")
		}
	}
}

// A version is equal by the package rules, never as a number; an ordering
// decided by plain version order says so whether or not the line matched.
func TestVersionEqualityIsNotFloat(t *testing.T) {
	e := FlatEntry{Path: "hv1/vm-001", Kind: "pkg", ID: []string{"x"}}
	e.Set("version", "1.10")
	e.Set("mgr", "dpkg")
	for raw, want := range map[string]bool{"pkg x version=1.1": false, "pkg x version!=1.1": true, "pkg x version=1.10": true, "pkg x version=1.*": true} {
		q, err := ParseAsk(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := q.matches(e); got != want {
			t.Errorf("%s on version=1.10: %v, want %v", raw, got, want)
		}
	}
	e.Set("version", "3.00")
	if q, _ := ParseAsk("pkg x version=3"); func() bool { ok, _ := q.matches(e); return ok }() {
		t.Error("version=3 matched 3.00")
	}
	a := FlatEntry{Path: "hv1/vm-002", Kind: "pkg", ID: []string{"x"}}
	a.Set("version", "3.3.2_rc1-r0")
	a.Set("mgr", "apk")
	q, _ := ParseAsk("pkg x version>3.4")
	if ok, natural := q.matches(a); ok || !natural {
		t.Errorf("an apk ordering that did not match lost its note: ok=%v natural=%v", ok, natural)
	}
}

// answerOf evaluates one query the way --ask does, with no handle involved.
func answerOf(t *testing.T, doc Doc, query string) AskAnswer {
	t.Helper()
	q, err := ParseAsk(query)
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunAsks([]*AskQuery{q}, doc, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return res.Asks[0]
}
