package cli

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// One call for a fleet of guests you cannot log into (ADR-0006).

// scopeDaemon is a hypervisor daemon for the guest-scope tests. With
// knowsScope false it behaves like a daemon below scopedCensusMin: it
// ignores vm_match / guest_parallel entirely and answers for every guest — the case
// the client-side enforcement exists for. Every request is recorded.
type scopeDaemon struct {
	mu         sync.Mutex
	ver        string
	knowsScope bool
	guests     []protocol.GuestInfo
	ncpu       int
	noHealth   bool
	execDelay  time.Duration
	reqs       []protocol.Request
	inFlight   int
	peak       int
}

func agentOK() *protocol.GuestAgent {
	return &protocol.GuestAgent{Present: true, Exec: true, FileIO: true}
}

// fleetGuests is a hypervisor with qa-* guests among others, one stopped and
// one whose agent cannot take a binary.
func fleetGuests() []protocol.GuestInfo {
	return []protocol.GuestInfo{
		{Name: "db01", State: "running", Agent: agentOK()},
		{Name: "qa-001", State: "running", Agent: agentOK(), MemMiB: 4096, CurMiB: 2048},
		{Name: "qa-002", State: "running", Agent: agentOK()},
		{Name: "qa-003", State: "shut off"},
		{Name: "qa-004", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: false, FileIO: false}},
		{Name: "web01", State: "running", Agent: agentOK()},
	}
}

func (d *scopeDaemon) serve(t *testing.T) string {
	t.Helper()
	dir := testenv.ShortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go d.handle(c)
		}
	}()
	return sock
}

func (d *scopeDaemon) handle(c net.Conn) {
	defer c.Close()
	enc, dec := protocol.NewEncoder(c), protocol.NewDecoder(c)
	for {
		var req protocol.Request
		if dec.Decode(&req) != nil {
			return
		}
		d.mu.Lock()
		d.reqs = append(d.reqs, req)
		d.mu.Unlock()
		switch req.Op {
		case protocol.OpList:
			enc.Encode(&protocol.Response{Op: protocol.OpSessions, DaemonVersion: d.ver,
				Sessions: []protocol.SessionInfo{{SID: "aaaa1111", Name: "x-node03", Host: "node03", Primary: true, Alive: true}}})
		case protocol.OpHealth:
			if d.noHealth {
				enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
				continue
			}
			enc.Encode(&protocol.Response{Op: protocol.OpHealth, Health: &protocol.HealthInfo{NumCPU: d.ncpu,
				Pressure: map[string]protocol.PSI{"cpu": {SomeAvg10: 1}, "memory": {SomeAvg10: 0}}}})
		case protocol.OpGuestList:
			resp := &protocol.Response{Op: protocol.OpGuestList, Guests: d.guests}
			if d.knowsScope && len(req.VMMatch) > 0 {
				resp.Guests = nil
				for _, g := range d.guests {
					if daemon.VMMatches(req.VMMatch, g.Name) {
						resp.Guests = append(resp.Guests, g)
					}
				}
				resp.VMMatch, resp.VMsFiltered = req.VMMatch, len(d.guests)-len(resp.Guests)
			}
			enc.Encode(resp)
		case protocol.OpGuestExec:
			d.mu.Lock()
			d.inFlight++
			if d.inFlight > d.peak {
				d.peak = d.inFlight
			}
			d.mu.Unlock()
			time.Sleep(d.execDelay)
			d.mu.Lock()
			d.inFlight--
			d.mu.Unlock()
			enc.Encode(&protocol.Response{Op: protocol.OpGuestExec, Guest: &protocol.GuestResult{VM: req.VM, Transport: "guest-agent", Stdout: []string{"ok " + req.VM}}})
		case protocol.OpGuestDeploy:
			var res []protocol.GuestResult
			switch {
			case req.VM != "":
				res = []protocol.GuestResult{{VM: req.VM, Transport: "guest-agent", Deployed: true}}
			case req.AllVMs:
				// An old daemon: every running guest, whatever else was sent.
				for _, g := range d.guests {
					if g.State == "running" {
						res = append(res, protocol.GuestResult{VM: g.Name, Transport: "guest-agent", Deployed: true})
					}
				}
			}
			enc.Encode(&protocol.Response{Op: protocol.OpGuestDeploy, GuestResults: res})
		case protocol.OpInventory:
			inv := &protocol.InventoryInfo{Hostname: "node03", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "vms", Status: "ok"}}}
			if d.knowsScope {
				inv.OS = &protocol.OSInfo{ID: "ubuntu", Init: "systemd", Pkg: "dpkg"}
				inv.VMMatch = req.VMMatch
				for _, g := range d.guests {
					if daemon.VMMatches(req.VMMatch, g.Name) {
						inv.VMs = append(inv.VMs, protocol.VMInfo{Name: g.Name, State: "shut off"})
					} else {
						inv.VMsFiltered++
					}
				}
			} else {
				for _, g := range d.guests {
					inv.VMs = append(inv.VMs, protocol.VMInfo{Name: g.Name, State: "shut off"})
				}
			}
			enc.Encode(&protocol.Response{Op: protocol.OpInventory, Inventory: inv})
		default:
			enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
		}
	}
}

