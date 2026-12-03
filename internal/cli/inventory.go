package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// inventoryOptions are the flags of `hauntty inventory`, and what validate
// derives from them for the call. The command binds its own value
// (newInventoryCmd); a verb that takes a census on the way to an answer
// (ask, run, fill, changed) builds one from defaultInventoryOptions.
type inventoryOptions struct {
	// Which census: a session, several (--each), a saved file, this machine.
	session  string
	each     string
	from     string
	self     bool
	noSave   bool
	maxAge   time.Duration // --max-age: how old the implicit census (--from last) may be
	timeout  time.Duration
	noStaged bool

	// How deep it looks.
	nest        bool
	viaAgent    bool
	guests      bool // --guests: --nest --via-agent in one word
	deploy      bool // place this build in in-scope guests that lack it (the one write)
	depth       int
	noSudo      bool
	tiers       string // --guest-tier a,b
	collect     string // --collect (hidden): the parts a census is narrowed to
	hostList    bool   // --host-list-only (hidden): the host is not a target, only its guests are
	probeScript bool   // print the shell-probe script and exit (hidden)

	// What else it collects.
	kernel bool   // the kernel-error brief
	pkgs   string // --pkg a,b
	units  string // --unit x,y
	health bool   // the health line of every machine and the GPU census
	noGPU  bool   // --no-gpu (hidden, --self): the health line only

	// How it is printed.
	json      bool
	summary   bool
	flat      bool
	diff      bool
	volatile  bool // --diff also reports fields that move by themselves
	byFact    bool
	tree      bool
	all       bool // by-fact with every fact (no cap, no per-machine totals)
	fullNames bool
	common    bool   // also list the facts every machine of a level shares
	contract  bool   // print the census data contract and exit
	schema    string // print a JSON Schema and exit
	handles   bool   // list the caller's named answers and proofs and exit

	// Questions (--ask) and the level they are about.
	asks  []string
	level string

	// Agreements (--agree FILE…, --no-agree, --agree-init).
	agree     []string
	noAgree   bool
	agreeInit bool

	// The class table (--by-class) and what selects and projects it.
	byClass    bool
	kinds      string
	values     string
	perMachine bool

	// collecting: the front door takes this census for an answer, so
	// --collect is allowed without --self.
	collecting bool

	// The guest scope and the hosts connected before the census.
	scope   guestScopeFlags
	connect connectFlags

	// Derived by validate.
	queries     []*census.AskQuery // --ask, parsed: a query that cannot be read stops the call before any probe
	fromLast    *lastCensus        // the newest saved census, when this call reads it
	ask         censusAsk          // the guest scope and facets, validated
	rules       []census.AgreeRule // the agreements loaded
	rulesName   string             // their file names
	classValues map[string]string  // --values, parsed
}

// defaultInventoryOptions are the options of an inventory call that set no
// flag: the defaults its flags state.
func defaultInventoryOptions() *inventoryOptions {
	o := &inventoryOptions{}
	o.bindFlags(pflag.NewFlagSet("inventory", pflag.ContinueOnError))
	return o
}

// Views of a census. viewByFact is the DEFAULT from census.DedupMin machines:
// a fleet's tree is thousands of lines an agent then greps one question at a
// time; its facts are a hundred.
const (
	viewTree    = "tree"
	viewFlat    = "flat"
	viewByFact  = "by-fact"
	viewSummary = "summary"
	viewJSON    = "json"
	viewDiff    = "diff"
	viewNone    = "none" // --ask alone: the answers are the output
)

// viewFlags are the flags that name a view.
type viewFlags struct{ Flat, ByFact, Summary, Diff, JSON, Tree bool }

// chooseView picks the view of a census of n machines. An explicit view
// flag always wins (--json alone is the census object; beside --by-fact,
// --summary or --diff it is that view's JSON). With none, one or two
// machines print the tree and three or more the by-fact view.
func chooseView(f viewFlags, machines int) string {
	switch {
	case f.Diff:
		return viewDiff
	case f.Flat:
		return viewFlat
	case f.ByFact:
		return viewByFact
	case f.Summary:
		return viewSummary
	case f.JSON:
		return viewJSON
	case f.Tree:
		return viewTree
	case machines >= census.DedupMin:
		return viewByFact
	}
	return viewTree
}

func (o *inventoryOptions) viewFlags() viewFlags {
	return viewFlags{Flat: o.flat, ByFact: o.byFact, Summary: o.summary, Diff: o.diff, JSON: o.json, Tree: o.tree}
}

func (o *inventoryOptions) factOpts() census.FactOpts {
	fo := census.FactOpts{All: o.all, FullNames: o.fullNames, Common: o.common, Compact: agentOut}
	if agentOut {
		fo.Budget = outputBudget()
	}
	return fo
}

// printedAs is how the answers are printed when that is the ask v2 text,
// whose lines a handle then records; nil otherwise.
func (o *inventoryOptions) printedAs() *census.FactOpts {
	if fo := o.factOpts(); !o.json && census.AskTextVersion(fo) != "v1" {
		return &fo
	}
	return nil
}

func (o *inventoryOptions) classOpts() census.ClassOpts {
	kinds := strings.FieldsFunc(o.kinds, func(r rune) bool { return r == ',' || r == ' ' })
	budget := 0
	if !o.perMachine {
		budget = outputBudgetDefault
	}
	return census.ClassOpts{Level: o.level, Kinds: kinds, Values: o.classValues, All: o.all, PerMachine: o.perMachine, FullNames: o.fullNames, Budget: budget}
}

// censusAsk is what this invocation asks of a census beyond the default
// areas: the guest scope and the facets, validated once (validateInventoryFlags).
type censusAsk struct {
	Scope  guestScope
	Deploy bool
	Kernel bool
	Pkgs   []string
	Units  []string
	Tiers  []string // --guest-tier: the guest tiers the census may use; empty = all
	Health bool     // --health
	NoGPU  bool     // --no-gpu: the health line only
	// Collect narrows the census to these parts (protocol.CensusAreas; empty =
	// every part): what a question needs (hauntty ask), run by this build's
	// own collectors — the staged run on a host.
	Collect []string
	// HostListOnly: the host is not a target, only its guests are; its own
	// census is its domain list (daemon.CensusOpts.HostListOnly).
	HostListOnly bool
}

// facets lists the asked-for facets as flags.
func (a censusAsk) facets() []string {
	var f []string
	if a.Health {
		f = append(f, "--health")
	}
	if a.Kernel {
		f = append(f, "--kernel")
	}
	if len(a.Pkgs) > 0 {
		f = append(f, "--pkg "+strings.Join(a.Pkgs, ","))
	}
	if len(a.Units) > 0 {
		f = append(f, "--unit "+strings.Join(a.Units, ","))
	}
	return f
}

// selfArgs are the flags that carry the ask to another hauntty of THIS
// build (`inventory --self`: the staged run on a host).
func (a censusAsk) selfArgs(viaAgent bool) string {
	var b strings.Builder
	if a.Scope.filtered() {
		b.WriteString(" --vm-match " + shellQuote(a.Scope.globList()))
	}
	if viaAgent {
		b.WriteString(" --guest-parallel " + a.Scope.parallelArg())
		if a.Deploy {
			b.WriteString(" --deploy")
		}
		if len(a.Tiers) > 0 {
			b.WriteString(" --guest-tier " + shellQuote(strings.Join(a.Tiers, ",")))
		}
	}
	if a.Health {
		b.WriteString(" --health")
	}
	if a.Kernel {
		b.WriteString(" --kernel")
	}
	if len(a.Pkgs) > 0 {
		b.WriteString(" --pkg " + shellQuote(strings.Join(a.Pkgs, ",")))
	}
	if len(a.Units) > 0 {
		b.WriteString(" --unit " + shellQuote(strings.Join(a.Units, ",")))
	}
	if len(a.Collect) > 0 {
		b.WriteString(" --collect " + shellQuote(strings.Join(a.Collect, ",")))
	}
	if a.HostListOnly {
		b.WriteString(" --host-list-only")
	}
	return b.String()
}

// opts is the ask as the in-process census takes it.
func (a censusAsk) opts(noSudo bool, nestDepth int) daemon.CensusOpts {
	return daemon.CensusOpts{NoSudo: noSudo, NestDepth: nestDepth, VMMatch: a.Scope.Globs, GuestParallel: a.Scope.Parallel,
		Deploy: a.Deploy && nestDepth > 0, Kernel: a.Kernel, Packages: a.Pkgs, Units: a.Units, Tiers: a.Tiers,
		Health: a.Health, NoGPUs: a.NoGPU, Areas: a.Collect, HostListOnly: a.HostListOnly}
}

// readCensusAsk validates the scope and facet flags.
func (o *inventoryOptions) readCensusAsk() (censusAsk, error) {
	a := censusAsk{Deploy: o.deploy, Kernel: o.kernel, Health: o.health, NoGPU: o.noGPU, HostListOnly: o.hostList}
	var err error
	if a.Scope, err = o.scope.scope(); err != nil {
		return a, err
	}
	if a.Pkgs, err = protocol.CleanPackageNames(strings.Split(o.pkgs, ",")); err != nil {
		return a, &codedError{Code: "usage", Msg: err.Error()}
	}
	if a.Units, err = protocol.CleanUnitNames(strings.Split(o.units, ",")); err != nil {
		return a, &codedError{Code: "usage", Msg: err.Error()}
	}
	if a.Tiers, err = daemon.CleanGuestTiers(strings.Split(o.tiers, ",")); err != nil {
		return a, &codedError{Code: "usage", Msg: err.Error()}
	}
	for _, c := range strings.Split(o.collect, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if !slices.Contains(protocol.CensusAreas, c) {
			return a, &codedError{Code: "usage", Msg: fmt.Sprintf("--collect %q: the parts a census can be narrowed to are %s", c, strings.Join(protocol.CensusAreas, ","))}
		}
		if !slices.Contains(a.Collect, c) {
			a.Collect = append(a.Collect, c)
		}
	}
	sort.Strings(a.Collect)
	return a, nil
}

// applyCollect settles what a narrowed census holds. A host whose census
// was taken by this build (staged) collected only the parts asked; one whose
// daemon answered (an older daemon that cannot be staged through, a dev
// build) collected everything, and a guest's census is taken by the guest's
// own tier, in full. When every host was narrowed, or some were, the record
// is cut to the parts asked — so that it says, and holds, exactly that —
// and the header says collected=<parts>. When none could be, nothing is
// cut, the census is a whole one, and the header says collected=full.
func (o *inventoryOptions) applyCollect(doc *census.Doc) {
	narrow, full := 0, []string{}
	for _, inv := range doc.Hosts() {
		if inv.Via == "staged-binary" {
			narrow++
		} else {
			full = append(full, census.HostPath(inv, ""))
		}
	}
	if narrow == 0 {
		doc.Reach = strings.Replace(doc.Reach, "+collect="+strings.Join(o.ask.Collect, ","), "", 1)
		if doc.Fleet != nil {
			doc.Fleet.Reach = doc.Reach
		}
		frontCollected = "full"
		// A narrowing that was wanted and refused is said, with the reason
		// the daemon path recorded (daemon text: escaped). Silent, it reads
		// as a first look: collected=full is also what a first look says.
		for _, inv := range doc.Hosts() {
			if inv.Staged != nil && inv.Staged.Note != "" {
				fmt.Fprintf(os.Stderr, "hauntty: collected in full on %s, not narrowed to %s (%s)\n",
					shown(strings.Join(full, ", ")), strings.Join(o.ask.Collect, ","), shown(inv.Staged.Note))
				break
			}
		}
		return
	}
	for _, inv := range doc.Hosts() {
		if o.ask.HostListOnly {
			// The host is not a target: its own census is its domain list,
			// its guests' the parts asked. A daemon that answered in full
			// is cut the same way.
			for i := range inv.VMs {
				trimCensus(inv.VMs[i].Nested, o.ask.Collect)
			}
			trimOwn(inv, []string{"vms"})
			continue
		}
		trimCensus(inv, o.ask.Collect)
	}
	frontCollected = strings.Join(o.ask.Collect, ",")
	if len(full) > 0 {
		fmt.Fprintf(os.Stderr, "hauntty: collected in full on %s (its daemon answered: it cannot be narrowed), kept to %s\n", strings.Join(full, ", "), frontCollected)
	}
}

