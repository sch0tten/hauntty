package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The front door resolves its targets to one explicit list of machines, and
// everything it prints comes from that list.

func TestTargetGrammar(t *testing.T) {
	type want struct {
		canon  string
		whole  []string
		guests map[string][]string
		globs  map[string][]string
	}
	for in, w := range map[string]want{
		"web01":                              {"web01", []string{"web01"}, nil, nil},
		"hv1/vm-014":                         {"hv1/vm-014", nil, map[string][]string{"hv1": {"vm-014"}}, nil},
		"hv1/vm-{001-003,009}":               {"hv1/vm-{001-003,009}", nil, map[string][]string{"hv1": {"vm-001", "vm-002", "vm-003", "vm-009"}}, nil},
		"hv1/vm-{001,002} hv2/vm-031,web01":  {"hv1/vm-{001,002} hv2/vm-031 web01", []string{"web01"}, map[string][]string{"hv1": {"vm-001", "vm-002"}, "hv2": {"vm-031"}}, nil},
		"hv1/* hv2/web-*":                    {"hv1/* hv2/web-*", nil, nil, map[string][]string{"hv1": {"*"}, "hv2": {"web-*"}}},
		"hv1/vm-0[12]? hv1/web-[ab]*":        {"hv1/vm-0[12]? hv1/web-[ab]*", nil, nil, map[string][]string{"hv1": {"vm-0[12]?", "web-[ab]*"}}},
		"hv1 hv1/vm-003":                     {"hv1 hv1/vm-003", []string{"hv1"}, map[string][]string{"hv1": {"vm-003"}}, nil},
		"ops@hv1.lab.test/vm-001 hv1/vm-002": {"ops@hv1.lab.test/vm-{001,002}", nil, map[string][]string{"ops@hv1.lab.test": {"vm-001", "vm-002"}}, nil},
		"@x-hv1/vm-001":                      {"@x-hv1/vm-001", nil, map[string][]string{"@x-hv1": {"vm-001"}}, nil},
	} {
		ft, err := parseTargets([]string{in}, nil)
		if err != nil {
			t.Errorf("targets %q: %v", in, err)
			continue
		}
		var whole []string
		guests, globs := map[string][]string{}, map[string][]string{}
		for _, h := range ft.Hosts {
			if h.Whole {
				whole = append(whole, h.Host)
			}
			if len(h.Guests) > 0 {
				guests[h.Host] = h.Guests
			}
			if len(h.Globs) > 0 {
				globs[h.Host] = h.Globs
			}
		}
		if w.guests == nil {
			w.guests = map[string][]string{}
		}
		if w.globs == nil {
			w.globs = map[string][]string{}
		}
		if ft.String() != w.canon || !reflect.DeepEqual(whole, w.whole) || !reflect.DeepEqual(guests, w.guests) || !reflect.DeepEqual(globs, w.globs) {
			t.Errorf("targets %q = %q whole=%v guests=%v globs=%v", in, ft, whole, guests, globs)
		}
		if back, err := parseTargets([]string{ft.String()}, nil); err != nil || back.String() != ft.String() {
			t.Errorf("%q does not round-trip: %q (%v)", in, back, err)
		}
	}
	for in, want := range map[string]string{
		"*":                                   "the host part is a name, not a pattern",
		"*/vm-001":                            "a change to everything must name what everything is",
		"hv{1,2}/vm-1":                        "the host part is a name, not a pattern",
		"hv1/":                                "a guest is <host>/<guest>",
		"hv1/a/b":                             "a guest is <host>/<guest>",
		"hv1/vm-[0":                           "not a pattern --vm-match reads",
		"{{a3}}":                              "an answer handle chooses machines only where",
		"[S3]":                                "a set label ([S3], [r1]) belongs to one output",
		"[r1]":                                "a set label ([S3], [r1]) belongs to one output",
		"{{c1}}":                              "a change of yours chooses machines only where",
		"{{d1}}":                              "only an answer of yours ({{aN}}, one of its lines {{aN.M}}) or a change of yours ({{cN}}, {{cN.failed}}, {{cN.unchanged}}, {{cN.u}}) is a target",
		"{{ask: port tcp/22}}":                "only an answer of yours ({{aN}}, one of its lines {{aN.M}}) or a change of yours",
		"node1.dc1.example node1.dc2.example": "would share your session",
		"u1@node1 u2@node1":                   "would share your session",
		"":                                    "no target: name the machines first",
	} {
		if _, err := parseTargets([]string{in}, nil); err == nil || !strings.Contains(err.Error()+" "+hintOf(err), want) {
			t.Errorf("targets %q: %v, want %q", in, err, want)
		}
	}
	// The same host short and in full is one host, and one session.
	if ft, err := parseTargets([]string{"hv1/vm-001 hv1.lab.test/vm-002"}, nil); err != nil || len(ft.Hosts) != 1 {
		t.Errorf("one host twice: %v (%v)", ft, err)
	}
	// Targets from a file.
	fo := &frontOptions{hostsFile: filepath.Join(t.TempDir(), "hosts")}
	_ = os.WriteFile(fo.hostsFile, []byte("# the fleet\nhv1/vm-001\nhv2/vm-031 web01\n"), 0o644)
	if ft, err := fo.frontBegin(nil, time.Minute); err != nil || ft.String() != "hv1/vm-001 hv2/vm-031 web01" {
		t.Errorf("--hosts-file = %q (%v)", ft, err)
	}
}