// sent returns the recorded requests of one op.
func (d *scopeDaemon) sent(op string) []protocol.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []protocol.Request
	for _, r := range d.reqs {
		if r.Op == op {
			out = append(out, r)
		}
	}
	return out
}

func (d *scopeDaemon) vmsOf(op string) []string {
	var vms []string
	for _, r := range d.sent(op) {
		vms = append(vms, r.VM)
	}
	sort.Strings(vms)
	return vms
}

// withScope is --vm-match / --guest-parallel as a test gives them, with
// $HAUNTTY_GUEST_PARALLEL unset for the test.
func withScope(t *testing.T, match, parallel string) guestScopeFlags {
	t.Helper()
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "")
	return guestScopeFlags{vmMatch: match, parallel: parallel}
}

// unscoped is the scope of a call that gives neither flag.
func unscoped() guestScope { return guestScopeFlags{}.scopeOrNone() }

func scopeTarget(sock, ver string) eachTarget {
	return eachTarget{Ref: "x-node03", Sock: sock, DaemonVer: ver, Info: protocol.SessionInfo{SID: "aaaa1111", Name: "x-node03", Host: "node03"}}
}

const oldDaemonVer = "hauntty v0.11.1 (e67e7b1, 2026-12-01T08:21:47Z)"

// ---------------------------------------------------------- the guest scope

func TestCurrentGuestScope(t *testing.T) {
	var sf guestScopeFlags
	sf = withScope(t, " web-0?,qa-* ", "12")
	s, err := sf.scope()
	if err != nil || !reflect.DeepEqual(s.Globs, []string{"qa-*", "web-0?"}) || s.Parallel != 12 || s.parallelArg() != "12" {
		t.Fatalf("scope = %+v, %v", s, err)
	}
	// The env is the default; the flag wins.
	sf = withScope(t, "", "")
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "24")
	if s, err := sf.scope(); err != nil || s.Parallel != 24 || s.filtered() {
		t.Errorf("env default: %+v, %v", s, err)
	}
	sf.parallel = "auto"
	if s, _ := sf.scope(); s.Parallel != 0 || s.parallelArg() != "auto" {
		t.Errorf("the flag wins over the env: %+v", s)
	}
	// Refused, with the right name in the message.
	sf.parallel = "200"
	if _, err := sf.scope(); err == nil || !strings.Contains(err.Error(), "--guest-parallel 200") {
		t.Errorf("out-of-range flag: %v", err)
	}
	sf.parallel = ""
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "0")
	if _, err := sf.scope(); err == nil || !strings.Contains(err.Error(), "HAUNTTY_GUEST_PARALLEL") {
		t.Errorf("out-of-range env: %v", err)
	}
	t.Setenv("HAUNTTY_GUEST_PARALLEL", "")
	sf.vmMatch = "qa-["
	var ce *codedError
	if _, err := sf.scope(); !errors.As(err, &ce) || ce.Code != "usage" {
		t.Errorf("a bad glob is a usage error: %v", err)
	}
}

func TestDaemonHasScopedCensus(t *testing.T) {
	savedV, savedC, savedD := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = savedV, savedC, savedD })
	Version, Commit, BuildDate = "v0.11.4", "abc1234", "2026-12-01T12:00:00Z"
	for ver, want := range map[string]bool{
		"":                       false, // unknown: never assumed
		"hauntty dev":            false,
		oldDaemonVer:             false,
		"hauntty v0.10.0 (a, b)": false,
		"hauntty v0.11.1-7-gdeadbee (deadbee, x)":         false,
		"hauntty v0.11.2 (zzz9999, 2026-12-02T00:00:00Z)": true,
		"hauntty v0.12.0 (a, b)":                          true,
		VersionString():                                   true,
	} {
		if got := daemonHasScopedCensus(ver); got != want {
			t.Errorf("daemonHasScopedCensus(%q) = %v, want %v", ver, got, want)
		}
	}
	// A dev client and a dev daemon are the same code.
	Version = "dev"
	if !daemonHasScopedCensus("hauntty dev") {
		t.Error("a dev daemon is this dev client's build")
	}
}

