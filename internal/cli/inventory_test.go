package cli

import (
	"testing"

	"errors"
	"net"
	"reflect"
	"strings"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A guest's census is taken through a session only when the operator
// connected to that guest: the session's socket was forwarded to a target
// that is the guest's name or one of its addresses. A daemon that merely
// reports the guest's name or address is not the guest, also when the
// operator connected to it through an alias and it reported that name at
// connect.
func TestMatchVMSession(t *testing.T) {
	live := func(psid, sid, host, ip string) sessionCandidate {
		return sessionCandidate{Sock: sock(psid), Info: protocol.SessionInfo{SID: sid, Host: host, IP: ip, Alive: true}}
	}
	bound := &clientState{Daemons: map[string]*daemonBinding{
		"aaaa1111": {Target: "ops@guest01"},    // connected by the guest's name
		"bbbb2222": {Target: "ops@192.0.2.20"}, // connected by the guest's address
		"cccc3333": {Target: "ops@jump-alias"}, // an alias; the daemon says it is guest03
		"dddd4444": {Target: "ops@node09"},     // another host altogether
	}}
	sessions := []sessionCandidate{
		live("aaaa1111", "aaaa1111", "guest01", ""),
		live("bbbb2222", "bbbb2222", "edge", ""),
		live("cccc3333", "cccc3333", "guest03", ""),
		// node09's daemon reports itself as each of the guests in turn.
		live("dddd4444", "dddd4444", "guest01", "192.0.2.20"),
		live("dddd4444", "eeee5555", "192.0.2.20", ""),
		live("dddd4444", "ffff6666", "guest03", ""),
	}
	for _, tc := range []struct {
		vm   protocol.VMInfo
		want []string
	}{
		{protocol.VMInfo{Name: "guest01", IPs: []string{"192.0.2.10"}}, []string{"aaaa1111"}},
		{protocol.VMInfo{Name: "guest02", IPs: []string{"198.51.100.7", "192.0.2.20"}}, []string{"bbbb2222"}},
		{protocol.VMInfo{Name: "guest03"}, nil},
		{protocol.VMInfo{Name: "guest04", IPs: []string{"192.0.2.40"}}, nil},
	} {
		var got []string
		for _, m := range matchVMSessions(&tc.vm, sessions, bound) {
			got = append(got, m.Info.SID)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("vm %s: sessions %v, want %v", tc.vm.Name, got, tc.want)
		}
	}

	// A session whose shell is dead never matches; every session of a bound
	// daemon does, in order (a mixed-version estate tries each).
	dead := sessions[0]
	dead.Info.Alive = false
	vm := &protocol.VMInfo{Name: "guest01"}
	if m := matchVMSessions(vm, []sessionCandidate{dead}, bound); len(m) != 0 {
		t.Errorf("dead session matched: %+v", m)
	}
	both := []sessionCandidate{sessions[0], live("aaaa1111", "0000aaaa", "guest01", "")}
	if m := matchVMSessions(vm, both, bound); len(m) != 2 || m[1].Info.SID != "0000aaaa" {
		t.Errorf("multi-match failed: %+v", m)
	}
	if m := matchVMSessions(vm, nil, bound); len(m) != 0 {
		t.Errorf("empty sessions matched: %+v", m)
	}
}

// ---------------------------------------------- the census: refuse, or echo

func withCensusFlags(t *testing.T) *inventoryOptions {
	t.Helper()
	return defaultInventoryOptions()
}

func asReleaseClient(t *testing.T) {
	t.Helper()
	savedV, savedC, savedD := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = savedV, savedC, savedD })
	Version, Commit, BuildDate = "v0.11.4", "abc1234", "2026-12-01T12:00:00Z"
}

func censusVia(t *testing.T, o *inventoryOptions, sock string) (*protocol.InventoryInfo, error) {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return o.censusFor(conn, "aaaa1111", resolution{Via: "name", Name: "x-node03", Sock: sock})
}

