package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/pflag"
)

// Guest scope and guest fan-out, client side (ADR-0006).
//
// --vm-match <glob>[,<glob>…] narrows "the guests of this hypervisor" on
// every verb that fans out over them; --guest-parallel N|auto bounds how
// many are in flight per hypervisor.
//
// THE RULE THAT MATTERS: a filter must never widen silently. A daemon
// ignores request fields it does not know, so a filter sent to one that does
// not know vm_match would come back as "everything". The filter is therefore ENFORCED where
// this build's code runs:
//
//   - sweeps (exec / kernel / wait --guests) and guest ls: the client narrows
//     the daemon's guest list itself, always, whatever the daemon did;
//   - guest deploy: the client resolves the set from guest-list and sends one
//     request per guest — never all_vms beside a field an old daemon drops;
//   - the census: in the staged / --self run (this build, in-process); when it
//     would have to go through an older daemon's own inventory op it is
//     REFUSED (scopedCensusRefusal), and the census's vm_match echo is checked
//     on the way back (checkScopeEcho).
//
// The fields sent to a daemon (vm_match, guest_parallel) are only an
// optimisation for daemons that know them.

// scopedCensusMin is the first daemon release whose inventory op knows
// vm_match, guest_parallel, nest_deploy and the facets. A daemon below it
// drops those fields without a word, so nothing it sends can say whether it
// applied them: the version decides. Why the number is a development
// build's: stagedMinDaemon.
const scopedCensusMin = "v0.11.2"

// guestScopeFlags are --vm-match and --guest-parallel, the flags of every
// verb that fans out over guests. Each such verb's options hold a value of
// it, bound by bind.
type guestScopeFlags struct {
	vmMatch  string // --vm-match
	parallel string // --guest-parallel
}

// bind registers --vm-match and --guest-parallel on fs, bound to f.
func (f *guestScopeFlags) bind(fs *pflag.FlagSet) {
	fs.StringVar(&f.vmMatch, "vm-match", "", "Only the guests whose libvirt domain name matches one of these comma-separated globs (web-*,db-0?) — or names folded as an answer prints them (vm-{008,024}); enforced client-side, so an older daemon can never widen it. For machine paths (hv1/vm-008) use --on")
	f.bindParallel(fs)
}

// bindParallel registers --guest-parallel alone on fs, bound to f: the
// front door's verbs name their guests in the targets, so they take no
// --vm-match.
func (f *guestScopeFlags) bindParallel(fs *pflag.FlagSet) {
	fs.StringVar(&f.parallel, "guest-parallel", "", fmt.Sprintf("Guests in flight per hypervisor: auto (its CPU count clamped to %d–%d; the default) or %d–%d; env HAUNTTY_GUEST_PARALLEL. A pressure guard halves it while the hypervisor's PSI is high",
		daemon.GuestParallelAutoMin, daemon.GuestParallelAutoMax, daemon.GuestParallelMin, daemon.GuestParallelMax))
}

// guestScope is one call's guest scope.
type guestScope struct {
	Globs    []string // canonical --vm-match globs; nil = every guest
	Parallel int      // explicit --guest-parallel; 0 = auto
}

func (s guestScope) filtered() bool { return len(s.Globs) > 0 }

func (s guestScope) globList() string { return strings.Join(s.Globs, ",") }

// parallelArg is the --guest-parallel value to hand another hauntty.
func (s guestScope) parallelArg() string {
	if s.Parallel == 0 {
		return "auto"
	}
	return fmt.Sprint(s.Parallel)
}

