package census

import (
	"bytes"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// The class table: every machine once (view
// `census by-class v1`).
//
// The by-fact digest names a machine once per fact it carries, so machine
// names are most of its bytes. This view is columnar: per KIND, the distinct
// value sets that occur ("classes"), each defined once behind a code; then
// one row per distinct combination of classes with the machines that have
// it. Every machine read appears exactly once; a machine that was not read
// is in no class and is listed at the end.

const byClassVersion = "v1"

// classKind is one column of the table. The letters are part of the view's
// contract: they do not change without a new version of it.
type classKind struct {
	Kind, Letter string
	Projections  []string // the first is the default
	What         string
}

var classKinds = []classKind{
	{"port", "P", []string{"port/process", "port", "port/process/user"}, "tcp listeners; a port one of the machine's containers publishes is written ctr:<name>"},
	{"ctr", "C", []string{"name", "image"}, "containers; (user:<owner>) marks a rootless one"},
	{"unit", "U", []string{"name=state", "name"}, "failed units, and each unit asked with --unit"},
	{"pkg", "K", []string{"name=version"}, "each package asked with --pkg"},
	{"kerr", "E", []string{"text"}, "kernel error texts, masked"},
	{"vm", "V", []string{"state"}, "libvirt domains by state"},
	{"health", "H", []string{"flags"}, "health flags, never the readings"},
	{"gpu", "G", []string{"flags"}, "gpu flags, never the readings"},
}

func classKindOf(kind string) *classKind {
	for i := range classKinds {
		if classKinds[i].Kind == kind {
			return &classKinds[i]
		}
	}
	return nil
}

const classNone = "(none)"

// classNotRead is the value of a kind whose part of the census was not read
// on a machine (a blind line, or a facet missing on it).
const classNotRead = "(not read)"

// classArea is the part of the census each kind of the table comes from.
var classArea = map[string]string{"port": "ports", "ctr": "containers", "unit": "units", "pkg": "packages",
	"kerr": "kernel", "vm": "vms", "health": "health", "gpu": "gpus"}

// partsNotRead says, per read machine, which parts of the census were not
// read on it: a blind line over the part, or a facet that other machines of
// the census carry and this one does not (no kerr= on its machine line, no
// own pkg line, no health line).
func partsNotRead(es []FlatEntry, read map[string]bool) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	mark := func(m, area string) {
		if out[m] == nil {
			out[m] = map[string]bool{}
		}
		out[m][area] = true
	}
	kerr, pkg, health := map[string]bool{}, map[string]bool{}, map[string]bool{}
	anyKerr, anyPkg, anyHealth := false, false, false
	for _, e := range es {
		if !read[e.Path] {
			continue
		}
		switch e.Kind {
		case "blind":
			if len(e.ID) > 0 {
				for _, a := range classArea {
					if blindCovers(e.ID[0], a) {
						mark(e.Path, a)
					}
				}
			}
		case "machine":
			if e.Field("kerr") != "" {
				kerr[e.Path], anyKerr = true, true
			}
		case "pkg":
			if e.Field("ctr") == "" {
				pkg[e.Path], anyPkg = true, true
			}
		case "health":
			health[e.Path], anyHealth = true, true
		}
	}
	for m := range read {
		if anyKerr && !kerr[m] {
			mark(m, "kernel")
		}
		if anyPkg && !pkg[m] {
			mark(m, "packages")
		}
		if anyHealth && !health[m] {
			mark(m, "health")
		}
	}
	return out
}

// kerrCut is where a kernel error text is cut in a class definition.
const kerrCut = 60

// ClassOpts selects and projects.
type ClassOpts struct {
	Level      string
	Kinds      []string          // --kinds (nil: every kind collected)
	Values     map[string]string // --values, per kind
	All        bool              // --all: in-container packages too
	PerMachine bool              // one line per machine instead of grouped rows
	FullNames  bool
	Handles    bool // rows carry [r1]…: the census is saved, `fill` resolves them
	Budget     int  // bytes the rows may take before the per-kind fallback (0: never)
}