// An answer used as a target: the caller's own, fresh, and its machines
// taken literally — a domain named web* is that domain, never a pattern —
// through the targets that reached their hosts.
func TestAnswerTargetsAreLiteralFreshAndYours(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	now := time.Now().UTC().Format(time.RFC3339)
	name := func(a census.AskAnswer, taken string, hosts map[string]string) string {
		res := census.AskResult{Taken: taken, Asks: []census.AskAnswer{a}}
		nameAnswers(&res, "", hosts, nil)
		return res.Asks[0].Handle
	}
	odd := census.AskAnswer{Query: "port tcp/22", Answers: []census.AskLine{{Fact: "port tcp/22", Count: 4, Machines: []string{"hv1/web*", "hv1/vm-{001,002}", "hv1/a b", "hv1"}}}}
	h := name(odd, now, map[string]string{"hv1": "@x-hv1"})
	ft, err := parseTargets([]string{"{{" + h + "}}"}, myAnswer(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(ft.Hosts) != 1 || ft.Hosts[0].Host != "@x-hv1" || !ft.Hosts[0].Whole || len(ft.Hosts[0].Globs) != 0 ||
		!reflect.DeepEqual(ft.Hosts[0].Guests, []string{"a b", "vm-{001,002}", "web*"}) || !reflect.DeepEqual(ft.Queries, []string{"port tcp/22"}) {
		t.Errorf("an answer as targets: %+v queries %v", ft.Hosts[0], ft.Queries)
	}
	// Stale, another caller's, a change made offline, an empty answer, a host
	// reached offline.
	stale := name(odd, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), map[string]string{"hv1": "@x-hv1"})
	proof := recordProof(changeRecord{Query: "q", Changed: []string{"hv1/web-1"}}, now, nil)
	empty := name(census.AskAnswer{Query: "port tcp/1", Answers: []census.AskLine{{Fact: "port tcp/1"}}}, now, map[string]string{"hv1": "@x-hv1"})
	offline := name(odd, now, nil)
	for ref, want := range map[string]string{
		stale:   "is older than 15m0s",
		proof:   "was not reached through a target of yours",
		empty:   "names no machine: nothing to do",
		offline: "was not reached through a target of yours",
		"a999":  "no such handle",
	} {
		if _, err := parseTargets([]string{"{{" + ref + "}}"}, myAnswer(15*time.Minute)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("target {{%s}}: %v, want %q", ref, err, want)
		}
	}
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	if _, err := parseTargets([]string{"{{" + h + "}}"}, myAnswer(15*time.Minute)); err == nil || !strings.Contains(err.Error(), "made by another caller") {
		t.Errorf("another caller's answer as a target: %v", err)
	}
}

// fleetOne is hv1 (no sshd of its own) with web-1 … web-4 and db-1:
// web-2's guest-exec is disabled, web-3 is shut off, web-4's agent does not
// answer, db-1 and web-1 are fine; db-1 has no sshd.
func fleetOne(t *testing.T) *fakeFleet {
	t.Helper()
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	return newFakeFleet(t, &fakeHost{name: "hv1", ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 16509, Comm: "libvirtd", User: "root"}},
		guests: []fakeGuest{
			{name: "db-1", inv: guestInv("db-1", 5432)},
			{name: "web-1", inv: guestInv("web-1", 22, 80)},
			{name: "web-2", agent: "noexec", inv: guestInv("web-2", 22, 80)},
			{name: "web-3", state: "shut off"},
			{name: "web-4", agent: "none"},
		}})
}

// A guest target is about that guest only: the hypervisor is never a machine
// of the answer, of its handle, or of a change on that handle.
func TestGuestTargetNeverAnswersTheHost(t *testing.T) {
	f := fleetOne(t)
	for _, c := range []struct {
		targets []string
		query   string
		want    string
	}{
		{[]string{"@x-hv1/db-1"}, "not port tcp/22", "1/1 not port tcp/22   on: hv1/db-1\n"},
		{[]string{"@x-hv1/web-1"}, "not port tcp/22", "0/1 not port tcp/22\n"},
		{[]string{"@x-hv1/{db-1,web-1}"}, "count ctr=0", "2/2 count ctr=0   on: hv1/db-1 hv1/web-1\n"},
		{[]string{"@x-hv1/db-*"}, "port tcp/*", "1/1 port tcp/5432 svc5432 user=root bind=any   on: hv1/db-1\n"},
	} {
		out := mustCLI(t, append(append([]string{"ask"}, c.targets...), c.query)...)
		if !strings.Contains(out, c.want) || strings.Contains(out, " hv1\n") || strings.Contains(out, "on: hv1 ") || strings.Contains(out, "unread above") {
			t.Errorf("ask %v %q:\n%s\nwant %q and never the host", c.targets, c.query, out, c.want)
		}
		if !strings.Contains(out, "level=all") {
			t.Errorf("the answer is not over the list: %s", out)
		}
	}
	// The handle names the guests only; a change on it runs in the guests only.
	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "not port tcp/80")
	h := handleIn(t, out)
	rec, _ := findHandle(h)
	for _, m := range answerMachines(*rec.Answer) {
		if !strings.Contains(m, "/") {
			t.Errorf("the handle names the host %s", m)
		}
	}
	out = mustCLI(t, "run", "{{"+h+"}}", "--change", "touch /x")
	if f.ranIn() != "hv1/db-1" || !strings.Contains(out, "# change on 1 machine(s): hv1/db-1\n") {
		t.Errorf("run {{%s}} ran in %q:\n%s", h, f.ranIn(), out)
	}
	if !strings.HasPrefix(out, "# change on") && !strings.Contains(out, "\n# change on") {
		t.Errorf("no change header:\n%s", out)
	}
}

func handleIn(t *testing.T, out string) string {
	t.Helper()
	i := strings.Index(out, "# [a")
	if i < 0 {
		t.Fatalf("no handle in:\n%s", out)
	}
	return out[i+3 : i+3+strings.Index(out[i+3:], "]")]
}