// scope reads --vm-match and --guest-parallel (flag, else
// $HAUNTTY_GUEST_PARALLEL, else auto). A bad glob or an N outside 1–128 is a
// usage error — refused, never clamped.
func (f guestScopeFlags) scope() (guestScope, error) {
	var s guestScope
	var err error
	globs, err := expandVMMatch(f.vmMatch)
	if err != nil {
		return s, err
	}
	if s.Globs, err = daemon.CleanVMMatch(globs); err != nil {
		return s, &codedError{Code: "usage", Msg: err.Error()}
	}
	raw, from := f.parallel, "--guest-parallel"
	if strings.TrimSpace(raw) == "" {
		raw, from = os.Getenv("HAUNTTY_GUEST_PARALLEL"), "HAUNTTY_GUEST_PARALLEL"
	}
	if s.Parallel, err = daemon.ParseGuestParallel(raw); err != nil {
		return s, &codedError{Code: "usage", Msg: strings.Replace(err.Error(), "--guest-parallel", from, 1)}
	}
	return s, nil
}

// expandVMMatch splits a --vm-match value into globs, and writes out the
// folded form an answer prints: vm-{008,024} is vm-008,vm-024, as
// in the contract — a token ending in "}" is its prefix followed by each
// comma-separated member. A comma inside braces does not separate globs.
// The expansion happens here, in the client: what goes to a daemon is plain
// globs, as before.
//
// A value that holds a machine PATH (hv1/vm-008) is refused: --vm-match
// matches domain names on every hypervisor, and a path belongs to --on.
func expandVMMatch(v string) ([]string, error) {
	var toks []string
	depth, start := 0, 0
	for i, r := range v {
		switch {
		case r == '{':
			depth++
		case r == '}' && depth > 0:
			depth--
		case (r == ',' || r == ' ') && depth == 0:
			toks = append(toks, v[start:i])
			start = i + 1
		}
	}
	toks = append(toks, v[start:])
	var out []string
	for _, t := range toks {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if strings.Contains(t, "+") {
			// A glob is echoed into reach=, where "+" separates what shaped
			// a census: vm+kernel would read back as a filter and a facet.
			return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--vm-match %q: a glob holds no \"+\" (it separates the parts of a census's reach=)", t)}
		}
		if strings.Contains(t, "/") {
			paths := strings.Fields(strings.Join(toks, " "))
			names := make([]string, len(paths))
			for i, p := range paths {
				names[i] = p[strings.LastIndexByte(p, '/')+1:]
			}
			return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--vm-match %q: a glob matches domain names on every hypervisor, and %q is a machine path — to act on exactly the machines an answer names, exec / kernel / wait take them as --on %s; by name on every hypervisor it is --vm-match %s",
				v, t, shellQuote(strings.Join(paths, " ")), shellQuote(strings.Join(names, ",")))}
		}
		open := strings.IndexByte(t, '{')
		if open < 0 || !strings.HasSuffix(t, "}") {
			out = append(out, t)
			continue
		}
		for _, m := range strings.Split(t[open+1:len(t)-1], ",") {
			if m = strings.TrimSpace(m); m == "" {
				// vm-{} or vm-{001,}: a list with a hole is not a filter
				// with one name less — it is a list that was not filled in.
				return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--vm-match %q: %q names no domain (an empty member inside {…}) — a filter that names nothing is refused, never read as \"every guest\"; write the names, e.g. --vm-match 'vm-{008,024}'", v, t)}
			}
			for _, one := range census.ExpandRange(m) { // vm-{004-009}: a range, as the class table writes it
				out = append(out, t[:open]+one)
			}
		}
	}
	if len(out) == 0 && strings.TrimSpace(v) != "" {
		return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--vm-match %q names no domain: a filter that names nothing is refused, never read as \"every guest\" — write the names, e.g. --vm-match 'vm-{008,024}'", v)}
	}
	return out, nil
}

// scopeOrNone is scope for code that runs after the verb validated its
// flags.
func (f guestScopeFlags) scopeOrNone() guestScope {
	s, err := f.scope()
	if err != nil {
		// Fail closed: a scope that could not be read matches no guest. The
		// verbs refuse it before this is reached; nothing here may widen it
		// to "every guest".
		return guestScope{Globs: []string{noGuestGlob}}
	}
	return s
}

