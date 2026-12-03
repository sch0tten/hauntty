package cli

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/spf13/pflag"
)

// Acting on an answer (ADR-0010): a fan-out to exactly the
// machines named.
//
// `exec --each A,B --guests` runs on the hosts AND on every running guest.
// A fix meant for some guests therefore also ran on the hypervisors, where
// it could only fail or do harm. Four flags, on every verb that fans out (exec,
// kernel, wait --until), decide where a command runs BEFORE anything runs:
//
//	--on '<machines>'   census machine paths, as an answer prints them after
//	                    "on:" — folded names accepted. Those machines and no
//	                    other; a host only when its own path is listed.
//	--on-ask '<query>'  the machines a saved census answers the query with
//	                    (--from FILE, default: the newest census saved for
//	                    exactly these sessions; refused when older than
//	                    --max-age).
//	--guests-only       with --guests: leave the hosts out.
//	--dry-run           print where it would run, and stop.
//
// All of it is client-side: the guests of each hypervisor are listed first
// (the same guest-list every sweep makes), the selection is checked against
// that list, and the sweep that follows is the ordinary one over fewer
// guests. No daemon or wire field is involved.

// fanTargetFlags are the four target flags, and the census --on-ask reads,
// of a verb that fans out (exec, kernel, wait --until). Each such verb's
// options hold a value of it, bound by bind.
type fanTargetFlags struct {
	on         string        // --on
	onAsk      string        // --on-ask
	from       string        // --from: the census --on-ask answers from
	maxAge     time.Duration // --max-age
	guestsOnly bool          // --guests-only
	dryRun     bool          // --dry-run
}

// errDryRun: --dry-run printed where the fan-out would run, and nothing ran.
var errDryRun = errors.New("dry run")

// fanMaxAgeDefault is how old a saved census may be for --on-ask to act on.
const fanMaxAgeDefault = 15 * time.Minute

// bind registers the target flags on fs, bound to f; verb is the word the
// help text uses for what the fan-out does.
func (f *fanTargetFlags) bind(fs *pflag.FlagSet, verb string) {
	fs.StringVar(&f.on, "on", "", "With --each: "+verb+" on exactly these machines and no other — census paths as an answer prints them after \"on:\" (hv1/vm-{008,024} hv2/vm-031; folded names accepted, space-separated). A host only if its own path is listed. A path that is not a running guest or a host of these sessions is refused before anything runs")
	fs.StringVar(&f.onAsk, "on-ask", "", "With --each: "+verb+" on the machines a saved census answers this query with ('unit x.service state=active', 'count ctr>=3' — the inventory --ask grammar). The census: --from <file>, else the newest one saved for exactly these sessions; refused when it is older than --max-age")
	fs.StringVar(&f.from, "from", "", "With --on-ask: the saved census to answer from — a file, or \"last\" (default: the newest saved for these sessions; with no --each, the newest you saved, run through the sessions that took it)")
	fs.Var(newSecondsDuration(&f.maxAge, fanMaxAgeDefault), "max-age", "With --on-ask: refuse a saved census older than this (a duration, or bare seconds; 0 refuses every one)")
	fs.BoolVar(&f.guestsOnly, "guests-only", false, "With --each … --guests: leave the hosts out — the guests only")
	fs.BoolVar(&f.dryRun, "dry-run", false, "With --each: print the machines it would run on, and stop — nothing is run")
}

// fanSelection is how a fan-out's targets were chosen, as the result says it.
type fanSelection struct {
	Mode    string   `json:"mode"`               // "on" | "on-ask" | "guests-only" | "all"
	Targets int      `json:"targets"`            // machines the command runs on
	Query   string   `json:"query,omitempty"`    // --on-ask: the query
	From    string   `json:"from,omitempty"`     // --on-ask: the census file
	Taken   string   `json:"taken,omitempty"`    // --on-ask: when that census was taken
	Level   string   `json:"level,omitempty"`    // --on-ask: the level the query answered at
	LeftOut []string `json:"left_out,omitempty"` // selected machines --vm-match left out
	// NotChecked are the machines the census could not read: the query says
	// nothing about them, so they are NOT targets — and not known to be fine.
	NotChecked []string `json:"not_checked,omitempty"`
	DryRun     bool     `json:"dry_run,omitempty"`
	Machines   []string `json:"machines,omitempty"` // --dry-run: where it would run
}

