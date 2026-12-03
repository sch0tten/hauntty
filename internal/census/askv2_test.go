package census

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The agent profile's answer text, ask v2 (askv2.go): one golden file per
// fixture, in v1 beside v2 (the same answers before and after), a property
// test that every machine of every answer is read back from the v2 text
// with the bench's own reader, and a fuzz target for the folding.

// v2Text is the ask v2 text of res within budget bytes (0 = none).
func v2Text(res AskResult, budget int) string {
	var b bytes.Buffer
	WriteAsks(&b, res, FactOpts{Compact: true, Budget: budget})
	return b.String()
}

// v1Text is the text of the script and human profiles.
func v1Text(res AskResult) string {
	var b bytes.Buffer
	WriteAsks(&b, res, FactOpts{})
	return b.String()
}

// guestsOf are the guests of a document that were read, in order.
func guestsOf(doc Doc) []*protocol.InventoryInfo {
	var out []*protocol.InventoryInfo
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			if g := hv.VMs[i].Nested; g != nil {
				out = append(out, g)
			}
		}
	}
	return out
}

// mixedDoc is synthDoc(30) with an exited container beside the running ones
// on every seventh guest, so that a machine can have two states.
func mixedDoc() Doc {
	doc := synthDoc(30, false)
	for i, g := range guestsOf(doc) {
		if i%7 == 3 {
			g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("ee%010d", i),
				Name: "migrate", Image: "registry.test/migrate:3", State: "exited"})
		}
	}
	for _, hv := range doc.Fleet.Machines {
		protocol.BuildVisibility(hv)
	}
	return doc
}

// wordsDoc is synthDoc(10) with guest names that end in no number: some
// share their first word, some share none.
func wordsDoc() Doc {
	doc := synthDoc(10, false)
	words := []string{"amber-otter", "amber-heron", "amber-lake", "cedar-flint", "cedar-vale", "dusk", "ember", "frost-tern", "gale-moss", "gale-reed",
		"opal-wren", "opal-crane", "quartz", "reef-lark", "slate-fern", "slate-pine", "thorn", "umber-kite", "vale-rook", "wisp"}
	k := 0
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			if strings.HasPrefix(hv.VMs[i].Name, "vm-") {
				hv.VMs[i].Name = words[k]
				if g := hv.VMs[i].Nested; g != nil {
					g.Hostname = words[k]
				}
				k++
			}
		}
		protocol.BuildVisibility(hv)
	}
	return doc
}

// unreadDoc is synthDoc(30) with guests not read for two reasons: the
// agent does not answer (vm-009, vm-032, vm-055 in the synthetic fleet),
// and the agent answers with guest-exec disabled (vm-014, vm-041); and
// every running container's OS not read on two guests.
func unreadDoc() Doc {
	doc := synthDoc(30, false)
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			vm := &hv.VMs[i]
			if vm.Name == "vm-014" || vm.Name == "vm-041" {
				vm.Agent = &protocol.GuestAgent{Present: true, Exec: false}
				vm.NestedTier, vm.Nested = protocol.TierAgentInfo, &protocol.InventoryInfo{Hostname: vm.Name, OS: &protocol.OSInfo{ID: "debian", VersionID: "13"}}
			}
			if g := vm.Nested; g != nil && (vm.Name == "vm-012" || vm.Name == "vm-036") {
				g.Sources = append(g.Sources, protocol.SourceInfo{Area: "containers/os", Status: "error", Note: "no process found in the cgroup of 1 of 1 running container(s), so their OS and packages were not read: cache"})
			}
			if g := vm.Nested; g != nil && len(g.Containers) > 0 && vm.Name != "vm-012" && vm.Name != "vm-036" {
				for c := range g.Containers {
					g.Containers[c].OS = &protocol.ContainerOS{ID: "alpine", VersionID: "3.20", Pkg: "apk"}
				}
			}
		}
		protocol.BuildVisibility(hv)
	}
	return doc
}

