package census

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --diff: what changed between two censuses, as flat lines. The
// identity of a line is its machine path + kind + identity tokens (vm name,
// runtime/scope + container name (+ pod), proto + addr:port, unit scope +
// name, service namespace/name; a blind line is identity entirely), so a
// container that changed image or state is ONE "~" line naming the fields,
// not a remove plus an add.
//
// Three rules for a fleet's diff (ADR-0010):
//
//   - a machine that stopped being readable (a guest that shut off, an agent
//     that no longer answers, a host that was lost) is ONE line, and so is
//     one that became readable: its facts were not compared, and are not
//     listed as removed — "the failed unit is gone" must never be how a
//     machine that went dark reads;
//   - a fact that moves by itself (the registry's Drift: a health flag, a
//     balloon, a kernel-error counter) is not a change unless --volatile
//     asks, and the diff says how many it left out;
//   - on a fleet (DedupMin machines) identical changes are grouped:
//     one line per change with the machines it happened on.

// FlatChange is one line whose identity is in both censuses and whose
// fields differ.
type FlatChange struct {
	Key  string            `json:"key"`
	From map[string]string `json:"from"` // only the fields that changed ("" = absent)
	To   map[string]string `json:"to"`
	old  FlatEntry
	new  FlatEntry
}

// DiffReadability is a machine whose facts were not compared, because one of
// the two censuses did not read it.
type DiffReadability struct {
	Machine string `json:"machine"`
	Now     string `json:"now"`   // "unreadable" | "readable"
	Why     string `json:"why"`   // the vm line's change on its hypervisor, or the blind line's reason
	Facts   int    `json:"facts"` // lines of the census that DID read it: not compared
}

// DiffGroup is one distinct change and the machines it happened on.
type DiffGroup struct {
	Sign     string   `json:"sign"`   // "+" | "-" | "~"
	Change   string   `json:"change"` // the line without its machine (and, for "~", "=> field: old → new")
	Count    int      `json:"count"`
	Machines []string `json:"machines"`
}

// FlatDiff is what changed between two censuses, as flat lines.
type FlatDiff struct {
	Baseline      string       `json:"baseline"`                 // the file compared against
	BaselineTaken string       `json:"baseline_taken,omitempty"` // its census time
	Taken         string       `json:"taken,omitempty"`          // this census
	Saved         string       `json:"saved,omitempty"`          // where this census was saved (.flat)
	Added         []string     `json:"added"`
	Removed       []string     `json:"removed"`
	Changed       []FlatChange `json:"changed"`
	// Readability: machines one of the two censuses did not read. Their
	// lines are in none of added / removed / changed.
	Readability []DiffReadability `json:"readability,omitempty"`
	// NotCompared: machines of the targets (hauntty changed) that were read
	// neither in the baseline nor now, by reason. Nothing is known of them:
	// they are in none of added / removed / changed, and never "unchanged".
	NotCompared []DiffNotCompared `json:"not_compared,omitempty"`
	// Groups: the same changes, one entry per distinct change with its
	// machines (what the text prints for a fleet).
	Groups  []DiffGroup `json:"groups,omitempty"`
	Summary struct {
		Added   int `json:"added"`
		Removed int `json:"removed"`
		Changed int `json:"changed"`
		// Unreadable / Readable: machines that stopped / started being read.
		Unreadable int `json:"unreadable,omitempty"`
		Readable   int `json:"readable,omitempty"`
		// NotCompared counts the machines of NotCompared.
		NotCompared int `json:"not_compared,omitempty"`
		// VolatileSkipped: changes of fields that move by themselves, not
		// reported (--volatile reports them).
		VolatileSkipped int `json:"volatile_skipped,omitempty"`
	} `json:"summary"`
	// Note says what was deliberately not compared: a baseline saved without
	// machine facts has no os/kernel/init/pkg/tier/user/enabled/cur_mib, and
	// their appearance is a change of the census, not of the estate.
	Note string `json:"note,omitempty"`

	added, removed []FlatEntry
	drifted        map[string]bool // the fields the volatile rule left out
}