// trimCensus keeps the parts of a census, and of every census nested in it,
// that were asked: the record then holds — and its reach says — exactly
// those. A unit asked by name stays (it is a facet, not the units part).
func trimCensus(inv *protocol.InventoryInfo, areas []string) {
	if inv == nil {
		return
	}
	for i := range inv.VMs {
		trimCensus(inv.VMs[i].Nested, areas)
	}
	trimOwn(inv, areas)
}

// trimOwn is trimCensus of one machine's own parts, its guests left as they
// are.
func trimOwn(inv *protocol.InventoryInfo, areas []string) {
	if inv == nil {
		return
	}
	keep := func(area string) bool { return slices.Contains(areas, area) }
	if !keep("containers") {
		inv.Containers = nil
	}
	if !keep("containers/os") {
		// What only the containers' OS part reads: each image's OS and the
		// packages in it.
		for i := range inv.Containers {
			inv.Containers[i].OS, inv.Containers[i].Packages = nil, nil
		}
	}
	if !keep("ports") {
		inv.Ports = nil
	}
	if !keep("units") {
		var named []protocol.UnitInfo
		for _, u := range inv.Units {
			if u.Named {
				named = append(named, u)
			}
		}
		inv.Units = named
	}
	var sources []protocol.SourceInfo
	for _, src := range inv.Sources {
		area, _, _ := strings.Cut(src.Area, "/")
		if area == "cri" || area == "k8s" {
			area = "containers"
		}
		if src.Area == "containers/os" || src.Area == "packages/containers" {
			area = "containers/os"
		}
		if slices.Contains(protocol.CensusAreas, area) && !keep(area) {
			continue
		}
		sources = append(sources, src)
	}
	inv.Sources = sources
	inv.Collected = append([]string(nil), areas...)
	sort.Strings(inv.Collected)
	if !keep("vms") {
		inv.VMs = nil
	}
	protocol.BuildVisibility(inv)
}

// inventoryLong is the help text of `hauntty inventory`.
const inventoryLong = `Takes a live census: what runs where — machines, libvirt guests, containers,
listening ports, systemd units — and answers questions from it.

A question about machines: hauntty ask <targets> '<query>' …   (it picks the route,
  opens your sessions, collects only what the questions need; hauntty ask --help)
The whole census of a fleet, guests included (nothing is installed in them):
  hauntty inventory --connect a,b --name X --guests [--ask '<query>' …]
  (the sessions X-a, X-b exist already? --each X-a,X-b in place of --connect … --name X)
  A question collects what it needs: a pkg, unit, kerr or health query adds its facet.

It is always saved. There is no save flag, and no need to redirect the output:
  the first line's saved= names the file (~/.hauntty/census/<sessions>/<UTC>.flat).
  Print the census; redirecting it only costs a second call to read it.
Ask, do not parse:  --ask 'port tcp/5432'  --ask 'not port tcp/22'  --ask 'count ctr>=3'
                    --ask 'pkg curl version<8.5.0'  --ask 'ctr by image'  --ask 'port user!=root ctr='
                    [not] <kind> [<positional>…] [<key><op><value>…] [by <key>] — the words of a
                    flat line. Every answer names the machines that were not read (unread:).
A later question:   hauntty inventory --ask '…'   (= --from last: the newest saved census; offline)
What changed:       hauntty changed (since your first look), or the same call with --diff
One machine:        hauntty ask hv1/vm-008 'port' 'ctr' 'unit'   (from your saved census while it is fresh)
Act on an answer:   hauntty run '{{a1}}' --change "cmd" --verify   (or exec --on-ask / --on)
A report:           a template with {{a1}}, {{a1.md}}, {{ask: <query>}}; hauntty fill <targets> tpl
All of the format:  hauntty inventory --contract

The census covers libvirt guests, containers (docker + podman, rootful +
rootless, Kubernetes pods via crictl/kubectl), listening ports with process
and systemd-unit attribution, and systemd units (running non-stock services,
users' services, failed units). Every probe reports how it read (api / cli /
sudo-cli / procfs / crictl / kubectl / systemctl) and whether it could (ok /
absent / denied), so "nothing listed" is never ambiguous. The result's
visibility block rolls that up: one boolean to check before concluding that
nothing runs somewhere.

The view. With no view flag a census of one or two machines prints a tree;
of three or more it prints one line per distinct fact with the machines that
state it (--by-fact, below) — a fleet in one screen instead of thousands of
lines — and its header names the saved flat file, which --from asks again offline.
--tree, --flat, --by-fact, --summary, --json and --diff choose explicitly.
The machine-readable outputs (--flat, --by-fact, --json) are a contract:
"hauntty inventory --contract" prints the grammar, every line kind and field,
the guarantees and the compatibility rule; "--schema [census|by-fact|ask|
by-class|agreements]" prints the JSON Schema of a --json output.

When the session's daemon is older than this client, the census is taken by
this client's own build, staged on the host (/tmp/hauntty-staged-<uid>-...,
sha256-guarded, reused when present) and run as a command in your session:
"via": "staged-binary". Nothing is restarted (ADR-0005). It needs a session
you named (SID or name); through a host ref, or with --no-staged, the daemon's
own census answers and "staged.note" says so.

With --nest, running VMs that have a live hauntty session are recursively
inventoried and embedded — one command shows containers inside VMs,
pstree-style. With --via-agent (or --guests), guests are also reached over the
qemu-guest-agent, which needs no session, no sshd and no guest credentials —
and nothing of hauntty's inside the guest:

  By default the census runs a read-only script in each guest, as root, over
  the agent, and writes nothing there. --deploy is the only write.

Per guest, the first tier that applies answers, and the result says which
(tier= on the guest's machine line, nested_tier in --json):
  guest-binary  a trusted hauntty already in the guest runs its own census
                (the most precise: the same collectors as on a host)
  shell-probe   no trusted hauntty there — the default: one read-only sh
                script over guest-exec (/proc, systemctl, podman/docker ps,
                dpkg-query/rpm/apk db), parsed on the hypervisor side into the
                same census; what it could not read is a blind line
  agent-info    the agent refuses guest-exec: its own queries give the guest's
                os/kernel/hostname/addresses; its contents stay a blind line
--deploy forces guest-binary everywhere (it places this build where the guest
has no current one). --guest-tier T[,T] restricts the tiers.
--depth descends further, so a guest that is itself a hypervisor reports its
own guests (binary tier only).

--guests is --nest --via-agent in one word (the same word exec, kernel and
wait use). One call for a fleet of guests you cannot log into:

  hauntty inventory --each A,B --guests --vm-match 'qa-*' --deploy \
      --kernel --pkg openssl --unit metrics-agent.service --flat

  --vm-match G[,G]   only the domains whose name matches a glob are listed as
                     vm rows and nested (vms_filtered counts the rest). Never
                     widened: where an older daemon would have to take the
                     census itself, the call is refused. Zero matches = error.
  --deploy           optional, and the one write a census can make: an in-scope
                     running guest whose hauntty is absent or not this build
                     gets this build at /tmp/hauntty-agent first (sha256-
                     guarded, arch-checked), then is censused by it. Without
                     it a guest with no hauntty is censused by the read-only
                     script (tier=shell-probe) — and so is one with an older
                     hauntty that could not answer every facet asked: that
                     binary is bypassed (info= on the vm line says so).
  --kernel           per machine: this boot's kernel errors in brief (kerr=N on
                     the machine line, a kerr line per group, 5 at most)
  --pkg a,b          package versions (exact names), by the machine's own
                     manager: pkg <name> version= mgr= — and in every running
                     container, read out of its image without exec (dpkg and
                     apk): pkg <name> version= mgr= ctr=<name> scope=. Every
                     running container's line also says what its image is
                     (os=debian-12 pkg=dpkg; os=unknown for scratch).
  --unit x,y         always report these system units, running or not:
                     state=active|inactive|failed|absent enabled=
  --health           per machine: health up= load= cpus= psi= mem_avail= swap=
                     steal= flags= (psi-cpu, psi-mem, psi-io, load-high,
                     mem-low, swap-used, steal-high — or ok). And the GPUs,
                     host first: every card the PCI bus lists, whatever holds
                     it — gpu <pci> "<name>" placement=host|host+mig|vgpu|
                     vm:<domain>|unbound driver= … flags= — with telemetry
                     where the card can be read; a card passed to a guest is
                     read in that guest, and only such a guest is asked about
                     GPUs. GPU flags: gpu-throttled, gpu-hot, gpu-capped,
                     gpu-power-max, gpu-clock-low, gpu-link-degraded, gpu-ecc.
                     reasons=0x… is the driver's raw throttle mask.
  --guest-parallel   guests in flight per hypervisor: auto (its CPU count
                     clamped to 4-64) or 1-128. A pressure guard halves it
                     while the hypervisor's PSI is high; the header says so
                     (guest_parallel= guest_parallel_min= throttled=).
Every machine line also says what the machine is (os= kernel= init= pkg=),
every port line who listens (user=), every unit line whether it is enabled.

--self runs the collectors here and now with no daemon and no session, which is
what a hypervisor executes inside a guest over the agent.

--summary flattens the census to one row per machine — the host and every
guest by path (node02, node02/gw01) — with running containers by scope
(runtime/scope[:owner]; Kubernetes as <runtime>/k8s), VMs running/total,
distinct listening TCP ports, units (running non-stock / failed) and condensed
blind spots; with --json it is one compact object
{"machines":[...],"totals":{...},"complete":bool,"blind_spots":[...]}. It is
computed client-side from the same census, so it works with --nest,
--via-agent and --self.

--flat is the census as one line per entity — the host and every guest, by
path — in the words --ask reads, so a question needs no schema:
  <path> machine complete= root= sudo= via= tier= os= kernel= init= pkg= kerr=
  <path> count ctr= ctr.system= ctr.user= ctr.k8s= port.tcp= unit.failed= kerr= vm=
  <path> vm <name> state= vcpu= mem_mib= cur_mib= ips= agent= nested= note=
  <path> ctr <runtime>/<scope>[:<owner>] <name> image= state= ports= ns= pod= infra=1
  <path> svc k8s <ns>/<name> type= ports=<nodeport>-><port>/<proto> ext=
  <path> port <tcp|udp>/<port> <process> addrs= unit= vm= user= ctr= owner=
  <path> unit <system|user:<owner>> <unit> state= enabled= desc=
  <path> health up= load= cpus= psi= mem_avail= swap= steal= flags=      (--health)
  <path> gpu <pci> "<name>" placement= driver= util= mem= temp= … flags=   (--health)
  <path> pkg <name> version= mgr=            (--pkg)
  <path> kerr <message pattern> count= prio= injected=1   (--kernel)
  <path> blind <area> <what could not be seen, and why>
No pids, no "Up 3 hours": two censuses of an unchanged estate are identical.

Every census taken here is saved (0600) as ~/.hauntty/census/<label>/<UTC>.json
and .flat (label = the -s ref, or the --each refs sorted and joined by "+";
newest 50 kept; --no-save opts out). The first line says where: the header's
saved=, else "# census saved: …" (on stderr with --json / --summary).
Answer later questions from that file (--from <file> --ask '…') instead of
re-taking the census.

--by-fact inverts the census for a fleet: one line per distinct fact with the
machines that have it — rare facts (the anomalies) first, blind spots before
everything:
  242/248 port tcp/53 systemd-resolve unit=systemd-resolved.service user=systemd-resolve bind=lo
   19/248 port tcp/4444 nc unit=metrics-agent.service user=root bind=any   on: <machines>
  203/248 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg   except: <machines>
    6     blind contents not censused — agent not answering   on: <machines>
A fact on every machine has no list; on most, "except:" names the minority;
otherwise "on:". Machine addresses, hostnames and pids are not facts (bind= is
any|lo|addr); five or more facts that differ in one field's value print as one
line with that field as *(n). It is a view: every guest is still visited, the
saved census is complete (--from <file> --ask asks it again), --diff compares
full records. Works with --each, -s and --from. Four things keep it inside
one tool result: machine lists fold numbered siblings by prefix, exactly —
node03/qa-n03-{008,024} is node03/qa-n03-008 node03/qa-n03-024 (--full-names
writes them out); a level of one or two machines beside a deduplicated one
(two hypervisors over their guests) prints each machine's blind lines, its
flagged health/gpu lines and "<path> totals …   rest: grep '^<path> ' <file>"
instead of its facts; of the facts every machine of a level shares the
first 20 are printed, then "# … +N more common facts (--by-fact --all)"; and
a port a container of that machine publishes (ctr= on the line) reads
<proto>/* — its number is in that ctr line's ports= — so a listener NO
container explains stands on a line of its own.
--all lifts the last three. --json always has full names and every fact.
Each deduplicated level opens with "# <level> totals running_ctr= … read=
unread= with_ctr= by_scope= by_image= port_tcp= …": its sums, over the
machines read. Per machine: its count line (<path> count ctr= ctr.system=
ctr.user= ctr.k8s= port.tcp= unit.failed= kerr= vm=).

--ask '<query>' answers instead of printing the census; repeat it for
several questions in one call. An answer is by-fact lines (ask v1):
  # [a1] not port tcp/22   level=guests read=388 unread=8   total=200 on 200
  200/388 not port tcp/22   on: <machines>
  [a1.u] unread: 8   <machines>   (not checked: say so)
In the agent profile (unless --all) it is ask v2: the machines not read once
per call, by why, then each question and its lines, rarest first:
  [u1] unread 8, not checked (say so) — agent=absent: <machines>
  # [a1] not port tcp/22   200 of 388 read [u1]
  200 not port tcp/22   on: <machines>
A machine matches when one of its lines does; "not" = the machines read with
no such line; "by <key>" = one line per value. Operators = != < <= > >=
(numbers as numbers; version by the package manager's rules: dpkg and rpm).
"key=" is "the field is absent", "key=*" is "present": 'port ctr=' is a
listener no container publishes. --level hosts|guests|all chooses the
machines (default: the deepest level with 3 or more). A query that cannot be
read, or asks about a facet this census did not collect (pkg without --pkg),
stops before any probe with exit status 2 and the query to run instead.
With --ask the by-fact view is printed only when --by-fact asks for it too.

--diff [<file>] takes a fresh census and prints what changed against <file> or
the newest saved census of the same targets: "+ line", "- line",
"~ <old line> => field: old → new". From 3 machines identical changes are
One line with their machines ("31 ~ unit system x.service => state: active →
inactive   on: …"); --flat beside --diff keeps one line per machine. A
machine that became unreadable (shut off, agent gone) is one line — "-
<path> unreadable now (<why>): N facts not compared" — never a list of
removals: nothing is known about it, so never report it as fixed. Fields
that move by themselves (health/GPU flags, cur_mib, kernel-error counts) are
counted, not listed (--volatile lists them). --json gives
{"added":[],"removed":[],"changed":[{"key","from","to"}],"readability":[],
"groups":[],"summary":{}}.
--from <file> renders a saved census offline (any view, --ask included, no
session); --from <new> --diff <old> compares two saved censuses.

--each A,B censuses several sessions' hosts in parallel (session SIDs or
names; a host ref is refused, as for exec --each): one flat view, one summary,
or with --json {"taken_at","machines":[census…],"errors":[…],"summary":{…}}.
Exit 1 when a target could not be censused.

  hauntty inventory --each X-node02,X-node03 --nest --via-agent --flat
  hauntty inventory --from last --ask 'ctr'
  hauntty inventory --each X-node02,X-node03 --nest --via-agent --diff

Inventory observes; it never starts, stops, or changes anything.`