// A guest pattern is resolved per host as --vm-match matches, before
// anything is collected: a class works, a miss is an error naming the
// pattern and the host, and a guest that is matched but cannot be read is
// named with the reason — never dropped, never counted as clean.
func TestPatternsResolveOnTheirHostAndNothingIsDropped(t *testing.T) {
	f := fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/web-[12]", "not port tcp/22")
	censustest.MustContain(t, out, "0/2 not port tcp/22\n")
	if got := f.censuses[len(f.censuses)-1]; !strings.HasSuffix(got, "|web-1,web-2") {
		t.Errorf("collected with %q: the census is of exactly the list", got)
	}
	// web-3 is shut off and web-4 has no agent: on the answer, with why.
	out = mustCLI(t, "ask", "@x-hv1/web-*", "not port tcp/22")
	censustest.MustContain(t, out, "0/2 not port tcp/22\n", "unread: 2   hv1/web-{3,4}", "unread reason=\"no qemu-guest-agent answering\": 1   hv1/web-4", "unread reason=\"the domain is shut off\": 1   hv1/web-3")
	// A pattern or a name that matches nothing on its host: refused, named.
	for target, want := range map[string]string{
		"@x-hv1/zz-*":      "@x-hv1/zz-*: the pattern matches no domain of hv1 (it has 5)",
		"@x-hv1/web-0[34]": "@x-hv1/web-0[34]: the pattern matches no domain of hv1",
		"@x-hv1/web-9":     "@x-hv1/web-9: hv1 lists no domain of that name",
	} {
		before := len(f.censuses)
		_, _, err := runCLI(t, "ask", target, "port tcp/22")
		if err == nil || !strings.Contains(err.Error(), want) || len(f.censuses) != before {
			t.Errorf("ask %s: %v (censuses %d→%d), want %q and nothing collected", target, err, before, len(f.censuses), want)
		}
		if _, _, err := runCLI(t, "run", target, "--read-only", "uptime"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("run %s: %v", target, err)
		}
	}
	if f.ranIn() != "" {
		t.Errorf("a refused run ran in %s", f.ranIn())
	}
}

// A run on a pattern runs in the guests it can and lists every other one,
// with its reason, in the header counts and the rows; "every selected guest
// covered" is printed only when it is true. --dry-run lists both and runs
// nothing.
func TestRunListsTheGuestsItCannotRunIn(t *testing.T) {
	withAgentOut(t)
	f := fleetOne(t)
	out, _, err := runCLI(t, "run", "@x-hv1/web-*", "--read-only", "--dry-run", "uptime")
	if err != nil || f.ranIn() != "" {
		t.Fatalf("dry run: %v, ran in %q", err, f.ranIn())
	}
	censustest.MustContain(t, out, "# hauntty run dry-run targets=4 unreachable=3 — nothing was run\non: hv1/web-1\n",
		"# not run: 1   hv1/web-2   reason=\"guest-exec is disabled in the guest\"\n", "# not run: 1   hv1/web-3   reason=\"the domain is shut off\"\n")
	out, _, err = runCLI(t, "run", "@x-hv1/web-*", "--read-only", "uptime")
	if f.ranIn() != "hv1/web-1" {
		t.Errorf("ran in %q", f.ranIn())
	}
	censustest.MustContain(t, out, "targets=4", "unreachable=3", "not_runnable", "hv1/web-2", "hv1/web-3", "hv1/web-4", "-- not all running guests covered")
	censustest.MustNotContain(t, out, "every selected guest covered")
	if err == nil {
		t.Error("a run that could not run everywhere exited 0")
	}
	// Every guest of the list runnable: covered, said so.
	out = mustCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", "uptime")
	censustest.MustContain(t, out, "-- every selected guest covered")
	// A change prints its list, and what it cannot reach, first.
	out, _, _ = runCLI(t, "run", "@x-hv1/web-[12]", "--change", "touch /x")
	censustest.MustContain(t, out, "# change on 1 machine(s): hv1/web-1\n# not run: 1   hv1/web-2   reason=\"guest-exec is disabled in the guest\"\n")
	// Nothing on the list can run: refused, nothing ran.
	before := f.ranIn()
	if _, _, err := runCLI(t, "run", "@x-hv1/web-[34]", "--read-only", "uptime"); err == nil || !strings.Contains(err.Error(), "nothing was run") || f.ranIn() != before {
		t.Errorf("a list with nothing runnable: %v, ran %q", err, f.ranIn())
	}
}