// DiffOpts shapes a comparison.
type DiffOpts struct {
	Volatile bool // --volatile: also report fields that move by themselves, and readings
}

// machineFactFields are the flat fields that came with the machine facts,
// on lines that existed before them. Against a baseline machine saved
// without them (its machine line names no os=), their first appearance is
// not reported as a change — otherwise the first --diff after upgrading
// would mark every port, unit and machine of an unchanged estate.
var machineFactFields = map[string]bool{"os": true, "kernel": true, "init": true, "pkg": true, "user": true, "enabled": true, "cur_mib": true, "tier": true}

// legacyPaths are the machine paths of a flat view whose census was saved
// without machine facts: a censused machine line with no os= field.
func legacyPaths(es []FlatEntry) map[string]bool {
	out := map[string]bool{}
	for _, e := range es {
		if e.Kind == "machine" && e.Field("os") == "" && e.Field("censused") != "false" {
			out[e.Path] = true
		}
	}
	return out
}

// keyedEntries indexes entries by identity; a repeated identity (two
// listeners on one address, say) gets "#2", "#3"… in line order.
func keyedEntries(es []FlatEntry) (map[string]FlatEntry, []string) {
	m := map[string]FlatEntry{}
	var order []string
	seen := map[string]int{}
	for _, e := range es {
		k := e.identity()
		seen[k]++
		if n := seen[k]; n > 1 {
			k = fmt.Sprintf("%s#%d", k, n)
		}
		m[k] = e
		order = append(order, k)
	}
	return m, order
}

// ReadMachines maps every machine path of a flat view to whether its
// contents were read (a machine line without censused=false).
func ReadMachines(es []FlatEntry) map[string]bool {
	out := map[string]bool{}
	for _, e := range es {
		if e.Kind == "machine" {
			out[e.Path] = e.Field("censused") != "false"
		}
	}
	return out
}

// vmLineOf finds the vm line that describes the machine at path, on its
// hypervisor.
func vmLineOf(es map[string][]FlatEntry, path string) (FlatEntry, bool) {
	i := strings.LastIndexByte(path, '/')
	if i < 0 {
		return FlatEntry{}, false
	}
	for _, e := range es[path[:i]] {
		if e.Kind == "vm" && len(e.ID) > 0 && e.ID[0] == path[i+1:] {
			return e, true
		}
	}
	return FlatEntry{}, false
}

// BlindReason is the first blind line of a machine, as text.
func BlindReason(es []FlatEntry) string {
	for _, e := range es {
		if e.Kind == "blind" {
			area := strings.Join(e.ID, " ")
			if area == "census" || area == "" {
				return e.Note
			}
			return area + ": " + e.Note
		}
	}
	return ""
}

// vmExplains are the vm fields that only follow from a guest being (or not
// being) read: when nothing else changed on the vm line, the machine's
// readability line says it all.
var vmExplains = map[string]bool{"state": true, "agent": true, "nested": true, "note": true, "info": true, "ips": true, "cur_mib": true}

// unreadAtBoth is every machine path read at neither look: unread at both,
// or unread at one and absent from the other.
func unreadAtBoth(old, cur []FlatEntry) map[string]bool {
	oldRead, curRead := ReadMachines(old), ReadMachines(cur)
	out := map[string]bool{}
	for p, r := range oldRead {
		if !r && !curRead[p] {
			out[p] = true
		}
	}
	for p, r := range curRead {
		if !r && !oldRead[p] {
			out[p] = true
		}
	}
	return out
}

// unreadVMFields are the vm fields that only say why a guest's contents
// were (not) read: for a guest read at neither look they are its reason,
// not a change of the domain.
var unreadVMFields = map[string]bool{"agent": true, "nested": true, "note": true, "info": true}