// ClassDef is one class of one kind.
type ClassDef struct {
	Code   string   `json:"code"`
	Values []string `json:"values"` // empty: the machines that have none
	Count  int      `json:"count"`  // machines in the class

	machines []string
}

// ClassRow is one combination of classes and the machines that have it.
type ClassRow struct {
	Handle   string            `json:"handle,omitempty"`
	Classes  map[string]string `json:"classes"` // kind → code
	Machines []string          `json:"machines"`

	codes []string // in column order
}

// ClassView is the class table.
type ClassView struct {
	Taken    string                `json:"taken,omitempty"`
	Saved    string                `json:"saved,omitempty"`
	Level    string                `json:"level"`
	Machines int                   `json:"machines"`
	Read     int                   `json:"read"`
	Order    []string              `json:"order"`            // the kinds, in column order
	Values   map[string]string     `json:"values,omitempty"` // projections that are not the default
	Kinds    map[string][]ClassDef `json:"kinds"`
	Rows     []ClassRow            `json:"rows"`
	Unread   []string              `json:"unread"`
	Above    []string              `json:"unread_above,omitempty"`
	Notes    []string              `json:"notes,omitempty"` // distribution lines: readings that are not classes
	// Allowed is how many lines an agreement's allow rules left out of the
	// class definitions (--agree), and by which file.
	Allowed   int    `json:"allowed,omitempty"`
	AgreeFile string `json:"agreement,omitempty"`

	perMachine map[string][]string // machine → its codes, in column order
}

// classValue is what one flat line contributes to its machine's value set
// under a projection ("" = nothing).
func classValue(e FlatEntry, proj string, all bool) string {
	id := func(i int) string {
		if i < len(e.ID) {
			return e.ID[i]
		}
		return ""
	}
	switch e.Kind {
	case "port":
		proto, num, ok := strings.Cut(id(0), "/")
		if !ok || proto != "tcp" {
			return ""
		}
		switch proj {
		case "port":
			return num
		case "port/process/user":
			return num + "/" + id(1) + "/" + e.Field("user")
		}
		if c := e.Field("ctr"); c != "" {
			return "ctr:" + c
		}
		return num + "/" + id(1)
	case "ctr":
		if proj == "image" {
			return e.Field("image")
		}
		if _, owner, ok := strings.Cut(id(0), "/user:"); ok {
			return id(1) + "(user:" + owner + ")"
		}
		return id(1)
	case "unit":
		if proj == "name" {
			return id(1)
		}
		return id(1) + "=" + e.Field("state")
	case "pkg":
		if e.Field("ctr") != "" && !all {
			return ""
		}
		v := id(0) + "=" + firstNonEmpty(e.Field("version"), e.Field("status"), "absent")
		if c := e.Field("ctr"); c != "" {
			v += "@" + c
		}
		return v
	case "kerr":
		return id(0)
	case "health", "gpu":
		return firstNonEmpty(e.Field("flags"), "ok")
	}
	return ""
}

// ParseClassValues reads --values: `kind:projection`, or a bare projection
// when exactly one of the kinds shown has it.
func ParseClassValues(spec string, kinds []string) (map[string]string, error) {
	out := map[string]string{}
	valid := func() string {
		var all []string
		for _, k := range kinds {
			if ck := classKindOf(k); ck != nil && len(ck.Projections) > 1 {
				all = append(all, k+": "+strings.Join(ck.Projections, " | "))
			}
		}
		return strings.Join(all, "; ")
	}
	for _, tok := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' }) {
		kind, proj, ok := strings.Cut(tok, ":")
		if !ok {
			proj = tok
			var owners []string
			for _, k := range kinds {
				if ck := classKindOf(k); ck != nil && contains(ck.Projections, proj) {
					owners = append(owners, k)
				}
			}
			switch len(owners) {
			case 1:
				kind = owners[0]
			case 0:
				return nil, &Error{Code: "usage", Msg: fmt.Sprintf("--values %s: no kind shown has that projection — %s", tok, valid())}
			default:
				return nil, &Error{Code: "usage", Msg: fmt.Sprintf("--values %s: %s all have it — say which: --values %s:%s (or narrow with --kinds)", tok, strings.Join(owners, ", "), owners[0], proj)}
			}
		}
		ck := classKindOf(kind)
		if ck == nil || !contains(kinds, kind) || !contains(ck.Projections, proj) {
			return nil, &Error{Code: "usage", Msg: fmt.Sprintf("--values %s: not a projection of a kind shown — %s", tok, valid())}
		}
		out[kind] = proj
	}
	return out, nil
}