// newInventoryCmd is `hauntty inventory`, its flags bound to o.
func newInventoryCmd(o *inventoryOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "inventory [--diff [<file>]]",
		Aliases: []string{"inv", "footprint"},
		Short:   "Live census of a host: VMs, containers, listening ports",
		Long:    inventoryLong,
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.contract {
				fmt.Print(census.ContractDoc(thisContract()))
				return nil
			}
			if o.handles {
				// Your named answers and proofs: each holds what its output
				// printed, so no census is read to list them.
				printHandles()
				return nil
			}
			if cmd.Flags().Changed("schema") {
				// "--schema by-fact": the value of a flag that also stands alone
				// arrives as an argument.
				which := o.schema
				if len(args) == 1 {
					which = args[0]
				}
				text, err := schemaText(which)
				if err != nil {
					return &codedError{Code: "usage", Msg: err.Error()}
				}
				fmt.Print(text)
				return nil
			}
			// --connect: the sessions it will stand for are known before
			// anything is connected, so the call is validated whole first.
			hosts, each, err := o.connect.plannedSessions(o.each, o.session)
			if err != nil {
				return err
			}
			if each != "" {
				o.each = each
			}
			if err := o.validate(args); err != nil {
				return err
			}
			if err := o.connect.connectFirst(hosts); err != nil {
				return err
			}
			if o.probeScript {
				// What the shell-probe tier would hand to /bin/sh -c in a guest
				// for this ask — for reading it, or running it by hand.
				fmt.Print(daemon.GuestProbeScript(o.ask.opts(false, 0)))
				return nil
			}
			if o.self {
				return o.runSelf()
			}
			return o.run(args)
		},
	}
	o.bindFlags(cmd.Flags())
	cmd.RegisterFlagCompletionFunc("session", completeSessionIDs)
	cmd.Flags().Lookup("schema").NoOptDefVal = "census"
	cmd.Flags().MarkHidden("probe-script")
	cmd.Flags().MarkHidden("no-gpu")
	_ = cmd.Flags().MarkHidden("collect")
	_ = cmd.Flags().MarkHidden("host-list-only")
	o.connect.bind(cmd)
	return cmd
}

// validate refuses combinations that have no single meaning.
func (o *inventoryOptions) validate(args []string) error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	if o.guests {
		// The same word exec / kernel / wait use for "and every guest".
		o.nest, o.viaAgent = true, true
	}
	// The census is the buffer: "last" is the newest one saved, and a
	// question with no target (--each, -s, --from, --self) is asked of it —
	// nobody has to handle a file name.
	o.fromLast = nil
	o.classValues = nil
	switch {
	case !o.byClass && (o.kinds != "" || o.values != "" || o.perMachine):
		return usage("--kinds, --values and --per-machine shape the class table: add --by-class (one row per distinct combination of what machines run, every machine once)")
	case o.byClass && (o.flat || o.byFact || o.summary || o.diff || o.tree):
		return usage("--by-class is a view of its own: drop --flat / --by-fact / --summary / --diff / --tree")
	case o.byClass:
		kinds := o.classOpts().Kinds
		for _, k := range kinds {
			if !census.IsClassKind(k) {
				return usage("--kinds " + k + ": the class table has the kinds port, ctr, unit, pkg, kerr, vm, health, gpu")
			}
		}
		if len(kinds) == 0 {
			kinds = census.ClassKindNames()
		}
		vals, err := census.ParseClassValues(o.values, kinds)
		if err != nil {
			return err
		}
		o.classValues = vals
	}
	if o.from == "last" || o.from == "" && len(o.asks) > 0 && o.each == "" && o.session == "" && !o.self && o.connect.hosts == "" {
		l, err := freshLastCensus(o.maxAge, "an answer")
		if err != nil {
			return err
		}
		o.fromLast, o.from = &l, l.JSON
	}
	if o.hostList && (o.collect == "" || !o.viaAgent) {
		return usage("--host-list-only narrows a census of guests whose host is not a target: it goes with --collect and --via-agent (what hauntty ask sets)")
	}
	if o.collect != "" && !o.self && !o.collecting {
		// A narrowed census answers the front-door call that took it and is
		// not saved: as a census of its own it would read as "none" for the
		// parts it never collected.
		return usage("--collect narrows the census a staged `--self` run takes for a question of `hauntty ask`; a census of your own is whole: drop --collect")
	}
	ask, err := o.readCensusAsk()
	if err != nil {
		return err
	}
	o.ask = ask
	asked := ask.Scope.filtered() || ask.Deploy || len(ask.facets()) > 0 || strings.TrimSpace(o.scope.parallel) != "" || len(ask.Tiers) > 0
	binaryTier := len(ask.Tiers) == 0
	for _, t := range ask.Tiers {
		binaryTier = binaryTier || t == protocol.TierGuestBinary
	}
	switch {
	case o.deploy && !o.viaAgent:
		return usage("--deploy places this build in the guests a census nests over their agents: add --guests (or --via-agent)")
	case len(ask.Tiers) > 0 && !o.viaAgent:
		return usage("--guest-tier chooses how guests are censused over their agents: add --guests (or --via-agent)")
	case o.deploy && !binaryTier:
		return usage("--deploy places a hauntty for the " + protocol.TierGuestBinary + " tier, which --guest-tier " + strings.Join(ask.Tiers, ",") + " excludes")
	case o.from != "" && asked:
		return usage("--from renders a saved census: --vm-match, --deploy, --guest-tier, --kernel, --pkg, --unit and --guest-parallel shape a census being taken")
	case strings.TrimSpace(o.scope.parallel) != "" && !o.viaAgent:
		return usage("--guest-parallel bounds the fan-out over guests: add --guests (or --via-agent)")
	}
	if o.volatile && !o.diff {
		return usage("--volatile widens what --diff reports (health and GPU flags, a balloon's cur_mib, kernel-error counts, readings): add --diff")
	}
	if err := o.readAgreements(); err != nil {
		return err
	}
	if err := o.readQueries(); err != nil {
		return err
	}
	return o.checkViews(args)
}

// readAgreements reads and parses the agreements BEFORE anything is
// probed; on a live census their every / no rules imply what to collect,
// like a question.
func (o *inventoryOptions) readAgreements() error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	o.rules, o.rulesName = nil, ""
	if o.agreeInit {
		switch {
		case o.noAgree:
			return usage("--agree-init writes an agreement and --no-agree ignores them: pick one")
		case len(o.agree) > 1:
			return usage("--agree-init writes one file: give one --agree <file> (default: ~/.hauntty/agreements/default)")
		}
	} else {
		rules, name, err := loadAgreements(o.agree, o.noAgree || o.self)
		if err != nil {
			return err
		}
		o.rules, o.rulesName = rules, name
		if qs := census.AgreeQueries(rules); len(qs) > 0 && o.from == "" {
			ask, err := withImpliedFacets(qs, o.ask)
			if err != nil {
				return err
			}
			o.ask = ask
		}
	}
	return nil
}