// readability finds the machines one census read and the other did not, why,
// and the vm lines that only repeat it. An ancestor that changed readability
// covers its guests: they are reported once, under its name.
func readability(old, cur []FlatEntry) (out []DiffReadability, skip map[string]bool, explained map[string]bool) {
	byPath := func(es []FlatEntry) map[string][]FlatEntry {
		m := map[string][]FlatEntry{}
		for _, e := range es {
			m[e.Path] = append(m[e.Path], e)
		}
		return m
	}
	oldBy, curBy := byPath(old), byPath(cur)
	oldRead, curRead := ReadMachines(old), ReadMachines(cur)
	skip, explained = map[string]bool{}, map[string]bool{}
	var paths []string
	for p := range oldRead {
		paths = append(paths, p)
	}
	for p := range curRead {
		if _, ok := oldRead[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths) // an ancestor sorts before what is under it
	now := map[string]string{}
	facts := func(es []FlatEntry) int {
		n := 0
		for _, e := range es {
			if e.Kind != "machine" && e.Kind != "blind" && !derivedKind(e.Kind) {
				n++
			}
		}
		return n
	}
	for _, p := range paths {
		was, is := oldRead[p], curRead[p]
		if was == is {
			continue
		}
		r := DiffReadability{Machine: p, Now: "unreadable", Facts: facts(oldBy[p])}
		if is {
			r.Now, r.Facts = "readable", facts(curBy[p])
		}
		skip[p] = true
		// Under a machine that itself changed the same way: one cause.
		for a := p; strings.Contains(a, "/"); {
			a = a[:strings.LastIndexByte(a, '/')]
			if now[a] == r.Now {
				r.Why = "under " + a + ", which is " + r.Now + " now"
				break
			}
		}
		now[p] = r.Now
		if r.Why == "" {
			ov, hadVM := vmLineOf(oldBy, p)
			nv, hasVM := vmLineOf(curBy, p)
			switch {
			case hadVM && hasVM:
				from, to := changedFieldsOpts(ov, nv, DiffOpts{Volatile: true})
				for _, k := range []string{"state", "agent"} {
					if _, ok := from[k]; ok {
						r.Why = fmt.Sprintf("vm %s: %s → %s", k, dashIfEmpty(from[k]), dashIfEmpty(to[k]))
						break
					}
				}
				only := true
				for k := range from {
					only = only && vmExplains[k]
				}
				if only && len(from) > 0 {
					explained[ov.identity()] = true
				}
			case hadVM && r.Now == "unreadable":
				r.Why = "its domain is no longer listed"
				explained[ov.identity()] = true
			case hasVM && r.Now == "readable":
				r.Why = "a domain that was not in the baseline"
				explained[nv.identity()] = true
			}
		}
		if r.Why == "" {
			switch reason := BlindReason(curBy[p]); {
			case r.Now == "unreadable" && reason != "":
				r.Why = reason
			case r.Now == "unreadable":
				r.Why = "it is not in this census"
			default:
				r.Why = "was: " + firstNonEmpty(BlindReason(oldBy[p]), "not in the baseline")
			}
		}
		out = append(out, r)
	}
	// What went dark first: it is what a reader must not miss.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Now > out[j].Now })
	return out, skip, explained
}

// diffFlat compares two flat views with the default rules.
// diffKindArea is the part of the census a kind of line comes from.
var diffKindArea = map[string]string{"port": "ports", "ctr": "containers", "unit": "units", "vm": "vms",
	"pkg": "packages", "kerr": "kernel", "health": "health", "gpu": "gpus", "gpu-mig": "gpus", "svc": "k8s"}

// diffLineArea is the part of the census a line is read from: a package
// inside a container is read through the container, not with the machine's
// own packages.
func diffLineArea(e FlatEntry) string {
	if e.Kind == "pkg" && e.Field("ctr") != "" {
		return "packages/containers"
	}
	return diffKindArea[e.Kind]
}

// diffFacetFields are the fields of a kind that a facet of the census
// (facetOf) states, by facet: they are compared only where the facet was
// read on both sides.
var diffFacetFields = map[string]map[string][]string{"ctr": {
	"containers/os":             {"os", "pkg"},
	protocol.ContainerStateArea: {"restarts", "restart", "exit", "ip", "net"},
}, "vm": {
	protocol.GuestGPUArea: {"guest_has_gpu", "guest_gpu_type"},
}}

// diffAreas are the parts and facets a blind line can leave unread.
func diffAreas() []string {
	var out []string
	for _, a := range diffKindArea {
		out = append(out, a)
	}
	for facet := range facetOf {
		out = append(out, facet)
	}
	return out
}

// blindParts is, per machine, the parts of the census its blind lines say
// were not read.
func blindParts(es []FlatEntry) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, e := range es {
		if e.Kind != "blind" || len(e.ID) == 0 {
			continue
		}
		for _, area := range diffAreas() {
			if blindCovers(e.ID[0], area) {
				if out[e.Path] == nil {
					out[e.Path] = map[string]bool{}
				}
				out[e.Path][area] = true
			}
		}
	}
	return out
}