// noGuestGlob matches no domain name: libvirt names hold no NUL.
const noGuestGlob = "\x00no-guest"

// needsGuests refuses --vm-match / --guest-parallel on a call that reaches
// no guests: a scope that silently did nothing would read as applied.
func (f guestScopeFlags) needsGuests(reachesGuests bool, how string) error {
	if reachesGuests {
		return nil
	}
	switch {
	case strings.TrimSpace(f.vmMatch) != "":
		return &codedError{Code: "usage", Msg: "--vm-match scopes the guests of a hypervisor: " + how}
	case strings.TrimSpace(f.parallel) != "":
		return &codedError{Code: "usage", Msg: "--guest-parallel bounds a fan-out over guests: " + how}
	}
	return nil
}

// daemonHasScopedCensus says whether a daemon of version ver understands the
// scoped-census request fields: this client's own build, or a release at or above
// scopedCensusMin. An unknown or unparseable version does not.
func daemonHasScopedCensus(ver string) bool {
	if ver == "" {
		return false
	}
	if ver == VersionString() || sameCommit(ver, VersionString()) {
		return true
	}
	v, ok := parseVersion(shortVersion(ver))
	if !ok {
		return false
	}
	min, _ := parseVersion(scopedCensusMin)
	for i := 0; i < 3; i++ {
		if v[i] != min[i] {
			return v[i] > min[i]
		}
	}
	return true
}

// scopedCensusRefusal is the error for a filtered census that could only be
// taken by a daemon that would ignore the filter.
func scopedCensusRefusal(globs []string, daemonVer, why string) error {
	return &codedError{Code: "vm_match_unenforceable",
		Msg: fmt.Sprintf("--vm-match %s refused: this census would be taken by the daemon's own inventory op, and daemon %s predates --vm-match — it would ignore the filter and census every guest (%s)",
			strings.Join(globs, ","), daemonVerLabel(daemonVer), firstNonEmpty(why, "no staged census was taken")),
		Hint: "let this client's build run staged (name your own session with -s/--each, drop --no-staged), or upgrade the daemon (hauntty upgrade — ends its sessions)"}
}

// checkScopeEcho verifies a census was filtered by code that knows the
// filter: it must echo exactly the globs asked for. Anything else means the
// taker did not apply them.
func checkScopeEcho(inv *protocol.InventoryInfo, globs []string) error {
	if len(globs) == 0 {
		return nil
	}
	if strings.Join(inv.VMMatch, ",") == strings.Join(globs, ",") {
		return nil
	}
	return &codedError{Code: "vm_match_not_applied",
		Msg: fmt.Sprintf("--vm-match %s: the census of %s came back without the filter's echo (got %q) — it was taken by code that does not know --vm-match, so it is not scoped and is discarded",
			strings.Join(globs, ","), firstNonEmpty(inv.Hostname, "the host"), strings.Join(inv.VMMatch, ","))}
}

// filterGuests narrows a guest list to the scope — the client-side
// enforcement every guest verb goes through. It returns the guests in scope
// and how many domains the globs left out, counting what a daemon that knows
// vm_match already left out (its echo proves it did).
func filterGuests(resp *protocol.Response, globs []string) ([]protocol.GuestInfo, int) {
	if len(globs) == 0 {
		return resp.Guests, 0
	}
	left := 0
	if strings.Join(resp.VMMatch, ",") == strings.Join(globs, ",") {
		left = resp.VMsFiltered
	}
	kept := make([]protocol.GuestInfo, 0, len(resp.Guests))
	for _, g := range resp.Guests {
		if daemon.VMMatches(globs, g.Name) {
			kept = append(kept, g)
		}
	}
	return kept, left + len(resp.Guests) - len(kept)
}

// vmNoMatchError is "zero matches": the globs, and how many domains exist
// where they were looked for.
func vmNoMatchError(globs []string, where []string) error {
	return &codedError{Code: "vm_match_no_match",
		Msg:  fmt.Sprintf("--vm-match %s matches no domain (%s)", strings.Join(globs, ","), strings.Join(where, "; ")),
		Hint: "hauntty guest ls -s <session> lists the domain names"}
}