// A filtered census that would have to be taken by an older daemon's own
// inventory op is REFUSED — and that daemon is never asked.
func TestFilteredCensusRefusedThroughAnOlderDaemon(t *testing.T) {
	o := withCensusFlags(t)
	asReleaseClient(t)
	scope := withScope(t, "qa-*", "")
	d := &scopeDaemon{ver: oldDaemonVer, guests: fleetGuests()}
	sock := d.serve(t)

	for name, setup := range map[string]func(){
		"--no-staged": func() { o.noStaged = true },
		"--no-staged with --guests and --deploy": func() {
			o.noStaged, o.guests, o.deploy = true, true, true
		},
	} {
		*o = *withCensusFlags(t)
		o.scope = scope
		setup()
		if err := o.validate(nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, err := censusVia(t, o, sock)
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "vm_match_unenforceable" {
			t.Fatalf("%s: err = %v, want vm_match_unenforceable", name, err)
		}
		for _, want := range []string{"qa-*", "v0.11.1", "every guest"} {
			if !strings.Contains(ce.Msg, want) {
				t.Errorf("%s: refusal %q does not say %q", name, ce.Msg, want)
			}
		}
		if n := len(d.sent(protocol.OpInventory)); n != 0 {
			t.Fatalf("%s: the older daemon was asked for the census %d time(s)", name, n)
		}
	}

	// Staging unsupported (a daemon too old to stage through): refused too.
	*o = *withCensusFlags(t)
	o.scope = scope
	d2 := &scopeDaemon{ver: "hauntty v0.9.0 (a, b)", guests: fleetGuests()}
	sock2 := d2.serve(t)
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	_, err := censusVia(t, o, sock2)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "vm_match_unenforceable" || len(d2.sent(protocol.OpInventory)) != 0 {
		t.Errorf("staging unsupported: err=%v, inventory requests=%d", err, len(d2.sent(protocol.OpInventory)))
	}

	// The same older daemon, NOT filtered: its census is taken as before.
	*o = *withCensusFlags(t)
	o.scope = withScope(t, "", "")
	o.noStaged = true
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	inv, err := censusVia(t, o, sock)
	if err != nil || len(inv.VMs) != 6 {
		t.Errorf("unfiltered census through an older daemon: %v, %d vms", err, len(inv.VMs))
	}
}

// A daemon of this build takes the filtered census itself: the request
// carries the scope and the facets, and the census echoes the filter.
func TestFilteredCensusThroughACurrentDaemon(t *testing.T) {
	o := withCensusFlags(t)
	asReleaseClient(t)
	o.scope = withScope(t, "qa-*", "12")
	d := &scopeDaemon{ver: VersionString(), knowsScope: true, guests: fleetGuests()}
	sock := d.serve(t)
	o.guests, o.deploy, o.kernel, o.pkgs, o.units = true, true, true, "openssl", "metrics-agent"
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	if !o.nest || !o.viaAgent {
		t.Fatal("--guests must mean --nest --via-agent")
	}
	inv, err := censusVia(t, o, sock)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.VMs) != 4 || inv.VMsFiltered != 2 || !reflect.DeepEqual(inv.VMMatch, []string{"qa-*"}) {
		t.Errorf("census: %d vms, filtered %d, echo %v", len(inv.VMs), inv.VMsFiltered, inv.VMMatch)
	}
	reqs := d.sent(protocol.OpInventory)
	if len(reqs) != 1 {
		t.Fatalf("inventory requests = %d", len(reqs))
	}
	r := reqs[0]
	if !reflect.DeepEqual(r.VMMatch, []string{"qa-*"}) || r.GuestParallel != 12 || !r.NestAgent || !r.NestDeploy || !r.FacetKernel ||
		!reflect.DeepEqual(r.FacetPkgs, []string{"openssl"}) || !reflect.DeepEqual(r.FacetUnits, []string{"metrics-agent.service"}) {
		t.Errorf("request = %+v", r)
	}
}

// Facets an older daemon could not have honoured are a blind spot, never
// left to look like "none found".
func TestFacetsThroughAnOlderDaemonAreABlindSpot(t *testing.T) {
	o := withCensusFlags(t)
	asReleaseClient(t)
	o.scope = withScope(t, "", "")
	d := &scopeDaemon{ver: oldDaemonVer, guests: fleetGuests()}
	sock := d.serve(t)
	o.noStaged, o.kernel, o.pkgs = true, true, "openssl"
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	inv, err := censusVia(t, o, sock)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Visibility == nil || inv.Visibility.Complete {
		t.Fatalf("visibility = %+v", inv.Visibility)
	}
	joined := strings.Join(inv.Visibility.BlindSpots, "\n")
	for _, want := range []string{"--kernel", "--pkg openssl", "not collected", "v0.11.1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("blind spots %q lack %q", joined, want)
		}
	}
	if w := unhonouredAsk(censusAsk{Kernel: true}, true, true, VersionString(), ""); w != "" {
		t.Errorf("a daemon that knows the facets needs no warning: %q", w)
	}
	if w := unhonouredAsk(censusAsk{}, true, false, oldDaemonVer, ""); w != "" {
		t.Errorf("nothing asked, nothing missed: %q", w)
	}
	if w := unhonouredAsk(censusAsk{Deploy: true}, true, false, oldDaemonVer, "x"); !strings.Contains(w, "--deploy") {
		t.Errorf("an unhonoured --deploy must be said: %q", w)
	}
}

