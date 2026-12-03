package census

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The digest folds the ports a container already explains,
// and every deduplicated level states its own sums.

func byFactText(doc Doc, o FactOpts) string {
	var buf bytes.Buffer
	WriteFactView(&buf, FactViewOf(doc, ""), o)
	return buf.String()
}

func TestScopeUnitFact(t *testing.T) {
	for in, want := range map[string]string{
		"podman-1219.scope": "podman-<n>.scope",
		"libpod-conmon-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.scope": "libpod-conmon-<id>.scope",
		"session-42.scope":       "session-<n>.scope",
		"docker.service":         "docker.service", // not a scope: as written
		"user@1001.service":      "user@1001.service",
		"run-r1a2b.scope":        "run-r<n>a<n>b.scope",
		"machine-qemu-7.scope":   "machine-qemu-<n>.scope",
		"app-deadbeef.scope":     "app-deadbeef.scope", // a short hex word is a name
		"feedface0000beef.scope": "<id>.scope",
	} {
		if got := scopeUnitFact(in); got != want {
			t.Errorf("scopeUnitFact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDigestFoldsPublishedPorts(t *testing.T) {
	doc := synthDoc(30, false)
	def := byFactText(doc, FactOpts{FullNames: true})
	all := byFactText(doc, FactOpts{All: true, FullNames: true})

	// Twenty guests publish "front" on twenty different host ports, fifteen
	// publish "queue" from fifteen different transient scopes: one line each.
	front := "port tcp/* conmon unit=front.service user=root ctr=front bind=any   on: "
	queue := "port tcp/* rootlessport unit=podman-<n>.scope user=appsvc ctr=queue owner=appsvc bind=any   on: "
	censustest.MustContain(t, def, "19/58 "+front, "15/58 "+queue)
	if n := strings.Count(def, " ctr=front "); n != 1 {
		t.Errorf("the published port of %q is on %d lines of the default view, want 1", "front", n)
	}
	censustest.MustNotContain(t, def, "port tcp/8003 ", "podman-1004.scope")
	// A listener no container explains keeps its number, its process, its
	// unit and its user, on its own line.
	censustest.MustContain(t, def, " 6/58 port tcp/7070 beacon unit=telemetry.service user=nobody bind=any   on: hv1/vm-005 hv1/vm-016 hv1/vm-027 hv2/vm-038 hv2/vm-049 hv2/vm-060\n")

	// The folded line's machines are exactly the machines that have such a line.
	var want []string
	for _, e := range doc.Entries() {
		if e.Kind == "port" && e.Field("ctr") == "front" {
			want = append(want, e.Path)
		}
	}
	sort.Strings(want)
	_, list, _ := strings.Cut(def[strings.Index(def, front):], "   on: ")
	list, _, _ = strings.Cut(list, "\n")
	if got, _ := ExpandMachines(list); !reflect.DeepEqual(got, want) {
		t.Errorf("folded line names %v, the census has %v", got, want)
	}

	// --all and --json keep every port, and the unit as written.
	censustest.MustContain(t, all, "port tcp/8003 conmon unit=front.service user=root ctr=front bind=any   on: hv1/vm-003\n",
		"port tcp/5672 rootlessport unit=podman-1004.scope user=appsvc ctr=queue owner=appsvc bind=any   on: hv1/vm-004\n")
	censustest.MustNotContain(t, all, "port tcp/* conmon", "<n>.scope")
	js, _ := json.Marshal(FactViewOf(doc, ""))
	censustest.MustContain(t, string(js), `port tcp/8003 conmon unit=front.service user=root ctr=front bind=any`)
	censustest.MustNotContain(t, string(js), `port tcp/* conmon`)

	// The flat file keeps every port too.
	censustest.MustContain(t, flatText(doc), "hv1/vm-003 port tcp/8003 conmon addrs=0.0.0.0 unit=front.service user=root ctr=front\n")

	// The header counts the facts of the view it heads.
	if !strings.Contains(strings.SplitN(def, "\n", 2)[0], fmt.Sprintf(" facts=%d ", FactViewOf(doc, "").foldedLines)) {
		t.Errorf("default header: %s", strings.SplitN(def, "\n", 2)[0])
	}
	if a, b := strings.Count(def, " port "), strings.Count(all, " port "); a*4 > b {
		t.Errorf("folding saved too little on this fleet: %d port lines by default, %d with --all", a, b)
	}
}

func TestLevelTotalsLine(t *testing.T) {
	doc := synthDoc(30, true)
	def := byFactText(doc, FactOpts{})
	var line string
	for _, l := range strings.Split(def, "\n") {
		if strings.HasPrefix(l, "# guests totals ") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no level totals line:\n%s", def)
	}
	// It comes right after the level's header.
	if !strings.Contains(def, "# guests: read=58 unread=2 domains=62\n# guests totals ") {
		t.Errorf("the totals line must follow the level's header:\n%s", def)
	}
	// Brute force over the flat lines of the READ guests.
	es := doc.Entries()
	read := map[string]bool{}
	for _, e := range es {
		if e.Kind == "machine" && PathDepth(e.Path) == 1 && e.Field("censused") != "false" {
			read[e.Path] = true
		}
	}
	ctr, failed, tcp, kerr := 0, 0, 0, 0
	with, ports := map[string]bool{}, map[string]bool{}
	images, scopes := map[string]int{}, map[string]int{}
	for _, e := range es {
		if !read[e.Path] {
			continue
		}
		switch e.Kind {
		case "ctr":
			ctr++
			with[e.Path] = true
			images[e.Field("image")]++
			scopes[strings.SplitN(e.ID[0], ":", 2)[0]]++
		case "unit":
			if e.Field("state") == "failed" {
				failed++
			}
		case "port":
			if strings.HasPrefix(e.ID[0], "tcp/") && !ports[e.Path+e.ID[0]] {
				ports[e.Path+e.ID[0]] = true
				tcp++
			}
		case "machine":
			if n := e.Field("kerr"); n != "" && n != "0" {
				kerr++
			}
		}
	}
	want := fmt.Sprintf("# guests totals running_ctr=%d failed_units=%d read=58 unread=2 with_ctr=%d by_scope=docker/system:%d,podman/system:%d,podman/user:%d by_image=",
		ctr, failed, len(with), scopes["docker/system"], scopes["podman/system"], scopes["podman/user"])
	if !strings.HasPrefix(line, want) {
		t.Errorf("totals line:\n got %s\nwant %s…", line, want)
	}
	censustest.MustContain(t, line, fmt.Sprintf(" by_image=registry.test/front:2.1:%d,registry.test/queue:7:%d,", images["registry.test/front:2.1"], images["registry.test/queue:7"]),
		fmt.Sprintf(" port_tcp=%d kerr_machines=%d", tcp, kerr))
	if err := validateFactLine(line); err != nil {
		t.Errorf("the totals line is not a line of the contract: %v", err)
	}
	// With the lost target the hosts' level has three machines and its own
	// sums — over the two that were read. Without it the level is too small
	// to deduplicate: per-machine totals, no sums line.
	censustest.MustContain(t, def, "# hosts totals running_ctr=0 failed_units=0 read=2 unread=1 with_ctr=0 port_tcp=2 kerr_machines=0\n")
	small := byFactText(synthDoc(30, false), FactOpts{})
	censustest.MustNotContain(t, small, "# hosts totals ")
	censustest.MustContain(t, small, "hv1 totals vms=30/31 ")

	// Unread machines are in no sum: reading two more guests' worth of
	// nothing must not change with_ctr.
	if with["hv1/vm-009"] || with["hv2/vm-055"] {
		t.Fatal("the fixture's unread guests have containers")
	}

	// by_image names the ten most frequent, then says how many more.
	many := synthDoc(6, false)
	g := many.Fleet.Machines[0].VMs[0].Nested
	for i := 0; i < 14; i++ {
		g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: "docker", Scope: "system", Name: fmt.Sprintf("c%02d", i), Image: fmt.Sprintf("registry.test/img%02d:1", i), State: "running"})
	}
	out := byFactText(many, FactOpts{})
	i := strings.Index(out, " by_image=")
	val, _, _ := strings.Cut(out[i+len(" by_image="):], " ")
	if parts := strings.Split(val, ","); len(parts) != factImagesMax+1 || !strings.HasPrefix(parts[factImagesMax], "+") || !strings.HasSuffix(parts[factImagesMax], "more") {
		t.Errorf("by_image = %s", val)
	}
}

// The size the release is about: a 400-guest fleet's digest, before and
// after the fold.
func TestDigestSizeAt400Guests(t *testing.T) {
	doc := synthDoc(200, false)
	def, all := byFactText(doc, FactOpts{}), byFactText(doc, FactOpts{All: true})
	t.Logf("400 guests: flat %d lines; digest default %d lines / %d bytes; --all %d lines / %d bytes",
		strings.Count(flatText(doc), "\n"), strings.Count(def, "\n"), len(def), strings.Count(all, "\n"), len(all))
	if len(def) > 20*1000 {
		t.Errorf("the default digest of 400 guests is %d bytes, the limit is 20,000", len(def))
	}
}

// Exceptions first. Null facts are never digest lines and their summary
// counts add up to the machines read; a majority line drops its except: list
// only when every machine in it is named by a line that differs in one
// field; what every machine shares is counted; --all, --flat and --json are
// what they were.
func TestDigestListsExceptionsNotTheNormal(t *testing.T) {
	doc := synthDoc(30, true)
	def := byFactText(doc, FactOpts{FullNames: true})
	all := byFactText(doc, FactOpts{All: true, FullNames: true})
	guests := def[strings.Index(def, "# guests:"):]

	// No null fact is a line of the default text; --all has them all.
	for _, null := range []string{"count ctr=0", "count unit.failed=0", "count vm=0", "count ctr.k8s=0", "machine kerr=0", "state=absent", "status=absent"} {
		for _, l := range strings.Split(guests, "\n") {
			if factCountRE.MatchString(l) && !strings.HasPrefix(l, "#") && strings.Contains(l, " "+null) {
				t.Errorf("a null fact is a digest line: %s", l)
			}
		}
	}
	censustest.MustContain(t, all, "machine kerr=0   except: ", "58/58 count vm=0\n", "# hauntty census by-fact v1 ")
	censustest.MustNotContain(t, all, "# common:", "# ctr:", "# kerr:")
	// Every collected facet says how many machines are clean — and the
	// numbers add up to the machines READ; the unread are counted apart.
	sums := map[string][]int{}
	sumRE := regexp.MustCompile(`^# (ctr|unit failed|kerr): (\d+) of (\d+) machines .*; (\d+) none; (\d+) unread$`)
	for _, l := range strings.Split(guests, "\n") {
		if m := sumRE.FindStringSubmatch(l); m != nil {
			var n [4]int
			for i := range n {
				n[i], _ = strconv.Atoi(m[i+2])
			}
			sums[m[1]] = n[:]
			if n[0]+n[2] != n[1] || n[1] != 58 || n[3] != 2 {
				t.Errorf("a summary that does not add up to the 58 machines read (2 unread): %s", l)
			}
		}
	}
	if len(sums) != 3 || sums["ctr"][0] != 29 || sums["unit failed"][0] != 3 || sums["kerr"][0] != 3 {
		t.Errorf("summaries = %v\n%s", sums, guests)
	}
	censustest.MustContain(t, guests, "# kerr: 3 of 58 machines have kernel errors (1 distinct, below); 55 none; 2 unread\n",
		"# unit logship.service: 56 active, 2 inactive; 2 unread\n", "# pkg zlib1g: 2 version(s) on 58 machines (below), 0 absent; 2 unread\n")
	// The honesty rule: hiding what is normal never hides what is unknown.
	censustest.MustContain(t, def, "blind contents not censused — agent not answering   on: hv1/vm-009 hv2/vm-055\n", "blind session_unreachable: session x-hv9: daemon went away   on: hv9\n")

	// What every machine shares: counted; --common lists it.
	if !regexp.MustCompile(`\n# common: \d+ facts on all 58 \(--common lists them\)\n`).MatchString(guests) || strings.Contains(guests, "58/58 ") {
		t.Errorf("common facts must be counted, not listed:\n%s", guests)
	}
	censustest.MustContain(t, byFactText(doc, FactOpts{Common: true}), "58/58 machine os=debian-13\n")

	// The dropped except: list, against a brute force over the printed text:
	// a majority line may have no list only when every machine it leaves out
	// is on the on: list of a line that differs from it in ONE token.
	v := FactViewOf(doc, "")
	quiet := 0
	for _, lvl := range v.folded {
		if lvl.Read+lvl.Unread < factSmallLevel {
			continue
		}
		for _, f := range lvl.Facts {
			if len(f.Except) == 0 {
				continue
			}
			line := ""
			for _, l := range strings.Split(def, "\n") {
				if m := factCountRE.FindStringSubmatch(l); m != nil && (m[4] == f.Fact || strings.HasPrefix(m[4], f.Fact+"   ")) {
					line = l
				}
			}
			if line == "" {
				t.Fatalf("the majority fact %q is not in the default text", f.Fact)
			}
			if strings.Contains(line, "   except: ") {
				continue
			}
			quiet++
			toks := censustest.ShellWords(f.Fact) // quote-aware: state="shut off" is one token
			named := map[string]bool{}
			for _, l := range strings.Split(def, "\n") {
				m := factCountRE.FindStringSubmatch(l)
				i := strings.LastIndex(l, "   on: ")
				if m == nil || i < 0 {
					continue
				}
				other := censustest.ShellWords(strings.SplitN(m[4], "   on: ", 2)[0])
				diff := 0
				for k := range toks {
					if len(other) != len(toks) || other[k] != toks[k] {
						diff++
					}
				}
				if len(other) == len(toks) && diff == 1 {
					ms, _ := ExpandMachines(l[i+len("   on: "):])
					for _, m := range ms {
						named[m] = true
					}
				}
			}
			for _, m := range f.Except {
				if !named[m] {
					t.Errorf("%q is printed with no list, and %s is named by no line that differs in one token:\n%s", f.Fact, m, def)
				}
			}
		}
	}
	if quiet == 0 {
		t.Error("the fixture has no majority line whose list could be dropped")
	}
	censustest.MustContain(t, def, "53/58 pkg zlib1g version=1:1.3.dfsg+really1.3.1-1 mgr=dpkg\n", " 5/58 pkg zlib1g version=1:1.3.dfsg-3.1 mgr=dpkg   on: hv1/vm-006 ")
	// A majority whose minority nothing else names keeps its list.
	censustest.MustContain(t, def, "56/58 port tcp/22 sshd unit=ssh.service user=root bind=any   except: hv1/vm-008 hv2/vm-046\n")

	// --json and the flat file: unchanged by any of it.
	js, _ := json.Marshal(v)
	censustest.MustContain(t, string(js), `"fact":"machine kerr=0"`, `"fact":"count vm=0"`)
	censustest.MustContain(t, flatText(doc), " count ctr=0 ", " kerr=0 ")
	// A census with nothing to deduplicate lists everything, nulls included.
	small := byFactText(Doc{Single: synthFleet(2, false).Machines[0]}, FactOpts{})
	censustest.MustContain(t, small, "count ctr=0", "machine os=debian-13")
	censustest.MustNotContain(t, small, "# common:")
}

// A machine set is written once. Expanding every label reproduces
// exactly the output of --full-names, over random fleets; a set that occurs
// once is never labelled; labels are stable for the same census; and no
// label appears in --ask, --json, --flat, --all or --full-names.
func TestMachineSetIsWrittenOnce(t *testing.T) {
	doc := synthDoc(30, true)
	def := byFactText(doc, FactOpts{})
	full := byFactText(doc, FactOpts{FullNames: true})
	if def != byFactText(doc, FactOpts{}) {
		t.Error("the labels differ between two renderings of one census")
	}
	// The same set on several lines: defined once, then named.
	labelRE := regexp.MustCompile(`   (on|except): \[(S\d+)\]( \S.*)?$`)
	defs, uses, order := map[string]int{}, map[string]int{}, []string{}
	for _, l := range strings.Split(def, "\n") {
		if m := labelRE.FindStringSubmatch(l); m != nil {
			if m[3] != "" {
				defs[m[2]]++
				order = append(order, m[2])
				if len(strings.TrimSpace(m[3])) <= labelMinBytes {
					t.Errorf("a list of %d bytes was labelled: %s", len(strings.TrimSpace(m[3])), l)
				}
			} else {
				uses[m[2]]++
				if defs[m[2]] == 0 {
					t.Errorf("[%s] is used before it is defined: %s", m[2], l)
				}
			}
		}
	}
	if len(defs) < 2 {
		t.Fatalf("the fixture labels only %d sets:\n%s", len(defs), def)
	}
	for i, name := range order {
		if name != fmt.Sprintf("S%d", i+1) || defs[name] != 1 || uses[name] < 1 {
			t.Errorf("label %s: #%d in order of appearance, defined %d times, used %d more", name, i+1, defs[name], uses[name])
		}
	}
	censustest.MustContain(t, def, "ctr podman/system front image=registry.test/front:2.1 state=running ports=*(19)   on: [S", "port tcp/* conmon unit=front.service user=root ctr=front bind=any   on: [S")
	// The count in front of a line is what it was.
	for _, l := range strings.Split(def, "\n") {
		if m := labelRE.FindStringSubmatch(l); m != nil && m[3] == "" {
			head := l[:strings.LastIndex(l, "   "+m[1]+": ")]
			if !strings.Contains(full, head+"   "+m[1]+": ") {
				t.Errorf("a labelled line whose head is not in --full-names: %s", l)
			}
		}
	}
	// The reading rule gives back exactly --full-names.
	back, err := ExpandFactLabels(def)
	if err != nil || back != full {
		t.Errorf("expanding the labels does not reproduce --full-names (%v):\n%s", err, firstDiff(back, full))
	}
	// Nowhere else.
	all := byFactText(doc, FactOpts{All: true})
	js, _ := json.Marshal(FactViewOf(doc, ""))
	res, _ := RunAsks([]*AskQuery{mustAsk(t, "ctr front"), mustAsk(t, "port ctr=front"), mustAsk(t, "count ctr>0")}, doc, "", "")
	var asked bytes.Buffer
	WriteAsks(&asked, res, FactOpts{})
	for what, text := range map[string]string{"--full-names": full, "--all": all, "--json": string(js), "--flat": flatText(doc), "--ask": asked.String()} {
		if regexp.MustCompile(`\[S\d+\]`).MatchString(text) {
			t.Errorf("a label in %s", what)
		}
	}
	// Property: over random fleets, the labelled text expands to --full-names.
	rng := rand.New(rand.NewSource(20261202))
	labelled := 0
	for i := 0; i < 60; i++ {
		d := randFleet(rng)
		short, long := byFactText(d, FactOpts{}), byFactText(d, FactOpts{FullNames: true})
		got, err := ExpandFactLabels(short)
		if err != nil || got != long {
			t.Fatalf("fleet %d: expanding the labels does not reproduce --full-names (%v):\n%s", i, err, firstDiff(got, long))
		}
		labelled += strings.Count(short, ": [S")
		// A set that occurs once is never labelled: every label is used at least twice.
		seen := map[string]int{}
		for _, m := range regexp.MustCompile(`\[(S\d+)\]`).FindAllStringSubmatch(short, -1) {
			seen[m[1]]++
		}
		for name, n := range seen {
			if n < 2 {
				t.Fatalf("fleet %d: [%s] names a set that occurs once:\n%s", i, name, short)
			}
		}
	}
	if labelled == 0 {
		t.Error("no random fleet had a set to label")
	}
	if _, err := ExpandFactLabels(" 3/9 unit x   on: [S7]\n"); err == nil {
		t.Error("a label that was never defined must be an error")
	}
}

// firstDiff is the first line at which two texts differ.
func firstDiff(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(x) || i < len(y); i++ {
		var l, r string
		if i < len(x) {
			l = x[i]
		}
		if i < len(y) {
			r = y[i]
		}
		if l != r {
			return fmt.Sprintf("line %d:\n got: %s\nwant: %s", i+1, l, r)
		}
	}
	return "(no difference)"
}

// A token copied from the digest with its placeholders is refused, with the
// glob form to run — never answered 0 (and its `not`, every machine).
func TestDigestPlaceholdersAreRefused(t *testing.T) {
	for raw, try := range map[string]string{
		"port tcp/* rootlessport unit=podman-<n>.scope": "port tcp/* rootlessport unit=podman-*.scope",
		"ctr web1 ports=*(5)":                           "ctr web1 ports=*",
		"not port tcp/* unit=podman-<n>.scope":          "not port tcp/* unit=podman-*.scope",
	} {
		_, err := ParseAsk(raw)
		var ae *AskError
		if !errors.As(err, &ae) || ae.Try != try {
			t.Errorf("%s: %v (try %q), want the glob form %q", raw, err, func() string {
				if ae != nil {
					return ae.Try
				}
				return ""
			}(), try)
		}
	}
}