// fanPlan is where a fan-out runs, decided before anything runs.
type fanPlan struct {
	Hosts  []bool     // per resolved target: the command runs in that session
	Guests bool       // a guest sweep runs
	Plan   *sweepPlan // the sweep, resolved (nil = resolve it when it runs)
	Sel    *fanSelection
	// Extra are rows for machines that are targets and cannot be run in
	// (the front door's list): reported with the results, never dropped.
	Extra []eachResult
	// Cov are coverage rows for hosts whose guests are targets and whose
	// guest list (or session) failed: the verdict never says "covered"
	// over them.
	Cov []census.Coverage
	// changeHeader: announce first prints where the change will run,
	// resolved machine by machine.
	changeHeader bool
}

// header is the line a selected fan-out prints first.
func (s *fanSelection) header() string {
	if s == nil {
		return ""
	}
	h := fmt.Sprintf("targets=%d", s.Targets)
	if s.From != "" {
		h += fmt.Sprintf(" from=%s taken=%s", s.From, firstNonEmpty(s.Taken, "-"))
	}
	if s.Mode == "guests-only" {
		h += " (the guests only: the hosts are left out)"
	}
	return h
}

// selecting says whether --on or --on-ask names the machines.
func (f fanTargetFlags) selecting() bool { return f.on != "" || f.onAsk != "" }

// usage refuses target flags that have no single meaning.
func (f fanTargetFlags) usage(each string, guests bool, verb string) error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	selecting := f.selecting()
	switch {
	case each == "" && (selecting || f.guestsOnly || f.dryRun):
		return usage("--on, --on-ask, --guests-only and --dry-run choose the machines of a fan-out: add --each <session>[,<session>…] — e.g. `hauntty " + verb + " --each A,B --on 'hv1/vm-008 hv1/vm-024' …`")
	case f.on != "" && f.onAsk != "":
		return usage("--on names the machines and --on-ask asks a census for them: pass one of the two")
	case f.from != "" && f.onAsk == "":
		return usage("--from names the census --on-ask answers from: add --on-ask '<query>'")
	case f.guestsOnly && !guests && !selecting:
		return usage("--guests-only leaves the hosts out of a guest fan-out: add --guests (`hauntty " + verb + " --each A,B --guests --guests-only …`)")
	}
	return nil
}

// implicitFanCensus fills in what `--on-ask '<query>'` leaves out: with no
// --each, the sessions are the ones the newest saved census was taken
// through, and with no --from that census is the one asked. Refused, with
// the census call to make, when there is none, when it is too old to act
// on, or when it does not say which sessions took it.
func (f *fanTargetFlags) implicitCensus(each *string) error {
	if f.onAsk == "" || *each != "" {
		return nil
	}
	l, err := freshLastCensus(f.maxAge, "a fan-out")
	if err != nil {
		return err
	}
	if len(l.Sessions) == 0 {
		return &codedError{Code: "usage", Msg: fmt.Sprintf("--on-ask with no --each: the newest saved census (%s) does not say which sessions took it, so there is nothing to run through", l.Flat),
			Hint: "name them: --each <session>,<session> --on-ask " + shellQuote(f.onAsk)}
	}
	if l.Caller != autoPrefix() {
		// Never another caller's sessions: a command run through them would
		// run in that caller's shells.
		return &codedError{Code: "usage", Msg: fmt.Sprintf("--on-ask with no --each: the newest saved census (%s) was not taken by this caller, so its sessions (%s) may be somebody else's — nothing was run", l.Flat, strings.Join(l.Sessions, ",")),
			Hint: "name your own sessions: --each <session>,<session> --on-ask " + shellQuote(f.onAsk)}
	}
	*each = strings.Join(l.Sessions, ",")
	if f.from == "" {
		f.from = l.JSON
	}
	return nil
}

