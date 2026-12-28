package census

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
)

// inventory --by-fact: the census inverted — one line per distinct
// FACT, with the machines that have it.
//
// On guests built from one image most flat lines repeat a fact seen on
// another guest, so an agent reading the flat view re-reads the same
// resolver, the same sshd and the same openssl once per guest to find the
// few guests that differ. This view prints each fact once and says where:
//
//	242/248 port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo
//	 19/248 port tcp/4444 nc unit=metrics-agent.service user=root bind=any   on: n02/qa-n02-014 n02/qa-n02-028 …
//	203/248 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg   except: n02/qa-n02-006 …
//	  6     blind contents not censused — agent not answering   on: n02/qa-n02-009 …
//
// It is a VIEW over the flat entries: the probing is unchanged (every guest
// is still visited), the saved census stays complete, and --diff keeps
// comparing full records. Dedup the output, never the probing.

// DedupMin is how many machines make a fleet: from this many the
// by-fact view is a census's default view, an answer picks the deepest level
// that has this many, and a diff groups its changes.
const DedupMin = 3

const factVersion = "v1"

// factCompactVersion is the version of the DEFAULT by-fact text: a
// majority line may print no list although
// it is not on every machine (the lines beside it name the others), and a
// machine list that repeats is written once and labelled. Both change what
// a v1 reader would conclude from a line, so by ADR-0009 the header says v2.
// --all prints the v1 grammar, and says v1.
const factCompactVersion = "v2"

// factWildcardMin is how many facts must differ in one field only before
// they are printed as one line with that field as "*".
const factWildcardMin = 5

// A wildcard never replaces a field the registry marks NoWild — what a thing
// IS: its image, its unit, its package version, a card's placement. (The
// entity's name is positional, and positional tokens are never fields.)
func factNeverWild(kind, field string) bool {
	f := kindOf(kind).Field(field)
	return f != nil && f.NoWild
}

// fact is one normalized entity line, without its machine.
type fact struct {
	kind   string
	ids    []string
	fields []FlatField
	note   string // blind: the sentence
}

func (f fact) String() string {
	var b strings.Builder
	b.WriteString(f.kind)
	for _, id := range f.ids {
		b.WriteByte(' ')
		b.WriteString(FlatQuote(id))
	}
	for _, fl := range f.fields {
		b.WriteByte(' ')
		b.WriteString(fl.K)
		if fl.V == factSet {
			continue // a bare token: "kerr>0"
		}
		b.WriteByte('=')
		if strings.HasPrefix(fl.V, "*(") {
			b.WriteString(fl.V) // a wildcard is not a value to quote
		} else {
			b.WriteString(FlatQuote(fl.V))
		}
	}
	if f.note != "" {
		b.WriteByte(' ')
		b.WriteString(f.note)
	}
	return b.String()
}

// factSet marks a field that is a bare token, not key=value.
const factSet = "\x00set"

// FactLine is one printed line: a fact and the machines that have it.
type FactLine struct {
	Count  int      `json:"count"`
	Of     int      `json:"of,omitempty"`     // the denominator; absent for a blind fact
	Fact   string   `json:"fact"`             // the line's text
	Blind  bool     `json:"blind,omitempty"`  // something the census could not see
	On     []string `json:"on,omitempty"`     // the machines that have it (a minority, or a blind fact)
	Except []string `json:"except,omitempty"` // the machines that do NOT (when most have it)

	f fact // the fact itself, for the rules of the default text
}

// FactLevel is the machines of one depth: hosts with hosts, guests with guests.
type FactLevel struct {
	Depth   int        `json:"depth"`             // 0 = the hosts named to the census
	Name    string     `json:"level"`             // "hosts" | "guests" | "guests/2" …
	Read    int        `json:"read"`              // machines whose contents were read
	Unread  int        `json:"unread"`            // machines that were not (they appear only in blind facts)
	Domains int        `json:"domains,omitempty"` // libvirt domains listed at this level (the denominator of vm facts)
	Facts   []FactLine `json:"facts"`

	// machines is each machine of the level on its own — what the text view
	// prints instead of facts when the level is too small to deduplicate.
	machines []factMachine
	// totals is the level's own sums: "# <level> totals …".
	totals FlatEntry
	// Summaries are the "# <kind>: …" lines of the default text: what
	// the null facts that are not listed add up to.
	summaries []string
}

// factMachine is one machine of a level, on its own: what the census could
// not see there, what is flagged, and its counts.
type factMachine struct {
	path   string
	read   bool
	lines  []string  // its blind lines and its flagged health / gpu lines, as flat lines
	totals FlatEntry // its totals line
}

// FactView is the whole view.
type FactView struct {
	Taken    string      `json:"taken,omitempty"`
	Saved    string      `json:"saved,omitempty"`
	Reach    string      `json:"reach,omitempty"`
	Machines int         `json:"machines"`
	Complete bool        `json:"complete"` // no blind spot anywhere
	Read     int         `json:"read"`
	Unread   int         `json:"unread"`
	Lines    int         `json:"facts"`
	Levels   []FactLevel `json:"levels"`
	// Agreements: with --agree, the verdict of the operator's rules.
	Agreements *AgreeResult `json:"agreements,omitempty"`

	hdr FlatHdr // the census's scope and fan-out, as the flat header states them

	// folded is the levels as the DEFAULT text prints them: a
	// listener a container publishes states no port number, so a fleet's
	// published ports are a few lines. --all and --json use Levels.
	folded      []FactLevel
	foldedLines int
}

// FactOpts shapes the TEXT of the view (--json always carries everything).
type FactOpts struct {
	All       bool // --all: every fact of every level — no cap on the common ones, small levels fact by fact
	FullNames bool // --full-names: machine lists written out, not folded by prefix
	Common    bool // --common: also list the facts every machine of a level shares
	// Preamble is printed right after the header line: the verdict of the
	// agreements, when some are loaded (agree.go).
	Preamble string
	// Compact is the agent profile's answer layout: a header of counts
	// only, and an unread block shared by several answers printed once.
	// It applies to the answers of a front-door call (writeAsks).
	Compact bool
	// Retry, when set, is the targets of the front-door call being
	// answered, as they are typed: a corrected query is offered about the
	// same machines.
	Retry string
	// Budget is the output budget in bytes the answers of the agent
	// profile's text (ask v2) are kept within (0 = none): over it, the
	// lines with the most machines are written without their lists.
	Budget int
}

// FactSmallLevel: a level with fewer machines has nothing to deduplicate.
const factSmallLevel = 3

// factCommonMax is how many facts shared by every machine of a level are
// printed before the rest are counted (they are the least informative lines
// of the view, and on a uniform fleet there are a hundred of them).
const factCommonMax = 20

// PathDepth is how deep a machine path is: 0 for a host, 1 for its guest.
func PathDepth(p string) int { return strings.Count(p, "/") }

// LevelName names the level of a depth: hosts, guests, guests/<n>.
func LevelName(depth int) string {
	switch depth {
	case 0:
		return "hosts"
	case 1:
		return "guests"
	}
	return "guests/" + strconv.Itoa(depth)
}