// The staged run is where the filter is enforced in-process: its arguments
// carry the whole ask, quoted.
func TestStagedArgsCarryTheAsk(t *testing.T) {
	a := censusAsk{Scope: guestScope{Globs: []string{"qa-*", "web-0?"}, Parallel: 0}, Deploy: true, Kernel: true,
		Pkgs: []string{"openssl"}, Units: []string{"metrics-agent.service"}}
	got := a.selfArgs(true)
	for _, want := range []string{" --vm-match 'qa-*,web-0?'", " --guest-parallel auto", " --deploy", " --kernel", " --pkg 'openssl'", " --unit 'metrics-agent.service'"} {
		if !strings.Contains(got, want) {
			t.Errorf("staged args %q lack %q", got, want)
		}
	}
	// Without nesting there is no fan-out to bound and nothing to deploy to.
	host := a.selfArgs(false)
	if strings.Contains(host, "--deploy") || strings.Contains(host, "--guest-parallel") || !strings.Contains(host, "--vm-match") {
		t.Errorf("host-only staged args = %q", host)
	}
	a.Scope.Parallel = 24
	if !strings.Contains(a.selfArgs(true), " --guest-parallel 24") {
		t.Errorf("explicit parallel: %q", a.selfArgs(true))
	}
	if (censusAsk{}).selfArgs(false) != "" {
		t.Errorf("nothing asked must add nothing: %q", (censusAsk{}).selfArgs(false))
	}
	// And the in-process options only deploy while nesting.
	if o := a.opts(false, 0); o.Deploy || !reflect.DeepEqual(o.VMMatch, a.Scope.Globs) {
		t.Errorf("opts without nesting = %+v", o)
	}
	if o := a.opts(true, 2); !o.Deploy || o.NestDepth != 2 || !o.NoSudo || o.GuestParallel != 24 {
		t.Errorf("opts = %+v", o)
	}
}