// BuildClassView computes the table from the flat lines.
func BuildClassView(es []FlatEntry, o ClassOpts) (ClassView, error) {
	scope, err := askLevelOf(es, o.Level)
	if err != nil {
		return ClassView{}, err
	}
	v := ClassView{Level: scope.Name, Read: len(scope.Read), Machines: len(scope.Read) + len(scope.unread),
		Kinds: map[string][]ClassDef{}, Rows: []ClassRow{}, Unread: sortedMachines(scope.unread), Above: scope.above, perMachine: map[string][]string{}}
	if err := v.chooseKinds(es, scope, o); err != nil {
		return v, err
	}
	sets, loads, loadOf := classValueSets(es, scope, o, v.Order)
	if len(loads) > 0 {
		sort.Float64s(loads)
		at := func(q float64) float64 { return loads[int(q*float64(len(loads)-1)+0.5)] }
		max := loads[len(loads)-1]
		v.Notes = append(v.Notes, fmt.Sprintf("health load1: min %.2f median %.2f p95 %.2f max %.2f (%s)", loads[0], at(0.5), at(0.95), max, loadOf[max]))
	}
	v.assignClasses(scope.Read, sets)
	v.buildRows(scope.Read, o.Handles)
	return v, nil
}

// chooseKinds sets the columns: the kinds asked for, else every kind that
// has a line at the level, and the projections that are not the default.
func (v *ClassView) chooseKinds(es []FlatEntry, scope *askScope, o ClassOpts) error {
	present := map[string]bool{}
	for _, e := range es {
		if scope.Read[e.Path] && classKindOf(e.Kind) != nil {
			present[e.Kind] = true
		}
	}
	for _, ck := range classKinds {
		if len(o.Kinds) == 0 && present[ck.Kind] || contains(o.Kinds, ck.Kind) {
			v.Order = append(v.Order, ck.Kind)
		}
	}
	for _, k := range o.Kinds {
		if classKindOf(k) == nil {
			var names []string
			for _, ck := range classKinds {
				names = append(names, ck.Kind)
			}
			return &Error{Code: "usage", Msg: fmt.Sprintf("--kinds %s: not a kind of the class table — it has: %s", k, strings.Join(names, ", "))}
		}
	}
	for k, p := range o.Values {
		if p != classKindOf(k).Projections[0] {
			if v.Values == nil {
				v.Values = map[string]string{}
			}
			v.Values[k] = p
		}
	}
	return nil
}

// classValueSets is each read machine's value set per kind of order
// (kind → machine → values), and the health load1 readings with the first
// machine, by path, that reported each.
func classValueSets(es []FlatEntry, scope *askScope, o ClassOpts, order []string) (map[string]map[string]map[string]bool, []float64, map[float64]string) {
	sets := map[string]map[string]map[string]bool{}
	for _, k := range order {
		sets[k] = map[string]map[string]bool{}
	}
	vmStates := map[string]map[string]int{}
	var loads []float64
	loadOf := map[float64]string{}
	for _, e := range es {
		if !scope.Read[e.Path] || sets[e.Kind] == nil {
			continue
		}
		if e.Kind == "vm" {
			if vmStates[e.Path] == nil {
				vmStates[e.Path] = map[string]int{}
			}
			vmStates[e.Path][e.Field("state")]++
			continue
		}
		if e.Kind == "health" {
			if l, err := strconv.ParseFloat(e.Field("load1"), 64); err == nil {
				loads = append(loads, l)
				if cur, seen := loadOf[l]; !seen || e.Path < cur {
					loadOf[l] = e.Path
				}
			}
		}
		val := classValue(e, firstNonEmpty(o.Values[e.Kind], classKindOf(e.Kind).Projections[0]), o.All)
		if val == "" {
			continue
		}
		if sets[e.Kind][e.Path] == nil {
			sets[e.Kind][e.Path] = map[string]bool{}
		}
		sets[e.Kind][e.Path][val] = true
	}
	for m, states := range vmStates {
		sets["vm"][m] = map[string]bool{}
		for st, n := range states {
			sets["vm"][m][fmt.Sprintf("%s:%d", st, n)] = true
		}
	}
	// A part of the census that was not read on a machine is a value of its
	// own, "(not read)": such a machine is never put in the class "(none)".
	for m, areas := range partsNotRead(es, scope.Read) {
		for _, k := range order {
			if area := classArea[k]; area != "" && areas[area] {
				if sets[k][m] == nil {
					sets[k][m] = map[string]bool{}
				}
				sets[k][m][classNotRead] = true
			}
		}
	}
	return sets, loads, loadOf
}