// addrClass reduces one listening or published address to what it says about
// exposure, dropping what only identifies the machine: "any" (a wildcard),
// "lo" (loopback), "addr" (one of the machine's own addresses).
func addrClass(a string) string {
	a = strings.Trim(a, "[]")
	switch a {
	case "", "0.0.0.0", "::", "*":
		return "any"
	}
	if ip := net.ParseIP(a); ip != nil {
		if ip.IsLoopback() {
			return "lo"
		}
		if ip.IsUnspecified() {
			return "any"
		}
	}
	return "addr"
}

// bindClasses is the sorted, deduplicated class list of an addrs= value.
func bindClasses(addrs string) string {
	seen := map[string]bool{}
	var out []string
	for _, a := range strings.Split(addrs, ",") {
		if a == "" {
			continue
		}
		if c := addrClass(a); !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// publishedPorts strips the machine's own addresses from a container's
// published ports: "198.51.100.11:8080->80/tcp" → "<addr>:8080->80/tcp". A
// wildcard or loopback bind is kept — it says how exposed the port is.
func publishedPorts(ports string) string {
	var out []string
	for _, p := range strings.Split(ports, ",") {
		host, rest, ok := strings.Cut(p, "->")
		if ok {
			if i := strings.LastIndexByte(host, ':'); i > 0 {
				if addrClass(host[:i]) == "addr" {
					host = "<addr>" + host[i:]
				}
			}
			p = host + "->" + rest
		}
		out = append(out, p)
	}
	return sortedJoin(out)
}

// publishedBind is the bind classes of a container's published ports: the
// class of each host address in ports= (an entry with none is published on
// every address), sorted and deduplicated; "" when nothing is published.
func publishedBind(ports string) string {
	var hosts []string
	for _, one := range strings.Split(ports, ",") {
		if p, ok := parsePublished(one); ok {
			hosts = append(hosts, orAny(p.host))
		}
	}
	return bindClasses(strings.Join(hosts, ","))
}

// orAny is an address, or 0.0.0.0 for none: a runtime that prints no host
// address published on every one.
func orAny(a string) string {
	if a == "" {
		return "0.0.0.0"
	}
	return a
}

// factsOf turns one flat entry into the facts it states, as the registry
// says each field is treated: a reading (volatile) is not a fact; neither is
// what only names this machine — its addresses, its hostname, a free-text
// note; listening addresses reduce to how exposed the port is; a kind whose
// entity IS the machine (machine, vm, health) states one fact per field, so
// a fleet that differs in one of them differs in one line.
func factsOf(e FlatEntry) []fact { return factsOfOpts(e, false) }

// factsOfOpts is factsOf; foldPublished applies the any-port rule (a listener
// a container publishes states no port number: the ctr line's ports= has it).
func factsOfOpts(e FlatEntry, foldPublished bool) []fact {
	spec := kindOf(e.Kind)
	if spec != nil && spec.Facts == factsNone {
		return nil
	}
	if spec != nil && spec.Rest != "" {
		ids := e.ID
		if len(ids) == 1 && ids[0] == "census" {
			ids = nil // the placeholder area of "contents not censused — why"
		}
		return []fact{{kind: e.Kind, ids: ids, note: e.Note}}
	}
	perField := spec != nil && spec.Facts == factsPerField
	f := fact{kind: e.Kind}
	if !perField {
		f.ids = append([]string{}, e.ID...)
	}
	var kept []FlatField
	bind := ""
	published := false
	for _, fl := range e.Fields {
		switch factRule(e.Kind, fl.K) {
		case factDropped:
			continue
		case factBind:
			bind = bindClasses(fl.V)
			continue
		case factPublished:
			fl.V = publishedPorts(fl.V)
		case factAnyVM:
			// A guest's console (VNC/SPICE) on its hypervisor: the port
			// number and the domain are that guest's, not a fact of the host.
			if len(f.ids) > 0 {
				proto, _, _ := strings.Cut(f.ids[0], "/")
				f.ids[0] = proto + "/*"
			}
			fl.V = "*"
		case factPositive:
			if n, _ := strconv.Atoi(fl.V); n > 0 {
				fl = FlatField{fl.K + ">0", factSet}
			}
		case factCount:
			// The exact value, and "above zero" beside it: the machines that
			// have ANY are one line, whatever each one's number.
			if n, _ := strconv.Atoi(fl.V); n > 0 {
				kept = append(kept, FlatField{fl.K + ">0", factSet})
			}
		case factAnyPort:
			if foldPublished && len(f.ids) > 0 {
				proto, _, _ := strings.Cut(f.ids[0], "/")
				f.ids[0] = proto + "/*"
				published = true
			}
		case factEach:
			for _, v := range strings.Split(fl.V, ",") {
				if v != "" {
					kept = append(kept, FlatField{fl.K, v})
				}
			}
			continue
		}
		kept = append(kept, fl)
	}
	if bind != "" {
		kept = append(kept, FlatField{"bind", bind})
	}
	if published {
		// The number in a transient scope's name (podman-1219.scope) is a
		// pid: it names this machine's instance, as an address would.
		for i := range kept {
			if kept[i].K == "unit" {
				kept[i].V = scopeUnitFact(kept[i].V)
			}
		}
	}
	if perField {
		out := make([]fact, 0, len(kept))
		for _, fl := range kept {
			out = append(out, fact{kind: e.Kind, fields: []FlatField{fl}})
		}
		return out
	}
	f.fields = kept
	return []fact{f}
}

// scopeUnitFact normalizes a transient scope unit for a fact: every run of
// digits reads <n>, and a container id (12 or more hex digits) reads <id>.
// A unit that is not a .scope is returned as it is.
func scopeUnitFact(u string) string {
	if !strings.HasSuffix(u, ".scope") {
		return u
	}
	isHex := func(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' }
	var b strings.Builder
	for i := 0; i < len(u); {
		j := i
		for j < len(u) && isHex(u[j]) {
			j++
		}
		digits := true
		for k := i; k < j; k++ {
			digits = digits && u[k] >= '0' && u[k] <= '9'
		}
		switch {
		case j-i >= 12:
			b.WriteString("<id>")
			i = j
		case j > i && digits:
			b.WriteString("<n>")
			i = j
		case j > i && u[i] >= '0' && u[i] <= '9':
			// Digits that run into a letter (1a2b): only the digits fold.
			k := i
			for k < j && u[k] >= '0' && u[k] <= '9' {
				k++
			}
			b.WriteString("<n>")
			i = k
		default:
			b.WriteByte(u[i])
			i++
		}
	}
	return b.String()
}

// factGroup is a fact and the machines that have it, while building.
type factGroup struct {
	f        fact
	machines map[string]bool
}

// wildcardFacts folds near-duplicates: when at least factWildcardMin facts
// are identical except for ONE field's value, they become one fact with that
// field as "*(<distinct values>)" and the union of their machines. Never the
// image, the unit or the package version; never a positional token; never a
// fact that would be nothing but that field.
func wildcardFacts(groups map[string]*factGroup) map[string]*factGroup {
	type cand struct {
		key   string // the fact with field i blanked
		field string
	}
	keyFor := func(f fact, i int) string {
		g := fact{kind: f.kind, ids: f.ids, note: f.note, fields: append([]FlatField{}, f.fields...)}
		g.fields[i].V = "\x00"
		return g.String()
	}
	members := map[cand][]string{} // candidate → the fact texts in it
	for text, g := range groups {
		f := g.f
		if f.kind == "blind" || len(f.ids)+len(f.fields) < 2 {
			continue
		}
		for i, fl := range f.fields {
			if factNeverWild(f.kind, fl.K) || fl.V == factSet || fl.V == "*" {
				continue
			}
			c := cand{keyFor(f, i), fl.K}
			members[c] = append(members[c], text)
		}
	}
	// A fact joins the largest candidate it belongs to (ties: field name),
	// so the result does not depend on map order.
	var cands []cand
	for c, m := range members {
		if len(m) >= factWildcardMin {
			cands = append(cands, c)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if len(members[a]) != len(members[b]) {
			return len(members[a]) > len(members[b])
		}
		if a.field != b.field {
			return a.field < b.field
		}
		return a.key < b.key
	})
	out := map[string]*factGroup{}
	taken := map[string]bool{}
	for _, c := range cands {
		var free []string
		for _, text := range members[c] {
			if !taken[text] {
				free = append(free, text)
			}
		}
		if len(free) < factWildcardMin {
			continue
		}
		sort.Strings(free)
		merged := &factGroup{machines: map[string]bool{}}
		base := groups[free[0]].f
		merged.f = fact{kind: base.kind, ids: base.ids, fields: append([]FlatField{}, base.fields...)}
		for i := range merged.f.fields {
			if merged.f.fields[i].K == c.field {
				merged.f.fields[i].V = fmt.Sprintf("*(%d)", len(free))
			}
		}
		for _, text := range free {
			taken[text] = true
			for m := range groups[text].machines {
				merged.machines[m] = true
			}
		}
		out[merged.f.String()] = merged
	}
	for text, g := range groups {
		if !taken[text] {
			out[text] = g
		}
	}
	return out
}

// buildFactView inverts flat entries into facts per level.
func buildFactView(es []FlatEntry) FactView {
	v := buildFactLevels(es, false)
	f := buildFactLevels(es, true)
	v.folded, v.foldedLines = f.Levels, f.Lines
	return v
}

// buildFactLevels is buildFactView for one treatment of published ports.
func buildFactLevels(es []FlatEntry, foldPublished bool) FactView {
	type level struct {
		read, unread map[string]bool
		domains      map[string]bool
		groups       map[string]*factGroup
	}
	levels := map[int]*level{}
	at := func(depth int) *level {
		if levels[depth] == nil {
			levels[depth] = &level{read: map[string]bool{}, unread: map[string]bool{}, domains: map[string]bool{}, groups: map[string]*factGroup{}}
		}
		return levels[depth]
	}
	// Which machines were read: only they count in a denominator.
	read := map[string]bool{}
	for _, e := range es {
		if e.Kind != "machine" {
			continue
		}
		l := at(PathDepth(e.Path))
		if e.Field("censused") == "false" {
			l.unread[e.Path] = true
		} else {
			l.read[e.Path] = true
			read[e.Path] = true
		}
	}
	add := func(depth int, machine string, f fact) {
		l := at(depth)
		text := f.String()
		if l.groups[text] == nil {
			l.groups[text] = &factGroup{f: f, machines: map[string]bool{}}
		}
		l.groups[text].machines[machine] = true
	}
	for _, e := range es {
		switch e.Kind {
		case "vm":
			if len(e.ID) == 0 {
				continue
			}
			dom := e.Path + "/" + e.ID[0]
			at(PathDepth(dom)).domains[dom] = true
			for _, f := range factsOf(e) {
				add(PathDepth(dom), dom, f)
			}
		case "blind":
			for _, f := range factsOf(e) {
				add(PathDepth(e.Path), e.Path, f)
			}
		default:
			// An unread machine states no fact but its blind ones.
			if !read[e.Path] {
				continue
			}
			for _, f := range factsOfOpts(e, foldPublished) {
				add(PathDepth(e.Path), e.Path, f)
			}
		}
	}

	byPathAll := map[string][]FlatEntry{}
	for _, e := range es {
		byPathAll[e.Path] = append(byPathAll[e.Path], e)
	}
	var v FactView
	v.Complete = true
	byPath := map[string][]FlatEntry{}
	for _, e := range es {
		byPath[e.Path] = append(byPath[e.Path], e)
		if e.Kind == "blind" {
			v.Complete = false
		}
	}
	var depths []int
	for d := range levels {
		depths = append(depths, d)
	}
	sort.Ints(depths)
	for _, d := range depths {
		l := levels[d]
		fl := FactLevel{Depth: d, Name: LevelName(d), Read: len(l.read), Unread: len(l.unread), Domains: len(l.domains), Facts: []FactLine{}}
		v.Read += fl.Read
		v.Unread += fl.Unread
		// (Only where there is something to deduplicate: a census of one or
		// two machines is listed fact by fact, nulls and all.)
		compact := foldPublished && len(l.read)+len(l.unread) >= factSmallLevel
		if compact {
			// The default text: a null fact (a zero, "absent", "ok") is not
			// a line — the level's summary lines say what they add up to.
			// (Before the count rule below: with no "=0" line to stand for
			// them, the machines above zero keep their own line.)
			for text, g := range l.groups {
				if nullFact(g.f) {
					delete(l.groups, text)
				}
			}
		}
		dropRedundantCounts(l.groups, len(l.read))
		for _, g := range wildcardFacts(l.groups) {
			fl.Facts = append(fl.Facts, factLineOf(g, l.read, l.domains, byPathAll))
		}
		sortFactLines(fl.Facts)
		for _, m := range append(sortedKeys(l.read), sortedKeys(l.unread)...) {
			fl.machines = append(fl.machines, machineBrief(m, l.read[m], byPath[m]))
		}
		sort.Slice(fl.machines, func(i, j int) bool { return fl.machines[i].path < fl.machines[j].path })
		fl.totals = levelTotals(fl.Name, l.read, len(l.unread), byPath)
		if compact {
			fl.summaries = levelSummaries(l.read, len(l.unread), byPath)
		}
		v.Lines += len(fl.Facts)
		v.Levels = append(v.Levels, fl)
	}
	v.Machines = v.Read + v.Unread
	return v
}

// factLineOf is one fact of a level as a line: on how many machines, and
// which — the ones that have it, or the ones that do not when they are
// fewer. A machine whose part of the census the fact is about was not read
// counts as neither.
func factLineOf(g *factGroup, read, domains map[string]bool, byPathAll map[string][]FlatEntry) FactLine {
	line := FactLine{Count: len(g.machines), Fact: g.f.String(), Blind: g.f.kind == "blind", f: g.f}
	have := sortedKeys(g.machines)
	switch {
	case line.Blind:
		line.On = have
	default:
		all := read
		if g.f.kind == "vm" {
			all = domains
		}
		narrowed := false
		if nr := notReadForFact(g.f, all, byPathAll); len(nr) > 0 {
			// A machine whose part of the census this fact is about
			// was not read is in neither the count nor its except:
			// list — not known to lack it (its blind line says so).
			kept := map[string]bool{}
			for m := range all {
				if !nr[m] || g.machines[m] {
					kept[m] = true
				}
			}
			narrowed = len(kept) < len(all)
			all = kept
		}
		line.Of = len(all)
		switch {
		case line.Count >= line.Of && narrowed:
			// On every machine where it is KNOWN, not on every
			// machine: named, never folded into "common".
			line.On = have
		case line.Count >= line.Of:
			// On all of them: no list.
		case line.Count*2 > line.Of:
			for m := range all {
				if !g.machines[m] {
					line.Except = append(line.Except, m)
				}
			}
			sort.Strings(line.Except)
		default:
			line.On = have
		}
	}
	return line
}

// sortFactLines orders a level's facts: blind facts first, then the rare
// ones — the anomalies are what an operator reads — ties by kind (the
// registry's order: what the machine is before what runs on it), then by
// text.
func sortFactLines(facts []FactLine) {
	sort.Slice(facts, func(i, j int) bool {
		a, b := facts[i], facts[j]
		if a.Blind != b.Blind {
			return a.Blind
		}
		if a.Count != b.Count {
			return a.Count < b.Count
		}
		if ka, kb := kindOrder(factKind(a.Fact)), kindOrder(factKind(b.Fact)); ka != kb {
			return ka < kb
		}
		return a.Fact < b.Fact
	})
}

// dropRedundantCounts keeps a count field to the lines that say something:
// of two lines that would name the same machines, one is printed.
//
//   - "count ctr>0" is left out when every machine above zero has the SAME
//     value: "count ctr=3" already names exactly those machines.
//   - "count ctr=0" is left out when MOST machines are at zero: it would be
//     printed with "except:" and the very list the line above zero prints
//     with "on:". Every machine the field's other lines do not name is then
//     at zero.
//   - "count ctr>0" is left out when most machines are above zero and some
//     are at zero: "count ctr=0   on: …" names the few that are not.
//
// read is how many machines of the level were read (the denominator).
func dropRedundantCounts(groups map[string]*factGroup, read int) {
	type field struct {
		zero, pos string   // the texts of "=0" and ">0"
		exact     []string // the texts of "=n", n > 0
	}
	fields := map[string]*field{}
	at := func(k string) *field {
		if fields[k] == nil {
			fields[k] = &field{}
		}
		return fields[k]
	}
	for text, g := range groups {
		if g.f.kind != "count" || len(g.f.fields) != 1 {
			continue
		}
		fl := g.f.fields[0]
		switch n, _ := strconv.Atoi(fl.V); {
		case fl.V == factSet:
			at(strings.TrimSuffix(fl.K, ">0")).pos = text
		case fl.V == "0":
			at(fl.K).zero = text
		case n > 0:
			at(fl.K).exact = append(at(fl.K).exact, text)
		}
	}
	for _, f := range fields {
		if f.pos != "" && len(f.exact) == 1 {
			delete(groups, f.pos)
			f.pos = ""
		}
		if f.zero == "" || f.pos == "" && len(f.exact) == 0 {
			continue
		}
		switch zeros := len(groups[f.zero].machines); {
		case zeros*2 > read:
			delete(groups, f.zero)
		case f.pos != "" && len(groups[f.pos].machines)*2 > read:
			delete(groups, f.pos)
		}
	}
}

// factKind is the kind a fact's text starts with.
func factKind(text string) string {
	k, _, _ := strings.Cut(text, " ")
	return k
}

// nullFact says whether a fact states the NORMAL, empty side of something:
// a count of zero, a unit or a package that is absent, no kernel errors, a
// Health line with no flag. The default text never lists one.
func nullFact(f fact) bool {
	if len(f.fields) == 0 {
		return false
	}
	has := func(k, v string) bool {
		for _, fl := range f.fields {
			if fl.K == k && fl.V == v {
				return true
			}
		}
		return false
	}
	switch f.kind {
	case "count":
		return len(f.fields) == 1 && f.fields[0].V == "0"
	case "machine":
		return has("kerr", "0")
	case "unit":
		return has("state", "absent")
	case "pkg":
		return has("status", "absent")
	case "health":
		return has("flags", "ok")
	}
	return false
}

// LevelSummaries are the "# <kind>: …" lines of a level: one
// per facet that was collected, saying how many of the machines READ have
// something and how many are clean — so that what is not listed is stated,
// never implied — and how many machines were not read at all.
func levelSummaries(read map[string]bool, unread int, byPath map[string][]FlatEntry) []string {
	n := len(read)
	if n == 0 {
		return nil
	}
	tail := fmt.Sprintf("; %d unread", unread)
	t := newLevelTally()
	for m := range read {
		for _, e := range byPath[m] {
			t.kerrCensus = t.kerrCensus || e.Kind == "machine" && e.Field("kerr") != ""
			t.healthCensus = t.healthCensus || e.Kind == "health"
		}
	}
	for m := range read {
		t.addMachine(byPath[m])
	}
	out := t.facetLines(n, tail)
	out = append(out, t.unitLines(n, tail)...)
	return append(out, t.pkgLines(n, tail)...)
}

// levelTally is what levelSummaries counts over the machines of a level
// that were read.
type levelTally struct {
	withCtr, withFailed, kerrAsked, withKerr, healthAsked, flagged int
	// Machines that were read, but not in the part a summary is about: in
	// neither "has" nor "none", and counted on their own.
	ctrNotRead, unitsNotRead, kerrNotRead, healthNotRead int
	// Whether any machine of the level carries the kernel or health facet.
	kerrCensus, healthCensus bool
	kerrMsgs                 map[string]bool
	units                    map[string]map[string]int // unit → state → machines
	unitSeen                 map[string]int
	pkgs                     map[string]*levelPkgStat
}

// levelPkgStat is one package across a level's machines.
type levelPkgStat struct {
	versions, ctrVersions      map[string]bool
	absent, ctrAbsent, machine int
}

func newLevelTally() *levelTally {
	return &levelTally{kerrMsgs: map[string]bool{}, units: map[string]map[string]int{}, unitSeen: map[string]int{}, pkgs: map[string]*levelPkgStat{}}
}

// addMachine counts one read machine's lines.
func (t *levelTally) addMachine(entries []FlatEntry) {
	ctr, failed, flag := false, false, false
	blindCtr, blindUnits, hasKerr, hasHealth := false, false, false, false
	unitState := map[string]string{}
	pkgHere := map[string]bool{}
	for _, e := range entries {
		switch e.Kind {
		case "blind":
			if len(e.ID) > 0 {
				blindCtr = blindCtr || blindCovers(e.ID[0], "containers")
				blindUnits = blindUnits || blindCovers(e.ID[0], "units")
			}
		case "machine":
			hasKerr = e.Field("kerr") != ""
			if k := e.Field("kerr"); k != "" {
				t.kerrAsked++
				if k != "0" {
					t.withKerr++
				}
			}
		case "kerr":
			if len(e.ID) > 0 {
				t.kerrMsgs[e.ID[0]] = true
			}
		case "health":
			t.healthAsked++
			hasHealth = true
			flag = flag || e.Field("flags") != "ok" && e.Field("flags") != ""
		case "ctr":
			ctr = ctr || e.Field("state") == "running" && e.Field("infra") == ""
		case "unit":
			st := e.Field("state")
			failed = failed || st == "failed"
			if len(e.ID) == 2 && e.ID[0] == "system" {
				unitState[e.ID[1]] = st
			}
		case "pkg":
			if len(e.ID) == 0 {
				continue
			}
			t.addPkg(e, pkgHere)
		}
	}
	for name := range pkgHere {
		t.pkgs[name].machine++
	}
	for u, st := range unitState {
		if t.units[u] == nil {
			t.units[u] = map[string]int{}
		}
		t.units[u][st]++
		t.unitSeen[u]++
	}
	switch {
	case ctr:
		t.withCtr++
	case blindCtr:
		t.ctrNotRead++
	}
	switch {
	case failed:
		t.withFailed++
	case blindUnits:
		t.unitsNotRead++
	}
	if t.kerrCensus && !hasKerr {
		t.kerrNotRead++
	}
	if t.healthCensus && !hasHealth {
		t.healthNotRead++
	}
	if flag {
		t.flagged++
	}
}

// addPkg counts one pkg line; pkgHere collects the packages this machine
// itself (not one of its containers) has a line for.
func (t *levelTally) addPkg(e FlatEntry, pkgHere map[string]bool) {
	ps := t.pkgs[e.ID[0]]
	if ps == nil {
		ps = &levelPkgStat{versions: map[string]bool{}, ctrVersions: map[string]bool{}}
		t.pkgs[e.ID[0]] = ps
	}
	inCtr, absent := e.Field("ctr") != "", e.Field("status") == "absent"
	switch {
	case inCtr && absent:
		ps.ctrAbsent++
	case inCtr:
		ps.ctrVersions[e.Field("version")] = true
	case absent:
		ps.absent++
		pkgHere[e.ID[0]] = true
	default:
		ps.versions[e.Field("version")] = true
		pkgHere[e.ID[0]] = true
	}
}

// facetLines are the ctr and unit lines, and the kerr and health lines when
// the level carries those facets.
func (t *levelTally) facetLines(n int, tail string) []string {
	notRead := func(k int, what string) string {
		if k == 0 {
			return ""
		}
		return fmt.Sprintf("; %d not read (%s)", k, what)
	}
	out := []string{
		fmt.Sprintf("# ctr: %d of %d machines run containers; %d none%s%s", t.withCtr, n, n-t.withCtr-t.ctrNotRead, notRead(t.ctrNotRead, "containers"), tail),
		fmt.Sprintf("# unit failed: %d of %d machines have a failed unit; %d none%s%s", t.withFailed, n, n-t.withFailed-t.unitsNotRead, notRead(t.unitsNotRead, "units"), tail),
	}
	if t.kerrAsked > 0 {
		line := fmt.Sprintf("# kerr: %d of %d machines have kernel errors", t.withKerr, n)
		if t.withKerr > 0 {
			line += fmt.Sprintf(" (%d distinct, below)", len(t.kerrMsgs))
		}
		out = append(out, line+fmt.Sprintf("; %d none%s%s", n-t.withKerr-t.kerrNotRead, notRead(t.kerrNotRead, "kernel"), tail))
	}
	if t.healthAsked > 0 {
		out = append(out, fmt.Sprintf("# health: %d of %d machines have a flag; %d ok%s%s", t.flagged, n, n-t.flagged-t.healthNotRead, notRead(t.healthNotRead, "health"), tail))
	}
	return out
}

// unitLines are the "# unit <name>:" lines. A unit that was NAMED to the
// census (--unit, or a question about it) has a line on every machine,
// whatever its state: those are the units a summary is owed for. (A unit
// the census found by itself is listed only where it runs or failed.)
func (t *levelTally) unitLines(n int, tail string) []string {
	var out, unitNames []string
	for u, c := range t.units {
		if c["active"]+c["inactive"]+c["absent"] > 0 {
			unitNames = append(unitNames, u)
		}
	}
	sort.Strings(unitNames)
	for _, u := range unitNames {
		var parts []string
		for _, st := range []string{"active", "running", "inactive", "failed", "absent"} {
			if c := t.units[u][st]; c > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", c, st))
			}
		}
		if miss := n - t.unitSeen[u]; miss > 0 {
			parts = append(parts, fmt.Sprintf("%d not listed", miss))
		}
		out = append(out, fmt.Sprintf("# unit %s: %s%s", u, strings.Join(parts, ", "), tail))
	}
	return out
}

// pkgLines are the "# pkg <name>:" lines, one per package with a line on
// any machine of the level.
func (t *levelTally) pkgLines(n int, tail string) []string {
	var out, pkgNames []string
	for name := range t.pkgs {
		pkgNames = append(pkgNames, name)
	}
	sort.Strings(pkgNames)
	for _, name := range pkgNames {
		ps := t.pkgs[name]
		line := fmt.Sprintf("# pkg %s: %d version(s) on %d machines", name, len(ps.versions), ps.machine-ps.absent)
		if len(ps.versions) > 0 {
			line += " (below)"
		}
		line += fmt.Sprintf(", %d absent", ps.absent)
		if miss := n - ps.machine; miss > 0 {
			line += fmt.Sprintf(", %d not listed", miss)
		}
		if len(ps.ctrVersions)+ps.ctrAbsent > 0 {
			line += fmt.Sprintf("; in containers: %d version(s), %d absent", len(ps.ctrVersions), ps.ctrAbsent)
		}
		out = append(out, line+tail)
	}
	return out
}

// exceptCovered says whether a majority fact's except: list tells the reader
// nothing new: every machine in it is on the on: list of another line of the
// level that differs from this one in exactly ONE field's value (the
// minority values). Then the count alone is printed. The rule is mechanical,
// and it errs towards keeping the list: a machine no such line names keeps
// the whole list.
func exceptCovered(facts []FactLine, f FactLine) bool {
	if len(f.Except) == 0 || len(f.f.fields) == 0 {
		return false
	}
	for i := range f.f.fields {
		named := map[string]bool{}
		for _, g := range facts {
			if len(g.On) == 0 || g.f.kind != f.f.kind || len(g.f.fields) != len(f.f.fields) || strings.Join(g.f.ids, "\x00") != strings.Join(f.f.ids, "\x00") {
				continue
			}
			same := true
			for j := range f.f.fields {
				a, b := f.f.fields[j], g.f.fields[j]
				if j == i {
					same = same && a.K == b.K && a.V != b.V
				} else {
					same = same && a == b
				}
			}
			if !same {
				continue
			}
			for _, m := range g.On {
				named[m] = true
			}
		}
		all := len(named) > 0
		for _, m := range f.Except {
			all = all && named[m]
		}
		if all {
			return true
		}
	}
	return false
}

// factImagesMax is how many images a level's totals line names.
const factImagesMax = 10

// levelTotals is the "# <level> totals …" line of a level: the sums of its
// READ machines' count lines, the running containers by scope and by image.
// An unread machine is in none of the sums; unread= says how many there are.
func levelTotals(name string, read map[string]bool, unread int, byPath map[string][]FlatEntry) FlatEntry {
	var withCtr, ctr, tcp, failed, kerrMachines int
	kernelAsked := false
	scopes, images := map[string]int{}, map[string]int{}
	notRead, blindSeen := map[string]int{}, map[string]bool{}
	notCollected := map[string]int{} // part → read machines whose census was narrowed without it
	for m := range read {
		hasCtr := false
		for _, e := range byPath[m] {
			switch e.Kind {
			case "machine":
				if parts := e.Field("collected"); parts != "" {
					for _, a := range []string{"containers", "ports", "units"} {
						if !contains(strings.Split(parts, ","), a) {
							notCollected[a]++
						}
					}
				}
			case "count":
				n := func(k string) int { v, _ := strconv.Atoi(e.Field(k)); return v }
				tcp += n("port.tcp")
				failed += n("unit.failed")
				if e.Field("kerr") != "" {
					kernelAsked = true
					if n("kerr") > 0 {
						kerrMachines++
					}
				}
			case "ctr":
				if e.Field("state") != "running" || e.Field("infra") != "" || len(e.ID) == 0 {
					continue
				}
				runtime, scope, _ := ctrScope(e.ID[0])
				scopes[runtime+"/"+scope]++
				images[e.Field("image")]++
				ctr++
				if !hasCtr {
					hasCtr = true
					withCtr++
				}
			case "blind":
				if len(e.ID) > 0 {
					for _, a := range []string{"containers", "ports", "units"} {
						if blindCovers(e.ID[0], a) && !blindSeen[m+"\x00"+a] {
							blindSeen[m+"\x00"+a] = true
							notRead[a]++
						}
					}
				}
			}
		}
	}
	pairs := func(m map[string]int, byCount bool, max int) string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if byCount && m[keys[i]] != m[keys[j]] {
				return m[keys[i]] > m[keys[j]]
			}
			return keys[i] < keys[j]
		})
		var out []string
		for i, k := range keys {
			if max > 0 && i == max {
				out = append(out, fmt.Sprintf("+%dmore", len(keys)-max))
				break
			}
			out = append(out, fmt.Sprintf("%s:%d", firstNonEmpty(k, "?"), m[k]))
		}
		return strings.Join(out, ",")
	}
	// A part no read machine collected has no sum (a 0 would read as none);
	// one some machines were narrowed without is not read on those.
	summed := func(a string) bool { return len(read) == 0 || notCollected[a] < len(read) }
	for a, n := range notCollected {
		if summed(a) {
			notRead[a] += n
		}
	}
	t := FlatEntry{Path: name, Kind: "totals"}
	if summed("containers") {
		t.Set("running_ctr", strconv.Itoa(ctr))
	}
	if summed("units") {
		t.Set("failed_units", strconv.Itoa(failed))
	}
	t.Set("read", strconv.Itoa(len(read)))
	t.Set("unread", strconv.Itoa(unread))
	if summed("containers") {
		t.Set("with_ctr", strconv.Itoa(withCtr))
		t.Set("by_scope", pairs(scopes, false, 0))
		t.Set("by_image", pairs(images, true, factImagesMax))
	}
	if summed("ports") {
		t.Set("port_tcp", strconv.Itoa(tcp))
	}
	if kernelAsked {
		t.Set("kerr_machines", strconv.Itoa(kerrMachines))
	}
	if len(notRead) > 0 {
		// The sums above are of what was read: these machines were read,
		// but not in that part, and are in no sum of it.
		t.Set("not_read", pairs(notRead, false, 0))
	}
	return t
}