func TestInventoryScopeFlagValidation(t *testing.T) {
	o := withCensusFlags(t)
	usage := func(name string, set func()) {
		t.Helper()
		*o = *withCensusFlags(t)
		o.scope = withScope(t, "", "")
		set()
		var ce *codedError
		if err := o.validate(nil); !errors.As(err, &ce) || ce.Code != "usage" {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
	usage("--deploy without guests", func() { o.deploy = true })
	usage("--guest-parallel without guests", func() { o.scope.parallel = "8" })
	usage("--guest-parallel out of range", func() { o.guests, o.scope.parallel = true, "129" })
	usage("--pkg pattern", func() { o.pkgs = "open*" })
	usage("--unit option", func() { o.units = "--now" })
	usage("--vm-match bad glob", func() { o.scope.vmMatch = "qa-[" })
	usage("--from with --kernel", func() { o.from, o.kernel = "x.json", true })

	*o = *withCensusFlags(t)
	o.scope = withScope(t, "qa-*", "auto")
	o.guests, o.deploy, o.kernel, o.pkgs, o.units = true, true, true, "openssl,curl", "metrics-agent.service"
	if err := o.validate(nil); err != nil {
		t.Fatalf("the target one-liner's flags must validate: %v", err)
	}
	if got := o.reach(); got != "nest+agent+match=qa-*+kernel+pkg=curl,openssl+unit=metrics-agent.service" {
		t.Errorf("reach = %q", got)
	}
}

// The target one-liner parses through cobra as documented.
func TestTargetOneLinerParses(t *testing.T) {
	o := withCensusFlags(t)
	o.scope = withScope(t, "", "")
	args := []string{"--each", "A,B", "--guests", "--vm-match", "qa-*", "--deploy", "--kernel", "--pkg", "openssl", "--unit", "metrics-agent.service", "--flat"}
	if err := newInventoryCmd(o).ParseFlags(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := o.validate(nil); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if o.each != "A,B" || !o.viaAgent || !o.nest || !o.ask.Deploy || !o.ask.Kernel || !o.flat ||
		!reflect.DeepEqual(o.ask.Scope.Globs, []string{"qa-*"}) || !reflect.DeepEqual(o.ask.Pkgs, []string{"openssl"}) ||
		!reflect.DeepEqual(o.ask.Units, []string{"metrics-agent.service"}) {
		t.Errorf("ask = %+v each=%q", o.ask, o.each)
	}
	// The other verbs take the scope flags too.
	for _, c := range []string{"exec", "kernel", "wait", "inventory"} {
		cmd, _, err := rootCmd.Find([]string{c})
		if err != nil || cmd.Flags().Lookup("vm-match") == nil || cmd.Flags().Lookup("guest-parallel") == nil {
			t.Errorf("%s lacks --vm-match / --guest-parallel", c)
		}
	}
	for _, c := range [][]string{{"guest", "ls"}, {"guest", "deploy"}} {
		cmd, _, err := rootCmd.Find(c)
		if err != nil || cmd.Flags().Lookup("vm-match") == nil || cmd.Flags().Lookup("guest-parallel") == nil {
			t.Errorf("%v lacks --vm-match / --guest-parallel", c)
		}
	}
}

func TestCensusZeroMatchesIsAnError(t *testing.T) {
	globs := []string{"zz-*"}
	fleet := census.Doc{Fleet: &census.Fleet{Machines: []*protocol.InventoryInfo{
		{Hostname: "node02", VMMatch: globs, VMsFiltered: 12, Sources: []protocol.SourceInfo{{Area: "vms", Status: "ok"}}},
		{Hostname: "mac-host", VMMatch: globs, Sources: []protocol.SourceInfo{{Area: "vms", Status: "absent"}}},
	}}}
	err := checkVMMatched(fleet, globs)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "vm_match_no_match" {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"zz-*", "node02: 12 domain(s) exist", "mac-host: domains not read (vms: absent)"} {
		if !strings.Contains(ce.Msg, want) {
			t.Errorf("error %q lacks %q", ce.Msg, want)
		}
	}
	// One host with a match is enough for the fleet.
	fleet.Fleet.Machines[0].VMs = []protocol.VMInfo{{Name: "zz-1"}}
	if err := checkVMMatched(fleet, globs); err != nil {
		t.Errorf("a match on one host: %v", err)
	}
	if err := checkVMMatched(fleet, nil); err != nil {
		t.Errorf("no filter: %v", err)
	}
}

// The default view: an explicit view flag always wins; with none, one or two
// machines print the tree and three or more the by-fact view.
func TestDefaultViewSelection(t *testing.T) {
	o := withCensusFlags(t)
	for _, tt := range []struct {
		name     string
		f        viewFlags
		machines int
		want     string
	}{
		{"one machine", viewFlags{}, 1, viewTree},
		{"two machines", viewFlags{}, 2, viewTree},
		{"three machines", viewFlags{}, 3, viewByFact},
		{"a fleet", viewFlags{}, 250, viewByFact},
		{"nothing censused", viewFlags{}, 0, viewTree},
		{"--tree on a fleet", viewFlags{Tree: true}, 250, viewTree},
		{"--flat on a fleet", viewFlags{Flat: true}, 250, viewFlat},
		{"--flat on one machine", viewFlags{Flat: true}, 1, viewFlat},
		{"--json on a fleet is the census object", viewFlags{JSON: true}, 250, viewJSON},
		{"--json on one machine", viewFlags{JSON: true}, 1, viewJSON},
		{"--summary on a fleet", viewFlags{Summary: true}, 250, viewSummary},
		{"--summary --json", viewFlags{Summary: true, JSON: true}, 250, viewSummary},
		{"--by-fact on one machine", viewFlags{ByFact: true}, 1, viewByFact},
		{"--by-fact --json", viewFlags{ByFact: true, JSON: true}, 250, viewByFact},
		{"--diff on a fleet", viewFlags{Diff: true}, 250, viewDiff},
		{"--diff --json", viewFlags{Diff: true, JSON: true}, 250, viewDiff},
		{"--flat --diff is --diff", viewFlags{Flat: true, Diff: true}, 250, viewDiff},
	} {
		if got := chooseView(tt.f, tt.machines); got != tt.want {
			t.Errorf("%s: view = %s, want %s", tt.name, got, tt.want)
		}
	}
	// What counts is machines — hosts and guests, read or not.
	if n := (census.Doc{Fleet: qaFleet(4)}).MachineCount(); n != 10 {
		t.Errorf("machines = %d, want 10 (2 hosts + 8 running guests)", n)
	}
	if n := (census.Doc{Single: censustest.FlatFixture()}).MachineCount(); n < 1 {
		t.Errorf("machines = %d", n)
	}
	// The flags that only shape the by-fact text are accepted beside it, and
	// --tree is a view like the others.
	*o = *withCensusFlags(t)
	o.tree, o.flat = true, true
	if err := o.validate(nil); err == nil || !strings.Contains(err.Error(), "different views") {
		t.Errorf("--tree --flat: %v", err)
	}
	o.flat, o.json = false, true
	if err := o.validate(nil); err == nil {
		t.Error("--tree --json must be refused")
	}
	o.tree, o.json, o.all, o.fullNames = false, false, true, true
	if err := o.validate(nil); err != nil {
		t.Errorf("--all --full-names with the default view: %v", err)
	}
}

// --guest-tier restricts the tiers a census may use — the way to force one
// (shell-probe for a guest that has a binary; guest-binary only).
func TestGuestTierFlag(t *testing.T) {
	o := withCensusFlags(t)
	usage := func(name string, set func()) {
		t.Helper()
		*o = *withCensusFlags(t)
		o.scope = withScope(t, "", "")
		o.tiers = ""
		set()
		var ce *codedError
		if err := o.validate(nil); !errors.As(err, &ce) || ce.Code != "usage" {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
	usage("unknown tier", func() { o.guests, o.tiers = true, "binary" })
	usage("without guests", func() { o.tiers = "shell-probe" })
	usage("--deploy with the binary tier excluded", func() { o.guests, o.deploy, o.tiers = true, true, "shell-probe,agent-info" })

	*o = *withCensusFlags(t)
	o.scope = withScope(t, "", "")
	o.guests, o.tiers = true, "agent-info, shell-probe"
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(o.ask.Tiers, ",") != "shell-probe,agent-info" {
		t.Errorf("tiers = %v (canonical order)", o.ask.Tiers)
	}
	if got := o.ask.selfArgs(true); !strings.Contains(got, " --guest-tier 'shell-probe,agent-info'") {
		t.Errorf("staged args = %q", got)
	}
	if o := o.ask.opts(false, 1); strings.Join(o.Tiers, ",") != "shell-probe,agent-info" {
		t.Errorf("opts = %+v", o)
	}
	// --deploy with the binary tier allowed is fine.
	o.deploy, o.tiers = true, "guest-binary"
	if err := o.validate(nil); err != nil {
		t.Errorf("--deploy --guest-tier guest-binary: %v", err)
	}
	// The script the shell tier runs can be printed for the same ask.
	script := daemon.GuestProbeScript(censusAsk{Kernel: true, Pkgs: []string{"openssl"}}.opts(false, 0))
	if !strings.Contains(script, "#HAUNTTY-PROBE 1") || !strings.Contains(script, "dpkg-query") {
		t.Error("probe script for an ask")
	}
}

// The ask travels: reach=, the staged --self arguments, the request field,
// and an older daemon that could not honour it.
func TestHealthAskTravels(t *testing.T) {
	a := censusAsk{Health: true, Kernel: true}
	if r := reachWithAsk("host+guests", a); r != "host+guests+health+kernel" {
		t.Errorf("reach = %q", r)
	}
	if args := a.selfArgs(true); !strings.Contains(args, " --health") || strings.Contains(args, "--no-gpu") {
		t.Errorf("staged args = %q", args)
	}
	if o := a.opts(false, 1); !o.Health || o.NoGPUs {
		t.Errorf("opts = %+v", o)
	}
	if !reflect.DeepEqual(a.facets(), []string{"--health", "--kernel"}) {
		t.Errorf("facets = %v", a.facets())
	}
	if msg := unhonouredAsk(a, false, false, "hauntty v0.11.1 (x, y)", ""); !strings.Contains(msg, "--health") {
		t.Errorf("an older daemon's census must say --health was not collected: %q", msg)
	}
	// The thresholds are in the JSON a caller reads.
	if th := censustest.HealthFixture().HealthThresholds; th == nil || th.PSICPU != 25 || th.GPUThrottleMask != "0xec" {
		t.Errorf("thresholds = %+v", th)
	}
}