// budgetDoc is capDoc with guest names that fold into nothing (each its own
// pair of words), so that its lists are long.
func budgetDoc() Doc {
	doc := capDoc()
	a := []string{"amber", "cedar", "dusk", "ember", "frost", "gale", "opal", "reef", "slate"}
	b := []string{"otter", "heron", "lake", "flint", "vale", "tern", "moss", "wren", "crane"}
	k := 0
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			if strings.HasPrefix(hv.VMs[i].Name, "vm-") {
				name := a[k%len(a)] + b[(k/len(a))%len(b)] + string(rune('a'+k/81))
				hv.VMs[i].Name = name
				if g := hv.VMs[i].Nested; g != nil {
					g.Hostname = name
				}
				k++
			}
		}
		protocol.BuildVisibility(hv)
	}
	return doc
}

// exampleDoc is unreadDoc with an exited container beside the running ones
// on every other guest that runs some, and one more on the last.
func exampleDoc() Doc {
	doc := unreadDoc()
	gs := guestsOf(doc)
	for i, g := range gs {
		if len(g.Containers) > 0 && i%2 == 0 {
			g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("ee%010d", i),
				Name: "migrate", Image: "registry.test/migrate:3", State: "exited"})
		}
	}
	last := gs[len(gs)-1]
	last.Containers = append(last.Containers, protocol.ContainerInfo{Runtime: "docker", Scope: "system", ID: "ef0000000001",
		Name: "worker-2", Image: "registry.test/worker:1.0.3", State: "exited"})
	for _, hv := range doc.Fleet.Machines {
		protocol.BuildVisibility(hv)
	}
	return doc
}