// readQueries parses --ask and checks it against what this census
// collects, BEFORE anything is probed: a typo must not cost a fleet census.
func (o *inventoryOptions) readQueries() error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	o.queries = nil
	if len(o.asks) > 0 {
		// Each question on its own: one that cannot be answered as written
		// is answered by its refusal, in its place. A call with none to
		// answer is refused before anything is probed.
		qs := census.ParseAsksEach(o.asks)
		if len(census.Answerable(qs)) == 0 {
			return askExit(census.FirstRefusal(qs), o.json)
		}
		o.queries = qs
		from := "hauntty inventory --from <the saved= file of this census>"
		switch {
		case o.self:
			return usage("--ask answers over a census taken through a session or loaded from a file: run it as `hauntty inventory -s <session> --ask '…'` or `hauntty inventory --from <file> --ask '…'`")
		case o.flat:
			return usage("--ask prints answers and --flat every line: one call each — the census is saved either way, so the second is offline: `" + from + " --flat`")
		case o.summary:
			return usage("--ask prints answers and --summary a table: one call each — the second is offline: `" + from + " --summary`")
		case o.tree:
			return usage("--ask prints answers and --tree the tree: one call each — the second is offline: `" + from + " --tree`")
		case o.json && (o.byFact || o.diff):
			return usage("--ask --json prints the answers object alone: drop --by-fact / --diff here and run that view as its own call (`" + from + " --by-fact --json`)")
		}
		if o.from == "" {
			// A question implies what to collect: the facets its
			// queries need are added to the ones the flags named, and reach=
			// records them exactly as if the flags had been given.
			for i, q := range qs {
				var ae *census.AskError
				if _, err := census.ImpliedFacets([]*census.AskQuery{q}, facetsOfAsk(o.ask)); q.Refusal() == nil && errors.As(err, &ae) {
					qs[i] = census.RefusedAsk(q.Raw, ae)
				}
			}
			ask, err := withImpliedFacets(census.Answerable(qs), o.ask)
			if err != nil {
				var ae *census.AskError
				if errors.As(err, &ae) {
					return askExit(err, o.json)
				}
				return err
			}
			o.ask = ask
			for i, q := range qs {
				if q.Refusal() != nil {
					continue
				}
				if err := census.AskFacetError(q, facetsOfAsk(ask), true); err != nil {
					qs[i] = census.RefusedAsk(q.Raw, err)
				}
			}
			if len(census.Answerable(qs)) == 0 {
				return askExit(census.FirstRefusal(qs), o.json)
			}
		}
	} else if o.level != "" {
		return usage("--level chooses the machines an --ask answer is about (hosts, guests, all): add --ask '<query>', e.g. `--ask 'port tcp/22' --level hosts`")
	}
	return nil
}

// checkViews refuses views and targets that have no single meaning
// together. --flat beside --diff changes nothing (the diff is already flat
// lines): "the same call with --diff" — what the brief tells an agent to
// run after a --flat census — must parse.
func (o *inventoryOptions) checkViews(args []string) error {
	usage := func(msg string) error { return &codedError{Code: "usage", Msg: msg} }
	modes := 0
	for _, on := range []bool{o.flat && !o.diff, o.summary, o.diff, o.byFact, o.tree} {
		if on {
			modes++
		}
	}
	switch {
	case len(args) > 0 && !o.diff:
		return usage(fmt.Sprintf("unexpected argument %q: only --diff takes a <file> (the baseline)", args[0]))
	case modes > 1:
		return usage("--flat, --by-fact, --summary, --tree and --diff are different views: pick one (--by-fact, --summary and --diff combine with --json; --diff is already flat lines, so --flat --diff is --diff)")
	case o.tree && o.json:
		return usage("--tree is the view for people; --json is the object: pick one")
	case o.flat && o.json:
		return usage("--flat is the line view; --json is the object: pick one")
	case o.each != "" && o.session != "":
		return usage("--each names every target; it cannot be combined with -s")
	case o.from != "" && (o.each != "" || o.session != ""):
		return usage("--from renders a saved census offline: it takes no -s / --each")
	case o.from != "" && o.diff && len(args) == 0:
		return usage("--from with --diff compares two files: name the baseline (inventory --from <new> --diff <old>)")
	case o.self && (o.each != "" || o.from != "" || o.diff):
		return usage("--self censuses this machine in-process: it takes no --each / --from / --diff")
	}
	return nil
}

// run takes (or, with --from, loads) the census, saves it, and
// renders the requested view.
func (o *inventoryOptions) run(args []string) error {
	doc, label, saved, err := o.takeCensus()
	if err != nil {
		return err
	}
	saved, baseline, otherReach := o.keepCensus(doc, label, saved, args)

	// The answers come first: they are what was asked, and a long view after
	// them can be cut by a harness without taking them along. With --ask the
	// digest is printed only when --by-fact (or --diff) asks for it too.
	view := chooseView(o.viewFlags(), doc.MachineCount())
	askFailed := false
	if len(o.queries) > 0 {
		if view, askFailed, err = o.printAnswers(doc, saved, view); err != nil {
			return err
		}
	}
	if o.agreeInit {
		file := defaultAgreement()
		if len(o.agree) == 1 {
			file = o.agree[0]
		}
		n, err := agreeInit(file, doc, o.level)
		if err != nil {
			return err
		}
		fmt.Printf("wrote %s: %d proposed allow rules, commented <out> — one per line every read machine has; none is in force until you uncomment it (the file is read from now on; --no-agree ignores it)\n", file, n)
		return nil
	}
	if o.byClass {
		return o.printClass(doc, saved, askFailed)
	}
	rulesUnjudged, err := o.printView(view, doc, saved, label, baseline, otherReach)
	if err != nil {
		return err
	}
	if agentOut && !askFailed {
		nextHint = censusNext(o)
	}
	if askFailed {
		// A query was not answered as written (its place in the output says
		// why and what to run): exit status 2, like a query that does not parse.
		return &ExitError{Code: 2, Silent: true}
	}
	if doc.Fleet != nil && len(doc.Fleet.Errors) > 0 || rulesUnjudged {
		// A host not read, or a rule this census cannot judge: not a clean
		// verdict.
		return &ExitError{Code: 1, Silent: true}
	}
	return nil
}

// takeCensus is the census a call is about: read from a saved file, taken
// through several sessions (--each), or through one; narrowed to the parts
// asked, and refused when a guest filter matched nothing. saved is the
// file a census read from disk was saved as.
func (o *inventoryOptions) takeCensus() (doc census.Doc, label, saved string, err error) {
	switch {
	case o.from != "":
		d, lerr := loadCensusDoc(o.from)
		if lerr != nil {
			return doc, label, saved, &codedError{Code: "census_unreadable", Msg: lerr.Error()}
		}
		doc = d
		if o.fromLast != nil {
			// Which census this is, and how old: the header says both.
			if age, ok := o.fromLast.age(time.Now()); ok {
				doc.Age = ageText(age)
			}
		}
		if f := strings.TrimSuffix(strings.TrimSuffix(o.from, ".json"), ".flat") + ".flat"; fileExists(f) {
			saved = f
		}
	case o.each != "":
		refs := splitRefs(o.each)
		if len(refs) == 0 {
			return doc, label, saved, &codedError{Code: "usage", Msg: "--each needs at least one session SID or name"}
		}
		fleet, err := o.runInventoryEach(refs)
		if err != nil {
			return doc, label, saved, err
		}
		doc, label = census.Doc{Fleet: fleet, Reach: o.reach()}, censusLabel(refs)
		if o.connect.once && o.connect.hosts != "" {
			label = onceLabel(o.connect.hosts)
		}
	default:
		ref := firstNonEmpty(o.session, os.Getenv("HAUNTTY_SID"))
		conn, target, res, err := resolveSessionDetail(o.session)
		if err != nil {
			return doc, label, saved, err
		}
		defer conn.Close()
		inv, err := o.censusFor(conn, target, res)
		if err != nil {
			return doc, label, saved, err
		}
		o.finishCensus(inv, res.User)
		doc, label = census.Doc{Single: inv, Reach: o.reach()}, censusLabel([]string{ref})
	}

	if o.from == "" && len(o.ask.Collect) > 0 {
		o.applyCollect(&doc)
	}
	// Zero matches is an error, not an empty census: a mistyped glob must
	// not read as "no such guests run here".
	if o.from == "" {
		if err := checkVMMatched(doc, o.ask.Scope.Globs); err != nil {
			return doc, label, saved, err
		}
	}

	return doc, label, saved, nil
}

// keepCensus saves a census just taken and remembers it as the newest, and
// chooses the census --diff compares it with first (so that it is never
// compared with itself). It returns the file the output names (none for a
// one-shot) and the baseline.
func (o *inventoryOptions) keepCensus(doc census.Doc, label, saved string, args []string) (string, string, string) {
	// The baseline is chosen BEFORE this census is saved, or it would be
	// compared with itself.
	var baseline, otherReach string
	if o.diff {
		if len(args) == 1 {
			baseline = args[0]
		} else {
			baseline, otherReach = latestCensus(label, doc.Reach)
		}
	}
	if o.from == "" && !o.noSave {
		p, err := saveCensus(label, doc, time.Now())
		if err != nil {
			fmt.Fprintf(os.Stderr, "hauntty: warning: census not saved: %v\n", err)
		} else {
			saved = p
			refs := splitRefs(o.each)
			if len(refs) == 0 && o.session != "" {
				refs = []string{o.session}
			}
			if o.connect.once {
				refs = nil // its sessions are closed when the call ends: a later --from last asks offline
			}
			rememberLastCensus(p, label, refs, doc, o.viaAgent)
		}
	}
	if o.connect.once {
		// A one-shot is the whole interaction: the census is saved (a later
		// --from last still reads it) but no path, no handle and no next
		// step are advertised.
		saved = ""
	}

	return saved, baseline, otherReach
}

// printAnswers answers --ask from the census (an agreement leaves the lines
// it allows out) and returns whether an answer failed and the view still to
// print.
func (o *inventoryOptions) printAnswers(doc census.Doc, saved, view string) (string, bool, error) {
	if o.from != "" {
		// A question about a facet this census was not taken with is
		// answered by its refusal, in its place.
		for i, q := range o.queries {
			if q.Refusal() != nil {
				continue
			}
			if err := census.AskFacetError(q, census.FacetsOfReach(doc.Reach), false); err != nil {
				o.queries[i] = census.RefusedAsk(q.Raw, err)
			}
		}
		if len(census.Answerable(o.queries)) == 0 {
			return view, false, askExit(census.FirstRefusal(o.queries), o.json)
		}
	}
	askDoc := doc
	var leftOut [][]string
	if len(o.rules) > 0 {
		// With an agreement, an answer leaves the allowed lines out — and
		// says how many, and by which rule.
		askDoc = census.HideAgreed(doc, o.rules, o.level, true)
		leftOut = census.AllowedOut(o.queries, o.rules, doc, o.level)
	}
	res, err := census.RunAsks(o.queries, headed(askDoc), saved, o.level)
	if err == nil && len(o.rules) > 0 {
		// "Who does NOT have X" is answered on the whole census: leaving
		// an allowed X out would turn every machine into one without it.
		whole, werr := census.RunAsks(o.queries, headed(doc), saved, o.level)
		for i := range res.Asks {
			switch {
			case werr == nil && o.queries[i].Not:
				res.Asks[i] = whole.Asks[i]
			case i < len(leftOut):
				res.Asks[i].Notes = append(res.Asks[i].Notes, leftOut[i]...)
			}
		}
	}
	if err != nil {
		return view, false, err
	}
	// Every answer has a name, recorded with the answer as printed, so
	// that `hauntty fill` can write {{a1}} out later. A one-shot leaves
	// nothing behind, a name included.
	if !o.connect.once {
		nameAnswers(&res, saved, liveHosts(doc), o.printedAs())
	}
	if o.json {
		announceSaved(saved, o.from == "")
		printJSON(res)
	} else {
		printSized(os.Stdout, func(w io.Writer) { census.WriteAsks(w, res, o.factOpts()) })
		cutUnit, cutRemedy = "lines", "ask less in one call, or narrow a query (the census is saved: nothing is re-run)"
	}
	if o.json || !o.byFact && !o.diff {
		view = viewNone
	}
	return view, res.Failed(), nil
}

