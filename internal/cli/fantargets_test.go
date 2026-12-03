package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
)

type cobraCmd = cobra.Command

// A fan-out to exactly the machines named: --on, --on-ask,
// --guests-only, --dry-run, and folded names in --vm-match.

// fanGuests is hypervisor hv1: vm-001…vm-006 running, vm-007 shut off,
// vm-008 with an agent that refuses exec.
func fanGuests() []protocol.GuestInfo {
	var gs []protocol.GuestInfo
	for i := 1; i <= 6; i++ {
		gs = append(gs, protocol.GuestInfo{Name: fmt.Sprintf("vm-%03d", i), State: "running", Agent: agentOK()})
	}
	return append(gs,
		protocol.GuestInfo{Name: "vm-007", State: "shut off"},
		protocol.GuestInfo{Name: "vm-008", State: "running", Agent: &protocol.GuestAgent{Present: true}})
}

// scopeDaemonVer is the version a daemon of the first release that knows
// the guest scope reports (scopedCensusMin): it filters, and echoes, what it
// is asked to.
const scopeDaemonVer = "hauntty " + scopedCensusMin + " (a, b)"

func fanTarget(sock string) eachTarget {
	return eachTarget{Ref: "x-hv1", Sock: sock, DaemonVer: scopeDaemonVer, Info: protocol.SessionInfo{SID: "aaaa1111", Name: "x-hv1", Host: "hv1"}}
}

// withFan is the target flags as a test gives them; --max-age is its
// default.
func withFan(t *testing.T, on, onAsk, from string, guestsOnly, dry bool) fanTargetFlags {
	t.Helper()
	return fanTargetFlags{on: on, onAsk: onAsk, from: from, maxAge: fanMaxAgeDefault, guestsOnly: guestsOnly, dryRun: dry}
}

// noFan is the target flags of a call that gives none of them.
func noFan() fanTargetFlags { return fanTargetFlags{maxAge: fanMaxAgeDefault} }

func fanDaemon(t *testing.T) (*scopeDaemon, []eachTarget) {
	t.Helper()
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return &protocol.HealthInfo{NumCPU: 8}, nil })
	d := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: fanGuests(), ncpu: 8}
	return d, []eachTarget{fanTarget(d.serve(t))}
}

func TestVMMatchAcceptsFoldedNames(t *testing.T) {
	var sf guestScopeFlags
	for in, want := range map[string][]string{
		"vm-{008,024}":          {"vm-008", "vm-024"},
		"vm-{008,024},web-*":    {"vm-008", "vm-024", "web-*"},
		"web-0?, vm-{1,2,3}":    {"vm-1", "vm-2", "vm-3", "web-0?"},
		"vm-{008}":              {"vm-008"},
		"db-[ab]1":              {"db-[ab]1"},
		"vm-{008,024} db-{1,2}": {"db-1", "db-2", "vm-008", "vm-024"}, // as an answer separates them
		"":                      nil,
	} {
		sf = withScope(t, in, "")
		s, err := sf.scope()
		if err != nil || !reflect.DeepEqual(s.Globs, want) {
			t.Errorf("--vm-match %q = %v, %v; want %v", in, s.Globs, err, want)
		}
	}
	// A machine path belongs to --on, and the refusal says so with the
	// command to run.
	sf = withScope(t, "hv1/vm-{008,024},hv2/vm-031", "")
	_, err := sf.scope()
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "usage" || !strings.Contains(err.Error(), "--on 'hv1/vm-{008,024} hv2/vm-031'") {
		t.Errorf("a path in --vm-match: %v", err)
	}
	// The folded names scope a sweep like any glob.
	d, targets := fanDaemon(t)
	sf = withScope(t, "vm-{002,005}", "")
	res, _, cov, _ := guestSweep(targets, eachJob{Cmd: "true", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10}, sf.scopeOrNone())
	if len(res) != 2 || !reflect.DeepEqual(d.vmsOf(protocol.OpGuestExec), []string{"vm-002", "vm-005"}) || cov[0].Ran != 2 || cov[0].VMsFiltered != 6 {
		t.Errorf("a folded --vm-match: %d results, ran in %v, coverage %+v", len(res), d.vmsOf(protocol.OpGuestExec), cov)
	}
}