// assignClasses groups the read machines of each kind by their value set:
// classes per kind, most machines first, coded by the kind's letter and
// rank. Each machine's codes, in column order, go to perMachine.
func (v *ClassView) assignClasses(read map[string]bool, sets map[string]map[string]map[string]bool) {
	for _, k := range v.Order {
		by := map[string]*ClassDef{}
		for m := range read {
			vals := sortedKeys(sets[k][m])
			sort.Slice(vals, func(i, j int) bool { return naturalCompare(vals[i], vals[j]) < 0 })
			key := strings.Join(vals, "\x00")
			if by[key] == nil {
				by[key] = &ClassDef{Values: vals}
				if vals == nil {
					by[key].Values = []string{}
				}
			}
			by[key].machines = append(by[key].machines, m)
		}
		keys := make([]string, 0, len(by))
		for key := range by {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if a, b := len(by[keys[i]].machines), len(by[keys[j]].machines); a != b {
				return a > b
			}
			return keys[i] < keys[j]
		})
		letter := classKindOf(k).Letter
		for i, key := range keys {
			d := by[key]
			d.Code, d.Count = letter+strconv.Itoa(i), len(d.machines)
			SortMachines(d.machines)
			v.Kinds[k] = append(v.Kinds[k], *d)
			for _, m := range d.machines {
				v.perMachine[m] = append(v.perMachine[m], d.Code)
			}
		}
	}
}

// buildRows makes one row per distinct combination of classes, most
// machines first, and names the rows r1, r2, … when handles are asked for.
func (v *ClassView) buildRows(read map[string]bool, handles bool) {
	rows := map[string]*ClassRow{}
	for m := range read {
		key := strings.Join(v.perMachine[m], " ")
		if rows[key] == nil {
			rows[key] = &ClassRow{Classes: map[string]string{}, codes: v.perMachine[m]}
			for i, k := range v.Order {
				rows[key].Classes[k] = v.perMachine[m][i]
			}
		}
		rows[key].Machines = append(rows[key].Machines, m)
	}
	for _, r := range rows {
		SortMachines(r.Machines)
		v.Rows = append(v.Rows, *r)
	}
	sort.Slice(v.Rows, func(i, j int) bool {
		if a, b := len(v.Rows[i].Machines), len(v.Rows[j].Machines); a != b {
			return a > b
		}
		for c := range v.Rows[i].codes {
			if a, b := v.Rows[i].codes[c], v.Rows[j].codes[c]; a != b {
				return naturalCompare(a, b) < 0
			}
		}
		return false
	})
	if handles {
		for i := range v.Rows {
			v.Rows[i].Handle = "r" + strconv.Itoa(i+1)
		}
	}
}

// SortMachines sorts machine paths in place, hypervisor first (GuestLess).
func SortMachines(ms []string) {
	sort.SliceStable(ms, func(i, j int) bool { return GuestLess(ms[i], ms[j]) })
}

func sortedMachines(set map[string]bool) []string {
	ms := sortedKeys(set)
	SortMachines(ms)
	return ms
}