// The example of ask v2 in the contract (§8.2) is the text the code prints
// for the example fixture, line for line.
func TestAskV2ContractExampleIsReal(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("testdata", "ask", "v2", "example.v2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeAskV2(&b)
	doc := b.String()
	start := strings.Index(doc, "```\n")
	end := strings.Index(doc[start+4:], "```")
	if start < 0 || end < 0 {
		t.Fatal("no example in the v2 section")
	}
	for _, l := range strings.Split(strings.TrimSpace(doc[start+4:start+4+end]), "\n")[1:] {
		if !strings.Contains(string(golden), l+"\n") {
			t.Errorf("the contract's example line is not what the code prints:\n%s", l)
		}
	}
}

// askV2Fixtures are the golden fixtures: a document and the questions
// asked of it, one call each.
var askV2Fixtures = []struct {
	name  string
	doc   func() Doc
	asks  []string
	limit int // the output budget (0 = none)
}{
	// The same image on every guest: ranges fold the lists.
	{"uniform", func() Doc { return Doc{Fleet: qaFleet(40)} }, []string{"port tcp/4444", "pkg openssl version<3.0.13-0ubuntu3.11", "ctr by image",
		"vm state!=running", "unit state=failed", "blind"}, 0},
	// Several facts and values: no total line, rarest first, lean lines,
	// by K writes K=value, a machine with two values on one line.
	{"mixed", mixedDoc, []string{"ctr state!=running", "ctr by state", "port tcp/* port!=tcp/53 by port", "count ctr>=2", "ctr by image", "port tcp/7070"}, 0},
	// Names that end in no number: grouped by their first word.
	{"words", wordsDoc, []string{"port tcp/22", "ctr by image", "not port tcp/22"}, 0},
	// Over the output budget: the lines with the most machines lose their
	// lists first, each one says so, and the rarest stay named.
	{"budget", budgetDoc, []string{"ctr name=app by image", "port tcp/22"}, 4000},
	// A question that cannot be read beside two that can: answered in place.
	{"refused", func() Doc { return synthDoc(30, false) }, []string{"port tcp/7070", "ctr by owner", "unit state=failed"}, 0},
	// The example of the contract (§8.2): two reasons not read, a filter
	// question and a by question with a machine of two values.
	{"example", exampleDoc, []string{"ctr state!=running", "ctr by state"}, 0},
	// The containers' runtime record: every key a question names is on
	// every line, an address included.
	{"ctrfacts", ctrFactsDoc, []string{"ctr restarts>0", "ctr ip=192.0.2.14", "ctr image=*redis* bind=any", "count ctr.restarted>0", "ctr restarts>0 by image"}, 0},
	// Unread for two reasons, once per call; a part not read only where the
	// question reads it.
	{"unread", unreadDoc, []string{"ctr by image", "ctr os=alpine*", "count ctr>=2", "blind"}, 0},
}

func TestAskV2Golden(t *testing.T) {
	for _, fx := range askV2Fixtures {
		t.Run(fx.name, func(t *testing.T) {
			qs := ParseAsksEach(fx.asks)
			res, err := RunAsks(qs, fx.doc(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			for i := range res.Asks {
				res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
			}
			dir := filepath.Join("testdata", "ask", "v2")
			v2 := v2Text(res, fx.limit)
			censustest.GoldenFile(t, filepath.Join(dir, fx.name+".v2.txt"), v2)
			censustest.GoldenFile(t, filepath.Join(dir, fx.name+".v1.txt"), v1Text(res))
			if err := ValidateCommentLine(strings.SplitN(v2, "\n", 2)[0]); err != nil {
				t.Errorf("v2 header: %v", err)
			}
			checkV2Readable(t, res, v2, fx.limit)
		})
	}
}

// Each rule, on the golden fixtures: what the text says and does not say.
func TestAskV2Rules(t *testing.T) {
	run := func(doc Doc, budget int, asks ...string) (AskResult, string) {
		res, err := RunAsks(ParseAsksEach(asks), doc, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for i := range res.Asks {
			res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
		}
		return res, v2Text(res, budget)
	}
	// The version is in the header; v1 is what --all and the other profiles print.
	_, text := run(mixedDoc(), 0, "ctr by state")
	if !strings.HasPrefix(text, "# hauntty census ask v2 ") {
		t.Errorf("header: %.80s", text)
	}
	var v1 bytes.Buffer
	res, _ := run(mixedDoc(), 0, "ctr by state")
	WriteAsks(&v1, res, FactOpts{Compact: true, All: true})
	if !strings.HasPrefix(v1.String(), "# hauntty census ask v1 ") {
		t.Errorf("--all header: %.80s", v1.String())
	}

	// Unread once per call, grouped by reason, referenced by each question.
	_, text = run(unreadDoc(), 0, "ctr by image", "count ctr>=2", "port tcp/22")
	if n := strings.Count(text, "[u1] unread 4, not checked (say so) — agent=absent: hv1/vm-009 hv2/vm-055; agent=no-exec: hv1/vm-014 hv2/vm-041\n"); n != 1 {
		t.Errorf("the unread block is printed %d times:\n%s", n, text)
	}
	if n := strings.Count(text, " [u1]\n"); n != 3 {
		t.Errorf("%d of 3 questions name [u1]:\n%s", n, text)
	}

	// No total line: a filter question's machines are named once, on its lines.
	_, text = run(mixedDoc(), 0, "ctr state!=running")
	censustest.MustNotContain(t, text, "the same machines", "total=")
	censustest.MustContain(t, text, "# [a1] ctr state!=running   8 of 58 read [u1]\n")

	// Lean lines: the identity and the keys asked; by K writes K=value.
	censustest.MustContain(t, text, " migrate image=registry.test/migrate:3 state=exited   on: ")
	censustest.MustNotContain(t, text, "scope=", "podman/system")
	_, text = run(mixedDoc(), 0, "port tcp/* port!=tcp/53 by port")
	censustest.MustContain(t, text, " port=tcp/7070   on: ")
	censustest.MustNotContain(t, text, "facts=", "/58 ")

	// A machine with two values is on one line, when that is shorter.
	_, text = run(unreadDoc(), 0, "ctr by image")
	censustest.MustContain(t, text, " image=registry.test/cache:5,registry.test/front:2.1,registry.test/queue:7,registry.test/worker:1.0.3   on: hv1/vm-{012,024} hv2/vm-{036,048,060}\n")

	// Ranges fold runs of numbers; names without a number fold by word.
	_, text = run(Doc{Fleet: qaFleet(40)}, 0, "ctr by image")
	censustest.MustContain(t, text, "n02/qa-n02-{001-009,011-040}")
	_, text = run(wordsDoc(), 0, "port tcp/22")
	censustest.MustContain(t, text, "hv1/amber-{heron,lake,otter}")

	// Blind spots by cause; a machine not read at all only on the [u] line.
	_, text = run(unreadDoc(), 0, "blind")
	censustest.MustContain(t, text, "# [a1] blind   2 of 56 read [u1]\n2 containers/os probe failed   on: hv1/vm-012 hv2/vm-036\n")
	censustest.MustNotContain(t, text, "no process found", "contents not censused")
	// The denominator of a blind question is the machines read, whatever
	// its area and whether a line matches: the unread are on [u1] only.
	_, text = run(unreadDoc(), 0, "blind containers/state", "blind containers/os", "not blind containers/os")
	censustest.MustContain(t, text, "# [a1] blind containers/state   0 of 56 read [u1]\n",
		"# [a2] blind containers/os   2 of 56 read [u1]\n", "# [a3] not blind containers/os   54 of 56 read [u1]\n")
	censustest.MustNotContain(t, text, " of 60 ")

	// `unread (<part>)` only when the question reads that part.
	_, text = run(unreadDoc(), 0, "ctr by image")
	censustest.MustNotContain(t, text, "unread (containers")
	_, text = run(unreadDoc(), 0, "ctr os=alpine*")
	censustest.MustContain(t, text, "unread (containers/os): 2   hv1/vm-012 hv2/vm-036")

	// Rarest first, every line, no cap.
	res, text = run(capDoc(), 0, "ctr name=app by image")
	if strings.Contains(text, "more lines") || strings.Count(text, " image=") != len(res.Asks[0].Answers) {
		t.Errorf("v2 capped the lines:\n%s", text)
	}
	first := regexp.MustCompile(`(?m)^\[a1\.1\] (\d+) `).FindStringSubmatch(text)
	if first == nil || first[1] != "1" {
		t.Errorf("the first line is not the rarest:\n%.600s", text)
	}

	// Over the budget: the most common lines lose their lists, and say so;
	// the rarest are named.
	_, text = run(budgetDoc(), 4000, "ctr name=app by image", "port tcp/22")
	censustest.MustContain(t, text, askNamesLeftOut+"\n", "# note: a line that ends (names: --json)",
		"image=registry.test/app:0.9-old name=app   on: ")

	// A bad question beside good ones: answered in place, the others answered.
	_, text = run(synthDoc(30, false), 0, "port tcp/7070", "ctr by owner", "unit state=failed")
	censustest.MustContain(t, text, "# [a2] ctr by owner\nerror: ", "# [a3] unit state=failed   ", "# answered 2 of 3 questions; not answered: [a2] (exit status 2)\n")
}

// The v2 text changes nothing else: --json is the same answers, and the
// lines a handle records are the printed ones.
func TestAskV2LeavesJSONAndRecordsThePrintedLines(t *testing.T) {
	res, err := RunAsks(ParseAsksEach([]string{"ctr by state", "port tcp/7070"}), mixedDoc(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	js := func() string {
		b, err := marshalNoEscape(res)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := js()
	_ = v2Text(res, 0)
	if js() != before || strings.Contains(before, "printed") || !strings.Contains(before, `"fact":"ctr state=exited scope=podman/system`) {
		t.Error("--json changed with the v2 text")
	}
	p := PrintedAnswer(res.Asks[0], FactOpts{Compact: true})
	if len(p.Answers) != 2 || p.Answers[0].Fact != "state=exited" || p.Answers[0].Count != 8 || p.Query != res.Asks[0].Query || len(p.Unread) != len(res.Asks[0].Unread) {
		t.Errorf("PrintedAnswer: %+v", p.Answers)
	}
}

// ------------------------------------------------------------- reading

var (
	v2UnreadRE   = regexp.MustCompile(`^\[(u\d+)\] unread \d+, not checked \(say so\)(?: — (.*)|: (.*))$`)
	v2AboveRE    = regexp.MustCompile(`^(.*?)(?:; and |^\[u\d+\] )unread above (\d+), not read, so the machines under (it|them) are unknown(?: \(say so\))?: (.*)$`)
	v2QuestionRE = regexp.MustCompile(`^# \[(a\d+)\] .*   (\d+) of (\d+) (read|domains)(?: level=\S+)?(?: \[(u\d+)\])?$`)
	v2LineRE     = regexp.MustCompile(`^(?:\[a\d+\.(\d+)\] )?(\d+)(?: (.*?))?(?:   on: (.*)|   \(names: --json\))?$`)
)

// v2Read is what a reader gets back from a v2 text, per answer handle: the
// machines of each line in order (nil for a line written without them),
// each line's count, and the machines its [u] block names.
type v2Read struct {
	lines  [][]string
	counts []int
	sizes  []int // each line's list as written, "   on: " included
	unread []string
	of     int
}

func readV2(t *testing.T, text string) map[string]*v2Read {
	t.Helper()
	blocks := map[string][]string{}
	out := map[string]*v2Read{}
	var cur *v2Read
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n")[1:] {
		// The machines above the level close a [u] line (or are the line):
		// they are not the answer's machines not read, so they are set aside.
		if strings.HasPrefix(l, "[u") {
			if m := v2AboveRE.FindStringSubmatch(l); m != nil {
				if m[1] == "" {
					continue
				}
				l = m[1]
			}
		}
		if m := v2UnreadRE.FindStringSubmatch(l); m != nil {
			if m[3] != "" {
				ns, _ := benchExpand(m[3])
				blocks[m[1]] = append(blocks[m[1]], ns...)
				continue
			}
			for _, part := range strings.Split(m[2], "; ") {
				i := strings.LastIndex(part, ": ")
				ns, _ := benchExpand(part[i+2:])
				blocks[m[1]] = append(blocks[m[1]], ns...)
			}
			continue
		}
		if m := v2QuestionRE.FindStringSubmatch(l); m != nil {
			cur = &v2Read{unread: blocks[m[5]]}
			cur.of, _ = strconv.Atoi(m[3])
			out[m[1]] = cur
			continue
		}
		if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "[u") || strings.HasPrefix(l, "unread (") || strings.HasPrefix(l, "error: ") || strings.HasPrefix(l, "  ") {
			if !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, "[u") {
				cur = nil
			}
			continue
		}
		m := v2LineRE.FindStringSubmatch(l)
		if m == nil || cur == nil {
			t.Errorf("not a v2 answer line: %q", l)
			continue
		}
		n, _ := strconv.Atoi(m[2])
		cur.counts = append(cur.counts, n)
		cur.sizes = append(cur.sizes, len(l)-strings.Index(l+"   on: ", "   on: "))
		if strings.HasSuffix(l, askNamesLeftOut) {
			cur.lines = append(cur.lines, nil)
			continue
		}
		ns, cut := benchExpand(m[4])
		if ns == nil {
			ns = []string{} // a line of no machines
		}
		if cut {
			t.Errorf("a list reads as cut: %q", l)
		}
		cur.lines = append(cur.lines, ns)
	}
	return out
}

// checkV2Readable reads every answer of res back from its v2 text: each
// listed line names exactly its count of machines, exactly the printed
// line's; together the lines name exactly the machines of the answer
// (--json), the blind answer's unread ones on the [u] line; and the [u]
// line names exactly the machines not read.
func checkV2Readable(t *testing.T, res AskResult, text string, budget int) {
	t.Helper()
	got := readV2(t, text)
	for _, a := range res.Asks {
		if a.Error != "" {
			continue
		}
		r := got[a.Handle]
		if r == nil {
			t.Errorf("%s (%s): no answer in the text", a.Handle, a.Query)
			continue
		}
		printed := PrintedAnswer(a, FactOpts{Compact: true, Budget: budget}).Answers
		if len(r.lines) != len(printed) {
			t.Errorf("%s (%s): %d lines read, %d printed", a.Handle, a.Query, len(r.lines), len(printed))
			continue
		}
		fromText := map[string]bool{}
		complete := true
		for k, ms := range r.lines {
			if ms == nil {
				complete = false
				continue
			}
			sort.Strings(ms)
			if r.counts[k] != len(ms) || strings.Join(ms, " ") != strings.Join(printed[k].Machines, " ") {
				t.Errorf("%s (%s) line %d: says %d, reads %v, printed %v", a.Handle, a.Query, k+1, r.counts[k], ms, printed[k].Machines)
			}
			for _, m := range ms {
				fromText[m] = true
			}
		}
		want := map[string]bool{}
		for _, l := range a.Answers {
			for _, m := range l.Machines {
				want[m] = true
			}
		}
		if a.Total != nil {
			for _, m := range a.Total.Machines {
				want[m] = true
			}
		}
		unread := map[string]bool{}
		for _, m := range r.unread {
			unread[m] = true
		}
		for _, m := range a.Unread {
			if !unread[m] {
				t.Errorf("%s (%s): %s is not read and not named", a.Handle, a.Query, m)
			}
		}
		if len(unread) != len(a.Unread) {
			t.Errorf("%s (%s): [u] names %d machines, %d were not read", a.Handle, a.Query, len(unread), len(a.Unread))
		}
		if !complete {
			continue
		}
		for m := range want {
			if !fromText[m] && !(strings.HasPrefix(a.Query, "blind") && unread[m]) {
				t.Errorf("%s (%s): %s is in the answer and not in the text", a.Handle, a.Query, m)
			}
		}
		for m := range fromText {
			if !want[m] {
				t.Errorf("%s (%s): %s is in the text and not in the answer", a.Handle, a.Query, m)
			}
		}
	}
}

// renameGuests gives the guests of doc names of one style: numbers of
// mixed widths, words that share a first word or not, or a mix.
func renameGuests(rng *rand.Rand, doc Doc) {
	style := rng.Intn(4)
	words := []string{"amber", "cedar", "dusk", "ember", "frost", "gale", "opal", "reef"}
	used := map[string]bool{}
	for _, hv := range doc.Fleet.Machines {
		for i := range hv.VMs {
			vm := &hv.VMs[i]
			var name string
			for name == "" || used[name] {
				switch style {
				case 0:
					name = vm.Name // vm-001 …: ranges
				case 1:
					name = fmt.Sprintf("web%d", rng.Intn(120)) // numbers of one to three digits
				case 2:
					name = words[rng.Intn(len(words))] + "-" + words[rng.Intn(len(words))] + string(rune('a'+rng.Intn(26)))
				default:
					switch rng.Intn(3) {
					case 0:
						name = fmt.Sprintf("db-%02d", rng.Intn(100))
					case 1:
						name = words[rng.Intn(len(words))] + string(rune('a'+rng.Intn(26)))
					default:
						name = words[rng.Intn(len(words))] + "-" + string(rune('a'+rng.Intn(26))) + "-x"
					}
				}
				if used[name] {
					name = name + "q" + strconv.Itoa(rng.Intn(1000))
				}
			}
			used[name] = true
			vm.Name = name
			if vm.Nested != nil {
				vm.Nested.Hostname = name
			}
		}
		protocol.BuildVisibility(hv)
	}
}

// For random fleets and questions, the v2 text names every machine of every
// answer, exactly, read back with the bench's reader; and within a budget,
// a line written without its machines never has fewer machines than a line
// written with them.
func TestAskV2TextIsTheAnswer(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("HAUNTTY_PROPERTY_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d (HAUNTTY_PROPERTY_SEED=%d reproduces)", seed, seed)
	fleets := 40
	if testing.Short() {
		fleets = 10
	}
	fixed := []string{"ctr by state", "ctr by image", "port tcp/* by port", "not port tcp/22", "vm by state", "vm state!=running", "blind",
		"count ctr>=1", "unit state=failed", "pkg zlib1g by version", "port by user", "ctr state!=running"}
	for f := 0; f < fleets; f++ {
		doc := randFleet(rng)
		renameGuests(rng, doc)
		lines := bruteParse(t, flatText(doc))
		var asks []string
		for i := 0; i < 6; i++ {
			asks = append(asks, fixed[rng.Intn(len(fixed))], randQuery(rng, lines).text())
		}
		res, err := RunAsks(ParseAsksEach(asks), doc, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for i := range res.Asks {
			res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
		}
		text := v2Text(res, 0)
		checkV2Readable(t, res, text, 0)
		// Within a budget: the lines that lost their lists are the ones
		// with the most machines (a list no longer than the mark that
		// would replace it is always written).
		budget := askAnswerBudgetReserve + len(text)/3
		cut := v2Text(res, budget)
		read := readV2(t, cut)
		minCut, maxListed := -1, -1
		for _, r := range read {
			for k, ms := range r.lines {
				switch {
				case ms == nil && (minCut < 0 || r.counts[k] < minCut):
					minCut = r.counts[k]
				case ms != nil && r.sizes[k] > len(askNamesLeftOut) && r.counts[k] > maxListed:
					maxListed = r.counts[k]
				}
			}
		}
		if minCut >= 0 && minCut < maxListed {
			t.Errorf("seed %d: a line of %d machines lost its list while one of %d kept it", seed, minCut, maxListed)
		}
		if t.Failed() {
			t.Logf("fleet %d, asks %q:\n%s", f, asks, text)
			return
		}
	}
}

// A key the question names is on every line of its answer, a by answer's
// included, and a field the by-fact view leaves out (an address) is read
// from the line itself. Pinned on keys every build has.
func TestAskV2LinesStateTheKeysAsked(t *testing.T) {
	for _, c := range []struct {
		doc  Doc
		ask  string
		want []string
	}{
		{exampleDoc(), "ctr state!=running by image", []string{" state=exited"}},
		{synthDoc(10, false), "port tcp/22 addrs=*", []string{" addrs="}},
		{synthDoc(10, false), "port addrs=* by port", []string{" addrs="}},
		{exampleDoc(), "ctr image=*queue* ports=*", []string{" ports="}},
	} {
		res, err := RunAsks(ParseAsksEach([]string{c.ask}), c.doc, "", "")
		if err != nil {
			t.Fatal(err)
		}
		lines := PrintedAnswer(res.Asks[0], FactOpts{Compact: true}).Answers
		if len(lines) == 0 || lines[0].Count == 0 {
			t.Errorf("%s: the fixture matches nothing", c.ask)
		}
		for _, l := range lines {
			for _, w := range c.want {
				if !strings.Contains(" "+l.Fact, w) {
					t.Errorf("%s: a line does not state%s: %q", c.ask, w, l.Fact)
				}
			}
		}
	}
}

// ctrFactsDoc is synthDoc(10) with the runtime's record of each container:
// restarts (some restarted, an exited one with its exit status), the
// restart policy, and the container's network and address; one cache
// container per hypervisor publishes a port to every address.
func ctrFactsDoc() Doc {
	doc := synthDoc(10, false)
	n := 0
	for gi, g := range guestsOf(doc) {
		for i := range g.Containers {
			c := &g.Containers[i]
			n++
			r := 0
			if n%4 == 1 {
				r = 1 + n%3
			}
			c.Restarts, c.RestartPolicy = &r, "always"
			c.Networks = []protocol.ContainerNet{{Name: "podman", IP: fmt.Sprintf("192.0.2.%d", 10+n)}}
		}
		if gi == 2 {
			x := 137
			g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: "dd0000000001", Name: "cache",
				Image: "docker.io/library/redis:7", State: "exited", ExitCode: &x, Restarts: new(int), RestartPolicy: "no"})
		}
		if gi == 5 || gi == 12 {
			r := 0
			g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("dd%010d", gi), Name: "cache",
				Image: "docker.io/library/redis:7", State: "running", Ports: []string{"0.0.0.0:6379->6379/tcp"}, Restarts: &r, RestartPolicy: "always",
				Networks: []protocol.ContainerNet{{Name: "podman", IP: fmt.Sprintf("192.0.2.%d", 100+gi)}}})
		}
	}
	for _, hv := range doc.Fleet.Machines {
		protocol.BuildVisibility(hv)
	}
	return doc
}

// The keys of the containers' runtime record, on every line of an answer
// that names them — a by answer's and a count's included — and an address,
// which the by-fact view leaves out, written when the question asks it.
func TestAskV2LinesStateTheContainerKeysAsked(t *testing.T) {
	doc := ctrFactsDoc()
	for _, c := range []struct {
		ask, want string
		lines     int // at least
	}{
		{"ctr restarts>0", " restarts=", 2},
		{"ctr restarts>0 by image", " restarts=", 2},
		{"ctr ip=192.0.2.14", " ip=192.0.2.14", 1},
		{"ctr image=*redis* bind=any", " bind=any", 1},
		{"count ctr.restarted>0", "ctr.restarted=", 1},
		{"ctr exit=* by net", " exit=137", 1},
	} {
		res, err := RunAsks(ParseAsksEach([]string{c.ask}), doc, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if e := res.Asks[0].Error; e != "" {
			t.Fatalf("%s: %s", c.ask, e)
		}
		lines := PrintedAnswer(res.Asks[0], FactOpts{Compact: true}).Answers
		if len(lines) < c.lines || lines[0].Count == 0 {
			t.Errorf("%s: %d lines, want %d or more: %+v", c.ask, len(lines), c.lines, lines)
		}
		for _, l := range lines {
			if !strings.Contains(" "+l.Fact, c.want) {
				t.Errorf("%s: a line does not state %s: %q", c.ask, strings.TrimSpace(c.want), l.Fact)
			}
		}
	}
}

// One label names one set, on one line: an answer whose machines below the
// level and above it were not read has them on one [u] line, and an answer
// with only the ones above has its own label. "Copy the [u1] line" is then
// one line, and the line says "it" of one machine and "them" of several.
func TestAskV2OneLabelIsOneLine(t *testing.T) {
	res, err := RunAsks(ParseAsksEach([]string{"ctr by scope", "vm state!=running"}), contractDocFixture(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range res.Asks {
		res.Asks[i].Handle = "a" + strconv.Itoa(i+1)
	}
	text := v2Text(res, 0)
	seen := map[string]int{}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "[u") {
			seen[l[:strings.Index(l, "]")+1]]++
		}
	}
	if len(seen) != 2 {
		t.Fatalf("want two [u] labels (one per set), got %v:\n%s", seen, text)
	}
	for label, n := range seen {
		if n != 1 {
			t.Errorf("%s is on %d lines:\n%s", label, n, text)
		}
	}
	censustest.MustContain(t, text,
		"; and unread above 1, not read, so the machines under it are unknown: x-gone\n",
		"[u2] unread above 1, not read, so the machines under it are unknown (say so): x-gone\n",
		"# [a1] ctr by scope   6 of 7 read [u1]\n", "# [a2] vm state!=running   2 of 12 domains [u2]\n")
	censustest.MustNotContain(t, text, "under them are unknown")
	checkV2Readable(t, res, text, 0)
}