// printClass prints the class table (--by-class): every machine once,
// with the values an agreement allows left out of the classes.
func (o *inventoryOptions) printClass(doc census.Doc, saved string, askFailed bool) error {
	// The class table: every machine once.
	co := o.classOpts()
	co.Handles = saved != ""
	classDoc, allowed := doc, 0
	if len(o.rules) > 0 {
		// The values an agreement allows are left out of the class
		// definitions: what is normal is not a class.
		classDoc = census.HideAgreed(doc, o.rules, o.level, true)
		allowed = len(doc.Entries()) - len(classDoc.Entries())
	}
	cv, err := census.BuildClassView(classDoc.Entries(), co)
	cv.Allowed, cv.AgreeFile = allowed, o.rulesName
	if err != nil {
		return err
	}
	cv.Taken, cv.Saved = doc.Taken(), saved
	if o.json {
		announceSaved(saved, o.from == "")
		printJSON(cv)
	} else {
		printSized(os.Stdout, func(w io.Writer) { census.WriteClassView(w, cv, co) })
		cutUnit, cutRemedy = "lines", "narrow it: --kinds port (one kind), or --ask '<query>' for one question"
	}
	if askFailed {
		return &ExitError{Code: 2, Silent: true}
	}
	return nil
}

// printView prints the census in the view chosen, and says whether an
// agreement could not be judged on it.
func (o *inventoryOptions) printView(view string, doc census.Doc, saved, label, baseline, otherReach string) (rulesUnjudged bool, err error) {
	switch view {
	case viewNone:
	case viewDiff:
		if err := o.printDiff(doc, baseline, saved, label, otherReach); err != nil {
			return false, err
		}
	case viewFlat:
		census.WriteFlat(os.Stdout, headed(doc).FlatHdr(saved), doc.Entries())
	case viewByFact:
		// A view — and, from three machines, the default one: the census
		// just taken (and saved) is complete, every guest was visited; only
		// the output is deduplicated. Its header names the saved flat file.
		if o.json {
			announceSaved(saved, o.from == "")
			fv := census.FactViewOf(headed(doc), saved)
			if len(o.rules) > 0 {
				verdict, err := census.JudgeAgreements(o.rules, o.rulesName, doc, "")
				if err != nil {
					return false, err
				}
				verdict.Uncovered = census.UncoveredFacts(census.HideAgreed(doc, o.rules, "", false), verdict.Level)
				fv.Agreements = &verdict
				rulesUnjudged = verdict.Unjudged()
			}
			printJSON(fv)
		} else {
			fo := o.factOpts()
			fv := census.FactViewOf(headed(doc), saved)
			if len(o.rules) > 0 && !o.all {
				// The verdict first, then only what no rule covers.
				verdict, err := census.JudgeAgreements(o.rules, o.rulesName, doc, "")
				if err != nil {
					return false, err
				}
				fv = census.AgreedView(headed(doc), o.rules, saved)
				fo.Preamble = census.AgreePreamble(verdict, fo)
				rulesUnjudged = verdict.Unjudged()
			}
			printSized(os.Stdout, func(w io.Writer) { census.WriteFactView(w, fv, fo) })
			cutUnit, cutRemedy = "facts", "add --ask '<query>' for what you need (the census is saved; --flat prints every line, unbounded)"
		}
	case viewSummary:
		announceSaved(saved, o.from == "")
		if doc.Fleet != nil {
			printSummary(census.SummaryOfFleet(doc.Fleet), o.json)
		} else {
			printInvSummary(doc.Single, o.json)
		}
	case viewJSON:
		announceSaved(saved, o.from == "")
		printJSON(doc.Value())
	default:
		if saved != "" && o.from == "" {
			fmt.Println(savedLine(saved))
		}
		if doc.Single != nil {
			printInventory(doc.Single)
		} else {
			printFleetTree(doc.Fleet)
		}
	}
	return rulesUnjudged, nil
}

// repeatFlag is a flag that may be given several times, each value kept in
// order and whole (a query holds spaces and commas, so no splitting). An
// empty value clears the list: the flag's default is the empty string, and
// setting a flag back to its default must leave it as it started.
type repeatFlag struct {
	vals *[]string
	kind string
}

func (f repeatFlag) String() string { return "" }
func (f repeatFlag) Type() string   { return f.kind }
func (f repeatFlag) Set(v string) error {
	if v == "" {
		*f.vals = nil
		return nil
	}
	*f.vals = append(*f.vals, v)
	return nil
}

// askExit reports a query that cannot be answered as written: exit status 2,
// the offending token, what is valid there and a query that works. With
// --json the same as one error object.
func askExit(err error, asJSON bool) error {
	if asJSON {
		je := jsonError{State: "error", ErrorCode: "ask_invalid", Error: err.Error()}
		var ae *census.AskError
		if errors.As(err, &ae) {
			var hint []string
			if ae.Valid != "" {
				hint = append(hint, "valid: "+ae.Valid)
			}
			if in := ae.Instead(); in != "" {
				hint = append(hint, "run instead: "+in)
			}
			if ae.See != "" {
				hint = append(hint, census.AskSeeLabel+ae.See)
			}
			je.Error, je.Hint = fmt.Sprintf("--ask %s: %s", shellQuote(ae.Query), ae.Problem), strings.Join(hint, " — ")
		}
		printJSON(je)
		return &ExitError{Code: 2, Silent: true, Err: err}
	}
	return &ExitError{Code: 2, Err: err}
}

// reach is the reach of the census this invocation takes: how deep it
// looked, then the filter and the facets that shaped it.
func (o *inventoryOptions) reach() string {
	return reachWithAsk(census.Reach(o.nest, o.viaAgent, o.depth, o.noSudo), o.ask)
}

// checkVMMatched is the "zero matches" rule for a census: with --vm-match,
// at least one censused hypervisor must list a matching domain.
func checkVMMatched(doc census.Doc, globs []string) error {
	if len(globs) == 0 {
		return nil
	}
	var invs []*protocol.InventoryInfo
	if doc.Single != nil {
		invs = append(invs, doc.Single)
	}
	if doc.Fleet != nil {
		invs = append(invs, doc.Fleet.Machines...)
	}
	if len(invs) == 0 {
		return nil // nothing was censused: the fleet's errors say why
	}
	var where []string
	for _, inv := range invs {
		if len(inv.VMs) > 0 {
			return nil
		}
		note := ""
		for _, s := range inv.Sources {
			if s.Area == "vms" && s.Status != "ok" {
				note = "domains not read (vms: " + s.Status + ")"
			}
		}
		where = append(where, domainCount(census.HostPath(inv, ""), inv.VMsFiltered, note))
	}
	return vmNoMatchError(globs, where)
}

// savedLine names where the census was saved and what to do with it.
func savedLine(saved string) string {
	return "# census saved: " + saved + ` (ask it again offline: --from <file> --ask '…'; "what changed" → --diff)`
}