// RangedList writes a machine list folded by prefix, with RANGES for three
// or more consecutive numbers: hv1/vm-{004-009,012}.
func RangedList(paths []string, full bool) string {
	if full {
		return machineList(paths, FactOpts{FullNames: true})
	}
	toks := CompressMachines(paths)
	for i, tok := range toks {
		open := strings.IndexByte(tok, '{')
		if open < 0 || !strings.HasSuffix(tok, "}") || strings.HasPrefix(tok, `"`) {
			continue
		}
		toks[i] = tok[:open+1] + strings.Join(foldRanges(strings.Split(tok[open+1:len(tok)-1], ",")), ",") + "}"
	}
	return strings.Join(toks, " ")
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// foldRanges replaces each run of three or more consecutive numbers of the
// same width with first-last.
func foldRanges(members []string) []string {
	var out []string
	for i := 0; i < len(members); {
		j := i
		if allDigits(members[i]) {
			prev, _ := strconv.Atoi(members[i])
			for j+1 < len(members) && allDigits(members[j+1]) && len(members[j+1]) == len(members[i]) {
				n, _ := strconv.Atoi(members[j+1])
				if n != prev+1 {
					break
				}
				prev, j = n, j+1
			}
		}
		if j-i >= 2 {
			out = append(out, members[i]+"-"+members[j])
		} else {
			out = append(out, members[i:j+1]...)
		}
		i = j + 1
	}
	return out
}

// ExpandRange is the inverse for one member of a folded name: "004-009" →
// 004 … 009. Anything else is returned as it is. A literal member can never
// look like a range: a folded member with a "-" in it does not end in a
// digit (machineStem takes the trailing digits as the member).
func ExpandRange(member string) []string {
	a, b, ok := strings.Cut(member, "-")
	if !ok || !allDigits(a) || !allDigits(b) || len(a) != len(b) {
		return []string{member}
	}
	lo, _ := strconv.Atoi(a)
	hi, _ := strconv.Atoi(b)
	if hi <= lo || hi-lo > 100000 {
		return []string{member}
	}
	out := make([]string, 0, hi-lo+1)
	for n := lo; n <= hi; n++ {
		out = append(out, fmt.Sprintf("%0*d", len(a), n))
	}
	return out
}

// classToken writes one value of a class definition: bare, or Go-quoted
// when it holds a space or a quote (a kernel error text). An "=" needs no
// quote here: a definition is a list of values, not of key=value fields.
func classToken(v string) string {
	if v == "" || strings.ContainsAny(v, "\"\\") {
		return strconv.Quote(v)
	}
	for _, r := range v {
		// Any space or rune that does not print (a line break, a no-break
		// space) is quoted: a value a process chose (its comm) must never
		// start a line of the table or pass for a row.
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return strconv.Quote(v)
		}
	}
	return v
}