// --on runs on the machines named and NOWHERE else: not on the host, not on
// another guest.
func TestOnRunsOnExactlyTheMachinesNamed(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	d, targets := fanDaemon(t)
	sf = withScope(t, "", "")
	ff = withFan(t, "hv1/vm-{002,005} hv1/vm-006", "", "", false, false)
	fp, err := ff.planFan([]string{"x-hv1"}, targets, false, sf)
	if err != nil {
		t.Fatal(err)
	}
	if fp.Hosts[0] {
		t.Error("the host runs though its path was not named")
	}
	if !fp.Guests || fp.Sel == nil || fp.Sel.Mode != "on" || fp.Sel.Targets != 3 || fp.Sel.header() != "targets=3" {
		t.Errorf("plan = %+v, selection %+v", fp, fp.Sel)
	}
	if got := fp.machines(targets); !reflect.DeepEqual(got, []string{"hv1/vm-002", "hv1/vm-005", "hv1/vm-006"}) {
		t.Errorf("machines = %v", got)
	}
	if len(d.sent(protocol.OpGuestExec)) != 0 {
		t.Fatal("planning ran something")
	}
	res, skipped, cov, _ := fp.Plan.run(eachJob{Cmd: "systemctl disable --now x", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10})
	if got := d.vmsOf(protocol.OpGuestExec); !reflect.DeepEqual(got, []string{"vm-002", "vm-005", "vm-006"}) {
		t.Errorf("the command ran in %v", got)
	}
	if len(res) != 3 || len(skipped) != 0 || !allRunningCovered(cov) || cov[0].Ran != 3 || cov[0].Running != 3 {
		t.Errorf("results %d, skipped %v, coverage %+v", len(res), skipped, cov)
	}
	// The host runs only when its own path is listed.
	ff = withFan(t, "hv1 hv1/vm-001", "", "", false, false)
	fp, err = ff.planFan([]string{"x-hv1"}, targets, false, sf)
	if err != nil || !fp.Hosts[0] || fp.count() != 2 || !reflect.DeepEqual(fp.machines(targets), []string{"hv1", "hv1/vm-001"}) {
		t.Errorf("host + guest: %+v %v", fp, err)
	}
	// A host alone: no guest is listed, none is swept.
	ff = withFan(t, "hv1", "", "", false, false)
	fp, err = ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil || !fp.Hosts[0] || fp.Guests || fp.count() != 1 {
		t.Errorf("host only: %+v %v", fp, err)
	}
	// A longer host name for the same host is the same host.
	if !sameHostName("hv1", "hv1.lab.example") || !sameHostName("HV1.", "hv1") || sameHostName("hv1", "hv10") || sameHostName("", "") {
		t.Error("sameHostName")
	}
}