// DiffFlat is the diff of two censuses' lines with the default options.
func DiffFlat(old, cur []FlatEntry) FlatDiff { return DiffFlatOpts(old, cur, DiffOpts{}) }

// DiffFlatOpts compares two flat views.
func DiffFlatOpts(old, cur []FlatEntry, o DiffOpts) FlatDiff {
	d := FlatDiff{Added: []string{}, Removed: []string{}, Changed: []FlatChange{}, drifted: map[string]bool{}}
	var skip, explained map[string]bool
	d.Readability, skip, explained = readability(old, cur)
	for _, r := range d.Readability {
		if r.Now == "unreadable" {
			d.Summary.Unreadable++
		} else {
			d.Summary.Readable++
		}
	}
	unreadBoth := unreadAtBoth(old, cur)
	skip = machinesNotCompared(old, cur, skip, unreadBoth)
	om, oorder := keyedEntries(old)
	nm, norder := keyedEntries(cur)
	legacy, skipped := legacyPaths(old), map[string]bool{}
	parts := newDiffBlindParts(old, cur)
	for _, k := range oorder {
		o := om[k]
		if derivedKind(o.Kind) || skip[o.Path] || explained[o.identity()] {
			continue
		}
		if _, ok := nm[k]; !ok {
			if parts.notCompared(o) {
				continue
			}
			d.Removed = append(d.Removed, o.String())
			d.removed = append(d.removed, o)
		}
	}
	for _, k := range norder {
		n := nm[k]
		if derivedKind(n.Kind) || skip[n.Path] || explained[n.identity()] {
			// A count line follows from the lines beside it, and those are
			// compared: one change in the estate is one line of the diff.
			continue
		}
		old, ok := om[k]
		if !ok {
			if parts.notCompared(n) {
				continue
			}
			d.Added = append(d.Added, n.String())
			d.added = append(d.added, n)
			continue
		}
		from, to := changedFieldsOpts(old, n, DiffOpts{Volatile: true})
		parts.dropFacets(n, from, to)
		if n.Kind == "ctr" {
			dropUnreadCtrState(old, n, from, to)
		}
		if n.Kind == "vm" {
			dropUnreadVMGPU(old, n, from, to)
		}
		if n.Kind == "vm" && len(n.ID) > 0 && unreadBoth[n.Path+"/"+n.ID[0]] {
			for f := range unreadVMFields {
				delete(from, f)
				delete(to, f)
			}
		}
		if legacy[old.Path] {
			for f := range from {
				if machineFactFields[f] && from[f] == "" {
					delete(from, f)
					delete(to, f)
					skipped[old.Path] = true
				}
			}
		}
		if !o.Volatile {
			d.dropVolatile(old.Kind, from, to)
		}
		if len(from) > 0 {
			d.Changed = append(d.Changed, FlatChange{Key: k, From: from, To: to, old: old, new: n})
		}
	}
	parts.flush(&d)
	d.Summary.Added, d.Summary.Removed, d.Summary.Changed = len(d.Added), len(d.Removed), len(d.Changed)
	if len(skipped) > 0 {
		d.Note = fmt.Sprintf("the baseline was saved without machine facts on %d machine(s): os, kernel, init, pkg, tier, user, enabled and cur_mib are new fields there and were not compared", len(skipped))
	}
	d.Groups = diffGroups(d)
	return d
}

