package census

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The class table: every machine once.

func classText(t *testing.T, doc Doc, o ClassOpts) (string, ClassView) {
	t.Helper()
	v, err := BuildClassView(doc.Entries(), o)
	if err != nil {
		t.Fatal(err)
	}
	v.Taken, v.Saved = doc.Taken(), ""
	var b bytes.Buffer
	WriteClassView(&b, v, o)
	return b.String(), v
}

// readClassTable is the reading rule, as code: the definitions and the rows
// of a printed table back to each machine's value set per kind.
func readClassTable(t *testing.T, text string) (perMachine map[string]map[string][]string, unread []string) {
	t.Helper()
	defs := map[string][]string{}
	letters := map[string]string{}
	for _, ck := range classKinds {
		letters[ck.Letter] = ck.Kind
	}
	perMachine = map[string]map[string][]string{}
	defRE := regexp.MustCompile(`^([A-Z]\d+) = (.*?)   \[(\d+)\](?:   (.*))?$`)
	rowRE := regexp.MustCompile(`^(?:\[r\d+\] )? *(\d+)  ((?:[A-Z]\d+ ?)+)   (.+)$`)
	oneRE := regexp.MustCompile(`^(\S+) ((?:[A-Z]\d+ ?)+)$`)
	place := func(machines []string, codes []string) {
		for _, m := range machines {
			if perMachine[m] == nil {
				perMachine[m] = map[string][]string{}
			} else if len(codes) > 1 {
				t.Fatalf("%s is in two rows", m)
			}
			for _, c := range codes {
				perMachine[m][letters[c[:1]]] = defs[c]
			}
		}
	}
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "#"):
		case strings.HasPrefix(l, "unread: "):
			list, _, _ := strings.Cut(l[strings.Index(l, "   ")+3:], "   (")
			unread, _ = ExpandMachines(list)
		case strings.HasPrefix(l, "unread above: "):
		case defRE.MatchString(l):
			m := defRE.FindStringSubmatch(l)
			var vals []string
			if m[2] != classNone {
				rest := m[2]
				for strings.TrimSpace(rest) != "" {
					tok, r, err := nextToken(strings.TrimLeft(rest, " "))
					if err != nil {
						t.Fatal(err)
					}
					vals, rest = append(vals, tok), r
				}
			}
			defs[m[1]] = vals
			if m[4] != "" { // rows=per-kind: the class carries its machines
				ms, err := ExpandMachines(m[4])
				if err != nil {
					t.Fatal(err)
				}
				place(ms, []string{m[1]})
			}
		case rowRE.MatchString(l):
			m := rowRE.FindStringSubmatch(l)
			ms, err := ExpandMachines(m[3])
			if err != nil || fmt.Sprint(len(ms)) != m[1] {
				t.Fatalf("row %q lists %d machines (%v)", l, len(ms), err)
			}
			place(ms, strings.Fields(m[2]))
		case oneRE.MatchString(l):
			m := oneRE.FindStringSubmatch(l)
			place([]string{m[1]}, strings.Fields(m[2]))
		default:
			t.Fatalf("not a line of the class table: %q", l)
		}
	}
	return perMachine, unread
}

// wantClasses is each read machine's value set per kind, computed straight
// from the flat lines.
func wantClasses(es []FlatEntry, v ClassView, o ClassOpts) map[string]map[string][]string {
	want := map[string]map[string][]string{}
	scope, _ := askLevelOf(es, o.Level)
	for m := range scope.Read {
		want[m] = map[string][]string{}
		for _, k := range v.Order {
			want[m][k] = nil
		}
	}
	vm := map[string]map[string]int{}
	for _, e := range es {
		if want[e.Path] == nil || !contains(v.Order, e.Kind) {
			continue
		}
		if e.Kind == "vm" {
			if vm[e.Path] == nil {
				vm[e.Path] = map[string]int{}
			}
			vm[e.Path][e.Field("state")]++
			continue
		}
		if val := classValue(e, firstNonEmpty(o.Values[e.Kind], classKindOf(e.Kind).Projections[0]), o.All); val != "" && !contains(want[e.Path][e.Kind], val) {
			want[e.Path][e.Kind] = append(want[e.Path][e.Kind], val)
		}
	}
	for m, states := range vm {
		for st, n := range states {
			want[m]["vm"] = append(want[m]["vm"], fmt.Sprintf("%s:%d", st, n))
		}
	}
	// A part that was not read on a machine reads "(not read)" there: a
	// blind line over it, or a facet that another machine carries and this
	// one does not.
	carries := map[string]map[string]bool{} // kind → machines that carry the facet
	for _, e := range es {
		if want[e.Path] == nil {
			continue
		}
		facet := ""
		switch {
		case e.Kind == "machine" && e.Field("kerr") != "":
			facet = "kerr"
		case e.Kind == "pkg" && e.Field("ctr") == "":
			facet = "pkg"
		case e.Kind == "health":
			facet = "health"
		}
		if facet != "" {
			if carries[facet] == nil {
				carries[facet] = map[string]bool{}
			}
			carries[facet][e.Path] = true
		}
	}
	notRead := func(m, k string) bool {
		if carries[k] != nil && !carries[k][m] {
			return true
		}
		area := map[string]string{"port": "ports", "ctr": "containers", "unit": "units", "pkg": "packages", "kerr": "kernel", "vm": "vms", "health": "health", "gpu": "gpus"}[k]
		for _, e := range es {
			if e.Path == m && e.Kind == "blind" && len(e.ID) > 0 {
				for _, b := range strings.Split(e.ID[0], ",") {
					if b == area || b == "census" || strings.HasPrefix(b, area+"/") || area == "containers" && b == "cri" {
						return true
					}
				}
			}
		}
		return false
	}
	for m, kinds := range want {
		for k := range kinds {
			if notRead(m, k) {
				kinds[k] = append(kinds[k], classNotRead)
			}
		}
	}
	for _, kinds := range want {
		for k := range kinds {
			sort.Strings(kinds[k])
		}
	}
	return want
}