// announceSaved puts savedLine on stderr, so JSON on stdout stays clean —
// for a census saved by this call (fresh), not one --from loaded.
func announceSaved(saved string, fresh bool) {
	if saved != "" && fresh {
		fmt.Fprintln(os.Stderr, savedLine(saved))
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// printFleetTree is --each's text form: each host's tree, then the targets
// that could not be censused.
func printFleetTree(f *census.Fleet) {
	for i, m := range f.Machines {
		if i > 0 {
			fmt.Println()
		}
		printInventory(m)
	}
	for _, c := range f.Covered {
		fmt.Printf("\n%s [%s]: same machine as session %s — censused there\n", termSafe(c.Hypervisor), c.Session, c.CoveredBy)
	}
	for _, e := range f.Errors {
		fmt.Printf("\n%s: census failed  %s: %s\n", termSafe(e.Target), e.ErrorCode, termSafe(e.Error))
		if e.Hint != "" {
			fmt.Printf("  hint: %s\n", termSafe(e.Hint))
		}
	}
}

// printDiff compares this census with the baseline file (or says
// there is none, in which case this census just became it).
func (o *inventoryOptions) printDiff(doc census.Doc, baseline, saved, label, otherReach string) error {
	if baseline == "" {
		note := fmt.Sprintf("no saved census for %q to compare with", label)
		if otherReach != "" {
			note = fmt.Sprintf("no saved census for %q that looked as deep (reach=%s); the newest one looked at reach=%s: %s — pass it as <file> to compare anyway",
				label, doc.Reach, flatHeaderField(strings.TrimSuffix(otherReach, ".json")+".flat", "reach"), otherReach)
		}
		if saved != "" {
			note += " — this one is now the baseline: " + saved
		}
		if o.json {
			printJSON(map[string]any{"baseline": "", "saved": saved, "note": note,
				"added": []string{}, "removed": []string{}, "changed": []census.FlatChange{}})
		} else {
			fmt.Println("# " + note)
		}
		return nil
	}
	old, oldTaken, err := loadBaseline(baseline)
	if err != nil {
		return &codedError{Code: "census_unreadable", Msg: "baseline: " + err.Error()}
	}
	// A census narrowed to some parts, or to other guests, is not a
	// baseline of this one: what it never held would read as removed.
	baseReach := flatHeaderField(strings.TrimSuffix(strings.TrimSuffix(baseline, ".json"), ".flat")+".flat", "reach")
	for _, part := range []string{"+collect=", "+match="} {
		if b, c := reachPart(baseReach, part), reachPart(doc.Reach, part); baseReach != "" && b != c {
			return &codedError{Code: "baseline_mismatch", Msg: fmt.Sprintf("the baseline %s was taken with %s%s and this census with %s%s: lines one of them never held would read as added or removed — not compared",
				baseline, part, firstNonEmpty(b, "(none)"), part, firstNonEmpty(c, "(none)")),
				Hint: "compare with a census taken the same way (the same guests, every part)"}
		}
	}
	cur := doc.Entries()
	// An explicit baseline may have collected other facets: a line of a
	// facet only one of the two censuses collected is not compared (a kerr
	// line "removed" would read as fixed). The note says which.
	var facetNote string
	if bf := census.FacetsOfReach(flatHeaderField(strings.TrimSuffix(strings.TrimSuffix(baseline, ".json"), ".flat")+".flat", "reach")); bf.Known {
		cf := census.FacetsOfReach(doc.Reach)
		var drop []string
		if bf.Kernel != cf.Kernel {
			drop = append(drop, "kerr")
		}
		if bf.Health != cf.Health {
			drop = append(drop, "health", "gpu", "gpu-mig")
		}
		if strings.Join(bf.Pkgs, ",") != strings.Join(cf.Pkgs, ",") {
			drop = append(drop, "pkg")
		}
		if len(drop) > 0 {
			keep := func(es []census.FlatEntry) []census.FlatEntry {
				var out []census.FlatEntry
				for _, e := range es {
					if !slices.Contains(drop, e.Kind) {
						out = append(out, e)
					}
				}
				return out
			}
			old, cur = keep(old), keep(cur)
			facetNote = fmt.Sprintf("the baseline and this census did not collect the same facets (%s): %s lines were not compared",
				firstNonEmpty(flatHeaderField(strings.TrimSuffix(strings.TrimSuffix(baseline, ".json"), ".flat")+".flat", "reach"), "?")+" vs "+doc.Reach, strings.Join(drop, ", "))
		}
	}
	d := census.DiffFlatOpts(old, cur, census.DiffOpts{Volatile: o.volatile})
	if facetNote != "" {
		d.Note = strings.TrimPrefix(d.Note+"; "+facetNote, "; ")
	}
	d.Baseline, d.BaselineTaken, d.Taken, d.Saved = baseline, oldTaken, doc.Taken(), saved
	switch {
	case o.json:
		printJSON(d)
	case !o.flat && doc.MachineCount() >= census.DedupMin:
		// A fleet: one line per distinct change with its machines. --flat
		// beside --diff keeps one line per machine and change.
		census.WriteDiffGrouped(os.Stdout, d, census.DiffTextOpts{FullNames: o.fullNames})
	default:
		census.WriteDiffText(os.Stdout, d, census.DiffTextOpts{})
	}
	return nil
}

// censusFor takes the census of the session's host: by the daemon's own
// inventory op when the daemon is this client's build (or newer), else by a
// staged client-matching binary run through the session (ADR-0005), which
// brings this client's collectors to an older daemon without restarting it.
// The result says which in via/staged. A staged run that cannot happen falls
// back to the daemon, and says why.
//
// One budget covers the whole call (-t, else censusBudget): the staged run
// and its retries (inside runStaged), then the daemon's census and ITS
// transport retries (daemonCensus) — each path retried once, in one place,
// never nested, and nothing starts once the budget is spent.
func (o *inventoryOptions) censusFor(conn net.Conn, target string, res resolution) (*protocol.InventoryInfo, error) {
	deadline := time.Now().Add(o.censusBudget(o.viaAgent))
	daemonVer, _ := daemonVersionAt(res.Sock)
	stage, why := stageDecision(daemonVer, VersionString())
	if len(o.ask.Collect) > 0 && !stage && why == "" {
		// A question narrowed to its kinds is collected by THIS build's
		// collectors, in your session (--self --collect): the daemon's own
		// census has no way to be narrowed, and no wire field is added.
		stage, why = true, "a narrowed collection runs this build's collectors in your session"
	}
	var note string
	switch {
	case !stage:
	case o.noStaged:
		note = "--no-staged: census by the daemon (" + why + ")"
	case res.Via == "host":
		// Staging runs a command in the session; a host ref resolved to that
		// daemon's primary, which may be another agent's shell.
		note = "not staged: -s named a host, whose primary session may be another agent's — name your own session (hauntty connect host --name X) for this client's collectors"
	case !res.namedSession():
		note = "not staged: the daemon's session list did not confirm -s as a SID or session name, so the session may not be yours"
	case !stagingSupportedVer(daemonVer):
		_, why := stagingSupported(daemonVer)
		note = "not staged: " + why
	default:
		inv, info, err := o.stagedInventory(res.Sock, target, deadline)
		if err == nil {
			if err := checkScopeEcho(inv, o.ask.Scope.Globs); err != nil {
				return nil, err
			}
			info.DaemonVersion = daemonVer
			inv.Via, inv.Staged = "staged-binary", info
			return inv, nil
		}
		note = "staged census failed, census by the daemon instead: " + err.Error()
	}
	// The daemon answers from here on. A daemon drops the request fields it
	// does not know, so a filtered census is REFUSED rather than asked of one
	// that does not know vm_match: it would come back as a
	// census of every guest (and, with --via-agent, would reach into every
	// guest to take it).
	scoped := daemonHasScopedCensus(daemonVer)
	if o.ask.Scope.filtered() && !scoped {
		return nil, scopedCensusRefusal(o.ask.Scope.Globs, daemonVer, firstNonEmpty(note, why))
	}
	// The daemon answers. With --via-agent that would make IT run the guest
	// binaries — and a daemon older than the guest-binary trust rule would
	// run a /tmp/hauntty any guest user planted, as root. Such a daemon only
	// takes the host census; the guests become a named blind spot.
	nestAgent, blind := viaAgentThroughDaemon(o.viaAgent, daemonVer, note, why)
	if time.Until(deadline) < minTryBudget {
		return nil, &codedError{Code: "timeout", Msg: "the census deadline was spent before the daemon could be asked: " + note,
			Hint: "raise it with -t"}
	}
	inv, err := o.daemonCensus(conn, res.Sock, target, nestAgent, o.depth, deadline)
	if err != nil {
		return nil, err
	}
	// The echo is the second lock on the same door: whatever the version
	// said, a census that does not name the filter was not filtered.
	if err := checkScopeEcho(inv, o.ask.Scope.Globs); err != nil {
		return nil, err
	}
	inv.Via = "daemon"
	if note != "" {
		inv.Staged = &protocol.StagedInfo{DaemonVersion: daemonVer, Note: note}
	}
	if blind != "" {
		inv.Warnings = append(inv.Warnings, blind)
	}
	// What an older daemon was asked and could not have honoured is said
	// once, as a blind spot — never left to look like "none found".
	if w := unhonouredAsk(o.ask, nestAgent, scoped, daemonVer, firstNonEmpty(note, why)); w != "" {
		inv.Warnings = append(inv.Warnings, w)
	}
	if blind != "" || len(inv.Warnings) > 0 {
		protocol.BuildVisibility(inv)
	}
	return inv, nil
}

// unhonouredAsk names what a census taken by a daemon that does not know the
// scoped-census fields did not do although this call asked for it ("" when the daemon knows the
// fields, or nothing of the kind was asked).
func unhonouredAsk(a censusAsk, nestAgent, scoped bool, daemonVer, why string) string {
	if scoped {
		return ""
	}
	missed := a.facets()
	if a.Deploy && nestAgent {
		missed = append(missed, "--deploy")
	}
	if len(missed) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: not collected — daemon %s took this census and predates them (%s)",
		strings.Join(missed, ", "), daemonVerLabel(daemonVer), firstNonEmpty(why, "no staged census was taken"))
}

// viaAgentThroughDaemon decides whether an --via-agent census may be asked of
// the daemon itself: only when it applies the guest-binary trust rule. Else
// it returns false and the blind spot that says why, naming the staging
// outcome (note, else the stage decision's why) as the other way out.
func viaAgentThroughDaemon(viaAgent bool, daemonVer, note, why string) (bool, string) {
	if !viaAgent || daemonHasGuestTrust(daemonVer) {
		return viaAgent, ""
	}
	reason := firstNonEmpty(note, why)
	if reason == "" {
		reason = "no staged census was taken"
	}
	return false, guestTrustBlindSpot(daemonVer, reason)
}

// daemonCensus asks the daemon for its census: first on conn, then — the
// census is read-only — on a fresh connection after a transient transport
// failure (transientTransport), every try within deadline. The ONE retry of the daemon
// path; the staged path retries inside runStaged.
func (o *inventoryOptions) daemonCensus(conn net.Conn, sock, target string, nestAgent bool, depth int, deadline time.Time) (*protocol.InventoryInfo, error) {
	tries := 0
	inv, _, err := withRetryBy(deadline, retryIdempotent, nil, func() (*protocol.InventoryInfo, error) {
		tries++
		if tries == 1 {
			return o.fetchInventoryBy(conn, target, nestAgent, depth, deadline)
		}
		if sock == "" {
			return nil, fmt.Errorf("inventory: transport lost and no socket to re-dial")
		}
		c, err := protocol.DialDaemonTimeout(sock, 2*time.Second)
		if err != nil {
			return nil, err
		}
		defer c.Close()
		return o.fetchInventoryBy(c, target, nestAgent, depth, deadline)
	})
	return inv, err
}

// censusBudget is a census call's whole deadline: -t, else 60 s, or 5 min
// when guests are reached over their agents (10 min with --deploy).
func (o *inventoryOptions) censusBudget(viaAgent bool) time.Duration {
	switch {
	case o.timeout > 0:
		return o.timeout // -t, like exec's: a census of a slow estate can need more
	case viaAgent && o.ask.Deploy:
		return 10 * time.Minute // a first --deploy moves ~9 MiB into every guest in scope
	case viaAgent:
		return 5 * time.Minute
	}
	return 60 * time.Second
}

// stagedInventory runs this client's `inventory --self` on the session's host.
func (o *inventoryOptions) stagedInventory(sock, sid string, deadline time.Time) (*protocol.InventoryInfo, *protocol.StagedInfo, error) {
	args := "inventory --self --json"
	if o.noSudo {
		args += " --no-sudo"
	}
	if o.viaAgent {
		args += " --via-agent" + intArg("depth", o.depth)
	}
	// The staged binary IS this client's build, so every census flag is one
	// it knows — this is where the filter is enforced in-process.
	args += o.ask.selfArgs(o.viaAgent)
	out, info, err := runStaged(sock, sid, args, time.Until(deadline))
	if err != nil {
		return nil, nil, err
	}
	var inv protocol.InventoryInfo
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		return nil, nil, fmt.Errorf("parse the staged census: %w", err)
	}
	return &inv, info, nil
}

// runSelf takes the census in this process. No socket, no daemon, no
// session: this is the form a guest runs when a hypervisor reaches it over the
// guest agent, and the reason there is one census implementation rather than a
// weaker second probe for machines hauntty cannot hold a session to.
func (o *inventoryOptions) runSelf() error {
	depth := 0
	if o.viaAgent {
		depth = o.depth
		if depth <= 0 {
			depth = 1
		}
	}
	inv := daemon.Census(o.ask.opts(o.noSudo, depth))
	if u, err := user.Current(); err == nil {
		census.StampOwnRootless(inv, u.Username)
	}
	if o.flat {
		doc := census.Doc{Single: inv, Reach: o.reach()}
		census.WriteFlat(os.Stdout, headed(doc).FlatHdr(""), doc.Entries())
		return nil
	}
	if o.byFact {
		v := census.FactViewOf(headed(census.Doc{Single: inv, Reach: o.reach()}), "")
		if o.json {
			printJSON(v)
		} else {
			census.WriteFactView(os.Stdout, v, o.factOpts())
		}
		return nil
	}
	if o.summary {
		printInvSummary(inv, o.json)
		return nil
	}
	if !o.json {
		printInventory(inv)
		return nil
	}
	printJSON(inv)
	return nil
}

// fetchInventory asks one daemon for its host's census. Inventory shells out
// to virsh/podman/docker with per-command timeouts, and --via-agent adds a
// round trip into every reachable guest, so allow a generous deadline.
func (o *inventoryOptions) fetchInventory(conn net.Conn, target string, nestAgent bool, depth int) (*protocol.InventoryInfo, error) {
	return o.fetchInventoryBy(conn, target, nestAgent, depth, time.Now().Add(o.censusBudget(nestAgent)))
}

// fetchInventoryBy is fetchInventory under a caller's absolute deadline.
func (o *inventoryOptions) fetchInventoryBy(conn net.Conn, target string, nestAgent bool, depth int, deadline time.Time) (*protocol.InventoryInfo, error) {
	conn.SetDeadline(deadline)
	resp, err := protocol.SendRequest(conn, &protocol.Request{
		Op:        protocol.OpInventory,
		SID:       target,
		NestAgent: nestAgent,
		NestDepth: depth,
		NoSudo:    o.noSudo,
		// Scoped-census fields: ignored by a daemon that does not know them,
		// which is why censusFor refuses a FILTERED census before it gets here (and why the facets
		// such a daemon did not collect are reported, unhonouredAsk).
		VMMatch:       o.ask.Scope.Globs,
		GuestParallel: o.ask.Scope.Parallel,
		NestDeploy:    o.ask.Deploy && nestAgent,
		FacetKernel:   o.ask.Kernel,
		FacetPkgs:     o.ask.Pkgs,
		FacetUnits:    o.ask.Units,
		NestTiers:     o.ask.Tiers,
		FacetHealth:   o.ask.Health,
	})
	if err != nil {
		return nil, err
	}
	if resp.Op == protocol.OpError {
		if strings.Contains(resp.Error, "unknown op") {
			return nil, fmt.Errorf("this daemon predates inventory — restart it to upgrade: hauntty kill <ref> && hauntty connect user@host")
		}
		return nil, fmt.Errorf("inventory: %s", resp.Error)
	}
	if resp.Inventory == nil {
		return nil, fmt.Errorf("inventory: empty response")
	}
	return resp.Inventory, nil
}