// A host is identified by the session that reaches it, never by its name:
// a target spelled as an alias or an address is answered under the name the
// host's census gives it; a census failure is named with its reason; two
// targets on one machine, or two machines with one name, are refused.
func TestHostIsItsSessionNotItsName(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	f := newFakeFleet(t,
		&fakeHost{name: "prod-db", census: "db-internal-7", ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", User: "root"}}},
		&fakeHost{name: "hv9", censusErr: "daemon went away"},
	)
	out, _, _ := runCLI(t, "ask", "@x-prod-db", "@x-hv9", "port tcp/22")
	censustest.MustContain(t, out, "1/1 port tcp/22 sshd user=root bind=any   on: db-internal-7\n", "unread: 1   hv9", "unread reason=\"census failed: census_failed: daemon went away\": 1   hv9")
	h := handleIn(t, out)
	rec, _ := findHandle(h)
	if rec.Hosts["db-internal-7"] != "@x-prod-db" {
		t.Errorf("the handle reaches db-internal-7 through %q", rec.Hosts["db-internal-7"])
	}
	// Two sessions on one daemon are one machine: named once.
	d := f.hosts[0].d
	d.Sessions = append(d.Sessions, protocol.SessionInfo{SID: testSID(t), Name: "y-prod-db", Host: "prod-db", User: "ops", Alive: true})
	if _, _, err := runCLI(t, "ask", "@x-prod-db", "@y-prod-db", "port tcp/22"); err == nil || !strings.Contains(err.Error(), "reach the same machine") {
		t.Errorf("two sessions of one machine: %v", err)
	}
	// Two machines that call themselves the same: refused, never merged.
	newFakeFleet(t, &fakeHost{name: "node1"}, &fakeHost{name: "node1b", census: "node1"})
	if _, _, err := runCLI(t, "ask", "@x-node1", "@x-node1b", "port tcp/22"); err == nil || !strings.Contains(err.Error(), "both call them \"node1\"") {
		t.Errorf("two machines, one name: %v", err)
	}
}

// The first look at a set of targets is a full census (the baseline). A
// later, narrowed collection is saved too, with the parts it holds: it
// answers later questions about those parts, never one about another part
// (that is collected), it is never the baseline, and never the newest
// census `--from last` reads. A one-shot saves nothing and names nothing.
func TestSavedCensusesAnswerOnlyThePartsTheyHold(t *testing.T) {
	f := fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22")
	if !strings.Contains(out, " source=collected collected=full") || strings.Contains(out, "saved=- ") {
		t.Errorf("the first look is a full, saved census:\n%s", out)
	}
	if b := baselineOf("@x-hv1/db-1 @x-hv1/web-1"); b == nil {
		t.Fatal("no baseline recorded")
	}
	// The same targets again, within --max-age: answered from it.
	n := len(f.censuses)
	out = mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	if !strings.Contains(out, " source=saved") || len(f.censuses) != n {
		t.Errorf("not answered from the saved census:\n%s", out)
	}
	// Part of the targets: answered from their census too (askreuse_test).
	// With --max-age 0, db-1 alone is a new set of targets: its first
	// collection is full, and its baseline.
	out = mustCLI(t, "ask", "@x-hv1/db-1", "--max-age", "0", "port tcp/22")
	if !strings.Contains(out, " source=collected collected=full") {
		t.Errorf("first look at db-1:\n%s", out)
	}
	last, _ := findLastCensus()
	base := baselineOf("@x-hv1/db-1")
	out = mustCLI(t, "ask", "@x-hv1/db-1", "--max-age", "1ns", "unit state=failed")
	if strings.Contains(out, " saved=- ") || !strings.Contains(out, "collected=units,vms") {
		t.Errorf("a narrowed collection is saved, and says what it holds:\n%s", out)
	}
	if l, _ := findLastCensus(); l.JSON != last.JSON {
		t.Errorf("a narrowed collection became the newest census: %s", l.JSON)
	}
	if b := baselineOf("@x-hv1/db-1"); b == nil || b.JSON != base.JSON {
		t.Errorf("the baseline moved to a narrowed collection: %+v", b)
	}
	// With the whole census too old to answer, the narrowed one answers a
	// question about its part, and a question about another part is a new
	// collection, never an answer of 0 from a census that did not read it.
	if err := updateFrontRecords(func(all []frontRecord) []frontRecord {
		for i := range all {
			if all[i].Collected == "" {
				all[i].Taken = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			}
		}
		return all
	}); err != nil {
		t.Fatal(err)
	}
	n = len(f.censuses)
	out = mustCLI(t, "ask", "@x-hv1/db-1", "unit state=running")
	if !strings.Contains(out, " source=saved") || len(f.censuses) != n {
		t.Errorf("a question about the part a narrowed census holds was not answered from it:\n%s", out)
	}
	out = mustCLI(t, "ask", "@x-hv1/db-1", "port tcp/5432")
	if !strings.Contains(out, " source=collected collected=ports,vms") || len(f.censuses) != n+1 ||
		!strings.Contains(out, "1/1 port tcp/5432") {
		t.Errorf("a question about a part the saved census did not read was not collected:\n%s", out)
	}
	// A one-shot saves nothing, records nothing, names nothing: its
	// collection answers the call and is gone, full or not.
	t.Setenv("HOME", t.TempDir())
	fo := &frontOptions{}
	ft, _ := parseTargets([]string{"@x-hv1/db-1"}, nil)
	bindScriptedDaemons(t)
	rs, err := fo.frontResolve(ft)
	fo.once = true
	if err != nil {
		t.Fatal(err)
	}
	if _, file, err := fo.frontCollect(rs, []string{"port tcp/22"}, collectFull, census.Facets{}); err != nil || file != "" {
		t.Errorf("a one-shot saved %q (%v)", file, err)
	}
	if _, err := findLastCensus(); err == nil || len(loadFrontRecords()) != 0 {
		t.Error("a one-shot left a census behind")
	}
}

// After a change on a machine, no saved census that holds it answers a
// question: the next ask collects again.
func TestAChangeMakesSavedCensusesStale(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/22")
	censustest.MustContain(t, mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80"), " source=saved")
	mustCLI(t, "run", "@x-hv1/web-1", "--change", "systemctl stop x")
	n := len(f.censuses)
	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80")
	if !strings.Contains(out, " source=collected") || len(f.censuses) != n+1 {
		t.Errorf("answered from a census taken before a change:\n%s", out)
	}
}

// The step after an answer is read-only, like the question: a closer look
// at exactly its machines, by its handle. A change is named only as what to
// send if the task is one, never as the step itself — and nothing follows an
// answer that names no machine.
func TestAskNextIsReadOnlyOnTheAnswer(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "not port tcp/22")
	h := handleIn(t, out)
	if want := "hauntty run '{{" + h + "}}' --read-only '<command>'"; !strings.HasPrefix(nextHint, want) {
		t.Errorf("next: %q, want %q", nextHint, want)
	}
	if !strings.Contains(nextHint, "only if the task is a change") {
		t.Errorf("next names a change without saying when: %q", nextHint)
	}
	mustCLI(t, "ask", "@x-hv1/web-1", "port tcp/9999")
	if nextHint != "" {
		t.Errorf("next after an answer that names no machine: %q", nextHint)
	}
}

// A guest unread for the part asked is a third state in the JSON too.
func TestAskJSONCarriesTheReasons(t *testing.T) {
	fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/web-*", "--json", "port tcp/22")
	var res census.AskResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(res.Asks) != 1 || len(res.Asks[0].UnreadWhy) != 2 || res.Asks[0].Handle == "" {
		t.Errorf("json: %+v", res.Asks)
	}
}

// A question with a kind that does not exist is named as one, wherever it
// stands; a corrected query is offered about the same targets; a run names
// no next step wider than its list.
func TestFrontDoorErrorsAndStepsKeepTheTargets(t *testing.T) {
	withAgentOut(t)
	f := fleetOne(t)
	f.guest("hv1/web-1").inv.Units = []protocol.UnitInfo{{Unit: "ssh.service", Scope: "system", State: "running", Enabled: "enabled"}}
	for _, args := range [][]string{
		{"ask", "@x-hv1/web-1", "--once", "service state=failed"},
		{"ask", "@x-hv1/web-1", "service state=failed"},
	} {
		_, _, err := runCLI(t, args...)
		if err == nil || !strings.Contains(err.Error(), "is not a kind") || strings.Contains(err.Error(), "machines first") {
			t.Errorf("%v: %v", args, err)
		}
	}
	// Beside a question that is answered, it is reported in its place.
	if out, _, err := runCLI(t, "ask", "@x-hv1/web-1", "port tcp/22", "srvc x"); err == nil || !strings.Contains(out, "] srvc x\nerror: \"srvc\" is not a kind") {
		t.Errorf("a kind misspelt beside a question: %v\n%s", err, out)
	}
	if _, _, err := runCLI(t, "ask", "@x-hv1/web-1", "@x-hv1/db-1"); err == nil || !strings.Contains(err.Error(), "machines first, then the questions") {
		t.Errorf("no question: %v", err)
	}
	// A near miss: the run-instead names the same targets, quoted.
	out, _, _ := runCLI(t, "ask", "@x-hv1/web-*", "unit ssh")
	if !strings.Contains(out, "not answered") || !strings.Contains(out, "run instead: hauntty ask '@x-hv1/web-*' 'unit ssh.service'") {
		t.Errorf("a near miss's retry lost the targets:\n%s", out)
	}
	// A query that does not parse: its remedy is about the same targets, a
	// corrected query or, for a fact the census does not hold, a command.
	if _, _, err := runCLI(t, "ask", "@x-hv1/web-*", "port usr=ops"); err == nil || !strings.Contains(err.Error(), "run instead: hauntty ask '@x-hv1/web-*' 'port user=ops'") {
		t.Errorf("a refused query's remedy: %v", err)
	}
	if _, _, err := runCLI(t, "ask", "@x-hv1/web-*", "port comm=svc8"); err == nil || !strings.Contains(err.Error(), "run instead: hauntty run '@x-hv1/web-*' --read-only '<command>'") {
		t.Errorf("a refused query's remedy: %v", err)
	}
	// A run: no `inventory … --diff` of every guest afterwards.
	nextHint = ""
	mustCLI(t, "run", "@x-hv1/{db-1,web-1}", "--read-only", "uptime")
	if nextHint != "" {
		t.Errorf("next after a run: %q", nextHint)
	}
}

// Smaller rules around the list: a set of targets is the same set in any
// order; a census of some guests never answers for a whole host; a
// narrowed census is not a census of its own; a baseline taken another way
// is not compared; "+" is not part of a guest pattern.
func TestTheListsSmallerRules(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/web-1", "@x-hv1/db-1", "port tcp/22")
	if out := mustCLI(t, "ask", "@x-hv1/db-1", "@x-hv1/web-1", "port tcp/80"); !strings.Contains(out, " source=saved") {
		t.Errorf("the same targets in another order were not the same set:\n%s", out)
	}
	censustest.MustContain(t, mustCLI(t, "changed", "@x-hv1/db-1", "@x-hv1/web-1"), "0 added, 0 removed")
	// A census of two guests does not answer for the host, nor for its guests.
	n := len(f.censuses)
	for _, target := range []string{"@x-hv1", "@x-hv1/*"} {
		if out := mustCLI(t, "ask", target, "port tcp/22"); !strings.Contains(out, " source=collected") {
			t.Errorf("ask %s was answered from a census of two guests:\n%s", target, out)
		}
	}
	if len(f.censuses) != n+2 {
		t.Errorf("%d censuses taken, want 2 more than %d", len(f.censuses), n)
	}
	// --collect is the front door's alone.
	if _, _, err := runCLI(t, "inventory", "--each", "x-hv1", "--collect", "ports"); err == nil || !strings.Contains(err.Error(), "drop --collect") {
		t.Errorf("inventory --collect: %v", err)
	}
	// A baseline narrowed another way is refused, not diffed into removals.
	doc := synthDoc(3, false)
	full, err := saveCensus("x-hv1+x-hv2", doc, censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	doc.Reach += "+collect=ports"
	narrow, err := saveCensus("x-hv1+x-hv2", doc, censustest.MustTime(t, "2026-12-01T09:01:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "inventory", "--from", full, "--diff", narrow); err == nil || !strings.Contains(err.Error(), "not compared") {
		t.Errorf("a narrowed baseline: %v", err)
	}
	// "+" in a guest pattern.
	if _, err := expandVMMatch("vm+kernel"); err == nil || !strings.Contains(err.Error(), `holds no "+"`) {
		t.Errorf("--vm-match vm+kernel: %v", err)
	}
}

// A host typed as an ssh name or an address is connected as your own
// session (auto-<you>-<label>) and answered under the name its census
// gives it — the session is the host, whatever the spelling.
func TestHostTokensAreConnectedAsYourSessions(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	f := newFakeFleet(t, &fakeHost{name: "hv5", census: "hv5.lab.test",
		ports:  []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", User: "root"}},
		guests: []fakeGuest{{name: "web-1", inv: guestInv("web-1", 22)}}})
	d := f.hosts[0].d
	mine := autoPrefix()
	d.Sessions = append(d.Sessions,
		protocol.SessionInfo{SID: testSID(t), Name: mine + "-hv5", Host: "hv5", User: "ops", Alive: true},
		protocol.SessionInfo{SID: testSID(t), Name: mine + "-192-0-2-15", Host: "hv5", User: "ops", Alive: true})
	withOnce(t, map[string]*connectOutcome{
		"hv5":        {SID: d.Sessions[1].SID, Sock: d.Sock, Status: "reused"},
		"192.0.2.15": {SID: d.Sessions[2].SID, Sock: d.Sock, Status: "reused"},
	})
	for _, target := range []string{"hv5", "192.0.2.15"} {
		out := mustCLI(t, "ask", target, "port tcp/22")
		if !strings.Contains(out, "1/1 port tcp/22 sshd user=root bind=any   on: hv5.lab.test\n") {
			t.Errorf("ask %s:\n%s", target, out)
		}
		out = mustCLI(t, "ask", target+"/web-1", "port tcp/22")
		if !strings.Contains(out, "on: hv5.lab.test/web-1\n") || strings.Contains(out, "on: hv5.lab.test\n") {
			t.Errorf("ask %s/web-1:\n%s", target, out)
		}
	}
	// The two spellings in one call are one machine: named once.
	if _, _, err := runCLI(t, "ask", "hv5", "192.0.2.15", "port tcp/22"); err == nil || !strings.Contains(err.Error(), "reach the same machine") {
		t.Errorf("hv5 and its address in one call: %v", err)
	}
}

// One line of your answer, {{a1.2}}, is a target: the machines on that
// line, under the same ownership and age rules as {{a1}}; a bare --verify
// then proves the answer's query.
func TestAnAnswerLineIsATarget(t *testing.T) {
	fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/*", "port tcp/*")
	censustest.MustContain(t, out, "[a1.3] 1/3 port tcp/5432 svc5432 user=root bind=any   on: hv1/db-1\n")
	out = mustCLI(t, "run", "{{a1.3}}", "--change", "--dry-run", "true")
	censustest.MustContain(t, out, "targets=1 unreachable=0", "on: hv1/db-1\n")
	out = mustCLI(t, "run", "{{a1.1}}", "--change", "--dry-run", "true")
	censustest.MustContain(t, out, "on: hv1/web-1\n", "# not run: 1   hv1/web-2")
	out, _, err := runCLI(t, "run", "{{a1.3}}", "--change", "true", "--verify")
	if err != nil {
		t.Fatal(err)
	}
	censustest.MustContain(t, out, "# proof: port tcp/*   before → after on 1 machine(s)")

	for _, c := range []struct{ tok, want string }{
		{"{{a1.9}}", "has no line 9"},
		{"{{a1.0}}", "has no line 0"},
	} {
		_, _, err := runCLI(t, "run", c.tok, "--read-only", "--dry-run", "true")
		ce, ok := codedOf(err)
		if !ok || !strings.Contains(ce.Msg, c.want) || !strings.Contains(ce.Hint, "{{a1}}") {
			t.Errorf("%s: %#v", c.tok, err)
		}
	}
	// Another caller's answer.
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	_, _, err = runCLI(t, "run", "{{a1.3}}", "--read-only", "--dry-run", "true")
	if ce, ok := codedOf(err); !ok || !strings.Contains(ce.Msg, "another caller") || !strings.Contains(ce.Hint, "{{aN}}") {
		t.Errorf("foreign: %#v", err)
	}
	// Too old to choose machines.
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	_ = updateHandles(func(hs *handleStore) bool {
		for i := range hs.Records {
			hs.Records[i].Taken = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		}
		return true
	})
	_, _, err = runCLI(t, "run", "{{a1.3}}", "--read-only", "--dry-run", "true")
	if ce, ok := codedOf(err); !ok || ce.Code != "census_stale" || !strings.Contains(ce.Hint, "{{aN}}") {
		t.Errorf("stale: %#v", err)
	}
}

// A pattern in the host part is refused with the caller's own line, the
// hosts written out and each guest pattern kept as typed; guest patterns
// that match nothing on their host are refused with the line without them.
func TestTargetRefusalsOfferTheCorrectedCall(t *testing.T) {
	fleetOne(t)
	_, _, err := runCLI(t, "ask", "hv[23]/vm-0[01]?", "port tcp/22")
	ce, ok := codedOf(err)
	if !ok || ce.Hint != "hauntty ask 'hv2/vm-0[01]?' 'hv3/vm-0[01]?' 'port tcp/22'" {
		t.Errorf("class: %#v", err)
	}
	_, _, err = runCLI(t, "run", "{hv1,hv2}/web-*", "--read-only", "uptime")
	if ce, ok = codedOf(err); !ok || ce.Hint != "hauntty run 'hv1/web-*' 'hv2/web-*' --read-only 'uptime'" {
		t.Errorf("brace: %#v", err)
	}
	_, _, err = runCLI(t, "ask", "*/vm-001", "port tcp/22")
	if ce, ok = codedOf(err); !ok || len(strings.Fields(ce.Hint)) > 25 || strings.Contains(ce.Hint, "hauntty ask") {
		t.Errorf("not expandable: %#v", err)
	}
	_, _, err = runCLI(t, "ask", "@x-hv1/web-*", "@x-hv1/zz-*", "@x-hv1/db-9", "port tcp/22")
	if ce, ok = codedOf(err); !ok || ce.Code != "no_match" || !strings.Contains(ce.Msg, "2 of the 3 guest name(s) and pattern(s) match nothing") ||
		ce.Hint != "hauntty ask '@x-hv1/web-*' 'port tcp/22'" {
		t.Errorf("crossed patterns: %#v", err)
	}
}

// A guest pattern names the guests of ITS host: run 'hv1/web-*' 'hv2/db-*'
// runs on hv1's web guests and hv2's db guests, nowhere else — and the
// --change header lists exactly the machines that then run it.
func TestRunPatternsResolvePerHost(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return &protocol.HealthInfo{NumCPU: 8}, nil })
	gs := []protocol.GuestInfo{{Name: "web-1", State: "running", Agent: agentOK()}, {Name: "db-1", State: "running", Agent: agentOK()}}
	for args, want := range map[string]string{
		"hv1/web-* hv2/db-*": "hv1/web-1 hv2/db-1",
		"hv1/* hv2/db-*":     "hv1/db-1 hv1/web-1 hv2/db-1",
		"hv1/web-? hv2":      "hv2 hv1/web-1",
	} {
		d1 := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: gs, ncpu: 8}
		d2 := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: gs, ncpu: 8}
		targets := []eachTarget{rvTarget("auto-x-hv1", "hv1", d1.serve(t)), rvTarget("auto-x-hv2", "hv2", d2.serve(t))}
		ft, err := parseTargets(strings.Fields(args), nil)
		if err != nil {
			t.Fatal(err)
		}
		sf = withScope(t, "", "")
		ff = withFan(t, onListOf(ft), "", "", false, false)
		fp, err := ff.planFan([]string{"auto-x-hv1", "auto-x-hv2"}, targets, false, sf)
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		fp.changeHeader = true
		header := censustest.CaptureStdout(t, func() { fp.announce(targets) })
		res, _, _, _ := runSweep(fp.Plan, targets, eachJob{Cmd: "touch /x", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10}, sf.scopeOrNone())
		var ran []string
		for i, on := range fp.Hosts {
			if on {
				ran = append(ran, targetHost(targets[i].Info, targets[i].Ref))
			}
		}
		for _, r := range res {
			ran = append(ran, r.Target)
		}
		if got := strings.Join(ran, " "); got != want {
			t.Errorf("run %s ran on %q, want %q", args, got, want)
		}
		if n := len(strings.Fields(want)); !strings.HasPrefix(header, "# change on "+strconv.Itoa(n)+" machine(s): ") {
			t.Errorf("run %s --change header %q, but %d machines run it", args, header, n)
		}
	}
}

