package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The front door's one list (ADR-0010 §14).
//
// Before anything is collected or run, the targets are resolved to an
// explicit list of machines, host by host:
//
//   - each host token is routed to the session this client bound for it
//     (yours, @name, or auto-<you>-<host>, connected when it is not there);
//     a host is that session, never a name compared with another name;
//   - each host's guest names and patterns are resolved against that host's
//     own guest list, as --vm-match matches (path.Match): a pattern that
//     matches nothing there is an error naming the pattern and the host, and
//     a name the host does not list is an error;
//   - a machine that is on the list but cannot be read or run in (shut off,
//     no agent answering, guest-exec disabled, a session that failed) stays
//     on the list with the reason: every answer, header, proof and report
//     names it.
//
// What a call prints — the census cut, the counts, the target list of a
// change, the handles — is computed from that list.

// rHost is one host of the list.
type rHost struct {
	spec   *frontHost
	ref    string     // the session this client bound for the host
	t      eachTarget // that session, resolved (t.Err: it cannot be used)
	label  string     // the host's machine path: as its session reports it, then as its census names it
	guests []string   // the guests, by name, in domain order
	// notRun is why a command cannot run in a guest (shut off, no agent,
	// guest-exec disabled; its guest list failed): the guest stays a target.
	notRun map[string]string
}

// resolved is the explicit list.
type resolved struct {
	ft    *frontTargets
	hosts []*rHost
	plan  *sweepPlan // the guest lists it was resolved against (nil: no guest targets)
	// rootErr is a host whose census failed, and why (by machine path).
	rootErr map[string]string
}

func (rs *resolved) refs() []string {
	out := make([]string, len(rs.hosts))
	for i, h := range rs.hosts {
		out[i] = h.ref
	}
	return out
}

func (rs *resolved) hasGuests() bool {
	for _, h := range rs.hosts {
		if len(h.guests) > 0 {
			return true
		}
	}
	return false
}

// paths is every machine of the list, as census paths.
// anyHostTarget says whether a host itself is among the targets (not only
// its guests).
func (rs *resolved) anyHostTarget() bool {
	for _, h := range rs.hosts {
		if h.spec.Whole {
			return true
		}
	}
	return false
}

func (rs *resolved) paths() []string {
	var out []string
	for _, h := range rs.hosts {
		if h.spec.Whole {
			out = append(out, h.label)
		}
		for _, g := range h.guests {
			out = append(out, h.label+"/"+g)
		}
	}
	census.SortMachines(out)
	return dedupeArgs(out)
}

// hostsMap is the target that reaches each host of the list: what a handle
// keeps, so that its machines are reached through the same sessions.
func (rs *resolved) hostsMap() map[string]string {
	m := map[string]string{}
	for _, h := range rs.hosts {
		m[h.label] = h.spec.Host
	}
	return m
}

// why is the reason a machine of the list cannot be read or run in ("" =
// none known).
func (rs *resolved) why(path string) string {
	host, guest, isGuest := strings.Cut(path, "/")
	for _, h := range rs.hosts {
		if h.label != host {
			continue
		}
		if h.t.Err != nil {
			return "its session cannot be used: " + h.t.Err.Error
		}
		if e := rs.rootErr[h.label]; e != "" {
			if isGuest {
				return "the census of " + h.label + " failed: " + e
			}
			return "census failed: " + e
		}
		if isGuest {
			return h.notRun[guest]
		}
	}
	return ""
}