// filterGuests is the enforcement: whatever list comes back, only the guests
// in scope leave it — and the count of what was left out is right whether
// the daemon narrowed the list (echo) or ignored the filter (no echo).
func TestFilterGuestsEnforcesWhateverTheDaemonDid(t *testing.T) {
	globs := []string{"qa-*"}
	// An old daemon: the full list, no echo.
	kept, left := filterGuests(&protocol.Response{Guests: fleetGuests()}, globs)
	if len(kept) != 4 || left != 2 {
		t.Errorf("old daemon: kept %d, left %d", len(kept), left)
	}
	for _, g := range kept {
		if !strings.HasPrefix(g.Name, "qa-") {
			t.Fatalf("a guest outside the filter got through: %s", g.Name)
		}
	}
	// A daemon that knows vm_match: already narrowed, and it says how many
	// it left out.
	kept, left = filterGuests(&protocol.Response{Guests: kept, VMMatch: globs, VMsFiltered: 2}, globs)
	if len(kept) != 4 || left != 2 {
		t.Errorf("new daemon: kept %d, left %d", len(kept), left)
	}
	// A daemon that echoes a DIFFERENT filter is not believed about counts,
	// and its list is narrowed all the same.
	kept, left = filterGuests(&protocol.Response{Guests: fleetGuests(), VMMatch: []string{"*"}, VMsFiltered: 99}, globs)
	if len(kept) != 4 || left != 2 {
		t.Errorf("mismatched echo: kept %d, left %d", len(kept), left)
	}
	// No filter: untouched.
	if kept, left := filterGuests(&protocol.Response{Guests: fleetGuests()}, nil); len(kept) != 6 || left != 0 {
		t.Errorf("no filter: kept %d, left %d", len(kept), left)
	}
}

// THE safety rule, end to end for a sweep: against a daemon that ignores
// vm_match, only the guests in scope receive a guest-exec.
func TestSweepNeverWidensThroughAnOldDaemon(t *testing.T) {
	var sf guestScopeFlags
	for _, knows := range []bool{false, true} {
		d := &scopeDaemon{ver: oldDaemonVer, knowsScope: knows, guests: fleetGuests(), ncpu: 8}
		sock := d.serve(t)
		sf = withScope(t, "qa-*", "")
		res, skipped, cov, _ := guestSweep([]eachTarget{scopeTarget(sock, "hauntty v0.11.0 (a, b)")}, eachJob{Cmd: "systemctl restart x", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10}, sf.scopeOrNone())

		if got := d.vmsOf(protocol.OpGuestExec); !reflect.DeepEqual(got, []string{"qa-001", "qa-002"}) {
			t.Fatalf("knowsScope=%v: guest-exec reached %v, want only the matching, running, exec-capable guests", knows, got)
		}
		if len(res) != 2 || res[0].Target != "node03/qa-001" || !res[0].ok() {
			t.Errorf("results = %+v", res)
		}
		if len(skipped) != 1 || skipped[0].Target != "node03/qa-004" {
			t.Errorf("a matching running guest that cannot run it is a skip: %+v", skipped)
		}
		c := cov[0]
		if c.Domains != 4 || c.Running != 3 || c.Ran != 2 || c.Skipped != 1 || c.VMsFiltered != 2 {
			t.Errorf("knowsScope=%v: coverage = %+v (domains/running count the MATCHING ones; vms_filtered the rest)", knows, c)
		}
		// The list request carries the filter (an optimisation for daemons
		// that know it) — the enforcement never depended on it.
		if l := d.sent(protocol.OpGuestList); len(l) != 1 || !reflect.DeepEqual(l[0].VMMatch, []string{"qa-*"}) {
			t.Errorf("guest-list request = %+v", l)
		}
	}
}