// sameHostName says whether a census host path and a session's host are the
// same name: equal, or — when ONE of the two is a short name (no dot) —
// equal up to the first dot (hv1 / hv1.example.org). Two full names are the
// same only when they are equal: node1.dc1.example is not node1.dc2.example.
func sameHostName(a, b string) bool {
	a, b = normHost(a), normHost(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if strings.Contains(a, ".") && strings.Contains(b, ".") {
		return false
	}
	as, _, _ := strings.Cut(a, ".")
	bs, _, _ := strings.Cut(b, ".")
	return as == bs
}

// onAskTargets answers --on-ask from a saved census: the machines, and where
// they came from. Nothing is probed.
func (f fanTargetFlags) onAskTargets(refs []string) ([]string, *fanSelection, error) {
	q, err := census.ParseAsk(f.onAsk)
	if err != nil {
		return nil, nil, &ExitError{Code: 2, Err: err}
	}
	file := f.from
	retake := "hauntty inventory --each " + strings.Join(refs, ",") + " --guests"
	if file == "last" {
		l, err := freshLastCensus(f.maxAge, "a fan-out")
		if err != nil {
			return nil, nil, err
		}
		file = l.JSON
	}
	if file == "" {
		file, _ = latestCensus(censusLabel(refs), "")
		if file == "" {
			return nil, nil, &codedError{Code: "census_missing", Msg: fmt.Sprintf("--on-ask: no census is saved for exactly these sessions (%s) — take one first: `%s` (add the --kernel / --pkg / --unit the query needs), or name a file with --from", strings.Join(refs, ","), retake)}
		}
	}
	if err := staleError(file, "--on-ask", retake+"   (a fresh census, with the facets the query needs; then --on-ask again)"); err != nil {
		return nil, nil, err
	}
	doc, err := loadCensusDoc(file)
	if err != nil {
		return nil, nil, &codedError{Code: "census_unreadable", Msg: fmt.Sprintf("--on-ask: %v — take a census first: `%s`", err, retake)}
	}
	sel := &fanSelection{Mode: "on-ask", Query: q.Raw, From: file, Taken: doc.Taken()}
	taken, terr := time.Parse(time.RFC3339, doc.Taken())
	switch age := time.Since(taken); {
	case terr != nil:
		return nil, nil, &codedError{Code: "census_stale", Msg: fmt.Sprintf("--on-ask: %s does not say when it was taken, so it cannot be trusted to choose where a command runs — take a fresh census: `%s`", file, retake)}
	case age > f.maxAge:
		return nil, nil, &codedError{Code: "census_stale", Msg: fmt.Sprintf("--on-ask: the census %s was taken %s ago (taken=%s), older than --max-age %s: the fleet may have changed — take a fresh one (`%s`, plus the facets the query needs) and run this again, or accept it with --max-age %s",
			file, age.Round(time.Second), doc.Taken(), f.maxAge, retake, (age + time.Minute).Round(time.Minute))}
	}
	if err := census.AskFacetError(q, census.FacetsOfReach(doc.Reach), false); err != nil {
		return nil, nil, &ExitError{Code: 2, Err: err}
	}
	res, err := census.RunAsks([]*census.AskQuery{q}, headed(doc), file, "")
	if err != nil {
		return nil, nil, err
	}
	a := res.Asks[0]
	if a.Error != "" {
		// A token that is not in the form the census writes it: nothing may
		// run on the strength of an answer that was never given.
		return nil, nil, &ExitError{Code: 2, Err: &census.AskError{Query: q.Raw, Problem: a.Error + " — nothing was run", Try: a.Try}}
	}
	sel.Level = a.Level
	sel.NotChecked = append(append([]string{}, a.Unread...), a.UnreadAbove...)
	var machines []string
	if a.Total != nil {
		machines = a.Total.Machines
	} else {
		set := map[string]bool{}
		for _, l := range a.Answers {
			for _, m := range l.Machines {
				set[m] = true
			}
		}
		machines = sortedKeys(set)
	}
	if len(machines) == 0 {
		msg := fmt.Sprintf("--on-ask %s: no machine of the census %s (taken=%s, level=%s, %d read) answers it, so there is nowhere to run — check the query offline: `hauntty inventory --from %s --ask %s`",
			shellQuote(q.Raw), file, doc.Taken(), a.Level, a.Read, file, shellQuote(q.Raw))
		for _, n := range a.Notes {
			msg += "\n  note: " + n
		}
		return nil, nil, &codedError{Code: "no_targets", Msg: msg}
	}
	return machines, sel, nil
}

// planFan decides where a fan-out runs. With no target flag it is the plain
// fan-out (every session; with guests, every running guest in scope), and
// the sweep is left to be planned when it runs, as it always was.
func (f fanTargetFlags) planFan(refs []string, targets []eachTarget, guests bool, sf guestScopeFlags) (*fanPlan, error) {
	fp := &fanPlan{Hosts: make([]bool, len(targets)), Guests: guests}
	for i, t := range targets {
		fp.Hosts[i] = t.Err == nil
	}
	want, sel, err := f.wanted(refs)
	if err != nil {
		return nil, err
	}
	fp.Sel = sel
	scope, err := sf.scope()
	if err != nil {
		return nil, err
	}
	if want == nil {
		return f.planUnselected(fp, targets, guests, scope)
	}

	// A selection: every path is checked against what is really there,
	// before anything runs.
	set := map[string]bool{}
	anyGuest := false
	for _, m := range want {
		set[m] = true
		anyGuest = anyGuest || strings.Contains(m, "/")
	}
	var bad []string
	valid := map[string]bool{}
	for i := range fp.Hosts {
		fp.Hosts[i] = false
	}
	unrun := map[string]map[string]string{} // host → guest a pattern matched that cannot be run in → why
	var hostLabels []string
	for _, t := range targets {
		if t.Err != nil {
			return nil, &codedError{Code: t.Err.ErrorCode, Msg: fmt.Sprintf("%s — nothing was run: with --on / --on-ask every session must resolve (%s)", t.Err.Error, firstNonEmpty(t.Err.Hint, "hauntty list"))}
		}
		hostLabels = append(hostLabels, targetHost(t.Info, t.Ref))
	}
	named := len(set)
	bad = append(bad, ambiguousHosts(set, valid, hostLabels, targets)...)
	for i := range targets {
		label := hostLabels[i]
		for m := range set {
			if !strings.Contains(m, "/") && sameHostName(m, label) {
				fp.Hosts[i], valid[m] = !f.guestsOnly, true
			}
		}
	}
	fp.Guests = anyGuest
	if anyGuest {
		fp.Plan = planGuestSweep(targets, scope)
		for _, h := range fp.Plan.hyps {
			mine := func(m string) (string, bool) {
				host, name, _ := strings.Cut(m, "/")
				return name, sameHostName(host, h.label) && !strings.Contains(name, "/")
			}
			if h.listErr != nil {
				for m := range set {
					if _, ok := mine(m); ok {
						bad = append(bad, fmt.Sprintf("%s: the guest list of %s failed (%s), so it cannot be checked", m, h.label, h.listErr.Error))
						valid[m] = true // reported: not also "unknown"
					}
				}
				continue
			}
			bad = append(bad, selectGuests(h, set, scope, fp, valid, unrun)...)
		}
	}
	notRun := map[string]string{}
	for host, gs := range unrun {
		for g, why := range gs {
			notRun[host+"/"+g] = why
		}
	}
	fp.Extra = notRunRows(notRun)
	bad = append(bad, unknownMachines(set, valid, hostLabels)...)
	if len(bad) > 0 {
		return nil, selectionRefusal(bad, set, refs, named)
	}
	if fp.Sel != nil {
		sort.Strings(fp.Sel.LeftOut)
		fp.Sel.Targets = fp.count() + len(fp.Extra)
		if fp.count() == 0 && len(fp.Extra) > 0 {
			var lines []string
			for _, r := range fp.Extra {
				lines = append(lines, r.Target+": "+r.Error)
			}
			return nil, &codedError{Code: "target_not_runnable", Msg: fmt.Sprintf("nothing was run: none of the %d machine(s) matched can be run in —\n  %s", len(lines), strings.Join(lines, ";\n  "))}
		}
		if fp.Sel.Targets == 0 {
			return nil, &codedError{Code: "no_targets", Msg: fmt.Sprintf("nothing was run: --vm-match %s leaves none of the %d machines named in scope — drop --vm-match, or name machines it matches", scope.globList(), len(set))}
		}
	}
	return fp, nil
}

// planUnselected is the plain fan-out, when no machine was selected: every
// session, and with guests every running guest in scope.
func (f fanTargetFlags) planUnselected(fp *fanPlan, targets []eachTarget, guests bool, scope guestScope) (*fanPlan, error) {
	// No selection. A filtered sweep is resolved first, so that "zero
	// matches" is an error and not a command that ran on the hosts only.
	if guests && (scope.filtered() || f.dryRun) {
		fp.Plan = planGuestSweep(targets, scope)
		if err := fp.Plan.noMatch(); err != nil {
			return nil, err
		}
	}
	if f.guestsOnly {
		for i := range fp.Hosts {
			fp.Hosts[i] = false
		}
		// Planned now, so that the one header line says how many guests
		// it runs on (not 0, then the real number).
		if fp.Plan == nil && guests {
			fp.Plan = planGuestSweep(targets, scope)
		}
		fp.Sel = &fanSelection{Mode: "guests-only"}
		fp.Sel.Targets = fp.count()
	}
	return fp, nil
}

// ambiguousHosts refuses a host name that names two sessions of the call,
// and takes it out of set: it names neither — two hosts with one short
// name, or two sessions that report the same host (two sessions on one
// host) — so that one machine named is never two machines, or one machine
// twice, run on.
func ambiguousHosts(set, valid map[string]bool, hostLabels []string, targets []eachTarget) (bad []string) {
	for m := range set {
		host, _, _ := strings.Cut(m, "/")
		var ls []string
		for i, l := range hostLabels {
			if sameHostName(host, l) {
				ls = append(ls, l+" ("+sessionRef(targets[i])+")")
			}
		}
		if len(ls) > 1 {
			sort.Strings(ls)
			bad = append(bad, fmt.Sprintf("%s: %q names %d sessions of this call (%s) — write the full host name, or --each one session per host", m, host, len(ls), strings.Join(ls, ", ")))
			valid[m] = true // reported: not also "unknown"
			delete(set, m)
		}
	}
	return bad
}

// wanted is the machines --on or --on-ask names (nil: no selection), and
// how they were chosen.
func (f fanTargetFlags) wanted(refs []string) ([]string, *fanSelection, error) {
	switch {
	case f.onAsk != "":
		ms, sel, err := f.onAskTargets(refs)
		if err != nil {
			return nil, nil, err
		}
		return ms, sel, nil
	case f.on != "":
		ms, err := census.ExpandMachines(f.on)
		if err != nil || len(ms) == 0 {
			return nil, nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--on %q: not a list of machine paths — pass them as an answer prints them after \"on:\", space-separated: --on 'hv1/vm-{008,024} hv2/vm-031'", f.on)}
		}
		for _, m := range ms {
			if strings.Contains(m, ",") && !strings.ContainsAny(m, "{}") {
				return nil, nil, &codedError{Code: "usage", Msg: fmt.Sprintf("--on %q: machine paths are separated by spaces, not commas (a comma only appears inside {…}) — run it with: --on %s", f.on, shellQuote(strings.Join(strings.FieldsFunc(f.on, func(r rune) bool { return r == ',' || r == ' ' }), " ")))}
			}
		}
		return ms, &fanSelection{Mode: "on"}, nil
	}

	return nil, nil, nil
}