// A machine that is not there — shut off, an agent that refuses exec, no
// such domain, another host — stops the whole call BEFORE anything runs,
// names each one with why, and says what to run instead.
func TestOnRefusesWhatCannotBeRunOn(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	d, targets := fanDaemon(t)
	sf = withScope(t, "", "")
	ff = withFan(t, "hv1/vm-{001,007,008,099} hv9/vm-001 hv1/vm-001/inner hv7", "", "", false, false)
	_, err := ff.planFan([]string{"x-hv1"}, targets, true, sf)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "target_not_runnable" {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	censustest.MustContain(t, msg, "nothing was run: 6 of the 7 machines named cannot be run on",
		"hv1/vm-007: the domain is shut off, not running",
		"hv1/vm-008: guest-exec is disabled in the guest",
		"hv1/vm-099: hv1 lists no such domain",
		"hv9/vm-001: hv9 is not the host of any --each session (they are on: hv1)",
		"hv7: not the host of any --each session (they are on: hv1)",
		"hv1/vm-001/inner: a guest inside a guest is not reached by a fan-out",
		"run it again with: --on 'hv1/vm-001'")
	if n := len(d.sent(protocol.OpGuestExec)); n != 0 {
		t.Errorf("%d guest-exec were sent before the refusal", n)
	}
	// None valid: the refusal sends the reader back to a census.
	ff = withFan(t, "hv1/vm-007", "", "", false, false)
	_, err = ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err == nil || !strings.Contains(err.Error(), "take a fresh census (`hauntty inventory --each x-hv1 --guests`)") {
		t.Errorf("none valid: %v", err)
	}
	// Commas instead of spaces, and a list that is no list.
	ff = withFan(t, "hv1/vm-001,hv1/vm-002", "", "", false, false)
	if _, err = ff.planFan([]string{"x-hv1"}, targets, true, sf); err == nil || !strings.Contains(err.Error(), "--on 'hv1/vm-001 hv1/vm-002'") {
		t.Errorf("commas: %v", err)
	}
	// A session that did not resolve: nothing runs anywhere.
	ff = withFan(t, "hv1/vm-001", "", "", false, false)
	broken := append([]eachTarget{{Ref: "x-gone", Err: &eachResult{Target: "x-gone", ErrorCode: "session_not_found", Error: "session x-gone: not found in any active daemon", Hint: "hauntty connect …"}}}, targets...)
	if _, err = ff.planFan([]string{"x-gone", "x-hv1"}, broken, true, sf); err == nil || !strings.Contains(err.Error(), "nothing was run") {
		t.Errorf("an unresolved session: %v", err)
	}
	// --vm-match composes: the intersection runs, and what it left out is said.
	sf = withScope(t, "vm-00[12]", "")
	ff = withFan(t, "hv1/vm-{001,002,003}", "", "", false, false)
	fp, err := ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil || fp.count() != 2 || !reflect.DeepEqual(fp.Sel.LeftOut, []string{"hv1/vm-003"}) {
		t.Fatalf("--on with --vm-match: %+v %v", fp, err)
	}
	sf = withScope(t, "web-*", "")
	if _, err = ff.planFan([]string{"x-hv1"}, targets, true, sf); err == nil {
		t.Error("--vm-match that leaves nothing of --on in scope must be refused")
	}
}

func TestGuestsOnlyAndDryRun(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	d, targets := fanDaemon(t)
	sf = withScope(t, "", "")
	ff = withFan(t, "", "", "", true, false)
	fp, err := ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil || fp.Hosts[0] || !fp.Guests || fp.Sel == nil || fp.Sel.Mode != "guests-only" {
		t.Fatalf("--guests-only: %+v %v", fp, err)
	}
	// Without it the host runs, as it always did, and nothing is announced.
	ff = withFan(t, "", "", "", false, false)
	fp, err = ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil || !fp.Hosts[0] || !fp.Guests || fp.Sel != nil || fp.Plan != nil {
		t.Fatalf("plain fan-out: %+v %v", fp, err)
	}
	// --dry-run: the targets, the skips, and NOTHING run.
	ff = withFan(t, "", "", "", true, true)
	fp, err = ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil {
		t.Fatal(err)
	}
	out := censustest.CaptureStdout(t, func() { fp.dryRun("exec", targets, false) })
	censustest.MustContain(t, out, "# hauntty exec dry-run targets=6 hosts=0 guests=6 — nothing was run\n", "on: hv1/vm-{001,002,003,004,005,006}\n",
		"skipped: hv1/vm-008 (guest-exec is disabled in the guest)\n", "# to run it: the same command without --dry-run\n")
	ff = withFan(t, "hv1 hv1/vm-003", "", "", false, true)
	fp, _ = ff.planFan([]string{"x-hv1"}, targets, false, sf)
	out = censustest.CaptureStdout(t, func() { fp.dryRun("exec", targets, true) })
	var dry struct {
		Selection fanSelection `json:"selection"`
	}
	if err := json.Unmarshal([]byte(out), &dry); err != nil || !dry.Selection.DryRun || dry.Selection.Targets != 2 || !reflect.DeepEqual(dry.Selection.Machines, []string{"hv1", "hv1/vm-003"}) {
		t.Errorf("--dry-run --json: %v\n%s", err, out)
	}
	if n := len(d.sent(protocol.OpGuestExec)) + len(d.sent(protocol.OpExec)); n != 0 {
		t.Errorf("a dry run sent %d commands", n)
	}
	// Flags that have no single meaning are refused with what to run.
	for name, tt := range map[string]struct {
		each, on, onAsk, from string
		guests, only, dry     bool
		want                  string
	}{
		"--on without --each":        {"", "hv1/vm-001", "", "", false, false, false, "add --each"},
		"--dry-run without --each":   {"", "", "", "", false, false, true, "add --each"},
		"--on with --on-ask":         {"x", "hv1/vm-001", "port tcp/22", "", false, false, false, "one of the two"},
		"--from without --on-ask":    {"x", "", "", "/c/x.flat", true, false, false, "add --on-ask"},
		"--guests-only, no --guests": {"x", "", "", "", false, true, false, "add --guests"},
	} {
		ff = withFan(t, tt.on, tt.onAsk, tt.from, tt.only, tt.dry)
		var ce *codedError
		if err := ff.usage(tt.each, tt.guests, "exec"); !errors.As(err, &ce) || ce.Code != "usage" || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ff = withFan(t, "hv1/vm-001", "", "", true, false)
	if err := ff.usage("x", false, "exec"); err != nil {
		t.Errorf("--on --guests-only: %v", err)
	}
}

// fanCensus is a census of hv1 as fanGuests has it, taken at the given time:
// vm-002 and vm-005 run the unit, vm-004 was not read.
func fanCensus(taken time.Time) census.Doc {
	inv := &protocol.InventoryInfo{Hostname: "hv1", Via: "staged-binary", OS: &protocol.OSInfo{ID: "debian", VersionID: "13"},
		Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}, TakenAt: taken.UTC().Format(time.RFC3339)}
	for i := 1; i <= 6; i++ {
		vm := censustest.SynthGuest(fmt.Sprintf("vm-%03d", i), 1) // six plain guests
		vm.Nested.Units[1].State = "inactive"
		switch i {
		case 2, 5:
			vm.Nested.Units[1].State = "active"
		case 4:
			vm.Agent, vm.Nested, vm.NestedVia, vm.NestedTier = &protocol.GuestAgent{Detail: "agent not answering"}, nil, "", ""
		}
		inv.VMs = append(inv.VMs, vm)
	}
	protocol.BuildVisibility(inv)
	f := &census.Fleet{TakenAt: inv.TakenAt, Machines: []*protocol.InventoryInfo{inv}, Reach: censustest.SynthReach}
	f.Summary = census.SummarizeFleet(f, 1)
	return census.Doc{Fleet: f, Reach: censustest.SynthReach}
}

// --on-ask: the targets are the machines a saved census answers the query
// with — never a machine it could not read — and a census too old to act on
// is refused.
func TestOnAskTargetsTheAnswer(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	d, targets := fanDaemon(t)
	sf = withScope(t, "", "")
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	stale, err := saveCensus("x-hv1", fanCensus(now.Add(-2*time.Hour)), now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// Only an old census is saved: refused, with the census call and --max-age.
	ff = withFan(t, "", "unit logship.service state=active", "", false, false)
	_, err = ff.planFan([]string{"x-hv1"}, targets, false, sf)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "census_stale" || !strings.Contains(err.Error(), "older than --max-age 15m0s") ||
		!strings.Contains(err.Error(), "`hauntty inventory --each x-hv1 --guests`") || !strings.Contains(err.Error(), "--max-age 2h1m0s") {
		t.Fatalf("a stale census: %v", err)
	}
	// A fresh one: it is the default, being the newest saved for these sessions.
	fresh, err := saveCensus("x-hv1", fanCensus(now.Add(-time.Minute)), now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	fp, err := ff.planFan([]string{"x-hv1"}, targets, false, sf)
	if err != nil {
		t.Fatal(err)
	}
	if got := fp.machines(targets); !reflect.DeepEqual(got, []string{"hv1/vm-002", "hv1/vm-005"}) || fp.Hosts[0] {
		t.Errorf("--on-ask targets = %v (host %v)", got, fp.Hosts[0])
	}
	s := fp.Sel
	if s.Mode != "on-ask" || s.Targets != 2 || s.Level != "guests" || !strings.HasSuffix(s.From, strings.TrimSuffix(fresh[strings.LastIndex(fresh, "/"):], ".flat")+".json") ||
		!strings.HasPrefix(s.header(), "targets=2 from="+s.From+" taken=") {
		t.Errorf("selection = %+v / %q", s, s.header())
	}
	// THE HONESTY RULE: the guest that census could not read is not a
	// target, and the result names it as not checked.
	if !reflect.DeepEqual(s.NotChecked, []string{"hv1/vm-004"}) {
		t.Errorf("not checked = %v", s.NotChecked)
	}
	out := censustest.CaptureStdout(t, func() { fp.announce(targets) })
	censustest.MustContain(t, out, "targets=2 from=", "not checked: 1   hv1/vm-004   (that census could not read them: the query says nothing about them, and nothing runs there — say so)\n")
	if _, _, _, _ = fp.Plan.run(eachJob{Cmd: "systemctl disable --now logship", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10}); !reflect.DeepEqual(d.vmsOf(protocol.OpGuestExec), []string{"vm-002", "vm-005"}) {
		t.Errorf("the command ran in %v", d.vmsOf(protocol.OpGuestExec))
	}
	// Absence: "not" names the read machines without the line — vm-004 is in
	// neither answer.
	ff = withFan(t, "", "not unit logship.service state=active", "", false, false)
	fp, err = ff.planFan([]string{"x-hv1"}, targets, false, sf)
	if err != nil || !reflect.DeepEqual(fp.machines(targets), []string{"hv1/vm-001", "hv1/vm-003", "hv1/vm-006"}) {
		t.Errorf("--on-ask not …: %v %v", fp, err)
	}
	// --from names the file; --max-age accepts an older one.
	ff = withFan(t, "", "unit logship.service state=active", stale, false, false)
	ff.maxAge = 3 * time.Hour
	if fp, err = ff.planFan([]string{"x-hv1"}, targets, false, sf); err != nil || fp.count() != 2 || fp.Sel.From != stale {
		t.Errorf("--from --max-age: %+v %v", fp, err)
	}
	// An answer of nobody is refused: there is nowhere to run.
	ff = withFan(t, "", "port tcp/9999", "", false, false)
	if _, err = ff.planFan([]string{"x-hv1"}, targets, false, sf); !errors.As(err, &ce) || ce.Code != "no_targets" || !strings.Contains(err.Error(), "hauntty inventory --from ") {
		t.Errorf("an empty answer: %v", err)
	}
	// A query that cannot be read, or about a facet that census lacks: exit 2.
	for _, q := range []string{"prot tcp/22", "health flags=mem-low"} {
		ff = withFan(t, "", q, "", false, false)
		var ee *ExitError
		if _, err = ff.planFan([]string{"x-hv1"}, targets, false, sf); !errors.As(err, &ee) || ee.Code != 2 || !strings.Contains(err.Error(), "run instead: ") {
			t.Errorf("--on-ask %q: %v", q, err)
		}
	}
	// No census saved for these sessions at all.
	ff = withFan(t, "", "port tcp/22", "", false, false)
	if _, err = ff.planFan([]string{"x-other"}, targets, false, sf); !errors.As(err, &ce) || ce.Code != "census_missing" || !strings.Contains(err.Error(), "`hauntty inventory --each x-other --guests`") {
		t.Errorf("no census: %v", err)
	}
	// A machine the census names that is no longer running: refused before
	// anything runs, with the rest ready to paste.
	gone := fanCensus(now)
	gone.Fleet.Machines[0].VMs = append(gone.Fleet.Machines[0].VMs, censustest.SynthGuest("vm-007", 1))
	if _, err := saveCensus("x-hv1", gone, now); err != nil {
		t.Fatal(err)
	}
	ff = withFan(t, "", "port tcp/22", "", false, false)
	before := len(d.sent(protocol.OpGuestExec))
	_, err = ff.planFan([]string{"x-hv1"}, targets, false, sf)
	if !errors.As(err, &ce) || ce.Code != "target_not_runnable" || !strings.Contains(err.Error(), "hv1/vm-007: the domain is shut off, not running") ||
		!strings.Contains(err.Error(), "--on 'hv1/vm-{001,002,003,005,006}'") || len(d.sent(protocol.OpGuestExec)) != before {
		t.Errorf("a target that went away: %v", err)
	}
}

// Agents searched `exec --help` for a guests-only option and `inventory
// --help` for a save flag: both answers are on the first screen.
func TestHelpFirstScreens(t *testing.T) {
	first := func(long string) string {
		lines := strings.Split(long, "\n")
		if len(lines) > 24 {
			lines = lines[:24]
		}
		return strings.Join(lines, "\n")
	}
	censustest.MustContain(t, first(execCmd.Long), "--guests-only", "--on '", "--on-ask '", "--dry-run", "--vm-match", "not the hosts", "also runs it\non the hypervisors")
	censustest.MustContain(t, first(inventoryCmd.Long), "It is always saved", "no save flag", "saved=", "--ask '", "--from ", "--diff", "--on-ask", "redirecting it only costs a second call", "--contract")
	for _, c := range []*cobraCmd{execCmd, kernelCmd, waitCmd} {
		for _, f := range []string{"on", "on-ask", "from", "max-age", "guests-only", "dry-run", "vm-match"} {
			if c.Flags().Lookup(f) == nil {
				t.Errorf("%s has no --%s", c.Name(), f)
			}
		}
	}
	for _, f := range []string{"ask", "level", "volatile", "from"} {
		if inventoryCmd.Flags().Lookup(f) == nil {
			t.Errorf("inventory has no --%s", f)
		}
	}
}

// A pattern given to exec --on that matches guests a command cannot run in
// names every one of them with its reason, counts them, says the selection
// was NOT covered, and exits non-zero — as `hauntty run` does.
func TestExecOnPatternNamesEveryMatchItCannotRunIn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	guests := []protocol.GuestInfo{
		{Name: "web-1", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
		{Name: "web-2", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: false}},
		{Name: "web-3", State: "running", Agent: &protocol.GuestAgent{Present: false}},
		{Name: "web-4", State: "shut off"},
		{Name: "db-1", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
	}
	d := startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op == protocol.OpGuestList {
			c.send(&protocol.Response{Op: protocol.OpGuestList, Guests: guests})
			return true
		}
		return false
	})
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "x-hv1", Host: "hv1", User: "ops", Primary: true, Alive: true}}
	var ran []string
	saved := guestRunFn
	t.Cleanup(func() { guestRunFn = saved })
	guestRunFn = func(label, sock, sid, vm string, job eachJob, pol inlinePolicy) eachResult {
		ran = append(ran, vm)
		rc := 0
		return eachResult{Target: label + "/" + vm, Via: "guest-agent", RC: &rc, Stdout: []string{"ok"}, StdoutLines: 1}
	}
	out, _, err := runCLI(t, "exec", "--each", "x-hv1", "--on", "hv1/web-*", "uptime")
	if strings.Join(ran, " ") != "web-1" {
		t.Errorf("ran in %v, want web-1 only", ran)
	}
	censustest.MustContain(t, out, "targets=4 ok=1 failed=0 unreachable=3",
		`reason="guest-exec is disabled in the guest"   on: hv1/web-2`,
		`reason="no qemu-guest-agent answering"   on: hv1/web-3`,
		`reason="the domain is shut off"   on: hv1/web-4`,
		"-- not all running guests covered")
	censustest.MustNotContain(t, out, "every selected guest covered", "db-1")
	if err == nil {
		t.Error("exec --on over guests it did not run in exited 0")
	}
	out, _, _ = runCLI(t, "exec", "--each", "x-hv1", "--on", "hv1/web-*", "--json", "uptime")
	if strings.Contains(out, `"all_running_guests":true`) || !strings.Contains(out, `"target":"hv1/web-3"`) {
		t.Errorf("--json: %s", out)
	}
	// A pattern that matches only guests it cannot run in runs nowhere.
	_, _, err = runCLI(t, "exec", "--each", "x-hv1", "--on", "hv1/web-[234]", "uptime")
	if err == nil || !strings.Contains(err.Error(), "target_not_runnable") && !strings.Contains(err.Error(), "none of the 3 machine(s) matched") {
		t.Errorf("only unrunnable matches: err=%v", err)
	}
}