func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// WriteClassView prints the table.
func WriteClassView(w io.Writer, v ClassView, o ClassOpts) {
	var defs, rows bytes.Buffer
	cut := map[string]string{}
	for _, k := range v.Order {
		ck := classKindOf(k)
		fmt.Fprintf(&defs, "# %s: %d classes (%s)\n", k, len(v.Kinds[k]), ck.What)
		for _, d := range v.Kinds[k] {
			vals := make([]string, len(d.Values))
			for i, val := range d.Values {
				vals[i] = classToken(val)
				if k == "kerr" && len(val) > kerrCut+8 {
					vals[i] = classToken(cutText(val, kerrCut))
					cut[vals[i]] = val
				}
			}
			body := strings.Join(vals, " ")
			if len(vals) == 0 {
				body = classNone
			}
			fmt.Fprintf(&defs, "%s = %s   [%d]\n", d.Code, body, d.Count)
		}
	}
	if len(cut) > 0 {
		fmt.Fprintln(&defs, "# kerr texts cut above, in full:")
		for _, short := range sortedKeys(func() map[string]bool {
			m := map[string]bool{}
			for s := range cut {
				m[s] = true
			}
			return m
		}()) {
			fmt.Fprintf(&defs, "#   %s = %s\n", short, classToken(cut[short]))
		}
	}
	for _, n := range v.Notes {
		fmt.Fprintln(&defs, "# "+n)
	}
	mode := strconv.Itoa(len(v.Rows))
	switch {
	case o.PerMachine:
		mode = "per-machine"
		fmt.Fprintf(&rows, "# machines: %d read, one line each (%s)\n", v.Read, strings.Join(v.Order, " "))
		for _, m := range sortedMachines(func() map[string]bool {
			set := map[string]bool{}
			for name := range v.perMachine {
				set[name] = true
			}
			return set
		}()) {
			fmt.Fprintf(&rows, "%s %s\n", machineToken(m), strings.Join(v.perMachine[m], " "))
		}
	default:
		fmt.Fprintf(&rows, "# machines: %d read in %d classes, each machine once (most machines first)\n", v.Read, len(v.Rows))
		width := 1
		if len(v.Rows) > 0 {
			width = len(strconv.Itoa(len(v.Rows[0].Machines)))
		}
		for _, r := range v.Rows {
			h := ""
			if r.Handle != "" {
				h = "[" + r.Handle + "] "
			}
			fmt.Fprintf(&rows, "%s%*d  %s   %s\n", h, width, len(r.Machines), strings.Join(r.codes, " "), RangedList(r.Machines, o.FullNames))
		}
		if o.Budget > 0 && defs.Len()+rows.Len() > o.Budget {
			// Nearly every machine is its own combination: the per-kind
			// classes with their machines instead — a name repeats once per
			// kind, not once per fact — and the header says so.
			mode = "per-kind"
			rows.Reset()
			defs.Reset()
			for _, k := range v.Order {
				fmt.Fprintf(&defs, "# %s: %d classes (%s)\n", k, len(v.Kinds[k]), classKindOf(k).What)
				for _, d := range v.Kinds[k] {
					vals := make([]string, len(d.Values))
					for i, val := range d.Values {
						vals[i] = classToken(val)
					}
					body := strings.Join(vals, " ")
					if len(vals) == 0 {
						body = classNone
					}
					fmt.Fprintf(&defs, "%s = %s   [%d]   %s\n", d.Code, body, d.Count, RangedList(d.machines, o.FullNames))
				}
			}
		}
	}
	hdr := fmt.Sprintf("# hauntty census by-class %s taken=%s machines=%d read=%d unread=%d level=%s kinds=%s", byClassVersion,
		firstNonEmpty(v.Taken, "-"), v.Machines, v.Read, len(v.Unread), v.Level, strings.Join(v.Order, ","))
	if len(v.Values) > 0 {
		var ps []string
		for _, k := range v.Order {
			if p := v.Values[k]; p != "" {
				ps = append(ps, k+":"+p)
			}
		}
		hdr += " values=" + strings.Join(ps, ",")
	}
	if v.Allowed > 0 {
		hdr += fmt.Sprintf(" allowed=%d agreement=%s", v.Allowed, FlatQuote(v.AgreeFile))
	}
	fmt.Fprintf(w, "%s rows=%s saved=%s\n", hdr, mode, firstNonEmpty(v.Saved, "-"))
	_, _ = w.Write(defs.Bytes())
	_, _ = w.Write(rows.Bytes())
	if len(v.Unread) > 0 {
		fmt.Fprintf(w, "unread: %d   %s   (not in any class: not read)\n", len(v.Unread), RangedList(v.Unread, o.FullNames))
	}
	if len(v.Above) > 0 {
		fmt.Fprintf(w, "unread above: %d   %s   (not read, so the machines under it are unknown: say so)\n", len(v.Above), RangedList(v.Above, o.FullNames))
	}
}

// GuestLess orders "<hypervisor>/<domain>" labels by hypervisor, then domain
// (a plain string compare would put "node02-b/x" before "node02/y").
func GuestLess(a, b string) bool {
	ah, ad, _ := strings.Cut(a, "/")
	bh, bd, _ := strings.Cut(b, "/")
	if ah != bh {
		return ah < bh
	}
	return ad < bd
}

// ClassKindNames are the kinds the class table has, in column order.
func ClassKindNames() []string {
	names := make([]string, len(classKinds))
	for i, ck := range classKinds {
		names[i] = ck.Kind
	}
	return names
}

// IsClassKind reports whether the class table has the kind.
func IsClassKind(kind string) bool { return classKindOf(kind) != nil }