// machineBrief is one machine on its own: its blind lines, its health and
// gpu lines that carry a flag, and its counts.
func machineBrief(path string, read bool, es []FlatEntry) factMachine {
	m := factMachine{path: path, read: read, totals: FlatEntry{Path: path, Kind: "totals"}}
	var vms, vmsRunning, ctr, ports, units, failed, pkgs, gpus, blind int
	kerr := ""
	var blindLines []string
	for _, e := range es {
		switch e.Kind {
		case "machine":
			kerr = e.Field("kerr")
		case "blind":
			blind++
			blindLines = append(blindLines, e.String())
		case "health", "gpu":
			if e.Kind == "gpu" {
				gpus++
			}
			if f := e.Field("flags"); f != "" && f != "ok" {
				m.lines = append(m.lines, e.String())
			}
		case "vm":
			vms++
			if e.Field("state") == "running" {
				vmsRunning++
			}
		case "ctr":
			if e.Field("state") == "running" && e.Field("infra") == "" {
				ctr++
			}
		case "port":
			ports++
		case "unit":
			units++
			if e.Field("state") == "failed" {
				failed++
			}
		case "pkg":
			pkgs++
		}
	}
	m.lines = append(blindLines, m.lines...) // what could not be seen comes first
	t := &m.totals
	if vms > 0 {
		t.Set("vms", fmt.Sprintf("%d/%d", vmsRunning, vms))
	}
	t.Set("running_ctr", strconv.Itoa(ctr))
	t.Set("ports", strconv.Itoa(ports))
	t.Set("units", strconv.Itoa(units))
	t.Set("failed_units", strconv.Itoa(failed))
	if pkgs > 0 {
		t.Set("pkg", strconv.Itoa(pkgs))
	}
	t.Set("kerr", kerr)
	if gpus > 0 {
		t.Set("gpus", strconv.Itoa(gpus))
	}
	t.Set("blind", strconv.Itoa(blind))
	return m
}