// vmMatch is the --vm-match value that reaches exactly the guests of the
// list: their names, each taken literally (a glob character in a name is
// escaped).
func (rs *resolved) vmMatch() (string, error) {
	var names []string
	for _, h := range rs.hosts {
		for _, g := range h.guests {
			if strings.HasPrefix(h.notRun[g], "guest list failed") {
				continue // a pattern over a list that could not be read: not a name
			}
			if strings.ContainsAny(g, ",{} \t\n") {
				return "", &codedError{Code: "usage", Msg: fmt.Sprintf("guest %s/%s: a domain name with a comma, a brace or a space cannot be collected by name", h.label, g)}
			}
			lit := g
			for _, c := range `\*?[` {
				lit = strings.ReplaceAll(lit, string(c), `\`+string(c))
			}
			if !slices.Contains(names, lit) {
				names = append(names, lit)
			}
		}
	}
	sort.Strings(names)
	return strings.Join(names, ","), nil
}

// Seams: what the front door asks of the daemons, replaceable in tests.
var (
	frontGuestsFn = func(ts []eachTarget) *sweepPlan { return planGuestSweep(ts, guestScope{}) }
	frontCensusFn = (*inventoryOptions).runInventoryEach
)

// frontConnect routes the targets to sessions — the caller's own, connected
// when they are not there — and returns the session of each host, in order.
func (o *frontOptions) frontConnect(ft *frontTargets) ([]string, error) {
	each, connect, prefix, err := frontSessions(ft)
	if err != nil {
		return nil, err
	}
	if connect == "" {
		if o.once {
			return nil, &codedError{Code: "usage", Msg: "--once leaves nothing behind, and @session targets are sessions that already exist: it cannot close them, and nothing was sent",
				Hint: "name the hosts instead (hauntty ask <host> --once '<query>'): a one-shot opens its own sessions and closes them"}
		}
		return strings.Split(each, ","), nil
	}
	o.connect.hosts, o.connect.name, o.connect.once = connect, prefix, o.once
	if o.once {
		o.connect.name = "" // a one-shot names its own
	}
	hosts, sessions, err := o.connect.plannedSessions("", "")
	if err != nil {
		return nil, err
	}
	// The connect is a step of this call, not a call of its own: in the agent
	// profile it says nothing about sessions it reused, and its next step
	// (a census of the hosts, wider than these targets) is never offered.
	savedHint := nextHint
	o.connect.quiet = agentOut
	o.connect.json = o.json || o.exec != nil && o.exec.json
	err = o.connect.connectFirst(hosts)
	nextHint = savedHint
	if err != nil {
		var ce *codedError
		if errors.As(err, &ce) && ce.Code == "connect_failed" {
			ce.Hint = "fix the host (ssh <host> must work), or leave it out of the targets — then the same call again"
		}
		return nil, err
	}
	return strings.Split(sessions, ","), nil
}

// frontResolve routes the targets and resolves them to the explicit list.
func (o *frontOptions) frontResolve(ft *frontTargets) (*resolved, error) {
	refs, err := o.frontConnect(ft)
	if err != nil {
		return nil, err
	}
	if len(refs) != len(ft.Hosts) {
		return nil, fmt.Errorf("internal: %d sessions for %d hosts", len(refs), len(ft.Hosts))
	}
	all, st, stErr := liveSessionsAndRecord()
	targets, err := resolveEachRefs(refs, all, st, stErr)
	if err != nil {
		return nil, err
	}
	byRef := map[string]eachTarget{}
	for _, t := range targets {
		byRef[t.Ref] = t
	}
	rs := &resolved{ft: ft, rootErr: map[string]string{}}
	for i, h := range ft.Hosts {
		t, ok := byRef[refs[i]]
		if !ok {
			return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("target %s is the same session as another target: name it once", h.Host)}
		}
		label := targetHost(t.Info, t.Ref)
		if t.Err != nil {
			label = normHost(h.Host[strings.LastIndex(h.Host, "@")+1:])
		}
		rs.hosts = append(rs.hosts, &rHost{spec: h, ref: refs[i], t: t, label: label, notRun: map[string]string{}})
	}
	// Two targets that reach one machine, or two machines that report one
	// name, would make one machine of the answer two, or two one: refused.
	for i, a := range rs.hosts {
		for _, b := range rs.hosts[i+1:] {
			switch {
			case a.t.Err == nil && b.t.Err == nil && sameMachine(a.t, b.t):
				return nil, &codedError{Code: "usage", Msg: fmt.Sprintf("targets %s and %s reach the same machine (%s, through sessions %s and %s): name it once", a.spec.Host, b.spec.Host, a.label, a.ref, b.ref)}
			case a.label == b.label:
				return nil, &codedError{Code: "ambiguous_host", Msg: fmt.Sprintf("targets %s and %s are two machines that both call themselves %q: their lines cannot be told apart in one answer — ask them in two calls", a.spec.Host, b.spec.Host, a.label)}
			}
		}
	}
	// The guests: each host's names and patterns against that host's own list.
	var listed []eachTarget
	for _, h := range rs.hosts {
		if h.t.Err == nil && len(h.spec.Guests)+len(h.spec.Globs) > 0 {
			listed = append(listed, h.t)
		}
	}
	if len(listed) > 0 {
		rs.plan = frontGuestsFn(listed)
	}
	var bad []string
	dropped := map[*frontHost]map[string]bool{} // the guest names and patterns that name no machine
	drop := func(fh *frontHost, g string) {
		if dropped[fh] == nil {
			dropped[fh] = map[string]bool{}
		}
		dropped[fh][g] = true
	}
	for _, h := range rs.hosts {
		if len(h.spec.Guests)+len(h.spec.Globs) == 0 {
			continue
		}
		var hyp *sweepHyp
		if rs.plan != nil {
			for _, x := range rs.plan.hyps {
				if x.sock == h.t.Sock {
					hyp = x
				}
			}
		}
		switch {
		case h.t.Err != nil:
			// Its session failed: what it names is not known to be anything
			// but named. Every one stays on the list, with the reason.
			for _, g := range append(append([]string{}, h.spec.Guests...), h.spec.Globs...) {
				h.guests = append(h.guests, g)
				h.notRun[g] = "its session cannot be used: " + h.t.Err.Error
			}
			continue
		case hyp == nil:
			return nil, fmt.Errorf("internal: no guest list for %s", h.label)
		case hyp.listErr != nil:
			// Its guest list failed: what the names and patterns stand for is
			// not known. Each stays on the list, as named, with the reason.
			for _, g := range append(append([]string{}, h.spec.Guests...), h.spec.Globs...) {
				h.guests = append(h.guests, g)
				h.notRun[g] = "guest list failed: " + hyp.listErr.Error
			}
			continue
		case hyp.note != "":
			for _, g := range append(append([]string{}, h.spec.Guests...), h.spec.Globs...) {
				bad = append(bad, fmt.Sprintf("%s/%s: %s has no guests (%s)", h.spec.Host, g, h.label, hyp.note))
				drop(h.spec, g)
			}
			continue
		}
		bad = append(bad, pickGuests(h, hyp, drop)...)
	}
	if len(bad) > 0 {
		return nil, guestsNoMatchError(ft, bad, dropped)
	}
	return rs, nil
}

// pickGuests resolves one host's guest names and patterns against the
// guests its hypervisor listed: the guests picked, in domain order, each
// with why it cannot be run in, and what names nothing (returned).
func pickGuests(h *rHost, hyp *sweepHyp, drop func(*frontHost, string)) (bad []string) {
	known := map[string]protocol.GuestInfo{}
	var names []string
	for _, g := range hyp.guests {
		known[g.Name] = g
		names = append(names, g.Name)
	}
	pick := map[string]bool{}
	for _, g := range h.spec.Guests {
		if _, ok := known[g]; !ok {
			bad = append(bad, fmt.Sprintf("%s/%s: %s lists no domain of that name", h.spec.Host, g, h.label))
			drop(h.spec, g)
			continue
		}
		pick[g] = true
	}
	for _, p := range h.spec.Globs {
		hit := 0
		for _, n := range names {
			if daemon.VMMatches([]string{p}, n) {
				pick[n] = true
				hit++
			}
		}
		if hit == 0 {
			bad = append(bad, fmt.Sprintf("%s/%s: the pattern matches no domain of %s (it has %d)", h.spec.Host, p, h.label, len(names)))
			drop(h.spec, p)
		}
	}
	for _, n := range names { // domain order
		if !pick[n] {
			continue
		}
		h.guests = append(h.guests, n)
		if why := notRunnable(known[n]); why != "" {
			h.notRun[n] = why
		}
	}
	return bad
}

// guestsNoMatchError refuses a list in which guest names or patterns match
// nothing on their host, offering the same call without them when
// something is left.
func guestsNoMatchError(ft *frontTargets, bad []string, dropped map[*frontHost]map[string]bool) error {
	sort.Strings(bad)
	total := len(bad)
	if total > 8 {
		bad = append(bad[:8:8], fmt.Sprintf("… and %d more", total-8))
	}
	named := 0
	for _, h := range ft.Hosts {
		named += len(h.Guests) + len(h.Globs)
	}
	ce := &codedError{Code: "no_match", Msg: fmt.Sprintf("nothing was collected or run: %d of the %d guest name(s) and pattern(s) match nothing on their host —\n  %s", total, named, strings.Join(bad, ";\n  ")),
		Hint: "hauntty guest ls -s <session> lists a host's domains; a pattern is matched as --vm-match matches (*, ?, [a-z])"}
	// The same call without them, when something is left.
	kept := &frontTargets{}
	for _, h := range ft.Hosts {
		k := &frontHost{Host: h.Host, Label: h.Label, Whole: h.Whole}
		for _, g := range h.Guests {
			if !dropped[h][g] {
				k.Guests = append(k.Guests, g)
			}
		}
		for _, g := range h.Globs {
			if !dropped[h][g] {
				k.Globs = append(k.Globs, g)
			}
		}
		if k.Whole || len(k.Guests)+len(k.Globs) > 0 {
			kept.Hosts = append(kept.Hosts, k)
		}
	}
	if l := retryLine(strings.Fields(kept.String())); len(kept.Hosts) > 0 && l != "" {
		ce.Msg += ";\n  drop them and re-run"
		ce.Hint = l
	}
	return ce
}

// notRunnable is why a command cannot run in a guest, "" when it can.
func notRunnable(g protocol.GuestInfo) string {
	if g.State != "running" {
		return "the domain is " + firstNonEmpty(g.State, "not running")
	}
	_, skipped := eligibleGuests("", []protocol.GuestInfo{g})
	if len(skipped) > 0 {
		return skipped[0].Reason
	}
	return ""
}

// ------------------------------------------------------------ collecting

// frontSource / frontCollected go into the header: where the answer came
// from (saved | collected) and, when a census was taken, what it collected —
// the parts the questions are about, or "full" (applyCollect).
// Per-invocation state, like the output state in agentout.go: each verb
// that sets them clears them when it returns.
var frontSource, frontCollected string

// frontVerb is the verb a census this call takes is recorded under
// (frontRecord.Verb), and frontFrom the targets of the saved census an
// answer came from when they are more than the call's own (the header's
// from=). Per-invocation state, cleared like frontSource.
var frontVerb, frontFrom string

// headed is doc with what this call's header states about it: frontSource
// and frontCollected.
func headed(doc census.Doc) census.Doc {
	doc.Source, doc.Collected = frontSource, frontCollected
	return doc
}

// collectMode is what frontCollect takes and keeps.
type collectMode int

const (
	collectFull     collectMode = iota // every part; saved, and the baseline when it is the first
	collectNarrowed                    // the parts the questions need; saved with them
	collectProof                       // the parts the question needs; never saved (a proof's before and after)
)

// collectModeOf is the collection of a call that answers questions: the
// first look at the targets is whole (the baseline), later ones narrowed.
func collectModeOf(full bool) collectMode {
	if full {
		return collectFull
	}
	return collectNarrowed
}

// frontCollect takes the census of the list: the parts the queries need
// (narrowed) or every part (full), with the facets asked besides. Either is
// saved and recorded as the caller's, a narrowed one with the parts it
// holds (its reach says +collect=): it answers later questions about those
// parts, and only those. Only a whole census is a baseline, or the newest
// census `--from last` reads. It returns the census and the file it was
// saved as ("" when it was not).
func (o *frontOptions) frontCollect(rs *resolved, queries []string, mode collectMode, facets census.Facets) (census.Doc, string, error) {
	full := mode == collectFull
	qs, err := census.ParseAsks(queries)
	if err != nil {
		return census.Doc{}, "", askExit(err, false)
	}
	match, err := rs.vmMatch()
	if err != nil {
		return census.Doc{}, "", err
	}
	opts := defaultInventoryOptions()
	opts.kernel, opts.health = facets.Kernel, facets.Health
	opts.pkgs, opts.units = strings.Join(facets.Pkgs, ","), strings.Join(facets.Units, ",")
	opts.asks, opts.each = queries, strings.Join(rs.refs(), ",")
	opts.guests, opts.scope.vmMatch, opts.noAgree = rs.hasGuests(), match, true
	opts.scope.parallel = o.scope.parallel
	if !full {
		opts.collect = strings.Join(collectFor(qs, rs.hasGuests()), ",")
		// No host of the list is a target: each one's own census is its
		// domain list, which reaching its guests needs anyway.
		opts.hostList = opts.collect != "" && rs.hasGuests() && !rs.anyHostTarget()
	}
	opts.collecting = true
	if err := opts.validate(nil); err != nil {
		return census.Doc{}, "", err
	}
	fleet, err := frontCensusFn(opts, rs.refs())
	if err != nil {
		return census.Doc{}, "", err
	}
	doc := census.Doc{Fleet: fleet, Reach: opts.reach()}
	frontCollected = "full"
	if opts.collect != "" {
		opts.applyCollect(&doc)
	}
	// The hosts as their census names them: the session that took each
	// census says which root is whose.
	for _, h := range rs.hosts {
		if root := fleet.RootOf[h.ref]; root != "" {
			h.label = root
		}
	}
	for i, a := range rs.hosts {
		for _, b := range rs.hosts[i+1:] {
			if a.label == b.label {
				return census.Doc{}, "", &codedError{Code: "ambiguous_host", Msg: fmt.Sprintf("targets %s and %s are two machines whose censuses both call them %q: their lines cannot be told apart in one answer — ask them in two calls", a.spec.Host, b.spec.Host, a.label)}
			}
		}
	}
	for _, e := range fleet.Errors {
		rs.rootErr[e.Target] = e.ErrorCode + ": " + e.Error
	}
	saved := ""
	// Saved — and so reused, and a baseline — only when every host was
	// censused: a census in which a host failed says nothing about that
	// host, and reused it would never try the host again. Guests that were
	// not read do not stop it: every answer from it names them unread,
	// with the reason the record keeps (resolvedOf).
	hostFailed := len(fleet.Errors) > 0
	for _, h := range rs.hosts {
		hostFailed = hostFailed || h.t.Err != nil
	}
	if !o.once && !hostFailed && mode != collectProof {
		label := censusLabel(rs.refs())
		p, err := saveCensus(label, doc, time.Now())
		if err != nil {
			fmt.Fprintf(os.Stderr, "hauntty: warning: census not saved: %v\n", err)
		} else {
			saved = p
			narrowed := ""
			if frontCollected != "full" {
				narrowed = frontCollected
			} else {
				rememberLastCensus(p, label, rs.refs(), doc, opts.viaAgent)
			}
			recordFrontCensus(rs, p, doc, narrowed)
		}
	}
	return doc, saved, nil
}

// collectFor is the parts of a census these questions are about ("" when
// they need every part: nothing is narrowed then).
func collectFor(qs []*census.AskQuery, guests bool) []string {
	need := map[string]bool{}
	if guests {
		need["vms"] = true // the guests are reached through their hypervisor's domain list
	}
	for _, q := range qs {
		switch q.Kind {
		case "machine", "blind", "count", "svc":
			if q.Kind != "count" || len(q.AskAreas()) == 0 || len(q.AskAreas()) == 4 {
				return nil // about everything a machine reports
			}
		case "vm":
			need["vms"] = true
		}
		// A port question reads the containers only when it asks which
		// container publishes the port (ctr=, owner=): AskAreas says so.
		// Without them its port lines carry no ctr=, and each machine's
		// collected= says the containers were not read.
		for _, a := range q.CensusParts() {
			need[a] = true
		}
	}
	if len(need) == 0 && census.AsksBMC(qs) {
		// A bmc, hw or fw question needs of the census only the machine's
		// hardware identity, which every census reads: the smallest part
		// stands for it, rather than every part (ADR-0016).
		need["vms"] = true
	}
	if len(need) == len(protocol.CensusAreas) {
		return nil
	}
	return sortedKeys(need)
}

// censusJSONOf is the .json of a saved census named by its .json or .flat.
func censusJSONOf(file string) string {
	return strings.TrimSuffix(strings.TrimSuffix(file, ".json"), ".flat") + ".json"
}

// cutTo is the census cut to the list: a host's own lines only when the host
// is a target, a guest's when it is; a domain's vm line when the host is a
// target or the guest is.
func cutTo(doc census.Doc, paths []string) census.Doc {
	set := map[string]bool{}
	for _, p := range paths {
		set[p] = true
	}
	doc.Hide = func(e census.FlatEntry) bool {
		if set[e.Path] {
			return false
		}
		return !(e.Kind == "vm" && set[census.AskMachine(e)])
	}
	return doc
}

// frontAnswers answers the queries about the list, and names on every
// answer each machine of the list that was not read, with the reason.
func frontAnswers(doc census.Doc, rs *resolved, paths []string, qs []*census.AskQuery, saved, level string) (census.AskResult, error) {
	cut := cutTo(doc, paths)
	if census.AsksBMC(qs) {
		// The newest saved report of each BMC, joined by the hardware
		// (ADR-0016): nothing reads a BMC here, and no account is needed.
		reps, notes := loadBMCReports()
		notes = append(notes, cut.JoinBMC(reps)...)
		for _, n := range notes {
			fmt.Fprintln(os.Stderr, "hauntty: note: "+shown(n))
		}
	}
	res, err := census.RunAsks(qs, headed(cut), saved, firstNonEmpty(level, "all"))
	if err != nil {
		return res, err
	}
	present, listed := map[string]bool{}, map[string]bool{}
	for _, e := range cut.Entries() {
		switch e.Kind {
		case "machine":
			present[e.Path] = true
		case "vm":
			listed[census.AskMachine(e)] = true
		}
	}
	for i := range res.Asks {
		a := &res.Asks[i]
		if a.Error != "" {
			continue
		}
		// A vm line is the hypervisor's: a guest is read for it when its
		// domain is listed, whether or not anything inside it was read
		// (a shut-off guest, one the census did not need to enter).
		read := present
		if i < len(qs) && qs[i].Kind == "vm" {
			read = listed
		}
		byWhy := map[string][]string{}
		for _, p := range paths {
			if lv := firstNonEmpty(level, "all"); lv != "all" && census.LevelName(census.PathDepth(p)) != lv {
				continue
			}
			why := rs.why(p)
			switch {
			case !read[p]:
				if !slices.Contains(a.Unread, p) {
					a.Unread = append(a.Unread, p)
				}
				res.Complete = false
				byWhy[firstNonEmpty(why, "not in the census")] = append(byWhy[firstNonEmpty(why, "not in the census")], p)
			case slices.Contains(a.Unread, p) && why != "":
				byWhy[why] = append(byWhy[why], p)
			}
		}
		census.SortMachines(a.Unread)
		whys := make([]string, 0, len(byWhy))
		for w := range byWhy {
			whys = append(whys, w)
		}
		sort.Strings(whys)
		for _, w := range whys {
			a.UnreadWhy = append(a.UnreadWhy, census.AskNotRead{Area: w, Machines: byWhy[w]})
		}
	}
	// The list as a whole, for the agent profile's header: a machine is
	// unread when an answer names it unread, or the census does not have it.
	unread := map[string]bool{}
	read := present
	// Only vm questions (a refused one reads nothing): a listed domain is a
	// read guest.
	if valid := census.Answerable(qs); len(valid) > 0 && slices.IndexFunc(valid, func(q *census.AskQuery) bool { return q.Kind != "vm" }) < 0 {
		read = listed
	}
	for _, p := range paths {
		if !read[p] {
			unread[p] = true
		}
	}
	for _, a := range res.Asks {
		for _, m := range a.Unread {
			unread[m] = true
		}
	}
	res.Front = &census.AskFront{Machines: len(paths), Unread: len(unread), Source: frontSource, Age: doc.Age, From: frontFrom}
	return res, nil
}

// ------------------------------------------------- your saved censuses

// frontRecord is one full census a caller took through the front door:
// what it was taken on, so that it can answer the same targets again (while
// it is fresh and no change of the caller's touched them) and be the
// baseline `hauntty changed` compares with.
type frontRecord struct {
	Key   string            `json:"key"` // the targets, canonical
	JSON  string            `json:"json"`
	Taken string            `json:"taken"`
	Reach string            `json:"reach"`
	Refs  []string          `json:"refs"`  // the sessions, in target order
	Hosts map[string]string `json:"hosts"` // machine path of each host → the target that reached it
	Paths []string          `json:"paths"` // the list, resolved
	Why   map[string]string `json:"why,omitempty"`
	Stale bool              `json:"stale,omitempty"` // a change of the caller's ran on one of its machines since
	// Collected are the parts a narrowed census holds ("" = a whole one):
	// it answers questions about those only, and is never a baseline.
	Collected string `json:"collected,omitempty"`
	// Verb is the verb whose call took it: "ask" for an ask, "" for any
	// other (changed, fill) and for a record of an older client. Only an
	// ask's census is one a later question could have been asked with.
	Verb string `json:"verb,omitempty"`
	// RefOf is the session of each host target (as typed), which an answer
	// on part of the targets needs; a record of an older client has none.
	RefOf map[string]string `json:"ref_of,omitempty"`
}

// frontRecordKeep is how many records a caller keeps; the first of each
// target set (the baseline) is kept whatever its age.
const frontRecordKeep = 60

// whole says whether a record is of a census that holds every part. Its
// reach says +collect= when it is narrowed, which an older client that
// rewrites the records (and drops Collected, a field it does not know)
// keeps.
func (r frontRecord) whole() bool {
	return r.Collected == "" && len(census.FacetsOfReach(r.Reach).Collect) == 0
}

func frontRecordsPath() string { return frontRecordsPathOf(callerID()) }

// frontRecordsPathOf is where the records of the caller with that id are.
func frontRecordsPathOf(caller string) string {
	root, err := censusRoot()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "front-"+autoPrefixOf(caller)+".json")
}

func loadFrontRecords() []frontRecord { return loadFrontRecordsOf(callerID()) }

// loadFrontRecordsOf is the records of the caller with that id: what a
// process that is not that caller (the harness gate) reads about it.
func loadFrontRecordsOf(caller string) []frontRecord {
	var rs []frontRecord
	if p := frontRecordsPathOf(caller); p != "" {
		if raw, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(raw, &rs) // unreadable: nothing to reuse, no baseline
		}
	}
	return rs
}

// updateFrontRecords changes the caller's records under a lock. An error
// means the records are as they were: the caller says so, because a record
// that is not written changes what answers later.
func updateFrontRecords(fn func([]frontRecord) []frontRecord) error {
	p := frontRecordsPath()
	if p == "" {
		return fmt.Errorf("no client state directory")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	unlock, err := lockState(p + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	rs := fn(loadFrontRecords())
	if over := len(rs) - frontRecordKeep; over > 0 {
		first := map[string]bool{}
		var kept []frontRecord
		for i, r := range rs {
			isFirst := !first[r.Key]
			first[r.Key] = true
			if isFirst || i >= over {
				kept = append(kept, r)
			}
		}
		rs = kept
	}
	raw, err := json.Marshal(rs)
	if err != nil {
		return err
	}
	if err := writePrivate(p, append(raw, '\n')); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

func recordFrontCensus(rs *resolved, flat string, doc census.Doc, narrowed string) {
	why := map[string]string{}
	for _, p := range rs.paths() {
		if w := rs.why(p); w != "" {
			why[p] = w
		}
	}
	refOf := map[string]string{}
	for _, h := range rs.hosts {
		refOf[h.spec.Host] = h.ref
	}
	rec := frontRecord{Key: rs.ft.key(), JSON: censusJSONOf(flat), Taken: doc.Taken(), Reach: doc.Reach,
		Refs: rs.refs(), Hosts: rs.hostsMap(), Paths: rs.paths(), Why: why, Collected: narrowed, Verb: frontVerb, RefOf: refOf}
	var markErr error
	err := updateFrontRecords(func(all []frontRecord) []frontRecord {
		// The baseline is the first WHOLE census of the targets: a narrowed
		// one holds nothing of the other parts, which would read as removed.
		first := narrowed == ""
		for _, r := range all {
			first = first && !(r.Key == rec.Key && r.whole())
		}
		if first {
			// The baseline: pruning never removes it (pruneCensus).
			markErr = writePrivate(baselineMark(rec.JSON), []byte(rec.Key+"\n"))
		}
		return append(all, rec)
	})
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "hauntty: warning: the census %s is saved but not recorded as yours (%s): it will not answer these targets again, and it is not the baseline hauntty changed compares with\n",
			shown(flat), oneLineErr(err))
	case markErr != nil:
		fmt.Fprintf(os.Stderr, "hauntty: warning: the census %s is your baseline for these targets, but the mark that keeps it from being pruned is not written (%s): once pruned, hauntty changed cannot compare with it\n",
			shown(flat), oneLineErr(markErr))
	}
}

// baselineMark is the file beside a census that keeps it from being pruned:
// it is somebody's baseline.
func baselineMark(file string) string {
	return strings.TrimSuffix(censusJSONOf(file), ".json") + ".baseline"
}

// baselineOf is the caller's FIRST full census of exactly these targets —
// also when its file is gone (`hauntty changed` then says so): never the
// next one in its place.
func baselineOf(key string) *frontRecord {
	for _, r := range loadFrontRecords() {
		if r.Key == key && r.whole() {
			r := r
			return &r
		}
	}
	return nil
}

// forgetBaseline drops every record of these targets whose baseline file is
// gone: the next full census of them is the new baseline. A drop that
// cannot be written is said: the records stay, and the next census is not
// the new baseline.
func forgetBaseline(key string) {
	err := updateFrontRecords(func(all []frontRecord) []frontRecord {
		var kept []frontRecord
		for _, r := range all {
			if r.Key != key {
				kept = append(kept, r)
				continue
			}
			osguard.Remove(baselineMark(r.JSON))
		}
		return kept
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "hauntty: warning: the records of the removed baseline are not dropped (%s): the next full census of these targets is not the new baseline until they are\n",
			oneLineErr(err))
	}
}

// markStale records that a change ran through these sessions: no census of
// the caller's that holds one of their machines answers a question again.
// Its caller, markChanged, says on stderr when the mark cannot be written.
func markStale(refs []string) error {
	return updateFrontRecords(func(all []frontRecord) []frontRecord {
		for i := range all {
			for _, r := range all[i].Refs {
				if slices.Contains(refs, r) {
					all[i].Stale = true
				}
			}
		}
		return all
	})
}

// savedFor is the caller's newest saved census of these targets, or of
// targets that cover them (coversTargets), that can answer the queries now:
// fresh, untouched by a change of the caller's, with every part and facet
// the queries need. A limit of 0 (or less) is "none may": --max-age 0 never
// answers from a saved census. A newer census that lacks a part (a narrowed
// one) does not hide an older one that has it; one that is too old ends the
// search, since every older one is older still.
func savedFor(ft *frontTargets, qs []*census.AskQuery, maxAge time.Duration, now time.Time) (*frontRecord, census.Doc, bool) {
	if maxAge <= 0 {
		return nil, census.Doc{}, false
	}
	recs := loadFrontRecords()
	key := ft.key()
next:
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Key != key && !coversTargets(r, ft) {
			continue
		}
		taken, err := time.Parse(time.RFC3339, r.Taken)
		if err != nil || now.Sub(taken) > maxAge {
			return nil, census.Doc{}, false
		}
		if _, _, changed := censusStale(r.JSON); r.Stale || changed || !fileExists(r.JSON) {
			continue
		}
		facets := census.FacetsOfReach(r.Reach)
		for _, q := range qs {
			if census.AskFacetError(q, facets, false) != nil {
				continue next
			}
		}
		doc, err := loadCensusDoc(r.JSON)
		if err != nil {
			continue
		}
		return &r, doc, true
	}
	return nil, census.Doc{}, false
}

// coversTargets says whether a saved census was taken on targets that
// include every machine of ft, so that it can answer about ft alone: each
// host of ft is a host of the census, as typed, and a target of it when ft
// names the host itself; each guest ft names is one the census listed and
// its targets named or matched; each pattern of ft is a pattern of the
// census, or the census took every guest of that host (*). A record
// without the session of each host (an older client's) covers only its
// own targets.
func coversTargets(r frontRecord, ft *frontTargets) bool {
	if r.RefOf == nil {
		return false
	}
	of, err := parseTargets(strings.Fields(r.Key), nil)
	if err != nil {
		return false
	}
	byToken := map[string]string{}
	for label, tok := range r.Hosts {
		byToken[tok] = label
	}
	listed := map[string]bool{}
	for _, p := range r.Paths {
		listed[p] = true
	}
	for _, h := range ft.Hosts {
		var oh *frontHost
		for _, x := range of.Hosts {
			if x.Host == h.Host {
				oh = x
			}
		}
		label := byToken[h.Host]
		if oh == nil || label == "" || h.Whole && !oh.Whole {
			return false
		}
		for _, g := range h.Guests {
			if !listed[label+"/"+g] || !slices.Contains(oh.Guests, g) && !globMatches(oh.Globs, g) {
				return false
			}
		}
		for _, p := range h.Globs {
			if !slices.Contains(oh.Globs, p) && !slices.Contains(oh.Globs, "*") {
				return false
			}
			hit := false
			for q := range listed {
				host, guest, ok := strings.Cut(q, "/")
				hit = hit || ok && host == label && globMatches([]string{p}, guest)
			}
			if !hit {
				return false // what matches nothing is refused by a collection, with its reason
			}
		}
	}
	return true
}

// globMatches says whether one of the guest patterns matches name, as
// --vm-match matches; no pattern matches nothing.
func globMatches(globs []string, name string) bool {
	return len(globs) > 0 && daemon.VMMatches(globs, name)
}

// resolvedOf is the list a saved census was taken on, or the part of it
// that ft names when the census covers more (coversTargets).
func resolvedOf(ft *frontTargets, r *frontRecord) *resolved {
	rs := &resolved{ft: ft, rootErr: map[string]string{}}
	byToken := map[string]string{}
	for label, tok := range r.Hosts {
		byToken[tok] = label
	}
	part := r.Key != ft.key()
	for i, h := range ft.Hosts {
		rh := &rHost{spec: h, label: byToken[h.Host], notRun: map[string]string{}}
		switch {
		case r.RefOf != nil:
			rh.ref = r.RefOf[h.Host]
		case i < len(r.Refs):
			rh.ref = r.Refs[i]
		}
		for _, p := range r.Paths {
			if host, guest, ok := strings.Cut(p, "/"); ok && host == rh.label {
				if part && !slices.Contains(h.Guests, guest) && !globMatches(h.Globs, guest) {
					continue // a machine of the census that this call does not name
				}
				rh.guests = append(rh.guests, guest)
				if w := r.Why[p]; w != "" {
					rh.notRun[guest] = w
				}
			}
		}
		rs.hosts = append(rs.hosts, rh)
	}
	return rs
}

// ------------------------------------------------------------------- ask

// frontAsk answers the queries about the targets: from the caller's saved
// census of the same targets when it covers them, else from a census taken
// now on the list. The first look at a set of targets is a full census (the
// baseline `hauntty changed` compares with); later ones collect only what
// the questions need, and are not saved.
func (o *frontOptions) frontAsk(ft *frontTargets, queries []string) error {
	// Each question on its own: one that cannot be answered as written is
	// answered by its refusal, in its place, and the others are answered.
	// It names no kind, so it adds nothing to what is collected.
	qs := census.ParseAsksEach(queries)
	for i, q := range qs {
		if q.Refusal() != nil {
			continue
		}
		var ae *census.AskError
		if _, err := census.ImpliedFacets([]*census.AskQuery{q}, census.Facets{}); errors.As(err, &ae) {
			qs[i] = census.RefusedAsk(q.Raw, ae)
		}
	}
	valid := census.Answerable(qs)
	if len(valid) == 0 {
		// Not one question to answer: refused before anything is connected.
		return askExit(aboutTargets(census.FirstRefusal(qs), ft), o.json)
	}
	queries = nil
	for _, q := range valid {
		queries = append(queries, q.Raw)
	}
	var err error
	oneShot = o.once
	defer o.connect.leaveNothing()
	defer func() { frontSource, frontCollected, frontVerb, frontFrom = "", "", "", "" }()
	frontVerb = "ask"
	var doc census.Doc
	var rs *resolved
	var saved string
	// A BMC question needs the machines' hardware identity, which a census
	// taken by an older build does not carry: such a census is collected again.
	if r, d, ok := savedFor(ft, valid, o.savedMaxAge(), time.Now()); ok && !o.once && (!census.AsksBMC(qs) || d.HasHWIdentity()) {
		doc, rs, saved = d, resolvedOf(ft, r), strings.TrimSuffix(r.JSON, ".json")+".flat"
		frontSource, frontCollected = "saved", ""
		if r.Key != ft.key() {
			frontFrom = r.Key
		}
		if t, err := time.Parse(time.RFC3339, r.Taken); err == nil {
			doc.Age = ageText(time.Since(t))
		}
	} else {
		if rs, err = o.frontResolve(ft); err != nil {
			return err
		}
		full := !o.once && baselineOf(ft.key()) == nil
		frontSource = "collected"
		if o.savedMaxAge() > 0 { // --max-age 0 asked for a fresh collection: nothing to note
			noteAskAgain(ft.key(), time.Now())
		}
		if doc, saved, err = o.frontCollect(rs, queries, collectModeOf(full), census.Facets{}); err != nil {
			return err
		}
	}
	res, err := frontAnswers(doc, rs, rs.paths(), qs, saved, o.level)
	if err != nil {
		return err
	}
	// The text the caller reads, and so the lines its handles name.
	fo := census.FactOpts{All: o.all, Compact: agentOut, Retry: ft.quoted()}
	if agentOut {
		fo.Budget = outputBudget()
	}
	var printed *census.FactOpts // the lines a handle names: the printed ones
	if !o.json && census.AskTextVersion(fo) != "v1" {
		printed = &fo
	}
	if !o.once {
		nameAnswers(&res, saved, rs.hostsMap(), printed)
	}
	for i := range res.Asks {
		res.Asks[i].Run = strings.ReplaceAll(res.Asks[i].Run, census.SameTargets, ft.quoted())
	}
	if o.json {
		printJSON(res)
	} else {
		// A query that is not answered as written is offered again about
		// the same targets.
		printSized(os.Stdout, func(w io.Writer) { census.WriteAsks(w, res, fo) })
		cutUnit, cutRemedy = "lines", "ask less in one call, or narrow a query"
	}
	if agentOut && !o.once && !res.Failed() {
		nextHint = askNext(res, printed)
	}
	switch {
	case res.Failed():
		return &ExitError{Code: 2, Silent: true}
	case len(rs.rootErr) > 0:
		return &ExitError{Code: 1, Silent: true}
	}
	return nil
}

// askNext is the step after an answer: a read-only look at exactly the
// machines of the first answer that names some, as its handle records them
// (printed: the lines as printed) — or nothing. A question is read-only, so
// its next step is too: a change is named only as what to send if the task
// is one, never as the step that follows an audit. A blind or vm answer
// is never one: its machines were not read, or are domains whose state may
// not let a command run in them, so the change would be refused.
func askNext(res census.AskResult, printed *census.FactOpts) string {
	for _, a := range res.Asks {
		if a.Handle == "" || a.Error != "" {
			continue
		}
		if q, err := census.ParseAsk(a.Query); err != nil || q.Kind == "blind" || q.Kind == "vm" {
			continue
		}
		if printed != nil {
			a = census.PrintedAnswer(a, *printed)
		}
		if len(answerMachines(a)) > 0 {
			return "hauntty run '{{" + a.Handle + "}}' --read-only '<command>'   (a closer look at exactly the machines of [" + a.Handle + "]; only if the task is a change: --change '<command>' --verify)"
		}
	}
	return ""
}

// ------------------------------------------------------------------- run

// frontRun runs the command on exactly the list.
func (o *frontOptions) frontRun(ft *frontTargets, command []string) error {
	oneShot = o.once
	defer o.connect.leaveNothing()
	rs, err := o.frontResolve(ft)
	if err != nil {
		return err
	}
	_, err = o.runOnList(rs, command)
	return err
}

// runOnList runs the command on the list and returns the rows of what ran
// (and of what could not). A change makes the caller's saved censuses of
// these sessions stale.
func (o *frontOptions) runOnList(rs *resolved, command []string) ([]eachResult, error) {
	scope, err := o.scope.scope() // --guest-parallel, checked before anything connected
	if err != nil {
		return nil, err
	}
	run, notRun := rs.split()
	if o.dryRun {
		printDryRun(run, notRun)
		if len(run) == 0 {
			return nil, &codedError{Code: "target_not_runnable", Msg: fmt.Sprintf("nothing would run: none of the %d machine(s) named can be run in (above)", len(notRun))}
		}
		if len(run) > 0 {
			// The step after a dry run is the run itself, on the same targets.
			// On several machines a run must say what the command is, so a
			// call that said neither is offered as read-only, with --change
			// named: a step that the change guard refuses is no step.
			o.dryRun = false
			undeclared := rs.ft.count() > 1 && !o.readOnly && !o.change
			o.readOnly = o.readOnly || undeclared
			if l := retryLine(strings.Fields(rs.ft.String())); l != "" {
				nextHint = l + "   (the same call, run)"
				if undeclared {
					nextHint = l + "   (the same call, run; --change instead of --read-only if it changes something)"
				}
			}
			o.readOnly = o.readOnly && !undeclared
			o.dryRun = true
		}
		return nil, nil
	}
	if len(run) == 0 {
		printNotRun(notRun)
		return nil, &codedError{Code: "target_not_runnable", Msg: fmt.Sprintf("nothing was run: none of the %d machine(s) named can be run in (above)", len(notRun))}
	}
	if o.change && !o.exec.json {
		fmt.Printf("# change on %d machine(s): %s\n", len(run), strings.Join(census.CompressMachines(run), " "))
		printNotRun(notRun)
	}
	if o.change {
		noteChange(o.verify != "", o.typed, rs.paths())
	}
	if !o.readOnly {
		// Not declared read-only: it may change something, so no census
		// taken through these sessions before it answers again.
		markChanged(rs.refs())
	}
	// The command goes through exec, with run's flags (o.exec). The
	// declaration travels with it: it is the command's first line, a
	// no-op, so the session records it with the command.
	x := *o.exec
	switch {
	case o.readOnly:
		x.declare = "hauntty run --read-only"
	case o.change:
		x.declare = "hauntty run --change"
	}
	x.queue = true // a busy session of your own is waited for, not refused; the header says for how long
	if len(rs.hosts) == 1 && rs.hosts[0].spec.Whole && len(rs.hosts[0].guests) == 0 {
		return runOneHost(&x, rs.hosts[0], command)
	}
	// A read on several machines waits a short time for each, so that one
	// machine that does not answer cannot hold the others (deadline.go).
	if o.readOnly && !o.timeoutSet && len(run) > 1 {
		x.timeout, x.fleetDefault = fleetReadTimeout, true
	}
	o.retryTimeout = longerDeadline(x.timeout)
	x.waitLonger = retryLine(strings.Fields(rs.ft.String()))
	o.retryTimeout = 0
	x.each, x.session, x.guests = strings.Join(rs.refs(), ","), "", rs.hasGuests()
	x.plan = func(targets []eachTarget) (*fanPlan, error) {
		fp, err := rs.fanPlan(targets)
		if err == nil && fp.Plan != nil {
			fp.Plan.scope.Parallel = scope.Parallel // --guest-parallel
		}
		return fp, err
	}
	// The sessions a one-shot opened are closed by the front door when the
	// call ends (frontRun). exec's own --once belongs to a --connect of its
	// own, which this call never has, so the fan-out runs with neither.
	x.connect = connectFlags{}
	if rs.hasGuests() && !x.json {
		fmt.Println("# guests run it over their guest agent, as root, with /bin/sh")
	}
	err = x.execute(command)
	if rs.hasGuests() {
		noteGuestLoop(commandText(command, o.exec.script), x.results)
	}
	// exec's own next step is a census of its sessions, wider than the
	// list: a run names none (after --verify, the proof names its own).
	nextHint = ""
	return x.results, err
}

// split is the list as two: the machines a command runs in, and the ones it
// cannot, with why.
func (rs *resolved) split() (run []string, notRun map[string]string) {
	notRun = map[string]string{}
	for _, p := range rs.paths() {
		if why := rs.why(p); why != "" {
			notRun[p] = why
			continue
		}
		run = append(run, p)
	}
	return run, notRun
}

func printNotRun(notRun map[string]string) {
	byWhy := map[string][]string{}
	for m, w := range notRun {
		byWhy[w] = append(byWhy[w], m)
	}
	whys := make([]string, 0, len(byWhy))
	for w := range byWhy {
		whys = append(whys, w)
	}
	sort.Strings(whys)
	for _, w := range whys {
		census.SortMachines(byWhy[w])
		fmt.Printf("# not run: %d   %s   reason=%s\n", len(byWhy[w]), strings.Join(census.CompressMachines(byWhy[w]), " "), census.FlatQuote(census.FlatNote(w)))
	}
}

func notRunRows(notRun map[string]string) []eachResult {
	var rows []eachResult
	for m, w := range notRun {
		rows = append(rows, eachResult{Target: m, Via: "front", ErrorCode: "not_runnable", Error: w})
	}
	sort.Slice(rows, func(i, j int) bool { return census.GuestLess(rows[i].Target, rows[j].Target) })
	return rows
}

// printDryRun is --dry-run: where it would run, where it could not.
func printDryRun(run []string, notRun map[string]string) {
	fmt.Printf("# hauntty run dry-run targets=%d unreachable=%d — nothing was run\n", len(run)+len(notRun), len(notRun))
	if len(run) > 0 {
		fmt.Println("on: " + strings.Join(census.CompressMachines(run), " "))
	}
	printNotRun(notRun)
}

// fanPlan is the list as runEach's plan: the hosts named whole, the guests
// that can be run in (from the guest lists the list was resolved against —
// nothing is listed again), and a row for every machine that cannot.
func (rs *resolved) fanPlan(targets []eachTarget) (*fanPlan, error) {
	fp := &fanPlan{Hosts: make([]bool, len(targets)), Guests: rs.hasGuests(), Sel: &fanSelection{Mode: "on"}}
	byRef := map[string]*rHost{}
	for _, h := range rs.hosts {
		byRef[h.ref] = h
	}
	for i, t := range targets {
		h := byRef[t.Ref]
		if h == nil {
			return nil, fmt.Errorf("internal: session %s is not on the list", t.Ref)
		}
		fp.Hosts[i] = h.spec.Whole && t.Err == nil && rs.why(h.label) == ""
	}
	_, notRun := rs.split()
	fp.Extra = notRunRows(notRun)
	if fp.Guests {
		// Never nil: a nil plan would be planned again, from flags.
		plan := &sweepPlan{scope: guestScope{}}
		var hyps []*sweepHyp
		if rs.plan != nil {
			plan.warnings, hyps = rs.plan.warnings, rs.plan.hyps
		}
		for _, h := range rs.hosts {
			if len(h.guests) == 0 {
				continue
			}
			listed := false
			for _, x := range hyps {
				listed = listed || h.t.Err == nil && x.sock == h.t.Sock && x.listErr == nil
			}
			if !listed {
				// Its session or its guest list failed: its guests are rows
				// (fp.Extra), and its coverage is unknown.
				fp.Cov = append(fp.Cov, census.Coverage{Hypervisor: h.label, ListFailed: true})
				continue
			}
			for _, x := range hyps {
				if x.sock != h.t.Sock || x.listErr != nil {
					continue
				}
				var run []string
				for _, g := range h.guests {
					if h.notRun[g] == "" {
						run = append(run, g)
					}
				}
				x.run, x.skipped, x.label = run, nil, h.label
				x.cov = census.Coverage{Hypervisor: h.label, Domains: len(h.guests), Ran: len(run),
					Skipped: len(h.guests) - len(run), Note: "only the machines named"}
				for _, g := range h.guests {
					if !strings.HasPrefix(h.notRun[g], "the domain is ") {
						x.cov.Running++
					}
				}
				plan.hyps = append(plan.hyps, x)
			}
		}
		fp.Plan = plan
	}
	fp.Sel.Targets = len(rs.paths())
	return fp, nil
}

// runOneHost runs the command on one host in the caller's session there,
// through exec's one-target path: `rc=… lines=…` and the output.
func runOneHost(x *execOptions, h *rHost, command []string) ([]eachResult, error) {
	if h.t.Err != nil {
		return []eachResult{*h.t.Err}, &codedError{Code: h.t.Err.ErrorCode, Msg: h.t.Err.Error, Hint: h.t.Err.Hint}
	}
	x.session, x.each = h.ref, ""
	err := x.execute(command)
	r := eachResult{Target: h.label, RC: x.lastRC, TimedOut: x.lastTimedOut}
	if r.RC == nil && err != nil {
		r.ErrorCode, r.Error = "exec_failed", err.Error()
	}
	return []eachResult{r}, err
}

// aboutTargets makes a refused query's remedy a front-door call on the same
// targets: the error is printed after the call, when nothing else says them.
func aboutTargets(err error, ft *frontTargets) error {
	var ae *census.AskError
	if errors.As(err, &ae) && ae.Run == "" && ae.Try != "" {
		ae.Run = "hauntty ask " + ft.quoted() + " " + shellQuote(ae.Try)
	}
	if ae != nil {
		ae.Run = strings.ReplaceAll(ae.Run, census.SameTargets, ft.quoted())
	}
	return err
}