// Zero matches is an error naming the globs and how many domains exist —
// and nothing runs anywhere.
func TestSweepZeroMatchesIsAnError(t *testing.T) {
	var sf guestScopeFlags
	d := &scopeDaemon{ver: oldDaemonVer, guests: fleetGuests(), ncpu: 8}
	sock := d.serve(t)
	sf = withScope(t, "zz-*,yy-?", "")
	targets := []eachTarget{scopeTarget(sock, oldDaemonVer)}

	plan, err := preflightSweep(targets, sf)
	var ce *codedError
	if plan != nil || !errors.As(err, &ce) || ce.Code != "vm_match_no_match" {
		t.Fatalf("preflight = %v, %v", plan, err)
	}
	for _, want := range []string{"yy-?,zz-*", "node03: 6 domain(s) exist"} {
		if !strings.Contains(ce.Msg, want) {
			t.Errorf("error %q does not name %q", ce.Msg, want)
		}
	}
	// guestSweep (no preflight) reports it as a failed row, still running nothing.
	res, _, _, _ := guestSweep(targets, eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{}, sf.scopeOrNone())
	if len(res) != 1 || res[0].ErrorCode != "vm_match_no_match" || res[0].ok() {
		t.Errorf("results = %+v", res)
	}
	if n := len(d.sent(protocol.OpGuestExec)); n != 0 {
		t.Errorf("%d guest-exec(s) ran with zero matches", n)
	}
	// Without a filter there is nothing to resolve first.
	sf = withScope(t, "", "")
	if plan, err := preflightSweep(targets, sf); plan != nil || err != nil {
		t.Errorf("unfiltered preflight = %v, %v", plan, err)
	}
}

// One hypervisor with matches, one without: not an error — the one without
// says so on its coverage row.
func TestSweepPartialMatchAcrossHypervisors(t *testing.T) {
	var sf guestScopeFlags
	a := &scopeDaemon{ver: oldDaemonVer, guests: fleetGuests(), ncpu: 4}
	b := &scopeDaemon{ver: oldDaemonVer, guests: []protocol.GuestInfo{{Name: "db02", State: "running", Agent: agentOK()}}, ncpu: 4}
	sf = withScope(t, "qa-*", "")
	ta := scopeTarget(a.serve(t), oldDaemonVer)
	tb := eachTarget{Ref: "x-node02", Sock: b.serve(t), DaemonVer: oldDaemonVer, Info: protocol.SessionInfo{SID: "bbbb1111", Name: "x-node02", Host: "node02"}}
	plan, err := preflightSweep([]eachTarget{ta, tb}, sf)
	if err != nil || plan == nil {
		t.Fatalf("preflight = %v, %v", plan, err)
	}
	_, _, cov, _ := plan.run(eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{})
	if len(cov) != 2 || cov[0].Hypervisor != "node02" || !strings.Contains(cov[0].Note, "no domain matches qa-* (1 domain(s) exist)") || cov[0].VMsFiltered != 1 {
		t.Errorf("coverage = %+v", cov)
	}
	if len(b.sent(protocol.OpGuestExec)) != 0 {
		t.Error("the hypervisor with no match ran something")
	}
	// qa-004 matches, runs, and cannot take the command: coverage says no.
	if allRunningCovered(cov) {
		t.Error("a matching running guest was skipped: all_running_guests must be false")
	}
}

// The echo is the second lock: a census that does not name the filter was
// not filtered, whatever version its taker claimed.
func TestCensusWithoutTheEchoIsDiscarded(t *testing.T) {
	o := withCensusFlags(t)
	asReleaseClient(t)
	o.scope = withScope(t, "qa-*", "")
	// Claims this build's version, behaves like an old daemon.
	d := &scopeDaemon{ver: VersionString(), knowsScope: false, guests: fleetGuests()}
	sock := d.serve(t)
	if err := o.validate(nil); err != nil {
		t.Fatal(err)
	}
	_, err := censusVia(t, o, sock)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "vm_match_not_applied" {
		t.Fatalf("err = %v, want vm_match_not_applied", err)
	}
	if checkScopeEcho(&protocol.InventoryInfo{VMMatch: []string{"qa-*"}}, []string{"qa-*"}) != nil ||
		checkScopeEcho(&protocol.InventoryInfo{}, nil) != nil ||
		checkScopeEcho(&protocol.InventoryInfo{VMMatch: []string{"*"}}, []string{"qa-*"}) == nil {
		t.Error("checkScopeEcho: exact echo only")
	}
}

// ---------------------------------------------------- the client-side bound

func stubHealth(t *testing.T, fn func(sock, sid string) (*protocol.HealthInfo, error)) {
	t.Helper()
	saved := fetchHealth
	t.Cleanup(func() { fetchHealth = saved })
	fetchHealth = fn
}

