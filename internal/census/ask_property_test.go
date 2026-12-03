package census

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The property test and the scale check.
//
// For random synthetic fleets, every --ask answer equals a brute-force
// evaluation over the flat TEXT of the census, written here with nothing of
// the evaluator in it; Q and "not Q" partition the machines read; and a
// machine that was not read is in neither.

// randFleet is a fleet of two or three hypervisors with a random number of
// guests each, every guest a random draw of the synthetic guest's features,
// some unread, some shut off — and sometimes a hypervisor that was lost.
func randFleet(rng *rand.Rand) Doc {
	f := &Fleet{TakenAt: "2026-12-01T09:00:00Z"}
	hosts := 2 + rng.Intn(2)
	n := 0
	for h := 1; h <= hosts; h++ {
		host := fmt.Sprintf("hv%d", h)
		inv := &protocol.InventoryInfo{
			Hostname: host, Via: "staged-binary",
			Access:  &protocol.AccessInfo{Sudo: "ok"},
			OS:      &protocol.OSInfo{ID: "debian", VersionID: "13", Kernel: "6.12.9-amd64", Init: "systemd", Pkg: "dpkg"},
			Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}},
			Kernel:  &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}},
			Ports:   []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"}},
		}
		for g := rng.Intn(14); g > 0; g-- {
			n++
			vm := censustest.SynthGuest(fmt.Sprintf("vm-%03d", n), 1+rng.Intn(400)) // the number draws the features
			vm.Name = fmt.Sprintf("vm-%03d", n)
			if vm.Nested != nil {
				vm.Nested.Hostname = vm.Name
				if rng.Intn(4) == 0 {
					vm.Nested.Ports = append(vm.Nested.Ports, protocol.PortInfo{Proto: []string{"tcp", "udp"}[rng.Intn(2)], Addr: "0.0.0.0", Port: 3000 + rng.Intn(4),
						Comm: []string{"node", "beacon", "java"}[rng.Intn(3)], Unit: "app.service", User: []string{"root", "app", "nobody"}[rng.Intn(3)]})
				}
				if rng.Intn(6) == 0 {
					vm.Nested.Containers = append(vm.Nested.Containers, protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: "extra", Image: "registry.test/extra:" + strconv.Itoa(rng.Intn(3)),
						State: []string{"running", "exited"}[rng.Intn(2)]})
				}
			}
			switch rng.Intn(12) {
			case 0: // shut off
				vm.State, vm.Nested, vm.NestedVia, vm.NestedTier, vm.Agent = "shut off", nil, "", "", nil
			case 1: // read by the agent's own queries only
				vm.NestedTier, vm.Nested = protocol.TierAgentInfo, &protocol.InventoryInfo{Hostname: vm.Name, OS: &protocol.OSInfo{ID: "debian", VersionID: "13"}}
			}
			inv.VMs = append(inv.VMs, vm)
		}
		protocol.BuildVisibility(inv)
		f.Machines = append(f.Machines, inv)
	}
	if rng.Intn(3) == 0 {
		f.Errors = []FleetError{{Target: "hv9", ErrorCode: "session_unreachable", Error: "daemon went away"}}
	}
	f.Summary = SummarizeFleet(f, len(f.Machines)+len(f.Errors))
	f.Reach = censustest.SynthReach
	return Doc{Fleet: f, Reach: censustest.SynthReach}
}

// bruteLine is one flat line, read from its text.
type bruteLine struct {
	path, kind string
	pos        []string
	fields     map[string]string
}