// Whose sessions a command runs in: a bare name is a host (another caller's
// session of that name is never used), and an --on-ask with no --each runs
// through the sessions of the newest census only when this caller took it.
func TestNeverAnotherCallersSession(t *testing.T) {
	var ff fanTargetFlags
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	d := startScriptedDaemon(t, nil)
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "web01", Host: "db07", User: "ops", Primary: true, Alive: true}}
	ft, _ := parseTargets([]string{"web01"}, nil)
	if each, connect, _, err := frontSessions(ft); err != nil || each != "" || connect != "web01" {
		t.Errorf("run web01 went to each=%q connect=%q (%v): the session web01 is another caller's, on db07", each, connect, err)
	}
	flat, _ := fillCensus(t)
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	rememberLastCensus(flat, "theirs-hv1+theirs-hv2", []string{"theirs-hv1", "theirs-hv2"}, census.Doc{Fleet: &census.Fleet{TakenAt: time.Now().UTC().Format(time.RFC3339)}}, true)
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	ff = withFan(t, "", "count ctr>=3", "", false, false)
	each := ""
	if err := ff.implicitCensus(&each); err == nil || each != "" {
		t.Errorf("--on-ask with no --each ran through another caller's sessions: --each %q (%v)", each, err)
	}
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	if err := ff.implicitCensus(&each); err != nil || each != "theirs-hv1,theirs-hv2" {
		t.Errorf("the caller that took the census: --each %q (%v)", each, err)
	}
}