// machinesNotCompared maps every machine path of either view to whether it
// is left out of the comparison. A machine whose readability changed
// (changed) is not compared — and neither is anything under it: a guest
// that was already unread before its hypervisor was lost has nothing to say
// about what changed. So is a machine read at neither look (unreadBoth:
// unread then and now, or unread at one look and absent at the other):
// nothing is known of it, and a change of the REASON it could not be read
// is not a change of the machine. Its reason is said where it is listed as
// not compared (hauntty changed), never as a +/- blind line; and the fields
// of its vm line that only say why it was unread are not a change either.
func machinesNotCompared(old, cur []FlatEntry, changed, unreadBoth map[string]bool) map[string]bool {
	direct := changed
	for p := range unreadBoth {
		direct[p] = true
	}
	skip := map[string]bool{}
	cover := func(path string) {
		if _, ok := skip[path]; ok {
			return
		}
		v := direct[path]
		for a := path; !v && strings.Contains(a, "/"); {
			a = a[:strings.LastIndexByte(a, '/')]
			v = direct[a]
		}
		skip[path] = v
	}
	for _, e := range old {
		cover(e.Path)
	}
	for _, e := range cur {
		cover(e.Path)
	}
	return skip
}

// diffBlindParts tracks the parts of the census that one side could not read
// on a machine (a blind line over it on that side only). Such a part is not
// compared there: a line missing from it is "not read", never "removed" —
// nor "added" when it became readable. One readability line per machine and
// part says so.
type diffBlindParts struct {
	oldBlind, curBlind map[string]map[string]bool
	unreadPart         map[string]*DiffReadability // machine \x00 area → its line
}

func newDiffBlindParts(old, cur []FlatEntry) *diffBlindParts {
	return &diffBlindParts{oldBlind: blindParts(old), curBlind: blindParts(cur), unreadPart: map[string]*DiffReadability{}}
}

// notCompared says whether e lies in a part read on one side only, and
// counts it on that part's readability line.
func (p *diffBlindParts) notCompared(e FlatEntry) bool {
	return p.readOnOneSide(e.Path, diffLineArea(e))
}

// dropUnreadCtrState removes from a change of a ctr line the state fields
// read on one side only: against a census taken before them, or read from a
// source that does not give them (a container store; crictl, which gives
// the count alone), their appearance is a change of the census, not of the
// container. A count read on both sides is compared — one that grew is the
// change a crash loop makes.
func dropUnreadCtrState(o, n FlatEntry, from, to map[string]string) {
	for _, full := range []bool{false, true} {
		if ctrStateRead(o, full) == ctrStateRead(n, full) {
			continue
		}
		for f := range ctrStateFields {
			if !full || f != "restarts" {
				delete(from, f)
				delete(to, f)
			}
		}
	}
}

// dropUnreadVMGPU removes from a change of a vm line the guest GPU fields
// read on one side only: against a census that did not read them (taken
// without --health, or a definition libvirt would not give), their
// appearance is a change of the census, not of the domain. Read on both
// sides, they are compared.
func dropUnreadVMGPU(o, n FlatEntry, from, to map[string]string) {
	if vmGPURead(o) == vmGPURead(n) {
		return
	}
	for f := range vmGPUFields {
		delete(from, f)
		delete(to, f)
	}
}

// dropFacets removes from a change of e the fields of a facet read on one
// side only, and counts them on that facet's readability line.
func (p *diffBlindParts) dropFacets(e FlatEntry, from, to map[string]string) {
	for facet, fields := range diffFacetFields[e.Kind] {
		dropped := false
		for _, f := range fields {
			_, inFrom := from[f]
			dropped = dropped || inFrom
		}
		if !dropped || !p.readOnOneSide(e.Path, facet) {
			continue
		}
		for _, f := range fields {
			delete(from, f)
			delete(to, f)
		}
	}
}