func rvTarget(ref, host, sock string) eachTarget {
	return eachTarget{Ref: ref, Sock: sock, DaemonVer: scopeDaemonVer, Info: protocol.SessionInfo{SID: "aaaa1111", Name: ref, Host: host}}
}

// Two hosts that share a short name are two hosts: a full name selects one
// of them, a short name that fits both is refused, and the front door does
// not merge them into one target.
func TestShortHostNameNeverWidens(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return &protocol.HealthInfo{NumCPU: 8}, nil })
	gs := []protocol.GuestInfo{{Name: "vm-001", State: "running", Agent: agentOK()}}
	d1 := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: gs, ncpu: 8}
	d2 := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: gs, ncpu: 8}
	targets := []eachTarget{rvTarget("x-a", "node1.dc1.example", d1.serve(t)), rvTarget("x-b", "node1.dc2.example", d2.serve(t))}
	sf = withScope(t, "", "")
	ff = withFan(t, "node1.dc1.example", "", "", false, false)
	fp, err := ff.planFan([]string{"x-a", "x-b"}, targets, false, sf)
	if err != nil || !fp.Hosts[0] || fp.Hosts[1] {
		t.Errorf("--on node1.dc1.example: hosts %v, %v", fp.Hosts, err)
	}
	ff = withFan(t, "node1.dc1.example/vm-001", "", "", false, false)
	fp, err = ff.planFan([]string{"x-a", "x-b"}, targets, false, sf)
	if err != nil {
		t.Fatal(err)
	}
	res, _, _, _ := runSweep(fp.Plan, targets, eachJob{Cmd: "reboot", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10}, sf.scopeOrNone())
	if len(res) != 1 || res[0].Target != "node1.dc1.example/vm-001" || len(d2.sent(protocol.OpGuestExec)) != 0 {
		t.Errorf("--on node1.dc1.example/vm-001 ran on %+v (dc2 sent %d)", res, len(d2.sent(protocol.OpGuestExec)))
	}
	ff = withFan(t, "node1/vm-001", "", "", false, false)
	if _, err := ff.planFan([]string{"x-a", "x-b"}, targets, false, sf); err == nil || !strings.Contains(err.Error(), "names 2 sessions") || !strings.Contains(err.Error(), "1 of the 1 machines") {
		t.Errorf("--on node1/vm-001 over two node1 hosts: %v", err)
	}
	// Two sessions that report the same host (two sessions on one host, or
	// two daemons whose hostname is the same short name): --on that host,
	// or a guest of it, is refused — never run twice, never on both.
	d3 := &scopeDaemon{ver: scopeDaemonVer, knowsScope: true, guests: gs, ncpu: 8}
	same := []eachTarget{rvTarget("x-hv1", "node1", d1.serve(t)), rvTarget("y-hv1", "node1", d3.serve(t))}
	for _, on := range []string{"node1", "node1/vm-001", "node1.dc1.example/vm-001"} {
		ff = withFan(t, on, "", "", false, false)
		if _, err := ff.planFan([]string{"x-hv1", "y-hv1"}, same, false, sf); err == nil || !strings.Contains(err.Error(), "names 2 sessions") {
			t.Errorf("--on %s over two sessions reporting node1: %v", on, err)
		}
	}
	if ft, err := parseTargets([]string{"node1.dc1.example", "node1.dc2.example"}, nil); err == nil {
		t.Errorf("two hosts named node1 became %d target(s): %s", len(ft.Hosts), ft)
	}
	if ft, err := parseTargets([]string{"node1.dc1.example", "node1"}, nil); err != nil || len(ft.Hosts) != 1 {
		t.Errorf("a host written in full and short is one host: %v %v", ft, err)
	}
}

// onListOf is targets as exec's --on paths (host labels, then each host's
// own guests and patterns).
func onListOf(ft *frontTargets) string {
	var out []string
	for _, h := range ft.Hosts {
		if h.Whole {
			out = append(out, h.Label)
		}
		for _, g := range append(append([]string{}, h.Guests...), h.Globs...) {
			out = append(out, h.Label+"/"+g)
		}
	}
	return strings.Join(out, " ")
}