// selectGuests checks the selected machines that name guests of one
// hypervisor against the guests it listed: the ones that can be run in are
// what its sweep runs, a pattern runs where it can and every other guest it
// matches is a row of the result with its reason, and what cannot be run
// in is a refusal (returned). valid marks what was accounted for.
func selectGuests(h *sweepHyp, set map[string]bool, scope guestScope, fp *fanPlan, valid map[string]bool, unrun map[string]map[string]string) (bad []string) {
	mine := func(m string) (string, bool) {
		host, name, _ := strings.Cut(m, "/")
		return name, sameHostName(host, h.label) && !strings.Contains(name, "/")
	}
	why := map[string]string{}
	for _, s := range h.skipped {
		why[strings.TrimPrefix(s.Target, h.label+"/")] = s.Reason
	}
	runnable := map[string]bool{}
	for _, n := range h.run {
		runnable[n] = true
	}
	known := map[string]string{}
	for _, g := range h.guests {
		known[g.Name] = g.State
	}
	var run []string
	for m := range set {
		name, ok := mine(m)
		if !ok {
			continue
		}
		if strings.ContainsAny(name, "*?[") {
			// A pattern over THIS host's guests (hv1/web-*): resolved
			// here, against this host's own list — never pooled into
			// a filter that is applied on every host. It runs in the
			// guests it matches that can be run in; every other
			// guest it matches is a row of the result with its
			// reason (not run), as `hauntty run` reports it.
			matched := 0
			for _, g := range h.guests {
				if ok, err := path.Match(name, g.Name); !ok || err != nil {
					continue
				}
				matched++
				if runnable[g.Name] {
					run = append(run, g.Name)
					continue
				}
				if unrun[h.label] == nil {
					unrun[h.label] = map[string]string{}
				}
				unrun[h.label][g.Name] = firstNonEmpty(why[g.Name], "the domain is "+firstNonEmpty(g.State, "not running"))
			}
			if matched == 0 {
				bad = append(bad, fmt.Sprintf("%s: the pattern matches no domain of %s (it has %d)", m, h.label, len(h.guests)))
			}
			valid[m] = true
			continue
		}
		switch state, isKnown := known[name]; {
		case runnable[name]:
			run = append(run, name)
			valid[m] = true
		case why[name] != "":
			bad = append(bad, fmt.Sprintf("%s: %s", m, why[name]))
			valid[m] = true
		case isKnown:
			bad = append(bad, fmt.Sprintf("%s: the domain is %s, not running", m, state))
			valid[m] = true
		case scope.filtered():
			if fp.Sel != nil {
				fp.Sel.LeftOut = append(fp.Sel.LeftOut, m)
			}
			valid[m] = true
		}
	}
	sort.Strings(run)
	h.restrict(dedupeArgs(run))
	// What a pattern matched and cannot run in counts on the
	// coverage line: never "every selected guest covered" over it.
	for g := range unrun[h.label] {
		if slices.Contains(h.run, g) {
			continue
		}
		h.cov.Domains++
		h.cov.Skipped++
		if known[g] == "running" {
			h.cov.Running++
		}
	}
	return bad
}