// auto asks the hypervisor for its CPU count once; N is used as given; a
// hypervisor that cannot say falls back to 16 with the guard off — reported.
func TestSweepLimiterAutoAsksTheHypervisor(t *testing.T) {
	calls := 0
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) {
		calls++
		return &protocol.HealthInfo{NumCPU: 32, Pressure: map[string]protocol.PSI{"cpu": {SomeAvg10: 2}, "memory": {}}}, nil
	})
	lim := newSweepLimiter("s", "sid", guestScope{})
	lim.Stop()
	if st := lim.Stats(); st.Parallel != 32 || st.ParallelMin != 32 || st.Guard != "" {
		t.Errorf("auto on a 32-CPU hypervisor: %+v", st)
	}
	if calls != 1 {
		t.Errorf("health was asked %d times at start, want once (CPU count and first reading together)", calls)
	}

	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) {
		return &protocol.HealthInfo{NumCPU: 96, Pressure: map[string]protocol.PSI{"cpu": {}, "memory": {}}}, nil
	})
	lim = newSweepLimiter("s", "sid", guestScope{})
	lim.Stop()
	if st := lim.Stats(); st.Parallel != 64 {
		t.Errorf("auto clamps at 64: %+v", st)
	}
	lim = newSweepLimiter("s", "sid", guestScope{Parallel: 100})
	lim.Stop()
	if st := lim.Stats(); st.Parallel != 100 {
		t.Errorf("an explicit N is used as given: %+v", st)
	}

	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return nil, errors.New("unknown op") })
	lim = newSweepLimiter("s", "sid", guestScope{})
	lim.Stop()
	if st := lim.Stats(); st.Parallel != daemon.GuestParallelFallback || !strings.HasPrefix(st.Guard, "off: ") {
		t.Errorf("a hypervisor that cannot say: %+v", st)
	}

	// PSI absent on the hypervisor: the count is known, the guard is off.
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) { return &protocol.HealthInfo{NumCPU: 8}, nil })
	lim = newSweepLimiter("s", "sid", guestScope{})
	lim.Stop()
	if st := lim.Stats(); st.Parallel != 8 || !strings.Contains(st.Guard, "PSI") {
		t.Errorf("no PSI: %+v", st)
	}
}

// A hypervisor already under pressure starts the sweep throttled, and the
// result says so on its coverage row and in the summary.
func TestSweepThrottlesUnderPressureAndReportsIt(t *testing.T) {
	var sf guestScopeFlags
	stubHealth(t, func(string, string) (*protocol.HealthInfo, error) {
		return &protocol.HealthInfo{NumCPU: 8, Pressure: map[string]protocol.PSI{"cpu": {SomeAvg10: 60}, "memory": {}}}, nil
	})
	var guests []protocol.GuestInfo
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		guests = append(guests, protocol.GuestInfo{Name: "qa-" + n, State: "running", Agent: agentOK()})
	}
	d := &scopeDaemon{ver: oldDaemonVer, guests: guests, execDelay: 15 * time.Millisecond}
	sf = withScope(t, "", "8")
	res, _, cov, _ := guestSweep([]eachTarget{scopeTarget(d.serve(t), oldDaemonVer)}, eachJob{Cmd: "true", Idempotent: true, ExecTimeout: testExecTimeout}, inlinePolicy{}, sf.scopeOrNone())
	if len(res) != 12 {
		t.Fatalf("results = %d", len(res))
	}
	d.mu.Lock()
	peak := d.peak
	d.mu.Unlock()
	if peak > 4 {
		t.Errorf("peak in flight = %d: the first reading (cpu 60) must halve 8 before any guest starts", peak)
	}
	c := cov[0]
	if c.GuestParallel != 8 || c.ParallelMin > 4 || c.ParallelMin < 2 {
		t.Errorf("coverage fan-out = %+v", c.FanoutInfo)
	}
	roll := rollupFanout(cov, nil)
	if roll.GuestParallel != 8 || roll.ParallelMin != c.ParallelMin {
		t.Errorf("rollup = %+v", roll)
	}
	b, _ := json.Marshal(eachSummary{Coverage: cov, FanoutInfo: roll})
	for _, key := range []string{`"guest_parallel":8`, `"guest_parallel_min":`, `"throttled":`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("summary JSON lacks %s: %s", key, b)
		}
	}
}