// domainCount words one hypervisor's domain count for vmNoMatchError.
func domainCount(host string, n int, note string) string {
	if note != "" {
		return host + ": " + note
	}
	return fmt.Sprintf("%s: %d domain(s) exist", host, n)
}

// ------------------------------------------------- client-side fan-out bound

// fetchHealth asks the daemon behind sock for its host's health: the CPU
// count `auto` needs and the PSI the pressure guard samples. Swappable in
// tests.
var fetchHealth = func(sock, sid string) (*protocol.HealthInfo, error) {
	conn, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpHealth, SID: sid})
	if err != nil {
		return nil, err
	}
	if resp.Op == protocol.OpError || resp.Health == nil {
		return nil, fmt.Errorf("health: %s", firstNonEmpty(resp.Error, "empty response"))
	}
	return resp.Health, nil
}

// healthPressure turns a health answer into the guard's reading.
func healthPressure(h *protocol.HealthInfo) daemon.Pressure {
	cpu, okC := h.Pressure["cpu"]
	mem, okM := h.Pressure["memory"]
	if !okC || !okM {
		return daemon.Pressure{}
	}
	return daemon.Pressure{CPU: cpu.SomeAvg10, Mem: mem.SomeAvg10, Present: true}
}

// newSweepLimiter bounds a CLIENT-side fan-out over the guests of the
// hypervisor behind sock (a sweep's guest-execs, guest deploy's per-guest
// requests — each its own daemon request, so there is no libvirt connection
// to share). One health round trip gives both the CPU count that `auto`
// means and the first pressure reading; the guard then samples the health op
// about once a second. A daemon that cannot answer health leaves `auto` at
// its fallback and the guard off — and the result says so.
func newSweepLimiter(sock, sid string, scope guestScope) *daemon.GuestLimiter {
	first, firstErr := fetchHealth(sock, sid)
	n := scope.Parallel
	if n == 0 {
		ncpu := 0
		if first != nil {
			ncpu = first.NumCPU
		}
		n = daemon.AutoGuestParallel(ncpu)
	}
	lim := daemon.NewGuestLimiter(n)
	used := false
	lim.Watch(func() (daemon.Pressure, error) {
		if !used {
			// The reading that came with the CPU count is the first sample.
			used = true
			if firstErr != nil {
				return daemon.Pressure{}, firstErr
			}
			return healthPressure(first), nil
		}
		h, err := fetchHealth(sock, sid)
		if err != nil {
			return daemon.Pressure{}, err
		}
		return healthPressure(h), nil
	}, daemon.PressureInterval)
	return lim
}

// rollupFanout is the summary-level census.FanoutInfo of several hypervisors:
// the filter, the domains it left out in all, and the worst-case fan-out.
func rollupFanout(coverage []census.Coverage, globs []string) census.FanoutInfo {
	out := census.FanoutInfo{VMMatch: globs}
	var worst *protocol.GuestFanout
	for _, c := range coverage {
		out.VMsFiltered += c.VMsFiltered
		worst = protocol.MergeFanout(worst, c.Fanout())
	}
	if worst != nil {
		out.SetFanout(*worst)
	}
	return out
}

// fanoutNote is the text form of a fan-out's numbers ("" when none ran).
func fanoutNote(f *protocol.GuestFanout) string {
	if f == nil || f.Parallel == 0 {
		return ""
	}
	s := fmt.Sprintf("guest_parallel=%d", f.Parallel)
	if f.ParallelMin < f.Parallel || f.ThrottledS > 0 {
		s += fmt.Sprintf(" guest_parallel_min=%d throttled=%gs", f.ParallelMin, f.ThrottledS)
	}
	if f.Guard != "" {
		s += " pressure_guard=" + f.Guard
	}
	return s
}
