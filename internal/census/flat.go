package census

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --flat: the census as one line per entity, the whole tree (host
// and every nested guest) in a deterministic order, stable across runs.
//
// Agents given the census JSON spent several turns learning its schema
// and then, in separate runs, wrote the same jq digest: one line per
// container/port/unit/VM, recursive into vms[].nested. Agents read lines
// natively; this is that digest, emitted by the binary, so "take the census
// once, then ask it" costs one call. Format v1 (docs/protocol.md):
//
//	# hauntty census flat v1 taken=<RFC3339> machines=<N> complete=<b> saved=<path|-> reach=<r>
//	    [vms_filtered=<n>] [guest_parallel=<n> guest_parallel_min=<n> throttled=<s>] [pressure_guard=off] [deployed=<n>]
//	<path> machine complete=<b> root=<b> sudo=<s> via=<v> [tier=<t>] os=<id-version> kernel=<r> init=<i> pkg=<m> [kerr=<n>] [kring=wrapped] [vms_filtered=<n>]
//	<path> count ctr=<n> ctr.system=<n> ctr.user=<n> ctr.k8s=<n> port.tcp=<n> unit.failed=<n> [kerr=<n>] vm=<n>   (a machine that was read)
//	<path> vm <name> state=<s> vcpu=<n> mem_mib=<n> [cur_mib=<n>] ips=<a,b> agent=<a> nested=<n> note=<n>
//	<path> ctr <runtime>/<scope>[:<owner>] <name> image=<i> state=<s> ports=<p,p> ns=<ns> pod=<pod> infra=1
//	<path> svc k8s <ns>/<name> type=<t> ports=<nodeport>-><port>/<proto>,... ext=<ips>
//	<path> port <tcp|udp>/<port> <comm|?> addrs=<a,[v6]> unit=<u> vm=<dom> user=<login|uid> [ctr=<name> [owner=<user>]]   (one line per process+port; tcp6 folds into tcp; ctr= names the container that publishes it)
//	<path> unit <system|user:<owner>> <unit> state=<running|failed|active|inactive|absent> enabled=<e> desc=<d>
//	<path> ctr …                          os=<id-version|unknown> pkg=<dpkg|apk|rpm> (a running container: its image, read out of its root)
//	<path> ctr …                          restarts=<n> restart=<policy> [exit=<status>] [ip=<a,b>] [net=<n,m>] (the runtime's inspect)
//	<path> pkg <name> version=<v> mgr=<dpkg|rpm|apk|pacman> [status=absent]
//	<path> pkg <name> version=<v> mgr=<m> [status=absent|unsupported] ctr=<name> scope=<runtime>/<scope> [owner=<user>] [ns= pod=]
//	<path> kerr <normalized message> count=<n> prio=<p> [injected=1]
//	<path> blind <area> <plain-language note>
//
// Volatile fields (pids, "Up 3 hours", per-row timestamps) are never
// rendered, so two censuses of an unchanged estate render identically and
// --diff reports only what changed.

// The kinds, their positional tokens, their fields and the order of both
// are the registry's (contract.go, docs/census-contract.md).
const flatVersion = contractMajor

// FlatField is one key=value pair of a flat line.
type FlatField struct{ K, V string }

// FlatEntry is one line of the flat view.
type FlatEntry struct {
	Path   string
	Kind   string
	ID     []string    // identity tokens after the kind
	Fields []FlatField // key=value pairs, empty values omitted
	Note   string      // blind only: the plain-language note (part of identity)
	sort   string      // ordering within the machine's kind
}

// Set adds the field k=v; an empty value is not written.
func (e *FlatEntry) Set(k, v string) {
	if v != "" {
		e.Fields = append(e.Fields, FlatField{k, v})
	}
}

// identity is the diff key: machine path + kind + what the registry marks
// identity — the positional tokens (a card is its PCI address, not the name
// its driver gives it), a blind line's whole sentence, and the identity
// fields: a pod's container name repeats across pods, a container's package
// is not the machine's, and two same-name processes on one port in different
// units (or guests) are two listeners.
func (e FlatEntry) identity() string {
	k := e.Path + " " + e.Kind
	spec := kindOf(e.Kind)
	for i, id := range e.ID {
		if spec != nil && i < len(spec.Pos) && spec.Pos[i].Class != classIdentity {
			continue
		}
		k += " " + FlatQuote(id)
	}
	if e.Note != "" {
		k += " " + e.Note
	}
	if spec != nil {
		for _, f := range spec.Fields {
			if f.Class != classIdentity {
				continue
			}
			if v := e.Field(f.Name); v != "" {
				k += " " + f.Name + "=" + FlatQuote(v)
			}
		}
	}
	return k
}

// Field is the value of the field k ("" when the line has none).
func (e FlatEntry) Field(k string) string {
	for _, f := range e.Fields {
		if f.K == k {
			return f.V
		}
	}
	return ""
}

// String renders the line.
func (e FlatEntry) String() string {
	var b strings.Builder
	b.WriteString(FlatQuote(e.Path))
	b.WriteByte(' ')
	b.WriteString(e.Kind)
	for _, id := range e.ID {
		b.WriteByte(' ')
		b.WriteString(FlatQuote(id))
	}
	// Fields in the registry's order, whatever order the writer set them in.
	for _, f := range kindOf(e.Kind).orderFields(e.Fields) {
		b.WriteByte(' ')
		b.WriteString(f.K)
		b.WriteByte('=')
		b.WriteString(FlatQuote(f.V))
	}
	if e.Note != "" {
		b.WriteByte(' ')
		b.WriteString(e.Note)
	}
	return b.String()
}

// FlatQuote leaves a token bare unless it holds a space, '=', a quote, a
// backslash or a non-printable rune, or starts with '#' (a line whose path
// began with '#' would read as a comment and be skipped by parseFlat); then
// it is Go-%q quoted.
func FlatQuote(s string) string {
	if s == "" {
		return `""`
	}
	if s[0] == '#' {
		return strconv.Quote(s)
	}
	for _, r := range s {
		if r == ' ' || r == '=' || r == '"' || r == '\'' || r == '\\' || !unicode.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}

// flatRoot is one top-level census of a flat rendering: a host (with its
// guests nested), or a target whose census failed.
type flatRoot struct {
	Path string
	Inv  *protocol.InventoryInfo
	Err  string // census failed: a machine line + a blind line say so
	BMC  *bmcJoined
}

// flatEntries renders every root to entries, machine by machine (depth
// first, guests by name), each machine's lines sorted by kind then name.
func flatEntries(roots []flatRoot) []FlatEntry {
	var out []FlatEntry
	for _, r := range roots {
		if r.Inv == nil {
			m := FlatEntry{Path: r.Path, Kind: "machine"}
			m.Set("censused", "false")
			m.Set("complete", "false")
			out = append(out, m, FlatEntry{Path: r.Path, Kind: "blind", ID: []string{"census"}, Note: FlatNote(firstNonEmpty(r.Err, "census failed"))})
			continue
		}
		out = append(out, flatMachinesBMC(r.Inv, r.Path, r.BMC)...)
	}
	return out
}

// flatMachines renders one census and its guests. Blind spots come from the
// summary (buildInvSummary), so --flat and --summary can never disagree on
// where the census was blind: a guest's "not censused" reason sits on the
// guest's own path.
func flatMachines(inv *protocol.InventoryInfo, root string) []FlatEntry {
	return flatMachinesBMC(inv, root, nil)
}

// flatMachinesBMC is flatMachines with a BMC report joined to the root
// machine (Doc.JoinBMC): its bmc, hw and fw lines are the root's.
func flatMachinesBMC(inv *protocol.InventoryInfo, root string, bmc *bmcJoined) []FlatEntry {
	sum := BuildSummary(inv)
	// buildInvSummary names the root by hostname; the caller's path wins.
	host := inv.Hostname
	if host == "" {
		host = "(host)"
	}
	blind := map[string][]string{}
	for _, b := range sum.BlindSpots {
		p, full, _ := strings.Cut(b, ": ")
		if p == host || strings.HasPrefix(p, host+"/") {
			p = root + strings.TrimPrefix(p, host)
		}
		blind[p] = append(blind[p], full)
	}
	var out []FlatEntry
	var walk func(inv *protocol.InventoryInfo, path string, vm *protocol.VMInfo)
	walk = func(inv *protocol.InventoryInfo, path string, vm *protocol.VMInfo) {
		var es []FlatEntry
		m := FlatEntry{Path: path, Kind: "machine"}
		spots := blind[path]
		if inv == nil {
			m.Set("censused", "false")
			m.Set("complete", "false")
		} else {
			if vm != nil && vm.NestedTier == protocol.TierAgentInfo {
				// Machine facts only (the agent's own queries): its contents
				// were not read.
				m.Set("censused", "false")
			}
			m.Set("complete", strconv.FormatBool(len(spots) == 0))
			if a := inv.Access; a != nil {
				m.Set("root", strconv.FormatBool(a.Root))
				m.Set("sudo", a.Sudo)
			}
			via := inv.Via
			if vm != nil {
				via = vm.NestedVia
			}
			m.Set("via", via)
			if vm != nil {
				// What answered inside the guest (guest-binary, …).
				m.Set("tier", vm.NestedTier)
			}
			if last := path[strings.LastIndex(path, "/")+1:]; inv.Hostname != "" && inv.Hostname != last {
				m.Set("hostname", inv.Hostname)
			}
			flatMachineFacts(&m, inv)
		}
		es = append(es, m)
		for _, s := range spots {
			es = append(es, blindEntry(path, s))
		}
		if inv != nil {
			es = append(es, flatContents(inv, path)...)
		}
		if vm == nil {
			es = append(es, bmcEntries(path, bmc)...) // the server's own BMC: a root machine only
		}
		// What follows from this machine's own lines: which
		// container publishes a listening port, and the count line.
		es = deriveMachine(es)
		sortFlat(es)
		out = append(out, es...)
		if inv == nil {
			return
		}
		guests := append([]protocol.VMInfo{}, inv.VMs...)
		sort.SliceStable(guests, func(i, j int) bool { return guests[i].Name < guests[j].Name })
		for i := range guests {
			g := &guests[i]
			if g.State != "running" && g.Nested == nil {
				continue
			}
			walk(g.Nested, path+"/"+g.Name, g)
		}
	}
	walk(inv, root, nil)
	return out
}

// flatMachineFacts adds what the machine is (os= kernel= init= pkg=), its
// kernel-error count when --kernel asked (kerr=, kring=wrapped), and, on a
// hypervisor whose guests were filtered, how many domains the filter left out.
func flatMachineFacts(m *FlatEntry, inv *protocol.InventoryInfo) {
	if o := inv.OS; o != nil {
		osName := o.ID
		if o.ID != "" && o.VersionID != "" {
			osName += "-" + o.VersionID
		}
		m.Set("os", osName)
		m.Set("kernel", o.Kernel)
		m.Set("init", o.Init)
		m.Set("pkg", o.Pkg)
	}
	if k := inv.Kernel; k != nil {
		m.Set("kerr", strconv.Itoa(k.Errors))
		if k.RingWrapped {
			m.Set("kring", "wrapped")
		}
	}
	if len(inv.VMMatch) > 0 {
		m.Set("vms_filtered", strconv.Itoa(inv.VMsFiltered))
	}
	m.Set("collected", strings.Join(inv.Collected, ","))
}

// flatContents renders one machine's vms, containers, services, ports,
// units, packages and kernel-error groups (not its machine or blind lines).
// The order here is not the order of the output: sortFlat orders a machine's
// lines by kind and then by name.
func flatContents(inv *protocol.InventoryInfo, path string) []FlatEntry {
	es := FlatHealth(inv, path)
	es = append(es, flatVMs(inv, path)...)
	es = append(es, flatContainers(inv, path)...)
	es = append(es, flatServices(inv, path)...)
	es = append(es, flatPorts(inv, path)...)
	es = append(es, flatUnits(inv, path)...)
	es = append(es, flatPackages(inv, path)...)
	es = append(es, flatKernelErrors(inv, path)...)
	return es
}

// flatVMs renders one vm line per libvirt domain.
func flatVMs(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	for _, vm := range inv.VMs {
		e := FlatEntry{Path: path, Kind: "vm", ID: []string{vm.Name}, sort: vm.Name}
		e.Set("state", vm.State)
		if vm.VCPU > 0 {
			e.Set("vcpu", strconv.Itoa(vm.VCPU))
		}
		if vm.MemMiB > 0 {
			e.Set("mem_mib", strconv.FormatUint(vm.MemMiB, 10))
		}
		if vm.CurMiB > 0 && vm.CurMiB != vm.MemMiB {
			// Only when the balloon holds less (or more) than the maximum.
			e.Set("cur_mib", strconv.FormatUint(vm.CurMiB, 10))
		}
		e.Set("ips", sortedJoin(vm.IPs))
		if a := vm.Agent; a != nil {
			switch {
			case a.Present && a.Exec:
				e.Set("agent", "ok")
			case a.Present:
				e.Set("agent", "no-exec")
			default:
				e.Set("agent", "absent")
			}
		}
		if vm.State == "running" || vm.NestedVia != "" {
			e.Set("nested", firstNonEmpty(vm.NestedVia, "no"))
		}
		e.Set("note", vm.NestNote)
		e.Set("info", vm.NestInfo)
		e.Set("guest_has_gpu", vm.GuestHasGPU)
		e.Set("guest_gpu_type", sortedJoin(vm.GuestGPUType))
		es = append(es, e)
	}
	return es
}

// flatContainers renders one ctr line per container, and after each the pkg lines of the
// packages asked for with --pkg as that container has them.
func flatContainers(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	k8sSeen := k8sContainerKeys(inv.Containers)
	for _, c := range inv.Containers {
		if c.Scope != "k8s" && seenAsK8s(c, k8sSeen) {
			continue // cri-dockerd: the same container, listed once as k8s (as --summary counts it)
		}
		scope := c.Runtime + "/" + c.Scope
		if c.Owner != "" {
			scope += ":" + c.Owner
		}
		e := FlatEntry{Path: path, Kind: "ctr", ID: []string{scope, c.Name}, sort: scope + " " + c.Name + " " + c.Namespace + "/" + c.Pod}
		e.Set("image", c.Image)
		e.Set("state", c.State)
		e.Set("ports", sortedJoin(c.Ports))
		e.Set("ns", c.Namespace)
		e.Set("pod", c.Pod)
		if isInfraContainer(c.Name, c.Image) {
			e.Set("infra", "1")
		}
		if o := c.OS; o != nil {
			// What the image is, read out of the container's root.
			osName := o.ID
			if o.VersionID != "" {
				osName += "-" + o.VersionID
			}
			e.Set("os", osName)
			e.Set("pkg", o.Pkg)
		}
		flatCtrState(&e, c)
		es = append(es, e)
		// A package asked for with --pkg, as THIS container has it: a pkg
		// line of the machine that names the container.
		for _, p := range c.Packages {
			pe := FlatEntry{Path: path, Kind: "pkg", ID: []string{p.Name}, sort: p.Name + " " + scope + " " + c.Name + " " + c.Namespace + "/" + c.Pod}
			pe.Set("version", p.Version)
			pe.Set("mgr", p.Manager)
			if p.Status != "installed" {
				pe.Set("status", p.Status)
			}
			pe.Set("ctr", c.Name)
			pe.Set("scope", c.Runtime+"/"+c.Scope)
			pe.Set("owner", c.Owner)
			pe.Set("ns", c.Namespace)
			pe.Set("pod", c.Pod)
			es = append(es, pe)
		}
	}
	return es
}

// flatCtrState adds what the runtime records of a container's runs: its
// restart count (0 included: absent is "not read"), its policy, the last
// exit status of one that is not running, its addresses while it is up
// (ctrUp) and the networks it is attached to, which a stopped container
// keeps.
// The start and finish times are not written: they move on every restart.
func flatCtrState(e *FlatEntry, c protocol.ContainerInfo) {
	if c.Restarts != nil {
		e.Set("restarts", strconv.Itoa(*c.Restarts))
	}
	e.Set("restart", c.RestartPolicy)
	if c.ExitCode != nil {
		e.Set("exit", strconv.Itoa(*c.ExitCode))
	}
	var ips, nets []string
	for _, n := range c.Networks {
		if ctrUp(c.State) {
			// An address is held only while the container is up: a runtime
			// may keep a stopped one's last address in its record.
			ips = append(ips, n.IP, n.IPv6) // sortedJoin drops the empty ones
		}
		nets = append(nets, n.Name)
	}
	e.Set("ip", sortedJoin(ips))
	e.Set("net", sortedJoin(nets))
}

// flatServices renders one svc line per Kubernetes Service.
func flatServices(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	for _, s := range inv.K8sServices {
		e := FlatEntry{Path: path, Kind: "svc", ID: []string{"k8s", s.Namespace + "/" + s.Name}, sort: s.Namespace + "/" + s.Name}
		e.Set("type", s.Type)
		var ps []string
		for _, p := range s.Ports {
			one := fmt.Sprintf("%d/%s", p.Port, strings.ToLower(p.Protocol))
			if p.NodePort > 0 {
				one = fmt.Sprintf("%d->%s", p.NodePort, one)
			}
			ps = append(ps, one)
		}
		e.Set("ports", sortedJoin(ps))
		e.Set("ext", sortedJoin(s.ExternalIPs))
		es = append(es, e)
	}
	return es
}

// flatPorts renders the port lines.
func flatPorts(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	// Ports collapse to one line per (protocol family, port, process, owner):
	// a host's libvirt dnsmasq listens on :53 once per bridge address, and
	// tcp/tcp6 of one socket pair are one fact. On a 9-machine estate that
	// took 207 lines to ~70 — every later turn re-reads what this prints.
	type portKey struct {
		fam, comm, owner, origin string
		port                     int
	}
	addrs := map[portKey][]string{}
	users := map[portKey][]string{}
	var order []portKey
	for _, p := range inv.Ports {
		addr := p.Addr
		if strings.Contains(addr, ":") {
			addr = "[" + addr + "]"
		}
		owner := "unit=" + p.Unit
		if p.VM != "" {
			owner = "vm=" + p.VM // a machine scope's escaped unit name is noise once the domain is known
		}
		k := portKey{strings.TrimSuffix(p.Proto, "6"), p.Comm, owner, p.Origin, p.Port}
		if _, ok := addrs[k]; !ok {
			order = append(order, k)
		}
		addrs[k] = append(addrs[k], addr)
		if p.User != "" {
			users[k] = append(users[k], p.User)
		}
	}
	for _, k := range order {
		comm := k.comm
		if comm == "" {
			comm = "?"
		}
		e := FlatEntry{Path: path, Kind: "port", ID: []string{fmt.Sprintf("%s/%d", k.fam, k.port), comm},
			sort: fmt.Sprintf("%s %05d %s %s", k.fam, k.port, comm, k.owner)}
		e.Set("addrs", sortedJoin(addrs[k]))
		if kv := strings.SplitN(k.owner, "=", 2); kv[1] != "" {
			e.Set(kv[0], kv[1])
		}
		e.Set("user", sortedJoin(users[k]))
		e.Set("origin", k.origin)
		es = append(es, e)
	}
	return es
}

// flatUnits renders one unit line per unit.
func flatUnits(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	for _, u := range inv.Units {
		who := u.Scope
		if u.Owner != "" {
			who += ":" + u.Owner
		}
		e := FlatEntry{Path: path, Kind: "unit", ID: []string{who, u.Unit}, sort: who + " " + u.Unit}
		e.Set("state", u.State)
		e.Set("enabled", u.Enabled)
		e.Set("desc", u.Desc)
		es = append(es, e)
	}
	return es
}

// flatPackages renders one pkg line per package of the machine itself.
func flatPackages(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	for _, p := range inv.Packages {
		// The machine's own package sorts before the containers' (" " < any name).
		e := FlatEntry{Path: path, Kind: "pkg", ID: []string{p.Name}, sort: p.Name + " "}
		e.Set("version", p.Version)
		e.Set("mgr", p.Manager)
		if p.Status != "installed" {
			e.Set("status", p.Status)
		}
		es = append(es, e)
	}
	return es
}

// flatKernelErrors renders one kerr line per group of kernel errors.
func flatKernelErrors(inv *protocol.InventoryInfo, path string) []FlatEntry {
	var es []FlatEntry
	if k := inv.Kernel; k != nil {
		for i, g := range k.Groups {
			// Largest group first, as the kernel report orders them.
			e := FlatEntry{Path: path, Kind: "kerr", ID: []string{FlatNote(g.Msg)}, sort: fmt.Sprintf("%04d", i)}
			e.Set("count", strconv.Itoa(g.Count))
			e.Set("prio", g.Prio)
			if g.UserspaceInjected {
				e.Set("injected", "1")
			}
			es = append(es, e)
		}
	}
	return es
}

// blindEntry splits a blind-spot sentence into its area (the part before the
// first ": ", one token) and the note. A sentence with no such area — a
// guest's "contents not censused — why" — gets the area "census".
func blindEntry(path, s string) FlatEntry {
	area, note := "census", s
	if head, rest, ok := strings.Cut(s, ": "); ok && !strings.Contains(head, " — ") {
		area, note = head, rest
	}
	area = strings.ReplaceAll(area, ", ", ",")
	area = strings.Join(strings.Fields(area), "-")
	return FlatEntry{Path: path, Kind: "blind", ID: []string{area}, Note: FlatNote(note), sort: area + " " + note}
}

// FlatNote keeps a free-text note on one line.
func FlatNote(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func sortFlat(es []FlatEntry) {
	sort.SliceStable(es, func(i, j int) bool {
		a, b := es[i], es[j]
		if a.Kind != b.Kind {
			return kindOrder(a.Kind) < kindOrder(b.Kind)
		}
		if a.sort != b.sort {
			return a.sort < b.sort
		}
		return a.String() < b.String()
	})
}

// sortedJoin is a stable comma list: sorted, deduplicated.
func sortedJoin(xs []string) string {
	if len(xs) == 0 {
		return ""
	}
	s := append([]string{}, xs...)
	sort.Strings(s)
	out := s[:0]
	for i, x := range s {
		if x == "" || i > 0 && x == s[i-1] {
			continue
		}
		out = append(out, x)
	}
	return strings.Join(out, ",")
}

// FlatHdr is what the header line states besides the counts.
type FlatHdr struct {
	Taken string // census time
	Saved string // where this view is saved, or ""
	Reach string // how deep the census looked and what shaped it (censusReach + reachWithAsk), or "" when unknown

	// The guest scope and fan-out (Doc.FlatHdr): stated whenever a
	// filter was applied or guests were fanned out over, so a filtered
	// census says so and a slow one explains itself.
	Filtered    bool                  // --vm-match was applied
	VMsFiltered int                   // domains it left out, all hosts
	Fanout      *protocol.GuestFanout // worst case over the hosts; nil = no fan-out ran
	Deployed    int                   // guests --deploy wrote this build into
	Age         string                // --from last: how long ago the census was taken
	Source      string                // hauntty ask: saved | collected (cli/frontresolve.go)
	Collected   string                // hauntty ask: the parts collected ("containers,ports"), or "full"
}

// flatHeader is the first line. complete is the whole tree's verdict.
func flatHeader(h FlatHdr, es []FlatEntry) string {
	machines, complete := 0, true
	for _, e := range es {
		switch e.Kind {
		case "machine":
			machines++
		case "blind":
			complete = false
		}
	}
	fields := []FlatField{
		{"taken", firstNonEmpty(h.Taken, "-")},
		{"machines", strconv.Itoa(machines)},
		{"complete", strconv.FormatBool(complete)},
		{"saved", firstNonEmpty(h.Saved, "-")},
	}
	return headerLine("hauntty", []string{"census", "flat", flatVersion}, append(fields, h.extra()...))
}

// extra is what a header says about how the census was taken: its reach,
// the guest scope and the fan-out. The flat and the by-fact header share it.
func (h FlatHdr) extra() []FlatField {
	fs := []FlatField{{"reach", h.Reach}}
	if h.Filtered {
		fs = append(fs, FlatField{"vms_filtered", strconv.Itoa(h.VMsFiltered)})
	}
	if f := h.Fanout; f != nil && f.Parallel > 0 {
		fs = append(fs, FlatField{"guest_parallel", strconv.Itoa(f.Parallel)}, FlatField{"guest_parallel_min", strconv.Itoa(f.ParallelMin)},
			FlatField{"throttled", fmt.Sprintf("%g", f.ThrottledS)})
		if f.Guard != "" {
			fs = append(fs, FlatField{"pressure_guard", "off"})
		}
	}
	if h.Deployed > 0 {
		fs = append(fs, FlatField{"deployed", strconv.Itoa(h.Deployed)})
	}
	if h.Age != "" {
		fs = append(fs, FlatField{"age", h.Age})
	}
	if h.Source != "" {
		fs = append(fs, FlatField{"source", h.Source})
	}
	if h.Collected != "" {
		fs = append(fs, FlatField{"collected", h.Collected})
	}
	return fs
}

// reachListMax bounds each list of a reach= (the +match= globs, the
// +pkg= and +unit= names) in a header that is read rather than kept: an
// answer's and the by-fact view's.
const reachListMax = 120

// reachMax bounds the whole reach in such a header, whatever it is made
// of: many lists, or a name that holds the "+" the parts are divided by.
const reachMax = 512

// ShortReach is reach as the header of an answer or of the by-fact view
// writes it: a list longer than reachListMax bytes keeps the names that fit
// and ends in …(+<n>), the number left out. A census scoped to its guests
// by name lists every guest in its reach, and written whole that one field
// would grow with the fleet and take the room of the answers. The result is
// never longer than reachMax bytes and an ellipsis. The flat view, the saved
// census and --json carry the reach whole: a later --diff compares it.
func ShortReach(reach string) string {
	parts := strings.Split(reach, "+")
	for i, p := range parts {
		k, v, ok := strings.Cut(p, "=")
		if !ok || len(v) <= reachListMax {
			continue
		}
		names := strings.Split(v, ",")
		kept, size := 0, 0
		for kept < len(names) && size+len(names[kept])+1 <= reachListMax {
			size += len(names[kept]) + 1
			kept++
		}
		shown := strings.Join(names[:kept], ",")
		if kept > 0 {
			shown += ","
		}
		parts[i] = fmt.Sprintf("%s=%s…(+%d)", k, shown, len(names)-kept)
	}
	short := strings.Join(parts, "+")
	if len(short) > reachMax {
		cut := reachMax
		for cut > 0 && !utf8.RuneStart(short[cut]) {
			cut--
		}
		short = short[:cut] + "…"
	}
	return short
}

// WriteFlat writes the header and every line.
func WriteFlat(w io.Writer, h FlatHdr, es []FlatEntry) {
	bw := bufio.NewWriter(w)
	fmt.Fprintln(bw, flatHeader(h, es))
	for _, e := range es {
		fmt.Fprintln(bw, e.String())
	}
	fmt.Fprintln(bw, flatTotals(es))
	bw.Flush()
}

// flatTotals is the closing comment line: running containers (pod infra
// excluded) per machine and scope, failed units and blind spots. Agents
// answer "how many" questions by eye from the census they already hold;
// counting 40 lines by eye is where they slip, and an awk turn costs a
// whole context re-read. A comment, so parseFlat and --diff ignore it.
func flatTotals(es []FlatEntry) string {
	byPath := map[string]map[string]int{}
	var paths []string
	running, failed, blind := 0, 0, 0
	readBy := map[string]bool{} // a part at least one machine's census read
	for _, e := range es {
		if e.Kind == "machine" && e.Field("censused") != "false" {
			parts := e.Field("collected")
			for _, a := range []string{"containers", "units"} {
				if parts == "" || contains(strings.Split(parts, ","), a) {
					readBy[a] = true
				}
			}
		}
		switch {
		case e.Kind == "ctr" && e.Field("state") == "running" && e.Field("infra") == "":
			if byPath[e.Path] == nil {
				byPath[e.Path] = map[string]int{}
				paths = append(paths, e.Path)
			}
			scope := ""
			if len(e.ID) > 0 {
				scope = e.ID[0]
			}
			byPath[e.Path][scope]++
			running++
		case e.Kind == "unit" && e.Field("state") == "failed":
			failed++
		case e.Kind == "blind":
			blind++
		}
	}
	sort.Strings(paths)
	var b strings.Builder
	// A part no machine collected has no total: a 0 would read as none. (A
	// machine that did not read it has none of its lines: it adds nothing.)
	var fs []FlatField
	if readBy["containers"] || len(readBy) == 0 && running > 0 {
		fs = append(fs, FlatField{"running_ctr", strconv.Itoa(running)})
	}
	if readBy["units"] || len(readBy) == 0 && failed > 0 {
		fs = append(fs, FlatField{"failed_units", strconv.Itoa(failed)})
	}
	b.WriteString(headerLine("totals", nil, append(fs, FlatField{"blind", strconv.Itoa(blind)})))
	for _, p := range paths {
		n, scopes := 0, make([]string, 0, len(byPath[p]))
		for sc, c := range byPath[p] {
			n += c
			scopes = append(scopes, fmt.Sprintf("%s:%d", sc, c))
		}
		sort.Strings(scopes)
		fmt.Fprintf(&b, " | %s=%d %s", FlatQuote(p), n, strings.Join(scopes, ","))
	}
	return b.String()
}

// errUnknownKind: a line of a kind this build's registry does not have.
var errUnknownKind = errors.New("unknown kind")

// ParseFlat reads a .flat file back into entries (comment lines skipped), so
// a saved flat view can be a --diff baseline. A line of a kind this build
// does not know — a newer writer's — is skipped, as the contract asks of
// every consumer; a field it does not know is kept.
func ParseFlat(r io.Reader) ([]FlatEntry, error) {
	var out []FlatEntry
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		e, err := parseFlatLine(line)
		if errors.Is(err, errUnknownKind) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

func parseFlatLine(line string) (FlatEntry, error) {
	var e FlatEntry
	rest := line
	var err error
	if e.Path, rest, err = nextToken(rest); err != nil {
		return e, err
	}
	if e.Kind, rest, err = nextToken(rest); err != nil {
		return e, err
	}
	spec := kindOf(e.Kind)
	if spec == nil || spec.Comment || e.Kind == "totals" {
		return e, fmt.Errorf("%w %q", errUnknownKind, e.Kind)
	}
	for _, p := range spec.Pos {
		if p.Optional {
			// An optional token (a card's name) is there when what follows
			// is quoted or is not a key=value.
			t := strings.TrimLeft(rest, " ")
			if t == "" || t[0] != '"' && strings.Contains(strings.SplitN(t, " ", 2)[0], "=") {
				break
			}
		}
		var id string
		if id, rest, err = nextToken(rest); err != nil {
			return e, err
		}
		e.ID = append(e.ID, id)
	}
	if spec.Rest != "" {
		e.Note = strings.TrimSpace(rest)
		return e, nil
	}
	for strings.TrimSpace(rest) != "" {
		rest = strings.TrimLeft(rest, " ")
		k, v, ok := strings.Cut(rest, "=")
		if !ok || k == "" || strings.Contains(k, " ") {
			return e, fmt.Errorf("expected key=value at %q", rest)
		}
		if v, rest, err = nextToken(v); err != nil {
			return e, err
		}
		e.Fields = append(e.Fields, FlatField{k, v})
	}
	return e, nil
}

// nextToken reads one bare or %q-quoted token.
func nextToken(s string) (string, string, error) {
	s = strings.TrimLeft(s, " ")
	if s == "" {
		return "", "", fmt.Errorf("missing token")
	}
	if s[0] == '"' {
		q, err := strconv.QuotedPrefix(s)
		if err != nil {
			return "", "", fmt.Errorf("bad quoted token at %q", s)
		}
		v, _ := strconv.Unquote(q)
		return v, s[len(q):], nil
	}
	tok, rest, _ := strings.Cut(s, " ")
	return tok, rest, nil
}