// readOnOneSide says whether area was read on machine on one side only,
// and if so counts one fact on its readability line.
func (p *diffBlindParts) readOnOneSide(machine, area string) bool {
	if area == "" {
		return false
	}
	was, is := p.oldBlind[machine][area], p.curBlind[machine][area]
	if was == is {
		return false
	}
	key := machine + "\x00" + area
	r := p.unreadPart[key]
	if r == nil {
		r = &DiffReadability{Machine: machine, Now: "unreadable", Why: area + " could not be read now"}
		if was {
			r.Now, r.Why = "readable", area+" could not be read then"
		}
		p.unreadPart[key] = r
	}
	r.Facts++
	return true
}

// flush appends the readability lines of the parts, by machine and part,
// to d and counts them in its summary.
func (p *diffBlindParts) flush(d *FlatDiff) {
	keys := make([]string, 0, len(p.unreadPart))
	for k := range p.unreadPart {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := p.unreadPart[k]
		d.Readability = append(d.Readability, *r)
		if r.Now == "unreadable" {
			d.Summary.Unreadable++
		} else {
			d.Summary.Readable++
		}
	}
}

// dropVolatile removes from a change the fields of kind that move by
// themselves; a drift field is counted as skipped and recorded in drifted.
func (d *FlatDiff) dropVolatile(kind string, from, to map[string]string) {
	for f := range from {
		if spec := kindOf(kind).Field(f); spec != nil && (spec.Drift || spec.Class == classVolatile) {
			if spec.Drift {
				d.Summary.VolatileSkipped++
				d.drifted[kind+" "+f] = true
			}
			delete(from, f)
			delete(to, f)
		}
	}
}

// derivedKind: a kind computed from the machine's other lines (count).
func derivedKind(kind string) bool {
	k := kindOf(kind)
	return k != nil && k.Derived
}

// bothOrNone are the fields compared only when both looks have one: absent
// on one side means it was not read there (the process or its cgroup was
// not readable), or that census predates the field — not that it changed.
// A listener that really moved also changes its unit=, which is compared.
var bothOrNone = map[string]bool{"port origin": true}

// changedFieldsOpts returns the old and new values of every field that
// differs. A derived field is never a change (the line it follows from is
// compared); a reading is one only with Volatile.
func changedFieldsOpts(o, n FlatEntry, opts DiffOpts) (map[string]string, map[string]string) {
	from, to := map[string]string{}, map[string]string{}
	keys := map[string]bool{}
	for _, f := range o.Fields {
		keys[f.K] = true
	}
	for _, f := range n.Fields {
		keys[f.K] = true
	}
	for k := range keys {
		// A reading (the registry's volatile class: every number of a
		// health or GPU line) is never a change; neither is a derived field
		// (a port's ctr=): the container line it follows from is compared.
		if c := fieldClassOf(o.Kind, k); c == classVolatile && !opts.Volatile || c == classDerived {
			continue
		}
		if a, b := o.Field(k), n.Field(k); bothOrNone[o.Kind+" "+k] && (a == "" || b == "") {
			continue
		}
		if a, b := o.Field(k), n.Field(k); a != b {
			from[k], to[k] = a, b
		}
	}
	// A descriptive positional token (a card's name) is compared like a
	// field, under its registry name.
	if spec := kindOf(o.Kind); spec != nil {
		at := func(e FlatEntry, i int) string {
			if i < len(e.ID) {
				return e.ID[i]
			}
			return ""
		}
		for i, p := range spec.Pos {
			if p.Class == classIdentity {
				continue
			}
			if a, b := at(o, i), at(n, i); a != b {
				from[p.Name], to[p.Name] = a, b
			}
		}
	}
	if len(from) == 0 {
		return nil, nil
	}
	return from, to
}

// changeText is "state: running → exited; image: a → b" ("-" = absent).
func changeText(c FlatChange) string {
	keys := make([]string, 0, len(c.From))
	for k := range c.From {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s: %s → %s", k, dashIfEmpty(c.From[k]), dashIfEmpty(c.To[k]))
	}
	return strings.Join(parts, "; ")
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return FlatQuote(s)
}