// FactViewOf is the view of a census document.
func FactViewOf(doc Doc, saved string) FactView {
	v := buildFactView(doc.Entries())
	v.Taken, v.Saved, v.Reach = doc.Taken(), saved, doc.Reach
	v.hdr = doc.FlatHdr(saved)
	return v
}

// ----------------------------------------------------------- machine lists

// machineStem splits a machine path into the part its numbered siblings
// share and the rest: "node03/qa-n03-008" → "node03/qa-n03-" + "008"; a name
// that ends in no digit splits after its last "/" ("node02/web" → "node02/" +
// "web"). ok is false for a path that cannot be folded: nothing to share, or
// a character the folded form gives a meaning to.
func machineStem(p string) (stem, rest string, ok bool) {
	if p == "" || strings.ContainsAny(p, "{},\"\\ \t='") || FlatQuote(p) != p {
		return "", "", false
	}
	i := len(p)
	for i > 0 && p[i-1] >= '0' && p[i-1] <= '9' {
		i--
	}
	if i == len(p) {
		i = strings.LastIndexByte(p, '/') + 1
	}
	if i == 0 || i == len(p) {
		return "", "", false
	}
	return p[:i], p[i:], true
}

// machineToken writes one path that is not folded: bare, or Go-quoted when a
// bare token could be misread (a space, a quote — or a brace or comma, which
// a bare token uses for folding).
func machineToken(p string) string {
	if strings.ContainsAny(p, "{},") {
		return strconv.Quote(p)
	}
	return FlatQuote(p)
}