// nestVMs embeds a live inventory into each running VM that has a reachable
// hauntty session, matched by session host == VM name or session host/IP in
// the VM's addresses. Composition happens client-side on purpose: the host
// daemon never reaches into guests, it only reports what it sees; the caller
// composes what it can reach.
func (o *inventoryOptions) nestVMs(inv *protocol.InventoryInfo) {
	sessions := allLocalSessions()
	bound, _ := loadState() // an unusable record binds no session to a guest: every guest is then "no session"
	for i := range inv.VMs {
		vm := &inv.VMs[i]
		if vm.State != "running" {
			continue
		}
		matches := matchVMSessions(vm, sessions, bound)
		if len(matches) == 0 {
			// Not a warning when the daemon already reached it over the guest
			// agent, and phrased to name the cheaper fix when it could have.
			if vm.Nested != nil {
				continue
			}
			hint := "connect to it to nest its inventory"
			switch {
			case vm.Agent != nil && vm.Agent.Present && vm.Agent.Exec && !o.viaAgent:
				hint = "no session, but its guest agent answers — add --via-agent"
			case vm.Agent != nil && vm.Agent.Present:
				// Reachable through its agent only: there is nothing to connect to.
				hint = "its guest agent answers but did not give its contents (see its blind line)"
			}
			inv.Warnings = append(inv.Warnings, fmt.Sprintf("vm %s: %s", vm.Name, hint))
			continue
		}
		if vm.Nested != nil {
			continue // the guest agent already answered for it
		}
		// Try every matching session until one answers the inventory op — in
		// a mixed-version estate, an older daemon's session must not shadow a
		// newer one that can actually answer.
		var lastErr error
		for _, match := range matches {
			conn, err := protocol.DialDaemon(match.Sock)
			if err != nil {
				lastErr = err
				continue
			}
			nested, err := o.fetchInventory(conn, match.Info.SID, false, 0)
			conn.Close()
			if err != nil {
				lastErr = err
				continue
			}
			census.StampOwnRootless(nested, match.Info.User)
			vm.Nested = nested
			vm.NestedVia = "session"
			// A session's daemon that does not know the facets (its census
			// names no OS) dropped the ones it was asked for.
			if f := o.ask.facets(); len(f) > 0 && nested.OS == nil {
				vm.NestNote = "its session's daemon predates " + strings.Join(f, ", ") + ", so that was not collected — reach it with --via-agent --deploy, or upgrade that daemon"
			}
			break
		}
		if vm.Nested == nil && lastErr != nil {
			inv.Warnings = append(inv.Warnings, fmt.Sprintf("vm %s: %v", vm.Name, lastErr))
		}
	}
}

// matchVMSessions finds every live session that terminates on the given VM:
// a session of a daemon the operator connected to under the VM's name or one
// of its addresses (the typed target or its host part; bindings.go). What a
// daemon reports as its host or address does not make it the guest, not
// even for a daemon reached through an alias: its census would be embedded as the
// guest's, so a daemon could otherwise describe a machine that is not its
// own.
func matchVMSessions(vm *protocol.VMInfo, sessions []sessionCandidate, bound *clientState) []*sessionCandidate {
	var out []*sessionCandidate
	for i := range sessions {
		d := bound.Daemons[socketSID(sessions[i].Sock)]
		if d == nil || !sessions[i].Info.Alive {
			continue
		}
		if d.hostRefOf(vm.Name) {
			out = append(out, &sessions[i])
			continue
		}
		for _, ip := range vm.IPs {
			if d.hostRefOf(ip) {
				out = append(out, &sessions[i])
				break
			}
		}
	}
	return out
}

// allLocalSessions enumerates every session reachable through local sockets.
func allLocalSessions() []sessionCandidate {
	var all []sessionCandidate
	matches, _ := filepath.Glob(protocol.SocketGlob())
	for _, m := range matches {
		conn, err := protocol.DialDaemon(m)
		if err != nil {
			continue
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
		conn.Close()
		if err != nil {
			continue
		}
		for _, s := range resp.Sessions {
			all = append(all, sessionCandidate{Sock: m, Info: s})
		}
	}
	return all
}

// termSafe returns s for a terminal: unchanged when every rune is printable,
// else Go-quoted, so an escape sequence or a bidi override in a name prints
// as text instead of acting on the reader's terminal. Census strings are
// largely chosen by whoever runs the thing censused — container, unit and
// process names, store-sourced names, a guest's hostname, runtime stderr in
// notes — and a census of a guest is read by the hypervisor's operator.
func termSafe(s string) string {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return strconv.Quote(s)
		}
	}
	return s
}

// termSafeAll is termSafe over each element.
func termSafeAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = termSafe(s)
	}
	return out
}

// printInventory renders the census pstree-style.
func printInventory(inv *protocol.InventoryInfo) {
	fmt.Printf("%s  (%d vms · %d containers · %d ports · %d units)  taken %s%s%s\n",
		termSafe(inv.Hostname), len(inv.VMs), len(inv.Containers), len(inv.Ports), len(inv.Units), inv.TakenAt,
		accessSuffix(inv.Access), viaSuffix(inv))
	printTree(inv, "")
	for _, w := range inv.Warnings {
		fmt.Printf("warning: %s\n", termSafe(w))
	}
	// The blind-spot list is the difference between "nothing runs there" and
	// "we could not look", so it is printed last where it will be read.
	if v := inv.Visibility; v != nil && !v.Complete {
		fmt.Printf("\nincomplete — %d blind spot(s):\n", len(v.BlindSpots))
		for _, b := range v.BlindSpots {
			fmt.Printf("  · %s\n", termSafe(b))
		}
	}
}

// viaSuffix names which code took the census when it was not the daemon's.
func viaSuffix(inv *protocol.InventoryInfo) string {
	switch {
	case inv.Via == "staged-binary" && inv.Staged != nil:
		return "  [via staged " + shortVersion(inv.Staged.Version) + " at " + inv.Staged.Path + "]"
	case inv.Staged != nil && inv.Staged.Note != "":
		return "\nnote: " + inv.Staged.Note
	}
	return ""
}

func accessSuffix(a *protocol.AccessInfo) string {
	if a == nil {
		return ""
	}
	who := "user"
	if a.Root {
		who = "root"
	}
	return fmt.Sprintf("  [as %s, sudo=%s]", who, a.Sudo)
}

func printTree(inv *protocol.InventoryInfo, prefix string) {
	type node struct {
		line   string
		nested *protocol.InventoryInfo
	}
	var nodes []node

	// --health: the machine's health line and its cards, as the flat view
	// words them.
	for _, e := range census.FlatHealth(inv, "") {
		e.Path = ""
		nodes = append(nodes, node{line: termSafe(strings.TrimPrefix(e.String(), `"" `))})
	}
	for _, vm := range inv.VMs {
		line := fmt.Sprintf("vm %-24s %-9s %s", termSafe(vm.Name), termSafe(vm.State), strings.Join(termSafeAll(vm.IPs), " "))
		line = strings.TrimRight(line, " ") + vmReach(&vm)
		nodes = append(nodes, node{line: line, nested: vm.Nested})
	}
	for _, c := range inv.Containers {
		scope := c.Scope
		if c.Owner != "" {
			// Two users can run a container of the same name; the owner is
			// part of which one this is.
			scope += ":" + c.Owner
		}
		name := c.Name
		if c.Pod != "" {
			name = c.Namespace + "/" + c.Pod + "/" + c.Name
		}
		line := fmt.Sprintf("ct %-24s %s/%s  %-8s %s", termSafe(name), termSafe(c.Runtime), termSafe(scope), termSafe(c.State), termSafe(c.Status))
		if o := c.OS; o != nil {
			line += "  os=" + termSafe(strings.TrimSuffix(o.ID+"-"+o.VersionID, "-"))
		}
		if len(c.Ports) > 0 {
			line += "  " + strings.Join(termSafeAll(c.Ports), " ")
		}
		nodes = append(nodes, node{line: line})
	}
	for _, p := range inv.Ports {
		attr := p.Comm
		if p.VM != "" {
			// A machine scope's escaped unit string is noise once the domain
			// is known — show the VM attribution instead.
			attr += "  vm=" + p.VM
		} else if p.Unit != "" {
			attr += "  " + p.Unit
		}
		if attr == "" {
			attr = fmt.Sprintf("uid=%d", p.UID)
		}
		if p.User != "" {
			attr += "  user=" + p.User
		}
		nodes = append(nodes, node{line: fmt.Sprintf(":%d/%-5s %-16s %s", p.Port, p.Proto, ipShort(p.Addr), termSafe(attr))})
	}
	for _, u := range inv.Units {
		who := u.Scope
		if u.Owner != "" {
			who += ":" + u.Owner
		}
		state := u.State
		if u.Enabled != "" {
			state += "/" + u.Enabled
		}
		nodes = append(nodes, node{line: fmt.Sprintf("un %-32s %-14s %-8s %s", termSafe(u.Unit), termSafe(who), termSafe(state), termSafe(u.Desc))})
	}
	for _, p := range inv.Packages {
		nodes = append(nodes, node{line: fmt.Sprintf("pk %-32s %-14s %s", termSafe(p.Name), termSafe(p.Manager), termSafe(firstNonEmpty(p.Version, p.Status)))})
	}
	if k := inv.Kernel; k != nil {
		ring := ""
		if k.RingWrapped {
			ring = "  ring wrapped"
		}
		nodes = append(nodes, node{line: fmt.Sprintf("kernel   %d error line(s) this boot (%d userspace-injected)%s", k.Errors, k.Injected, ring)})
		for _, g := range k.Groups {
			flag := ""
			if g.UserspaceInjected {
				flag = "  [userspace-injected]"
			}
			nodes = append(nodes, node{line: fmt.Sprintf("kerr %5d× %-7s %s%s", g.Count, termSafe(g.Prio), termSafe(clipText(g.Msg, 100)), flag)})
		}
	}
	if o := inv.OS; o != nil {
		nodes = append(nodes, node{line: termSafe(strings.TrimSpace(fmt.Sprintf("os       %s %s  kernel %s  init %s  pkg %s",
			o.ID, o.VersionID, o.Kernel, o.Init, firstNonEmpty(o.Pkg, "-"))))})
	}
	if inv.UnitsStock > 0 {
		nodes = append(nodes, node{line: fmt.Sprintf("un (+%d stock system services not listed)", inv.UnitsStock)})
	}
	nodes = append(nodes, node{line: "sources  " + termSafe(sourcesLine(inv.Sources))})

	for i, n := range nodes {
		branch, cont := "├─ ", "│  "
		if i == len(nodes)-1 {
			branch, cont = "└─ ", "   "
		}
		fmt.Println(prefix + branch + n.line)
		if n.nested != nil {
			printTree(n.nested, prefix+cont)
		}
	}
}