// bruteParse reads the flat text with its own tokenizer: tokens are
// separated by one space; a token (or the value after key=) that starts
// with a double quote runs to its closing quote.
func bruteParse(t *testing.T, text string) []bruteLine {
	t.Helper()
	var out []bruteLine
	for _, raw := range strings.Split(text, "\n") {
		if raw == "" || raw[0] == '#' {
			continue
		}
		var toks []string
		for i := 0; i < len(raw); {
			j := i
			for j < len(raw) && raw[j] != ' ' {
				if raw[j] == '"' {
					q, err := strconv.QuotedPrefix(raw[j:])
					if err != nil {
						t.Fatalf("bad quote in %q", raw)
					}
					j += len(q)
					continue
				}
				j++
			}
			toks = append(toks, raw[i:j])
			i = j + 1
		}
		l := bruteLine{path: toks[0], kind: toks[1], fields: map[string]string{}}
		if l.kind == "blind" {
			l.pos = toks[2:3]
			out = append(out, l)
			continue
		}
		unq := func(s string) string {
			if strings.HasPrefix(s, `"`) {
				v, err := strconv.Unquote(s)
				if err != nil {
					t.Fatalf("unquote %q in %q", s, raw)
				}
				return v
			}
			return s
		}
		for _, tok := range toks[2:] {
			if k, v, ok := strings.Cut(tok, "="); ok && !strings.HasPrefix(tok, `"`) {
				l.fields[k] = unq(v)
			} else {
				l.pos = append(l.pos, unq(tok))
			}
		}
		out = append(out, l)
	}
	return out
}

// bruteQuery is a query in a form the brute force evaluates itself.
type bruteQuery struct {
	kind  string
	pos   string // one positional pattern, matched against ANY positional token ("" = none)
	conds []struct{ key, op, val string }
}

func (q bruteQuery) text() string {
	parts := []string{q.kind}
	if q.pos != "" {
		parts = append(parts, q.pos)
	}
	for _, c := range q.conds {
		parts = append(parts, c.key+c.op+c.val)
	}
	return strings.Join(parts, " ")
}

func bruteGlob(pattern, s string) bool {
	re := "^" + strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern)) + "$"
	return regexp.MustCompile(re).MatchString(s)
}

// bruteNumeric are the int fields the generator draws: a number compared
// with != on one of them needs a value (absent is unknown, not different).
var bruteNumeric = map[string]bool{"count.ctr": true, "count.ctr.system": true, "count.ctr.user": true, "count.ctr.k8s": true, "count.port.tcp": true,
	"count.unit.failed": true, "count.vm": true, "count.kerr": true, "count.ctr.restarted": true, "kerr.count": true, "machine.kerr": true,
	"ctr.restarts": true, "ctr.exit": true}

var bruteLists = map[string]bool{"port.user": true, "port.ctr": true, "port.owner": true, "port.addrs": true, "ctr.ports": true}