// unknownMachines are the selected machines nothing accounted for: a
// guest of a guest, a domain its host does not list, a host of no session.
func unknownMachines(set, valid map[string]bool, hostLabels []string) (bad []string) {
	for m := range set {
		switch {
		case valid[m]:
		case strings.Count(m, "/") > 1:
			bad = append(bad, fmt.Sprintf("%s: a guest inside a guest is not reached by a fan-out (hosts and their guests are)", m))
		case strings.Contains(m, "/"):
			host, _, _ := strings.Cut(m, "/")
			known := false
			for _, l := range hostLabels {
				known = known || sameHostName(host, l)
			}
			if known {
				bad = append(bad, fmt.Sprintf("%s: %s lists no such domain", m, host))
			} else {
				bad = append(bad, fmt.Sprintf("%s: %s is not the host of any --each session (they are on: %s)", m, host, strings.Join(hostLabels, ", ")))
			}
		default:
			bad = append(bad, fmt.Sprintf("%s: not the host of any --each session (they are on: %s)", m, strings.Join(hostLabels, ", ")))
		}
	}
	return bad
}

// selectionRefusal is the error of a selection some of whose machines
// cannot be run on: each with why, and the call with the rest.
func selectionRefusal(bad []string, set map[string]bool, refs []string, named int) error {
	sort.Strings(bad)
	var ok []string
	for m := range set {
		good := true
		for _, b := range bad {
			good = good && !strings.HasPrefix(b, m+": ")
		}
		if good {
			ok = append(ok, m)
		}
	}
	sort.Strings(ok)
	more, total := "", len(bad)
	if len(bad) > 8 {
		more, bad = fmt.Sprintf("\n  … and %d more", len(bad)-8), bad[:8]
	}
	instead := "none of the machines named can be run on: take a fresh census (`hauntty inventory --each " + strings.Join(refs, ",") + " --guests`) and choose from it"
	if len(ok) > 0 {
		instead = "the other " + fmt.Sprint(len(ok)) + " can be run on — run it again with: --on " + shellQuote(strings.Join(census.CompressMachines(ok), " "))
	}
	return &codedError{Code: "target_not_runnable", Msg: fmt.Sprintf("nothing was run: %d of the %d machines named cannot be run on —\n  %s%s;\n  %s",
		total, named, strings.Join(bad, ";\n  "), more, instead)}
}