// vmReach annotates a guest with how its contents were read, or how they could
// be. "agent" on a guest with no nested census is an invitation, not noise:
// it is the difference between unreachable and merely not asked for.
func vmReach(vm *protocol.VMInfo) string {
	if vm.NestedVia != "" {
		if vm.NestedTier != "" {
			return "  via=" + vm.NestedVia + "/" + vm.NestedTier
		}
		return "  via=" + vm.NestedVia
	}
	if vm.State != "running" || vm.Agent == nil {
		return ""
	}
	switch {
	case vm.Agent.Present && vm.Agent.Exec:
		return "  agent=ready"
	case vm.Agent.Present:
		return "  agent=limited"
	default:
		return "  agent=no"
	}
}

func sourcesLine(srcs []protocol.SourceInfo) string {
	var parts []string
	for _, s := range srcs {
		p := s.Area + "=" + s.Status
		if s.Source != "" {
			p = s.Area + "=" + s.Source + ":" + s.Status
		}
		if s.Note != "" {
			p += " (" + s.Note + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " · ")
}

func ipShort(addr string) string {
	switch addr {
	case "0.0.0.0", "::":
		return "*"
	}
	return addr
}

// bindFlags binds the flags of an inventory call to o, but for the
// --connect group, which wraps the command (connectFlags.bind): the
// defaults they state are o's values until a command line sets them.
func (o *inventoryOptions) bindFlags(fs *pflag.FlagSet) {
	fs.StringVarP(&o.session, "session", "s", "", "Session ref: SID, name, or host (default: $HAUNTTY_SID)")
	fs.BoolVar(&o.json, "json", false, "Emit the census as one JSON object (for agents)")
	fs.BoolVar(&o.nest, "nest", false, "Recursively inventory running VMs that have a live session (containers inside VMs)")
	fs.BoolVar(&o.viaAgent, "via-agent", false, "Also reach guests over the qemu-guest-agent (no session/sshd/credentials needed; runs a hauntty already in the guest, and places one only with --deploy)")
	fs.IntVar(&o.depth, "depth", 1, "Levels of guests to descend with --via-agent (a guest that is itself a hypervisor reports its own)")
	fs.BoolVar(&o.self, "self", false, "Census this machine in this process — no daemon, no session (what a guest runs over the agent)")
	fs.VarP(newSecondsDuration(&o.timeout, 0), "timeout", "t", "Client deadline for the census (default 60s, 5m with --via-agent, 10m with --deploy); duration or bare seconds")
	fs.BoolVar(&o.summary, "summary", false, "One row per machine (host + every guest by path): running containers by scope, VMs, TCP ports, blind spots; --json makes it one compact object")
	fs.BoolVar(&o.noStaged, "no-staged", false, "Never stage this client's binary: take the census with the daemon's own (older) collectors")
	fs.BoolVar(&o.flat, "flat", false, "One line per entity (machine, vm, ctr, svc, port, unit, pkg, kerr, blind) across the whole tree, in the words --ask reads; first line names the saved file")
	fs.BoolVar(&o.diff, "diff", false, "Take a census and print what changed (+ added, - removed, ~ changed fields) vs [<file>] or the newest saved census for the same targets. From 3 machines identical changes are one line with their machines (--flat beside it: one line per machine and change); a machine that became unreadable is one line, never a list of removals")
	fs.BoolVar(&o.volatile, "volatile", false, "With --diff: also report changes of fields that move by themselves (health and GPU flags, a balloon's cur_mib, kernel-error counts) and of readings; by default they are left out and counted")
	fs.StringVar(&o.from, "from", "", "Read a saved census offline — no session, no probe: a <file> (.json or its .flat), or \"last\" = the newest one you saved. \"last\" is the default for --ask with no --each / -s")
	fs.Var(newSecondsDuration(&o.maxAge, invMaxAgeDefault), "max-age", "With --from last (and --ask with no target): refuse a saved census older than this (a duration, or bare seconds; 0 refuses every one)")
	fs.StringVar(&o.each, "each", "", "Comma-separated session SIDs/names: census every one's host in parallel, one combined result (host refs refused)")
	fs.BoolVar(&o.noSave, "no-save", false, "Do not save this census under ~/.hauntty/census/")
	fs.BoolVar(&o.noSudo, "no-sudo", false, "Never escalate: report only what the running identity can see unaided")
	fs.BoolVar(&o.guests, "guests", false, "Also census every running guest: --nest --via-agent in one word (the word exec/kernel/wait use)")
	fs.BoolVar(&o.deploy, "deploy", false, "With --guests/--via-agent: place this build at /tmp/hauntty-agent in each in-scope running guest whose hauntty is absent or older, then census it with that binary (the most precise tier). Optional: without it such a guest is censused by a read-only script that writes nothing. The one write a census makes, and only when asked")
	fs.StringVar(&o.tiers, "guest-tier", "", "With --guests/--via-agent: only these guest tiers, comma-separated (guest-binary = a hauntty already in the guest; shell-probe = the read-only script; agent-info = the agent's own queries where guest-exec is disabled). Default: all, in that order")
	fs.BoolVar(&o.byFact, "by-fact", false, "One line per distinct fact with the machines that have it (rare first), instead of one line per entity per machine — a fleet of same-image guests in ~100 lines")
	fs.Var(repeatFlag{&o.agree, "file"}, "agree", "An agreement <file> (repeatable): rules in the --ask grammar, one per line — allow <query> | every <query> | no <query>. The digest then opens with the verdict and lists only what breaks a rule and what no rule covers; an --ask answer leaves allowed lines out. Default: ~/.hauntty/agreements/default when it exists")
	fs.BoolVar(&o.noAgree, "no-agree", false, "Ignore every agreement, the default one included")
	fs.BoolVar(&o.agreeInit, "agree-init", false, "Write a starting agreement from this census (to --agree <file>, default ~/.hauntty/agreements/default): one allow per line every read machine has, for you to edit. Never replaces a file")
	fs.BoolVar(&o.byClass, "by-class", false, "The class table: per kind the distinct value sets (classes: P0, C1, …), then one row per distinct combination with its machines — every machine exactly once, the whole per-machine picture in a fraction of the digest. Unread machines are in no class and are listed last")
	fs.StringVar(&o.kinds, "kinds", "", "With --by-class: only these kinds (port,ctr,unit,pkg,kerr,vm,health,gpu). One kind = \"the listening ports of every machine\"")
	fs.StringVar(&o.values, "values", "", "With --by-class: what a class is built from — port: port/process (default) | port | port/process/user; ctr: name | image; unit: name=state | name. As kind:projection, or bare when one kind has it")
	fs.BoolVar(&o.perMachine, "per-machine", false, "With --by-class: after the class definitions one line per machine (hv2/vm-244 P1 C0 U0) instead of grouped rows — the form for \"what is machine X\"")
	fs.BoolVar(&o.all, "all", false, "With the by-fact view: every fact of every level — no cap on the facts all machines share, and a level of one or two machines listed fact by fact. With --ask: every line and every field of an answer, the ask v1 text (without it the agent profile prints ask v2 — each line the thing's identity and the keys asked, rarest first, every line, the lists of the commonest dropped only over the output budget — and the other profiles print the lines with the most machines and with the fewest of a long answer, and count the ones between)")
	fs.BoolVar(&o.handles, "handles", false, "List your named answers and proofs (a1, c1, … — what `hauntty fill` and a target {{a1}} resolve) and exit")
	fs.BoolVar(&o.common, "common", false, "With the by-fact view: also list the facts every machine of a level shares (by default one line says how many there are)")
	fs.BoolVar(&o.fullNames, "full-names", false, "With the by-fact view: write every machine path out instead of folding numbered siblings (node03/qa-n03-{008,024})")
	fs.BoolVar(&o.tree, "tree", false, "The pstree-style view for people — the default for one or two machines; from three the default is the by-fact view")
	fs.BoolVar(&o.contract, "contract", false, "Print the census data contract — the grammar, every line kind and field of --flat and --by-fact, the guarantees and the compatibility rule — and exit")
	fs.StringVar(&o.schema, "schema", "", "Print the JSON Schema of a --json output and exit: census (default), by-fact, by-class, ask or agreements")
	fs.Var(repeatFlag{&o.asks, "query"}, "ask", "Answer a question from the census instead of printing it; repeat for several in one call. '[not] <kind> [<positional>…] [<key><op><value>…] [by <key>]' in the flat line's words: 'port tcp/5432', 'not port tcp/22', 'count ctr>=3', 'pkg curl version<8.5.0', 'ctr by image'. Works live and with --from <file> (offline)")
	fs.StringVar(&o.level, "level", "", "With --ask: the machines the answers are about — hosts, guests, guests/2 or all (default: the deepest level with 3 or more machines; the answer says which)")
	fs.BoolVar(&o.probeScript, "probe-script", false, "Print the read-only sh script the shell-probe tier runs in a guest (shaped by --kernel/--pkg/--unit) and exit")
	fs.BoolVar(&o.health, "health", false, "Per machine: a health line (uptime, load, PSI, memory, CPU steal) with threshold flags — and the GPUs, host first: every card the PCI bus lists, where it is placed (host, host+mig, vgpu, vm:<domain>, unbound), its telemetry and flags where it can be read; only a guest that holds a card is asked about GPUs")
	fs.BoolVar(&o.noGPU, "no-gpu", false, "With --health: the health line only, no GPU census (what a guest that holds no card is asked)")
	fs.BoolVar(&o.kernel, "kernel", false, "Per machine: this boot's kernel errors in brief (kerr=N, a kerr line per group; --json kernel{errors,ring_wrapped,groups})")
	fs.StringVar(&o.pkgs, "pkg", "", "Comma-separated exact package names to report per machine (version by dpkg-query / rpm / apk / pacman)")
	fs.BoolVar(&o.hostList, "host-list-only", false, "With --collect: this host is not a target, only its guests are; its own census is its domain list")
	fs.StringVar(&o.collect, "collect", "", "Narrow the census to these parts (containers,containers/os,ports,units,vms; containers/os is read with containers): what hauntty ask sets for a question that names its kinds")
	fs.StringVar(&o.units, "unit", "", "Comma-separated system units to report per machine whatever their state (active|inactive|failed|absent, enabled=)")
	o.scope.bind(fs)
}

var inventoryCmd = newInventoryCmd(&inventoryOptions{})

func init() {
	rootCmd.AddCommand(inventoryCmd)
}

// liveHosts is, for a census taken in this process through sessions, the
// session that reached each host as a target (@session): what an answer's
// handle keeps so that it can choose machines later. nil for a census read
// from a file.
func liveHosts(doc census.Doc) map[string]string {
	if doc.Fleet == nil || doc.Fleet.RootOf == nil {
		return nil
	}
	m := map[string]string{}
	for ref, root := range doc.Fleet.RootOf {
		if !looksLikeSIDRef(ref) {
			m[root] = "@" + ref
		}
	}
	return m
}

// reachPart is the value of one part of a reach= ("+match=" → "web-*"), ""
// when the reach has none.
func reachPart(reach, part string) string {
	i := strings.Index(reach, part)
	if i < 0 {
		return ""
	}
	v := reach[i+len(part):]
	if j := strings.Index(v, "+"); j >= 0 {
		v = v[:j]
	}
	return v
}

func facetsOfAsk(a censusAsk) census.Facets {
	return census.Facets{Known: true, Health: a.Health, Kernel: a.Kernel, Pkgs: a.Pkgs, Units: a.Units}
}

// withImpliedFacets is a with the facets a live census must collect to
// answer the queries added (impliedFacets).
func withImpliedFacets(qs []*census.AskQuery, a censusAsk) (censusAsk, error) {
	f, err := census.ImpliedFacets(qs, facetsOfAsk(a))
	a.Health, a.Kernel, a.Pkgs, a.Units = f.Health, f.Kernel, f.Pkgs, f.Units
	return a, err
}