func (q bruteQuery) matches(l bruteLine) bool {
	if l.kind != q.kind {
		return false
	}
	if q.pos != "" {
		any := false
		for _, p := range l.pos {
			any = any || bruteGlob(q.pos, p)
		}
		if !any {
			return false
		}
	}
	for _, c := range q.conds {
		v, present := l.fields[c.key]
		eq := func() bool {
			switch c.val {
			case "":
				return !present
			case "*":
				return present
			}
			if a, errA := strconv.ParseFloat(v, 64); errA == nil {
				if b, errB := strconv.ParseFloat(c.val, 64); errB == nil {
					return a == b
				}
			}
			if bruteGlob(c.val, v) {
				return true
			}
			if bruteLists[q.kind+"."+c.key] {
				for _, one := range strings.Split(v, ",") {
					if bruteGlob(c.val, one) {
						return true
					}
				}
			}
			return false
		}
		ok := false
		switch c.op {
		case "=":
			ok = eq()
		case "!=":
			_, errB := strconv.ParseFloat(c.val, 64)
			ok = !eq() && (present || !bruteNumeric[q.kind+"."+c.key] || errB != nil)
		default:
			a, errA := strconv.ParseFloat(v, 64)
			b, errB := strconv.ParseFloat(c.val, 64)
			if !present || errA != nil || errB != nil {
				return false // the generator orders numbers only
			}
			switch c.op {
			case "<":
				ok = a < b
			case "<=":
				ok = a <= b
			case ">":
				ok = a > b
			case ">=":
				ok = a >= b
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// randQuery draws a query: a kind, sometimes a positional taken from a line
// that exists (or a glob of it, or a well-formed token nothing has), and up
// to two conditions on that kind's fields.
func randQuery(rng *rand.Rand, lines []bruteLine) bruteQuery {
	kinds := []string{"port", "ctr", "unit", "pkg", "count", "machine", "kerr"}
	q := bruteQuery{kind: kinds[rng.Intn(len(kinds))]}
	var mine []bruteLine
	for _, l := range lines {
		if l.kind == q.kind {
			mine = append(mine, l)
		}
	}
	if len(mine) == 0 {
		return q
	}
	pick := mine[rng.Intn(len(mine))]
	if len(pick.pos) > 0 && rng.Intn(2) == 0 {
		p := pick.pos[rng.Intn(len(pick.pos))]
		switch rng.Intn(4) {
		case 0:
			if len(p) > 2 {
				p = p[:len(p)/2] + "*"
			}
		case 1:
			p = "zz-" + strconv.Itoa(rng.Intn(9)) // nothing has it, and nothing is like it
		}
		if !strings.ContainsAny(p, " \"<>=") {
			q.pos = p
		}
	}
	var keys []string
	for k := range pick.fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Ordering is drawn for the fields that hold a number (the registry's
	// int fields of these kinds): on anything else the parser refuses it.
	numeric := bruteNumeric
	for n := rng.Intn(3); n > 0 && len(keys) > 0; n-- {
		k := keys[rng.Intn(len(keys))]
		v := pick.fields[k]
		c := struct{ key, op, val string }{key: k, op: []string{"=", "!="}[rng.Intn(2)], val: v}
		switch {
		case numeric[q.kind+"."+k] && rng.Intn(3) > 0:
			c.op, c.val = []string{"<", "<=", ">", ">=", "=", "!="}[rng.Intn(6)], strconv.Itoa(rng.Intn(5))
		case rng.Intn(5) == 0:
			c.val = "" // absent
		case rng.Intn(5) == 0:
			c.val = "*" // present
		case rng.Intn(4) == 0 && len(v) > 3:
			c.val = v[:len(v)/2] + "*"
		}
		if strings.ContainsAny(c.val, " \"") {
			continue // a quoted value: the parser's own tests cover those
		}
		q.conds = append(q.conds, c)
	}
	// Another key the kind has but this line may not: absence and presence.
	if rng.Intn(4) == 0 {
		extra := map[string][]string{"port": {"ctr", "owner", "user", "unit"}, "ctr": {"ports", "infra"}, "unit": {"enabled", "desc"}, "pkg": {"status"}, "machine": {"tier", "kerr", "hostname"}}[q.kind]
		if len(extra) > 0 {
			q.conds = append(q.conds, struct{ key, op, val string }{extra[rng.Intn(len(extra))], "=", []string{"", "*"}[rng.Intn(2)]})
		}
	}
	return q
}

func TestAskEqualsBruteForceOverTheFlatLines(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("HAUNTTY_PROPERTY_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d (HAUNTTY_PROPERTY_SEED=%d reproduces)", seed, seed)
	fleets, queries, answered, refused, nonEmpty := 40, 0, 0, 0, 0
	if testing.Short() {
		fleets = 10
	}
	for f := 0; f < fleets; f++ {
		doc := randFleet(rng)
		lines := bruteParse(t, flatText(doc))
		// The level, and who was read there — from the text alone.
		perDepth := map[int]int{}
		for _, l := range lines {
			if l.kind == "machine" {
				perDepth[strings.Count(l.path, "/")]++
			}
		}
		level := -1
		for d, n := range perDepth {
			if n >= 3 && d > level {
				level = d
			}
		}
		read, unread := map[string]bool{}, map[string]bool{}
		for _, l := range lines {
			if l.kind != "machine" || level >= 0 && strings.Count(l.path, "/") != level {
				continue
			}
			if l.fields["censused"] == "false" {
				unread[l.path] = true
			} else {
				read[l.path] = true
			}
		}
		for i := 0; i < 60; i++ {
			bq := randQuery(rng, lines)
			raw := bq.text()
			q, err := ParseAsk(raw)
			if err != nil {
				t.Fatalf("seed %d: the generator wrote a query that does not parse: %v", seed, err)
			}
			nq, err := ParseAsk("not " + raw)
			if err != nil {
				t.Fatal(err)
			}
			queries++
			want := map[string]bool{}
			for _, l := range lines {
				if read[l.path] && bq.matches(l) {
					want[l.path] = true
				}
			}
			res, err := RunAsks([]*AskQuery{q, nq}, doc, "", "")
			if err != nil {
				t.Fatalf("seed %d: %q: %v", seed, raw, err)
			}
			pos, neg := res.Asks[0], res.Asks[1]
			fail := func(format string, a ...any) {
				t.Helper()
				var buf bytes.Buffer
				WriteAsks(&buf, res, FactOpts{FullNames: true})
				t.Fatalf("seed %d, fleet %d, query %q: %s\n%s", seed, f, raw, fmt.Sprintf(format, a...), buf.String())
			}
			if pos.Error != "" || neg.Error != "" {
				// Not answered: only ever when nothing matched, and for both.
				if len(want) != 0 || pos.Error == "" || neg.Error == "" {
					fail("refused (%q / %q) though the brute force finds %d machines", pos.Error, neg.Error, len(want))
				}
				refused++
				continue
			}
			answered++
			got := matchedOf(pos)
			if len(want) > 0 {
				nonEmpty++
			}
			// 1. The answer is the brute force's.
			if strings.Join(got, " ") != strings.Join(sortedKeys(want), " ") {
				fail("answer has %d machines, brute force %d: %v vs %v", len(got), len(want), got, sortedKeys(want))
			}
			// 2. Q and "not Q" partition the machines READ.
			not := neg.Answers[0].Machines
			seen := map[string]int{}
			for _, m := range got {
				seen[m]++
			}
			for _, m := range not {
				seen[m]++
			}
			// A machine not read for this kind of fact is in neither, and named.
			notRead := map[string]bool{}
			for _, n := range pos.NotRead {
				for _, m := range n.Machines {
					notRead[m] = true
					seen[m]++
				}
			}
			if len(got)+len(not)+len(notRead) != len(read) {
				fail("%d match + %d do not + %d not read ≠ %d read", len(got), len(not), len(notRead), len(read))
			}
			for m := range read {
				if seen[m] != 1 {
					fail("read machine %s is in %d of {Q, not Q}", m, seen[m])
				}
			}
			// 3. A machine that was not read is in neither, in no line, and is named.
			for _, a := range []AskAnswer{pos, neg} {
				lines := a.Answers
				if a.Total != nil {
					lines = append(lines, *a.Total)
				}
				for _, l := range lines {
					for _, m := range l.Machines {
						if !read[m] {
							fail("the line %q names %s, which was not read", l.Fact, m)
						}
					}
					if l.Of != len(read)-len(notRead) {
						fail("the line %q is out of %d, %d machines were read and %d not read for it", l.Fact, l.Of, len(read), len(notRead))
					}
				}
				if a.Read != len(read) || strings.Join(a.Unread, " ") != strings.Join(sortedKeys(unread), " ") {
					fail("read=%d unread=%v, the text says read=%d unread=%v", a.Read, a.Unread, len(read), sortedKeys(unread))
				}
			}
		}
	}
	t.Logf("%d fleets, %d queries: %d answered (%d with machines), %d refused as near-misses", fleets, queries, answered, nonEmpty, refused)
	if nonEmpty < queries/5 {
		t.Errorf("the generator is too weak: only %d of %d queries matched anything", nonEmpty, queries)
	}
}