// CompressMachines folds a machine list by common prefix:
//
//	node02/qa-n02-014 node02/qa-n02-028 node03/qa-n03-008  →  node02/qa-n02-{014,028} node03/qa-n03-008
//
// Exact and complete — every machine is in the result, none elided — and
// reversible by expandMachines. Tokens are in the order of their first
// machine; within braces, in the order given (sorted).
func CompressMachines(paths []string) []string {
	type group struct {
		stem  string
		rests []string
		whole string // a path that is not folded
	}
	var groups []*group
	byStem := map[string]*group{}
	for _, p := range paths {
		stem, rest, ok := machineStem(p)
		if !ok {
			groups = append(groups, &group{whole: p})
			continue
		}
		g := byStem[stem]
		if g == nil {
			g = &group{stem: stem}
			byStem[stem] = g
			groups = append(groups, g)
		}
		g.rests = append(g.rests, rest)
	}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		switch {
		case g.stem == "":
			out = append(out, machineToken(g.whole))
		case len(g.rests) == 1:
			out = append(out, machineToken(g.stem+g.rests[0]))
		default:
			out = append(out, g.stem+"{"+strings.Join(g.rests, ",")+"}")
		}
	}
	return out
}

// ExpandMachines is the inverse: a list as the view prints it (bare tokens,
// quoted tokens, prefix{a,b,c}) back to machine paths. The expansion rule is
// the whole grammar: a BARE token that ends in "}" is its prefix — the text
// before its first "{" — followed by each comma-separated member in turn.
func ExpandMachines(list string) ([]string, error) {
	var out []string
	rest := list
	for strings.TrimSpace(rest) != "" {
		rest = strings.TrimLeft(rest, " ")
		quoted := rest[0] == '"'
		tok, r, err := nextToken(rest)
		if err != nil {
			return nil, err
		}
		rest = r
		open := strings.IndexByte(tok, '{')
		if quoted || open < 0 || !strings.HasSuffix(tok, "}") {
			out = append(out, tok)
			continue
		}
		for _, m := range strings.Split(tok[open+1:len(tok)-1], ",") {
			// A member can be a range, 004-009 (the class table writes them).
			for _, one := range ExpandRange(m) {
				out = append(out, tok[:open]+one)
			}
		}
	}
	return out, nil
}