// restrict narrows a planned hypervisor to the named guests (all of them
// runnable): what it will run in, and what its coverage row counts.
func (h *sweepHyp) restrict(run []string) {
	h.run, h.skipped = run, nil
	h.cov.Domains, h.cov.Running, h.cov.Ran, h.cov.Skipped = len(run), len(run), len(run), 0
	h.cov.Note = "--on: only the machines named"
}

// count is how many machines the plan runs on (a sweep that is not planned
// yet is not counted: the result will).
func (fp *fanPlan) count() int {
	n := 0
	for _, on := range fp.Hosts {
		if on {
			n++
		}
	}
	if fp.Guests && fp.Plan != nil {
		for _, h := range fp.Plan.hyps {
			n += len(h.run)
		}
	}
	return n
}

// machines lists where the plan runs: hosts, then guests by hypervisor.
func (fp *fanPlan) machines(targets []eachTarget) []string {
	var out []string
	for i, on := range fp.Hosts {
		if on {
			out = append(out, targetHost(targets[i].Info, targets[i].Ref))
		}
	}
	if fp.Guests && fp.Plan != nil {
		var gs []string
		for _, h := range fp.Plan.hyps {
			for _, n := range h.run {
				gs = append(gs, h.label+"/"+n)
			}
		}
		sort.SliceStable(gs, func(i, j int) bool { return census.GuestLess(gs[i], gs[j]) })
		out = append(out, gs...)
	}
	return out
}