// lineSansMachine is a flat line without its machine path: what identical
// changes on different machines share. A fact that only names its machine
// (an address) is reduced as the by-fact view reduces it, so the same
// container published on each guest's own address is still one change.
func lineSansMachine(e FlatEntry) string {
	if spec := kindOf(e.Kind); spec != nil && spec.Facts == factsLine {
		if fs := factsOf(e); len(fs) == 1 {
			return fs[0].String()
		}
	}
	return strings.TrimPrefix(e.String(), FlatQuote(e.Path)+" ")
}

// entitySansMachine is what a changed line IS, without its machine: the
// kind and its identity.
func entitySansMachine(e FlatEntry) string {
	return strings.TrimPrefix(e.identity(), e.Path+" ")
}

// diffGroups folds a diff into one entry per distinct change.
func diffGroups(d FlatDiff) []DiffGroup {
	type key struct{ sign, change string }
	machines := map[key]map[string]bool{}
	add := func(sign, change, machine string) {
		k := key{sign, change}
		if machines[k] == nil {
			machines[k] = map[string]bool{}
		}
		machines[k][machine] = true
	}
	for _, e := range d.removed {
		add("-", lineSansMachine(e), e.Path)
	}
	for _, e := range d.added {
		add("+", lineSansMachine(e), e.Path)
	}
	for _, c := range d.Changed {
		add("~", entitySansMachine(c.old)+" => "+changeText(c), c.old.Path)
	}
	out := make([]DiffGroup, 0, len(machines))
	for k, ms := range machines {
		out = append(out, DiffGroup{Sign: k.sign, Change: k.change, Count: len(ms), Machines: sortedKeys(ms)})
	}
	order := map[string]int{"-": 0, "+": 1, "~": 2}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Sign != b.Sign {
			return order[a.Sign] < order[b.Sign]
		}
		return a.Change < b.Change
	})
	return out
}

// DiffTextOpts shapes the text of a diff.
type DiffTextOpts struct {
	FullNames bool // machine lists written out (grouped text)
	Compact   bool // the header names no file (hauntty changed, agent profile)
}

func diffHeader(d FlatDiff, o DiffTextOpts) string {
	if o.Compact {
		// The agent profile's `changed`: the times; the files are in --json.
		return fmt.Sprintf("# hauntty census diff %s baseline_taken=%s taken=%s", flatVersion, firstNonEmpty(d.BaselineTaken, "-"), firstNonEmpty(d.Taken, "-"))
	}
	return fmt.Sprintf("# hauntty census diff %s baseline=%s baseline_taken=%s taken=%s saved=%s",
		flatVersion, firstNonEmpty(d.Baseline, "-"), firstNonEmpty(d.BaselineTaken, "-"), firstNonEmpty(d.Taken, "-"), firstNonEmpty(d.Saved, "-"))
}

// DiffNotCompared is machines not compared, and why.
type DiffNotCompared struct {
	Reason   string   `json:"reason"`        // why, now
	Was      string   `json:"was,omitempty"` // why, at the baseline, when that was another reason
	Machines []string `json:"machines"`
}

// diffFooter is the closing lines: what was left out and why, then the
// counts.
func diffFooter(w io.Writer, d FlatDiff) {
	if d.Note != "" {
		fmt.Fprintln(w, "# "+d.Note)
	}
	if n := d.Summary.VolatileSkipped; n > 0 {
		fmt.Fprintf(w, "# %d change(s) of fields that move by themselves are not shown (%s): the same call with --volatile shows them\n", n, strings.Join(sortedKeys(d.drifted), ", "))
	}
	if n := d.Summary.NotCompared; n > 0 {
		var all []string
		for _, nc := range d.NotCompared {
			all = append(all, nc.Machines...)
		}
		SortMachines(all)
		fmt.Fprintf(w, "not compared: %d   %s   (read neither at the baseline nor now: never report them as unchanged — say so)\n", n, strings.Join(CompressMachines(all), " "))
		for _, nc := range d.NotCompared {
			was := ""
			if nc.Was != "" {
				was = fmt.Sprintf(" (was: %s)", FlatQuote(FlatNote(nc.Was)))
			}
			fmt.Fprintf(w, "  not compared reason=%s%s: %d   %s\n", FlatQuote(FlatNote(nc.Reason)), was, len(nc.Machines), strings.Join(CompressMachines(nc.Machines), " "))
		}
	}
	fmt.Fprintf(w, "-- %d added, %d removed, %d changed", d.Summary.Added, d.Summary.Removed, d.Summary.Changed)
	if n := d.Summary.NotCompared; n > 0 {
		fmt.Fprintf(w, ", %d machine(s) not compared", n)
	}
	if d.Summary.Unreadable > 0 {
		fmt.Fprintf(w, ", %d machine(s) unreadable now (their facts were not compared: never report them as fixed or clean)", d.Summary.Unreadable)
	}
	if d.Summary.Readable > 0 {
		fmt.Fprintf(w, ", %d machine(s) readable now", d.Summary.Readable)
	}
	fmt.Fprintln(w)
}