func machineList(paths []string, o FactOpts) string {
	if o.FullNames {
		toks := make([]string, len(paths))
		for i, p := range paths {
			toks[i] = machineToken(p)
		}
		return strings.Join(toks, " ")
	}
	return strings.Join(CompressMachines(paths), " ")
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// WriteFactView prints the view: the header, then per level its facts —
// blind first, then the rarest — each with the machines it is about.
//
// What keeps a fleet's census inside one tool result: machine lists are
// folded by prefix (never elided); a level too small to deduplicate prints
// each machine's blind lines, flagged lines and counts instead of its facts;
// and the facts every machine of a level shares stop after factCommonMax.
// o.All and o.FullNames turn those off; --json never applies them.
func WriteFactView(w io.Writer, v FactView, o FactOpts) {
	bw := bufio.NewWriter(w)
	defer bw.Flush()
	// The default text folds the ports containers publish; --all does not.
	levels, lines := v.Levels, v.Lines
	if !o.All && v.folded != nil {
		levels, lines = v.folded, v.foldedLines
	}
	fields := []FlatField{
		{"taken", firstNonEmpty(v.Taken, "-")},
		{"machines", strconv.Itoa(v.Machines)},
		{"complete", strconv.FormatBool(v.Complete)},
		{"read", strconv.Itoa(v.Read)},
		{"unread", strconv.Itoa(v.Unread)},
		{"facts", strconv.Itoa(lines)},
		{"saved", firstNonEmpty(v.Saved, "-")},
	}
	hdr := v.hdr
	hdr.Reach = ShortReach(v.Reach)
	version := factCompactVersion
	if o.All {
		version = factVersion
	}
	fmt.Fprintln(bw, headerLine("hauntty", []string{"census", "by-fact", version}, append(fields, hdr.extra()...)))
	_, _ = fmt.Fprint(bw, o.Preamble)
	// A small level is summarised only beside a level that IS deduplicated:
	// a census of one or two machines asked for by fact is listed by fact.
	dedup := false
	for _, l := range levels {
		dedup = dedup || l.Read+l.Unread >= factSmallLevel
	}
	labels := &MachineLabels{}
	for _, l := range levels {
		small := dedup && !o.All && l.Read+l.Unread < factSmallLevel
		if len(levels) > 1 {
			line := fmt.Sprintf("# %s: read=%d unread=%d", l.Name, l.Read, l.Unread)
			if l.Domains > 0 {
				line += fmt.Sprintf(" domains=%d", l.Domains)
			}
			if small {
				line += fmt.Sprintf(" — fewer than %d machines: each one's blind and flagged lines and its totals, not its facts (--all lists them)", factSmallLevel)
			}
			fmt.Fprintln(bw, line)
		}
		if small {
			writeSmallLevel(bw, l, v.Saved)
			continue
		}
		if l.Read+l.Unread >= factSmallLevel {
			// The level's own sums, so "how many in all" is read, not added
			// up over the count facts below.
			fmt.Fprintln(bw, levelTotalsLine(l))
			if !o.All {
				// What is NOT listed below, stated: every collected facet
				// says how many machines have something and how many are clean.
				for _, sum := range l.summaries {
					fmt.Fprintln(bw, sum)
				}
			}
		}
		width := 1
		for _, f := range l.Facts {
			for _, n := range []int{f.Count, f.Of} {
				if d := len(strconv.Itoa(n)); d > width {
					width = d
				}
			}
		}
		common := 0
		// The facts every machine shares are counted, not listed — where
		// there are machines to share them (three or more).
		listCommon := o.All || o.Common || l.Read+l.Unread < factSmallLevel
		var out []LabelledLine
		for _, f := range l.Facts {
			var count string
			if f.Blind {
				count = fmt.Sprintf("%*d %*s", width, f.Count, width, "")
			} else {
				count = fmt.Sprintf("%*d/%-*d", width, f.Count, width, f.Of)
			}
			line := LabelledLine{Head: count + " " + f.Fact}
			// Every machine, sorted, never elided: an operator has to act
			// on every one of them.
			switch {
			case len(f.On) > 0:
				line.Sep, line.Machines = "   on: ", f.On
			case len(f.Except) > 0:
				// The minority is named by the lines beside this one that
				// differ in one field: the list would only repeat them.
				if o.All || !exceptCovered(l.Facts, f) {
					line.Sep, line.Machines = "   except: ", f.Except
				}
			case !f.Blind:
				// On every machine of the level: the least a reader learns.
				// --all lists them; the default says how many there are.
				if common++; !listCommon {
					continue
				}
			}
			out = append(out, line)
		}
		// A machine set is written once: a list that repeats in
		// this level is written in full the first time, behind a label, and
		// by its label after that. Not with --all or --full-names.
		labels.Write(bw, out, o)
		if common > 0 && !listCommon {
			fmt.Fprintf(bw, "# common: %d facts on all %d (--common lists them)\n", common, l.Read)
		}
	}
}

// levelTotalsLine is "# <level> totals key=value…", fields in the registry's
// order.
func levelTotalsLine(l FactLevel) string {
	return strings.Replace(headerLine("totals", nil, l.totals.Fields), "# totals", "# "+l.Name+" totals", 1)
}

// writeSmallLevel prints a level too small to deduplicate: per machine its
// blind lines and its flagged health / gpu lines — flat lines, as the saved
// file has them — then its totals and how to see the rest.
func writeSmallLevel(w io.Writer, l FactLevel, saved string) {
	for _, m := range l.machines {
		for _, line := range m.lines {
			fmt.Fprintln(w, line)
		}
		if !m.read {
			continue // nothing was read there: its blind lines are all there is
		}
		rest := "--flat"
		if saved != "" {
			rest = "grep '^" + m.path + " ' " + saved
		}
		fmt.Fprintln(w, m.totals.String()+"   rest: "+rest)
	}
}

// ------------------------------------------------- a machine set, written once

// LabelMinBytes: a list shorter than this, folded, is not worth a label.
const labelMinBytes = 60

// LabelledLine is one line of a level about to be printed: its text, and
// the machine list behind "on:" or "except:" (sep "" = no list).
type LabelledLine struct {
	Head     string
	Sep      string
	Machines []string
}

// MachineLabels numbers the machine sets of one output: S1, S2, … in order
// of first appearance, never reused, and gone with the output.
type MachineLabels struct {
	n int
}

// Write prints the lines of one level. A machine list that occurs on two or
// more of them, and is longer than labelMinBytes folded, is written in full
// only the FIRST time, with a label in front — `on: [S3] hv1/vm-{014,028} …`
// — and every later line with exactly the same set writes the label alone:
// `on: [S3]` or `except: [S3]`. The count in front of a line is unchanged, so
// a label can be checked against it; `except: [S3]` is, as ever, every
// machine read but those. --all and --full-names write every list out.
func (ml *MachineLabels) Write(w io.Writer, lines []LabelledLine, o FactOpts) {
	uses := map[string]int{}
	key := func(l LabelledLine) string { return strings.Join(l.Machines, "\x00") }
	if !o.All && !o.FullNames {
		for _, l := range lines {
			if l.Sep != "" {
				uses[key(l)]++
			}
		}
	}
	label := map[string]string{}
	for _, l := range lines {
		if l.Sep == "" {
			fmt.Fprintln(w, l.Head)
			continue
		}
		list := machineList(l.Machines, o)
		k := key(l)
		switch name, defined := label[k]; {
		case defined:
			list = "[" + name + "]"
		case uses[k] >= 2 && len(list) > labelMinBytes:
			ml.n++
			label[k] = "S" + strconv.Itoa(ml.n)
			list = "[" + label[k] + "] " + list
		}
		fmt.Fprintln(w, l.Head+l.Sep+list)
	}
}

// ExpandFactLabels rewrites a by-fact text so that every machine list is
// written out in full — each label replaced by the set it was defined with,
// each folded name unfolded — which is the text --full-names prints. It is
// the reading rule of the labels, as code.
func ExpandFactLabels(text string) (string, error) {
	sets := map[string]string{}
	var out []string
	for _, line := range strings.Split(text, "\n") {
		at, sep := -1, ""
		if !strings.HasPrefix(line, "#") {
			for _, s := range []string{"   on: ", "   except: "} {
				if i := strings.LastIndex(line, s); i > at {
					at, sep = i, s
				}
			}
		}
		if at < 0 {
			out = append(out, line)
			continue
		}
		list := line[at+len(sep):]
		if strings.HasPrefix(list, "[S") {
			name, rest, _ := strings.Cut(list[1:], "]")
			rest = strings.TrimPrefix(rest, " ")
			if rest == "" {
				full, ok := sets[name]
				if !ok {
					return "", fmt.Errorf("label [%s] is used before it is defined", name)
				}
				out = append(out, line[:at]+sep+full)
				continue
			}
			if _, dup := sets[name]; dup {
				return "", fmt.Errorf("label [%s] is defined twice", name)
			}
			list = rest
			ms, err := ExpandMachines(list)
			if err != nil {
				return "", err
			}
			sets[name] = machineList(ms, FactOpts{FullNames: true})
			out = append(out, line[:at]+sep+sets[name])
			continue
		}
		ms, err := ExpandMachines(list)
		if err != nil {
			return "", err
		}
		out = append(out, line[:at]+sep+machineList(ms, FactOpts{FullNames: true}))
	}
	return strings.Join(out, "\n"), nil
}

// factAreas are the parts of a census a digest fact is read from: where a
// blind line means the fact is not known on that machine.
func factAreas(f fact) []string {
	switch f.kind {
	case "port":
		return []string{"ports"}
	case "ctr":
		if f.Field("os") != "" || f.Field("pkg") != "" {
			return []string{"containers", "containers/os"}
		}
		return []string{"containers"}
	case "unit":
		return []string{"units"}
	case "pkg":
		if f.Field("ctr") != "" {
			return []string{"packages/containers"}
		}
		return []string{"packages"}
	case "kerr":
		return []string{"kernel"}
	case "health":
		return []string{"health"}
	case "gpu", "gpu-mig":
		return []string{"gpus"}
	case "svc":
		return []string{"k8s"}
	case "count", "machine":
		var out []string
		for _, fl := range f.fields {
			var a string
			switch k := fl.K; {
			case k == "ctr" || strings.HasPrefix(k, "ctr."):
				a = "containers"
			case k == "port.tcp":
				a = "ports"
			case k == "unit.failed":
				a = "units"
			case k == "kerr" || k == "kring" || strings.HasPrefix(k, "kerr"):
				a = "kernel"
			}
			if a != "" && !contains(out, a) {
				out = append(out, a)
			}
		}
		return out
	}
	return nil
}

// notReadForFact is the machines of a level for which a digest fact is not
// known: a blind line over its part, a package it names with no line of
// that package on the machine, a kernel fact on a machine whose kernel was
// not read while others' were.
func notReadForFact(f fact, machines map[string]bool, byPath map[string][]FlatEntry) map[string]bool {
	if f.kind == "vm" {
		return vmGPUNotRead(f, machines, byPath)
	}
	areas := factAreas(f)
	if len(areas) == 0 {
		return nil
	}
	kernelCensus := false
	if contains(areas, "kernel") {
		for m := range machines {
			for _, e := range byPath[m] {
				kernelCensus = kernelCensus || e.Kind == "machine" && e.Field("kerr") != ""
			}
		}
	}
	out := map[string]bool{}
	for m := range machines {
		hasPkg, hasKerr := false, false
		for _, e := range byPath[m] {
			switch e.Kind {
			case "blind":
				for _, a := range areas {
					if len(e.ID) > 0 && blindCovers(e.ID[0], a) {
						out[m] = true
					}
				}
			case "pkg":
				hasPkg = hasPkg || f.kind == "pkg" && len(f.ids) > 0 && len(e.ID) > 0 && e.ID[0] == f.ids[0] && e.Field("ctr") == ""
				hasPkg = hasPkg || f.Field("ctr") != "" // a container's package: the host's own list says nothing of it
			case "machine":
				hasKerr = e.Field("kerr") != ""
			}
		}
		if f.kind == "pkg" && len(f.ids) > 0 && !hasPkg {
			out[m] = true
		}
		if kernelCensus && !hasKerr {
			out[m] = true
		}
	}
	return out
}

// vmGPUNotRead is, for a vm fact about guest_has_gpu or guest_gpu_type, the
// domains of the given set whose vm line does not carry guest_has_gpu=: their
// definition was not read for it, so they are not known to lack the fact. nil
// for any other fact.
func vmGPUNotRead(f fact, domains map[string]bool, byPath map[string][]FlatEntry) map[string]bool {
	asksGPU := false
	for _, fl := range f.fields {
		asksGPU = asksGPU || vmGPUFields[fl.K]
	}
	if !asksGPU {
		return nil
	}
	out := map[string]bool{}
	for d := range domains {
		out[d] = true
	}
	for _, es := range byPath {
		for _, e := range es {
			// The domain a vm line speaks of is the hypervisor's path and its
			// name — which may itself hold a "/", so it is not split back out.
			if e.Kind == "vm" && len(e.ID) > 0 && vmGPURead(e) {
				delete(out, AskMachine(e))
			}
		}
	}
	return out
}

// Field is the value a fact has for a key ("" = none).
func (f fact) Field(k string) string {
	for _, fl := range f.fields {
		if fl.K == k {
			return fl.V
		}
	}
	return ""
}