func checkClassTable(t *testing.T, doc Doc, o ClassOpts, label string) (string, ClassView) {
	t.Helper()
	text, v := classText(t, doc, o)
	got, unread := readClassTable(t, text)
	want := wantClasses(doc.Entries(), v, o)
	if len(got) != len(want) {
		t.Fatalf("%s: the table places %d machines, %d were read\n%s", label, len(got), len(want), text)
	}
	for m, kinds := range want {
		for k, vals := range kinds {
			g := append([]string(nil), got[m][k]...)
			sort.Strings(g)
			if k == "kerr" {
				// A long text is cut in a definition (the legend and --json
				// have it whole): compare how many, and each by its prefix.
				if len(g) != len(vals) {
					t.Fatalf("%s: %s has %d kerr texts in the table, %d in its flat lines", label, m, len(g), len(vals))
				}
				for i := range g {
					if !strings.HasPrefix(vals[i], strings.TrimSuffix(g[i], "…")) {
						t.Fatalf("%s: %s kerr %q is not %q", label, m, g[i], vals[i])
					}
				}
				continue
			}
			if !reflect.DeepEqual(g, vals) && (len(g) != 0 || len(vals) != 0) {
				t.Fatalf("%s: %s %s reads %q from the table, its flat lines say %q\n%s", label, m, k, g, vals, text)
			}
		}
	}
	scope, _ := askLevelOf(doc.Entries(), o.Level)
	for _, u := range unread {
		if got[u] != nil || !scope.unread[u] {
			t.Fatalf("%s: %s is listed unread and is in a class (or was read)", label, u)
		}
	}
	if len(unread) != len(scope.unread) {
		t.Fatalf("%s: %d unread machines listed, %d were not read", label, len(unread), len(scope.unread))
	}
	// Code numbering: by descending machine count within each kind.
	for k, defs := range v.Kinds {
		for i, d := range defs {
			if d.Code != classKindOf(k).Letter+fmt.Sprint(i) || i > 0 && d.Count > defs[i-1].Count {
				t.Fatalf("%s: %s classes are not numbered by descending count: %+v", label, k, defs)
			}
		}
	}
	// Every read machine in exactly one row; --json holds the same.
	seen := map[string]bool{}
	for _, r := range v.Rows {
		for _, m := range r.Machines {
			if seen[m] {
				t.Fatalf("%s: %s is in two rows", label, m)
			}
			seen[m] = true
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("%s: rows hold %d machines, %d read", label, len(seen), len(want))
	}
	return text, v
}

func TestClassTableReproducesEveryMachine(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("HAUNTTY_PROPERTY_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d (HAUNTTY_PROPERTY_SEED=%d reproduces)", seed, seed)
	for round := 0; round < 60; round++ {
		doc := randFleet(rng)
		o := ClassOpts{}
		switch rng.Intn(6) {
		case 1:
			o.PerMachine = true
		case 2:
			o.Kinds, o.Values = []string{"port"}, map[string]string{"port": "port"}
		case 3:
			o.Kinds, o.Values = []string{"ctr", "unit"}, map[string]string{"ctr": "image", "unit": "name"}
		case 4:
			o.Budget = 1 // forces the per-kind fallback
		case 5:
			o.Level, o.FullNames = "all", true
		}
		checkClassTable(t, doc, o, fmt.Sprintf("round %d %+v", round, o))
	}
}

func TestGoldenClassTable(t *testing.T) {
	doc := synthDoc(30, true)
	text, v := checkClassTable(t, doc, ClassOpts{Handles: true}, "synthetic 60")
	dir := filepath.Join("testdata", "class")
	censustest.GoldenFile(t, filepath.Join(dir, "by-class.txt"), text)
	js, _ := json.MarshalIndent(v, "", "  ")
	censustest.GoldenFile(t, filepath.Join(dir, "by-class.json"), string(js)+"\n")
	ports, _ := checkClassTable(t, doc, ClassOpts{Kinds: []string{"port"}, Values: map[string]string{"port": "port"}}, "ports")
	censustest.GoldenFile(t, filepath.Join(dir, "ports.txt"), ports)
	per, pv := checkClassTable(t, doc, ClassOpts{PerMachine: true}, "per-machine")
	censustest.GoldenFile(t, filepath.Join(dir, "per-machine.txt"), per)
	kind, _ := checkClassTable(t, doc, ClassOpts{Budget: 1}, "per-kind")
	censustest.GoldenFile(t, filepath.Join(dir, "per-kind.txt"), kind)

	lines := strings.Split(text, "\n")
	if !strings.HasPrefix(lines[0], "# hauntty census by-class v1 taken=2026-12-01T09:00:00Z machines=") || !strings.Contains(lines[0], " level=guests kinds=port,ctr,unit,pkg") {
		t.Errorf("header: %s", lines[0])
	}
	censustest.MustContain(t, text, "\nP0 = ", "\nC0 = (none)   [", "# machines: ", " read in ", "\n[r1] ", "\nunread: ", "   (not in any class: not read)\n", "vm-{0")
	censustest.MustContain(t, kind, " rows=per-kind ")
	censustest.MustContain(t, ports, " kinds=port values=port:port rows=", "\nP0 = 22 53 9200   [")
	// --per-machine: every read machine once, sorted, with the codes of the grouped form.
	n := 0
	for _, l := range strings.Split(per, "\n") {
		if f := strings.Fields(l); len(f) > 1 && strings.Contains(f[0], "/") && !strings.HasPrefix(l, "unread") {
			n++
			if got := strings.Join(f[1:], " "); got != strings.Join(v.perMachine[f[0]], " ") || got != strings.Join(pv.perMachine[f[0]], " ") {
				t.Errorf("%s is %q per machine and %q in the grouped form", f[0], got, strings.Join(v.perMachine[f[0]], " "))
			}
		}
	}
	if n != v.Read {
		t.Errorf("--per-machine lists %d machines, %d were read", n, v.Read)
	}
	// A projection changes what a class is built from: one more
	// distinguishing field never gives fewer classes, and the bare port
	// number writes a published port by its number, not by its container.
	full, _ := BuildClassView(doc.Entries(), ClassOpts{Kinds: []string{"port"}})
	rich, _ := BuildClassView(doc.Entries(), ClassOpts{Kinds: []string{"port"}, Values: map[string]string{"port": "port/process/user"}})
	bare, _ := BuildClassView(doc.Entries(), ClassOpts{Kinds: []string{"port"}, Values: map[string]string{"port": "port"}})
	if len(full.Kinds["port"]) != 10 || len(rich.Kinds["port"]) != 25 || len(bare.Kinds["port"]) != 25 || strings.Contains(ports, "ctr:front") {
		t.Errorf("classes by projection: port %d, port/process %d, port/process/user %d", len(bare.Kinds["port"]), len(full.Kinds["port"]), len(rich.Kinds["port"]))
	}
	// The same input gives the same bytes.
	if again, _ := classText(t, doc, ClassOpts{Handles: true}); again != text {
		t.Error("two renderings of one census differ")
	}
}

// The kind letters are part of the view's contract.
func TestClassKindLettersAreFixed(t *testing.T) {
	want := map[string]string{"port": "P", "ctr": "C", "unit": "U", "pkg": "K", "kerr": "E", "vm": "V", "health": "H", "gpu": "G"}
	if len(classKinds) != len(want) {
		t.Fatalf("%d class kinds, the contract fixes %d", len(classKinds), len(want))
	}
	seen := map[string]bool{}
	for _, ck := range classKinds {
		if want[ck.Kind] != ck.Letter || seen[ck.Letter] {
			t.Errorf("kind %s has the letter %s, the contract says %s", ck.Kind, ck.Letter, want[ck.Kind])
		}
		seen[ck.Letter] = true
		if kindOf(ck.Kind) == nil {
			t.Errorf("class kind %s is not a kind of the census registry", ck.Kind)
		}
	}
	censustest.MustContain(t, ContractDoc(ContractParams{}), "`P` port, `C` ctr, `U` unit, `K` pkg, `E` kerr, `V` vm, `H` health, `G` gpu")
}

// The port projection is the port number, a published port included.
func TestPublishedPortClassValue(t *testing.T) {
	e := FlatEntry{Path: "hv1/vm-003", Kind: "port", ID: []string{"tcp/8003", "conmon"}}
	e.Set("ctr", "front")
	if v := classValue(e, "port", false); v != "8003" {
		t.Errorf("a published port under --values port reads %q, want its number", v)
	}
}

// A value a process chose cannot forge a row of the class table.
func TestClassTableQuotesWhatDoesNotPrint(t *testing.T) {
	for _, v := range []string{"x\n1000 P0 ", "a b", "tab\there", " "} {
		got := classToken(v)
		if !strings.HasPrefix(got, `"`) || strings.ContainsAny(got, "\n \t ") {
			t.Errorf("classToken(%q) = %q", v, got)
		}
	}
	if classToken("22/sshd") != "22/sshd" {
		t.Error("a plain value was quoted")
	}
}