// A fan-out that was never throttled still says so: "throttled": 0 beside
// guest_parallel, never an absent key — and no fan-out, no key at all.
func TestThrottledIsStatedWheneverAFanoutRan(t *testing.T) {
	var info census.FanoutInfo
	info.SetFanout(protocol.GuestFanout{Parallel: 16, ParallelMin: 16})
	b, _ := json.Marshal(eachSummary{FanoutInfo: info})
	if !strings.Contains(string(b), `"guest_parallel":16,"guest_parallel_min":16,"throttled":0`) {
		t.Errorf("summary = %s", b)
	}
	if b, _ := json.Marshal(eachSummary{}); strings.Contains(string(b), "throttled") || strings.Contains(string(b), "guest_parallel") {
		t.Errorf("no fan-out must add no fan-out keys: %s", b)
	}
	zero := 0.0
	inv, _ := json.Marshal(&protocol.InventoryInfo{Hostname: "h", GuestParallel: 8, ParallelMin: 8, ThrottledS: &zero})
	if !strings.Contains(string(inv), `"guest_parallel":8,"guest_parallel_min":8,"throttled":0`) {
		t.Errorf("census = %s", inv)
	}
	if plain, _ := json.Marshal(&protocol.InventoryInfo{Hostname: "h"}); strings.Contains(string(plain), "throttled") {
		t.Errorf("a census with no guest fan-out: %s", plain)
	}
}

// The bound holds: never more guest-execs in flight than --guest-parallel.
func TestSweepParallelBound(t *testing.T) {
	var sf guestScopeFlags
	var guests []protocol.GuestInfo
	for i := 0; i < 30; i++ {
		guests = append(guests, protocol.GuestInfo{Name: "g" + string(rune('a'+i%26)) + string(rune('a'+i/26)), State: "running", Agent: agentOK()})
	}
	for _, tt := range []struct {
		parallel string
		ncpu     int
		max      int
	}{{"3", 64, 3}, {"", 6, 6}, {"1", 64, 1}} {
		d := &scopeDaemon{ver: oldDaemonVer, guests: guests, ncpu: tt.ncpu, execDelay: 4 * time.Millisecond}
		sf = withScope(t, "", tt.parallel)
		res, _, cov, _ := guestSweep([]eachTarget{scopeTarget(d.serve(t), oldDaemonVer)}, eachJob{Cmd: "true", Idempotent: true, ExecTimeout: testExecTimeout}, inlinePolicy{}, sf.scopeOrNone())
		d.mu.Lock()
		peak := d.peak
		d.mu.Unlock()
		if len(res) != 30 || peak > tt.max {
			t.Errorf("--guest-parallel %q on %d CPUs: %d results, peak %d (max %d)", tt.parallel, tt.ncpu, len(res), peak, tt.max)
		}
		if tt.max > 1 && peak < 2 {
			t.Errorf("--guest-parallel %q: peak %d — the fan-out did not run in parallel at all", tt.parallel, peak)
		}
		if cov[0].GuestParallel != tt.max {
			t.Errorf("--guest-parallel %q: reported %d, want %d", tt.parallel, cov[0].GuestParallel, tt.max)
		}
	}
}

// A --vm-match that is given but names no domain (an empty folded list) is
// an error, never "no filter" — which would be every guest.
func TestVMMatchEmptyFoldIsRefused(t *testing.T) {
	var sf guestScopeFlags
	for _, v := range []string{"vm-{}", "vm-{,}", "{ }", "vm-{001,}"} {
		sf = withScope(t, v, "")
		s, err := sf.scope()
		if err == nil {
			t.Errorf("--vm-match %q accepted: globs=%v filtered=%v", v, s.Globs, s.filtered())
		}
	}
	// A sweep that reaches the scope anyway (it is validated before) matches
	// no guest: it fails closed.
	d, targets := fanDaemon(t)
	sf = withScope(t, "vm-{}", "")
	res, _, _, _ := guestSweep(targets, eachJob{Cmd: "systemctl disable --now x", ExecTimeout: defaultExecTimeout}, inlinePolicy{Limit: 10}, sf.scopeOrNone())
	for _, r := range res {
		if r.RC != nil {
			t.Errorf("--vm-match vm-{} gave %s an exit code", r.Target)
		}
	}
	if ran := d.vmsOf(protocol.OpGuestExec); len(ran) > 0 {
		t.Errorf("--vm-match vm-{} ran in %v: %+v", ran, res)
	}
	if !strings.Contains(func() string { sf = withScope(t, "vm-{}", ""); _, err := sf.scope(); return err.Error() }(), "names no domain") {
		t.Error("the refusal does not say what is wrong")
	}
}