func readabilitySign(r DiffReadability) string {
	if r.Now == "readable" {
		return "+"
	}
	return "-"
}

// WriteDiffText prints the diff one line per change: a header, a line per
// machine that stopped or started being readable, "- " removed, "+ " added,
// "~ <old line> => <changes>", then the count line.
func WriteDiffText(w io.Writer, d FlatDiff, o DiffTextOpts) {
	fmt.Fprintln(w, diffHeader(d, o))
	for _, r := range d.Readability {
		fmt.Fprintf(w, "%s %s %s now (%s): %d facts not compared\n", readabilitySign(r), FlatQuote(r.Machine), r.Now, r.Why, r.Facts)
	}
	for _, l := range d.Removed {
		fmt.Fprintln(w, "- "+l)
	}
	for _, l := range d.Added {
		fmt.Fprintln(w, "+ "+l)
	}
	for _, c := range d.Changed {
		fmt.Fprintf(w, "~ %s => %s\n", c.old.String(), changeText(c))
	}
	diffFooter(w, d)
}

// WriteDiffGrouped prints the diff of a fleet: one line per distinct change
// with the machines it happened on, most machines first —
//
//	31 ~ unit system logship.service => enabled: enabled → disabled; state: active → inactive   on: hv1/vm-{010,…}
//	 2 - unreadable now (vm state: running → "shut off"): 14 facts not compared   on: hv2/vm-{028,041}
//
// so "what changed" is a handful of lines and "did it land everywhere" is
// one of them. Machines that stopped being readable come first.
func WriteDiffGrouped(w io.Writer, d FlatDiff, o DiffTextOpts) {
	fmt.Fprintln(w, diffHeader(d, o))
	fmt.Fprintln(w, "# one line per distinct change: <machines> <+|-|~> <the line without its machine>   on: <machines> (--flat: one line per machine and change)")
	type rgroup struct {
		sign, now, why string
		facts          int
		machines       []string
	}
	var rgroups []*rgroup
	byWhy := map[string]*rgroup{}
	for _, r := range d.Readability {
		k := r.Now + " " + r.Why
		if byWhy[k] == nil {
			byWhy[k] = &rgroup{sign: readabilitySign(r), now: r.Now, why: r.Why}
			rgroups = append(rgroups, byWhy[k])
		}
		byWhy[k].facts += r.Facts
		byWhy[k].machines = append(byWhy[k].machines, r.Machine)
	}
	width := 1
	for _, g := range d.Groups {
		if n := len(fmt.Sprint(g.Count)); n > width {
			width = n
		}
	}
	for _, g := range rgroups {
		if n := len(fmt.Sprint(len(g.machines))); n > width {
			width = n
		}
	}
	fo := FactOpts{FullNames: o.FullNames}
	for _, g := range rgroups {
		fmt.Fprintf(w, "%*d %s %s now (%s): %d facts not compared   on: %s\n", width, len(g.machines), g.sign, g.now, g.why, g.facts, machineList(g.machines, fo))
	}
	for _, g := range d.Groups {
		fmt.Fprintf(w, "%*d %s %s   on: %s\n", width, g.Count, g.Sign, g.Change, machineList(g.Machines, fo))
	}
	diffFooter(w, d)
}