// announce prints the selection's first line (text mode): where the targets
// came from, and what the census said nothing about.
func (fp *fanPlan) announce(targets []eachTarget) {
	if fp.changeHeader {
		ms := fp.machines(targets)
		fmt.Printf("# change on %d machine(s): %s\n", len(ms), strings.Join(census.CompressMachines(ms), " "))
	}
	s := fp.Sel
	if s == nil {
		return
	}
	fmt.Println(s.header())
	if len(s.LeftOut) > 0 {
		fmt.Printf("left out by --vm-match: %d   %s\n", len(s.LeftOut), strings.Join(census.CompressMachines(s.LeftOut), " "))
	}
	if len(s.NotChecked) > 0 {
		fmt.Printf("not checked: %d   %s   (that census could not read them: the query says nothing about them, and nothing runs there — say so)\n",
			len(s.NotChecked), strings.Join(census.CompressMachines(s.NotChecked), " "))
	}
}

// dryRun prints where the fan-out would run, and that nothing ran.
func (fp *fanPlan) dryRun(verb string, targets []eachTarget, asJSON bool) {
	sel := fp.Sel
	if sel == nil {
		sel = &fanSelection{Mode: "all"}
	}
	out := *sel
	out.DryRun, out.Machines = true, fp.machines(targets)
	out.Targets = len(out.Machines)
	var skipped []eachSkip
	if fp.Guests && fp.Plan != nil {
		for _, h := range fp.Plan.hyps {
			skipped = append(skipped, h.skipped...)
		}
	}
	if asJSON {
		printJSON(struct {
			Selection fanSelection `json:"selection"`
			Skipped   []eachSkip   `json:"skipped,omitempty"`
			NotRun    []eachResult `json:"not_run,omitempty"`
		}{out, skipped, fp.Extra})
		return
	}
	hosts := 0
	for _, on := range fp.Hosts {
		if on {
			hosts++
		}
	}
	notRun := ""
	if len(fp.Extra) > 0 {
		notRun = fmt.Sprintf(" unreachable=%d", len(fp.Extra))
	}
	fmt.Printf("# hauntty %s dry-run targets=%d hosts=%d guests=%d%s — nothing was run\n", verb, out.Targets+len(fp.Extra), hosts, out.Targets-hosts, notRun)
	if out.From != "" {
		fmt.Printf("# --on-ask %s   from=%s taken=%s level=%s\n", shellQuote(out.Query), out.From, firstNonEmpty(out.Taken, "-"), out.Level)
	}
	if len(out.Machines) > 0 {
		fmt.Println("on: " + strings.Join(census.CompressMachines(out.Machines), " "))
	}
	if len(out.LeftOut) > 0 {
		fmt.Printf("left out by --vm-match: %d   %s\n", len(out.LeftOut), strings.Join(census.CompressMachines(out.LeftOut), " "))
	}
	if len(out.NotChecked) > 0 {
		fmt.Printf("not checked: %d   %s   (that census could not read them: nothing would run there)\n", len(out.NotChecked), strings.Join(census.CompressMachines(out.NotChecked), " "))
	}
	for _, s := range skipped {
		fmt.Printf("skipped: %s (%s)\n", s.Target, s.Reason)
	}
	for _, r := range fp.Extra {
		fmt.Printf("not run: %s (%s)\n", r.Target, r.Error)
	}
	fmt.Fprintln(os.Stdout, "# to run it: the same command without --dry-run")
}