// A narrowed census collects the parts the questions read, the ones a
// facet is read through included: the packages inside containers are read
// only where the containers are, so a pkg question that can match them
// collects the containers, and a census narrowed without them is not used
// for it.
func TestCollectForReadsThroughTheContainers(t *testing.T) {
	for raw, want := range map[string]string{
		"pkg openssl version<3": "containers,containers/os,vms",
		"pkg openssl ctr=*":     "containers,containers/os,vms",
		"pkg openssl ctr=":      "vms",
		"ctr by os":             "containers,containers/os,vms",
		"ctr state=running":     "containers,vms", // the list, not each image's OS
		"port tcp/22":           "ports,vms",      // the containers only for a question about ctr= / owner=
		"port origin=session":   "ports,vms",
		"port ctr=web":          "containers,ports,vms",
		"port tcp/* by owner":   "containers,ports,vms",
		"unit state=failed":     "units,vms",
		"vm state!=running":     "vms",
		"fw BIOS version<2.05":  "vms", // a BMC question: the machine's identity, read by every census
	} {
		if got := strings.Join(collectFor([]*census.AskQuery{mustAsk(t, raw)}, true), ","); got != want {
			t.Errorf("collectFor(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := strings.Join(collectFor([]*census.AskQuery{mustAsk(t, "hw memory state=Absent")}, false), ","); got != "vms" {
		t.Errorf("a BMC question with no guests collects %q, want the smallest part, not every part", got)
	}
	narrowed := census.FacetsOfReach("nest+agent+pkg=openssl+collect=vms")
	if err := census.AskFacetError(mustAsk(t, "pkg openssl version<3"), narrowed, false); err == nil {
		t.Error("a census narrowed without its containers answers a question about the packages in them")
	}
	if err := census.AskFacetError(mustAsk(t, "pkg openssl ctr="), narrowed, false); err != nil {
		t.Errorf("the machine's own packages: %v", err)
	}
}

// A question about vm lines needs only the hypervisors' domain lists: the
// collection enters no guest, every listed domain is read for the answer (a
// shut-off one too), and that census never answers a question about
// anything inside a guest — that question is collected.
func TestAVMQuestionEntersNoGuest(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/22") // the first look: whole, the baseline
	f.entered = nil
	out := mustCLI(t, "ask", "--max-age", "1ns", "@x-hv1/*", "vm state!=running")
	censustest.MustContain(t, out, "collected=vms", "domains=5", "1/5 vm state=\"shut off\"   on: hv1/web-3\n")
	censustest.MustNotContain(t, out, "unread")
	for _, g := range f.entered {
		if !strings.HasPrefix(g, "-") {
			t.Errorf("guest %s was entered for a question about the domain list", g)
		}
	}
	// The whole census too old to answer: the census of the domain list
	// answers the next vm question, and only that.
	if err := updateFrontRecords(func(all []frontRecord) []frontRecord {
		for i := range all {
			if all[i].Collected == "" {
				all[i].Taken = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			}
		}
		return all
	}); err != nil {
		t.Fatal(err)
	}
	n := len(f.censuses)
	out = mustCLI(t, "ask", "@x-hv1/*", "vm state=running")
	if !strings.Contains(out, " source=saved") || len(f.censuses) != n {
		t.Errorf("a vm question was not answered from the census of the domain list:\n%s", out)
	}
	out = mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	if !strings.Contains(out, " source=collected") || len(f.censuses) != n+1 || !strings.Contains(out, "2/3 port tcp/22") {
		t.Errorf("a port question was answered from a census that entered no guest:\n%s", out)
	}
}

// A census cut to the parts asked holds exactly them, says so, and is not
// mistaken for one taken by a build that predates the unit collector.
func TestTrimCensusKeepsAndRecordsTheParts(t *testing.T) {
	inv := guestInv("app01", 22)
	inv.Sources = append(inv.Sources, protocol.SourceInfo{Area: "ports", Status: "ok"},
		protocol.SourceInfo{Area: "containers/podman-system", Status: "ok"}, protocol.SourceInfo{Area: "containers/os", Status: "ok"})
	inv.Containers = []protocol.ContainerInfo{{Runtime: "podman", Scope: "system", Name: "web", State: "running",
		OS: &protocol.ContainerOS{ID: "alpine"}, Packages: []protocol.PackageInfo{{Name: "openssl", Status: "installed"}}}}
	trimCensus(inv, []string{"containers", "ports", "vms"})
	if strings.Join(inv.Collected, ",") != "containers,ports,vms" {
		t.Errorf("collected = %v", inv.Collected)
	}
	if c := inv.Containers[0]; c.OS != nil || c.Packages != nil {
		t.Errorf("the containers' OS was kept in a census narrowed without it: %+v", c)
	}
	for _, s := range inv.Sources {
		if s.Area == "containers/os" || s.Area == "units" {
			t.Errorf("source %s kept", s.Area)
		}
	}
	if !inv.Visibility.Complete {
		t.Errorf("blind spots: %v", inv.Visibility.BlindSpots)
	}
}

// A vm question asked beside a refused one still reads every listed domain:
// the refusal reads nothing, so it adds no machine to the unread count.
func TestAVMQuestionBesideARefusedOneReadsEveryDomain(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	out, _, _ := runCLI(t, "ask", "--max-age", "1ns", "@x-hv1/*", "vm state!=running", "nosuchkind x")
	censustest.MustContain(t, out, " machines=5 read=5 unread=0 ")
}

// A limit of 0 is "none may": however fresh the caller's saved census, the
// reuse lookup returns nothing, so the call collects (--max-age 0).
func TestSavedForWithNoAgeAllowedFindsNothing(t *testing.T) {
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	ft, _ := parseTargets([]string{"@x-hv1/*"}, nil)
	qs, _ := census.ParseAsks([]string{"port tcp/80"})
	if _, _, ok := savedFor(ft, qs, time.Minute, time.Now()); !ok {
		t.Fatal("the fresh census does not answer within a minute")
	}
	for _, zero := range []time.Duration{0, -time.Second} {
		if r, _, ok := savedFor(ft, qs, zero, time.Now()); ok {
			t.Errorf("limit %v: answered from %s", zero, r.JSON)
		}
	}
}

// A narrowed record whose collected field an older client dropped (it
// rewrites the records with the fields it knows) is still narrowed: its
// reach says so, and it never becomes the baseline.
func TestANarrowedRecordStaysNarrowedWithoutItsField(t *testing.T) {
	narrowed := frontRecord{Key: "k", Reach: "nest+agent+collect=units,vms"}
	if narrowed.whole() {
		t.Error("a record whose reach says +collect= is whole")
	}
	if !(frontRecord{Key: "k", Reach: "nest+agent"}).whole() {
		t.Error("a whole record is narrowed")
	}
}

// A host that is not itself a target is asked only for its domain list:
// the narrowed collection says so on its machine line and holds none of its
// own lines; with the host among the targets, its parts are collected.
func TestAHostThatIsNotATargetIsOnlyItsDomainList(t *testing.T) {
	f := fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	mustCLI(t, "ask", "--max-age", "1ns", "@x-hv1/*", "port tcp/80")
	l := lastSaved(t)
	if !strings.Contains(l, "\nhv1 machine ") || !strings.Contains(l, " collected=vms\n") || strings.Contains(l, "\nhv1 port ") {
		t.Errorf("the host of guest targets, narrowed:\n%s", l)
	}
	if !strings.Contains(f.censuses[len(f.censuses)-1], "|host-list-only") {
		t.Errorf("the staged run was not told the host is not a target: %v", f.censuses)
	}
	mustCLI(t, "ask", "@x-hv1", "@x-hv1/*", "port tcp/22")
	mustCLI(t, "ask", "--max-age", "1ns", "@x-hv1", "@x-hv1/*", "port tcp/80")
	if l := lastSaved(t); !strings.Contains(l, "\nhv1 port tcp/16509 ") {
		t.Errorf("the host as a target lost its ports:\n%s", l)
	}
}

// lastSaved is the flat text of the newest census this test saved.
func lastSaved(t *testing.T) string {
	t.Helper()
	recs := loadFrontRecords()
	if len(recs) == 0 {
		t.Fatal("nothing saved")
	}
	b, err := os.ReadFile(strings.TrimSuffix(recs[len(recs)-1].JSON, ".json") + ".flat")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
