package census

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The census data contract (ADR-0009): ONE registry of the line kinds of the
// machine-readable census views. The flat writer orders its fields by it,
// the parser takes its positional counts from it, --diff takes identity and
// "is this a reading" from it, --by-fact takes its normalization from it,
// and docs/census-contract.md is generated from it (a test fails when the
// checked-in file is stale) — so the document and the four pieces of code
// cannot drift apart.
//
// Compatibility: within a major version (the "v1" of the header) the
// registry only GROWS — new kinds, new fields after the existing ones, new
// values of an enum marked open. Renaming, removing, reordering positionals
// or changing a meaning is a new major version.

// contractMajor is the major version of the flat and by-fact formats.
const contractMajor = "v1"

// fieldClass says what a value is to a reader comparing two censuses.
type fieldClass string

const (
	// classIdentity: names the entity. Part of the key --diff matches lines by.
	classIdentity fieldClass = "identity"
	// classStable: a fact of the estate. --diff reports a change; --by-fact keeps it.
	classStable fieldClass = "stable"
	// ClassVolatile: a reading that moves with no change to the estate.
	// --diff never compares it; it is never a fact.
	classVolatile fieldClass = "volatile"
	// classDerived: computed by the client from other lines of the same
	// machine (a port's container, the count line). A fact like any
	// stable field; --diff never compares it, because the lines it is
	// computed from are compared and one change must be one diff line.
	classDerived fieldClass = "derived"
)

// How --by-fact treats a field (fieldSpec.Fact). The default depends on the
// class: identity and stable fields are kept as written, volatile dropped.
const (
	factDefault   = ""
	factDropped   = "dropped"   // names this machine (its addresses, its hostname) or is free text: not a fact
	factBind      = "bind"      // listening addresses reduce to bind=<any|lo|addr>
	factPublished = "published" // the machine's own address in a published port reads <addr>
	factEach      = "each"      // one fact per value of the list
	factPositive  = "positive"  // a count above zero reads "<name>>0"
	factAnyVM     = "any-vm"    // a guest's console on its hypervisor: vm=* and <proto>/*
	factCount     = "count"     // the exact value is a fact, and a value above zero is also "<name>>0"
	factAnyPort   = "any-port"  // a listener a container publishes: the port reads <proto>/* (--all keeps the number)
)

// How a kind's line becomes facts (kindSpec.Facts).
const (
	factsLine     = "line"  // one fact: the positionals and the kept fields
	factsPerField = "field" // one fact per kept field (the entity's name is the machine)
	factsNone     = "none"  // never a fact (comment lines)
)

// fieldSpec is one key=value field of a kind.
type fieldSpec struct {
	Name   string
	Type   string     // string | int | bool | enum | list | flags | form
	Unit   string     // what the number counts, where it is one
	Values []string   // enum / flags: the values
	Open   bool       // enum / flags: values may be added within this major version
	Form   string     // form: the shape, for a reader
	re     string     // form: the shape, for the validator (anchored)
	Class  fieldClass // identity | stable | volatile | derived
	Fact   string     // by-fact treatment; "" = the class's default
	NoWild bool       // by-fact never folds this field to *(n): it is what the thing IS
	// Drift: a fact that moves while nobody changes the estate — a threshold
	// flag that flaps, a balloon, a counter that only grows. --diff reports a
	// change of it only with --volatile (and says how many it left out).
	Drift bool
	Desc  string
	// Of names the field this one is computed from, by Of's by-fact rule
	// (bind from addrs; a container's bind from its published ports). Such
	// a field is never written on a flat line: a query compares it, and —
	// where it replaces the field it is computed from (addrs) — the by-fact
	// view and the answers write it.
	Of string
}

// posSpec is one positional token after the kind.
type posSpec struct {
	Name     string
	Form     string
	Optional bool       // may be absent (then the next token is a key=value)
	Class    fieldClass // identity, or stable for a descriptive token
	Desc     string
}

// kindSpec is one line kind.
type kindSpec struct {
	Name    string
	When    string // what asks for it
	Desc    string
	Pos     []posSpec
	Rest    string // free text after the positionals, to the end of the line (part of identity)
	Fields  []fieldSpec
	Facts   string // factsLine | factsPerField | factsNone
	Comment bool   // a "# …" line: header or trailer, not an entity
	Derived bool   // computed from the machine's other lines: --diff does not compare it

	index map[string]int
}

// kinds is the registry. The order is the order of kinds within one
// machine of the flat view; a kind's Fields are in the order they are written.
var kinds = []*kindSpec{
	{
		Name: "machine", When: "always", Facts: factsPerField,
		Desc: "One per machine in scope — a host, or a guest by path — read or not. The first line of a machine.",
		Fields: []fieldSpec{
			{Name: "censused", Type: "enum", Values: []string{"false"}, Class: classStable, Fact: factDropped,
				Desc: "Present (false) when the machine's contents were not read; its blind lines say why. Absent = read."},
			{Name: "complete", Type: "bool", Class: classStable, Desc: "false when this machine has a blind line."},
			{Name: "root", Type: "bool", Class: classStable, Desc: "The census ran as root there."},
			{Name: "sudo", Type: "enum", Values: []string{"ok", "denied", "disabled", "absent"}, Open: true, Class: classStable,
				Desc: "Passwordless sudo: ok, denied (needs a password), disabled (--no-sudo, or not tried), absent (no sudo binary)."},
			{Name: "via", Type: "enum", Values: []string{"daemon", "staged-binary", "guest-agent", "session"}, Open: true, Class: classStable,
				Desc: "What took this machine's census. Absent on a census taken in-process (--self)."},
			{Name: "tier", Type: "enum", Values: []string{"guest-binary", "shell-probe", "agent-info"}, Class: classStable,
				Desc: "A guest censused over its agent: which tier answered."},
			{Name: "hostname", Type: "string", Class: classStable, Fact: factDropped,
				Desc: "The machine's own hostname, when it differs from the last element of its path."},
			{Name: "os", Type: "string", Class: classStable, Desc: "<id>-<version_id> of os-release (ubuntu-24.04); the id alone when there is no version."},
			{Name: "kernel", Type: "string", Class: classStable, Desc: "uname -r."},
			{Name: "init", Type: "enum", Values: []string{"systemd", "openrc", "sysvinit", "busybox", "launchd", "unknown"}, Open: true, Class: classStable},
			{Name: "pkg", Type: "enum", Values: []string{"dpkg", "rpm", "apk", "pacman", "unknown"}, Open: true, Class: classStable,
				Desc: "The machine's package manager."},
			{Name: "kerr", Type: "int", Unit: "kernel error lines this boot", Class: classStable, Fact: factPositive, Drift: true,
				Desc: "With --kernel. 0 = asked and none; absent = not asked."},
			{Name: "kring", Type: "enum", Values: []string{"wrapped"}, Class: classStable,
				Desc: "The kernel ring buffer wrapped: older errors may be gone."},
			{Name: "vms_filtered", Type: "int", Unit: "domains", Class: classStable,
				Desc: "On a hypervisor censused with --vm-match: the domains the filter left out."},
			{Name: "collected", Type: "list", Class: classStable, Fact: factDropped,
				Desc: "The parts this machine's census was narrowed to (containers, containers/os, ports, units, vms), by a question of hauntty ask. A part not listed was not read here: it has no lines and no count field, which is neither none nor a blind spot. Absent = every part."},
		},
	},
	{
		Name: "count", When: "always (a machine that was read)", Facts: factsPerField, Derived: true,
		Desc: "The machine's own numbers, one line, computed from its other lines — so \"how many\" and \"at least N\" are read, never counted. Written for every machine that was read, zeros included; a machine with censused=false has none, so a missing count line is never a zero. A field whose part of the census could not be read on that machine (a blind line over its containers, ports, units or domains), or was not collected there (its machine line's collected= does not name it), is left out, never written as 0. A blind line over a facet of the containers (containers/os: their OS was not read) leaves ctr= written: the containers were listed.",
		Fields: []fieldSpec{
			{Name: "ctr", Type: "int", Unit: "running containers, every scope, pod infra excluded", Class: classDerived, Fact: factCount},
			{Name: "ctr.system", Type: "int", Unit: "of them rootful (<runtime>/system)", Class: classDerived, Fact: factPositive},
			{Name: "ctr.user", Type: "int", Unit: "of them rootless (<runtime>/user, any owner)", Class: classDerived, Fact: factPositive},
			{Name: "ctr.k8s", Type: "int", Unit: "of them Kubernetes pod containers (<runtime>/k8s)", Class: classDerived, Fact: factPositive},
			{Name: "port.tcp", Type: "int", Unit: "distinct listening TCP ports", Class: classDerived, Fact: factDropped,
				Desc: "By-fact: not a fact (nearly every machine has its own number); the level's totals line has the sum, and --ask 'count port.tcp>=N' the machines."},
			{Name: "unit.failed", Type: "int", Unit: "units with state=failed", Class: classDerived, Fact: factCount},
			{Name: "kerr", Type: "int", Unit: "kernel error lines this boot", Class: classDerived, Fact: factDropped,
				Desc: "With --kernel (the machine line's kerr, repeated so one line holds every number); absent = not asked. By-fact: the machine line's kerr states it."},
			{Name: "vm", Type: "int", Unit: "running libvirt domains", Class: classDerived, Fact: factCount},
			{Name: "ctr.restarted", Type: "int", Unit: "containers, any state, pod infra excluded, that their runtime has restarted (restarts>0) or is restarting now", Class: classDerived, Fact: factPositive,
				Desc: "What one census can show of a crash loop: a restart count above zero. Whether it still grows is a second look: hauntty changed reports each container whose restarts= grew. Left out where any container's restart count was not read (its ctr line has no restarts=, or a blind line covers containers/state)."},
		},
	},
	{
		Name: "health", When: "--health", Facts: factsPerField,
		Desc: "The machine's health, one line. Every number is a reading; the flags are the facts.",
		Fields: []fieldSpec{
			{Name: "up", Type: "form", Form: "<d>d<h>h | <h>h<m>m | <m>m", re: `(\d+d\d+h|\d+h\d+m|\d+m)`, Class: classVolatile, Desc: "Uptime."},
			{Name: "load", Type: "form", Form: "<1m>/<5m>/<15m>", re: `\d+\.\d\d/\d+\.\d\d/\d+\.\d\d`, Class: classVolatile, Desc: "Load averages."},
			{Name: "cpus", Type: "int", Unit: "online CPUs", Class: classVolatile},
			{Name: "psi", Type: "form", Form: "<cpu>/<mem>/<io> | n/a", re: `(\d+\.\d/\d+\.\d/\d+\.\d|n/a)`, Unit: "% (some avg10)", Class: classVolatile,
				Desc: "Pressure stall information. n/a = this kernel exposes none, and no pressure flag can be raised."},
			{Name: "mem_avail", Type: "form", Form: "<available>/<total>, each <n>G or <n>M", re: `\d+[GM]/\d+[GM]`, Class: classVolatile},
			{Name: "swap", Type: "form", Form: "0 | <used>/<total>", re: `(0|\d+[GM]/\d+[GM])`, Class: classVolatile,
				Desc: "0 = swap configured and unused. Absent = no swap configured."},
			{Name: "steal", Type: "form", Form: "<n.n>%", re: `\d+\.\d%`, Class: classVolatile,
				Desc: "CPU time stolen by the hypervisor between two samples at least a second apart. Absent = not sampled."},
			{Name: "flags", Type: "flags", Values: []string{"ok", "psi-cpu", "psi-mem", "psi-io", "load-high", "mem-low", "swap-used", "steal-high"}, Open: true,
				Class: classStable, Fact: factEach, NoWild: true, Drift: true,
				Desc: "ok, or every threshold crossed (--json: health_thresholds)."},
		},
	},
	{
		Name: "gpu", When: "--health", Facts: factsLine,
		Desc: "One per display-class PCI device, whatever holds it. Listed from the PCI bus, placed, then read where it can be read.",
		Pos: []posSpec{
			{Name: "pci", Form: "<dddd:bb:ss.f>", Class: classIdentity, Desc: "The card's PCI address on this machine."},
			{Name: "name", Form: "quoted", Optional: true, Class: classStable,
				Desc: "The driver's name for the card: read from the driver, or — for a card no driver here holds — the name of a card with the same PCI vendor:device id that one does hold. With neither, vendor= and device= identify it."},
		},
		Fields: []fieldSpec{
			{Name: "vendor", Type: "form", Form: "<4 hex>", re: `[0-9a-f]{4}`, Class: classStable, Desc: "PCI vendor id (10de = NVIDIA). Present when there is no name."},
			{Name: "device", Type: "form", Form: "<4 hex>", re: `[0-9a-f]{4}`, Class: classStable, Desc: "PCI device id."},
			{Name: "placement", Type: "form", Form: "host | host+mig | vgpu | vm:<domain> | unbound", re: `(host|host\+mig|vgpu|unbound|vm:.+)`, Class: classStable, NoWild: true,
				Desc: "Who has the card: this machine's driver; this machine, split into MIG instances; this machine, carved into mediated devices; a running domain, whole; nobody. Absent for a card with no driver on a machine that is not a hypervisor (a guest): nothing places it there, and driver=none says it."},
			{Name: "driver", Type: "string", Class: classStable, NoWild: true, Desc: "The bound kernel driver (nvidia, vfio-pci, nouveau, …), or none."},
			{Name: "reserved_for", Type: "list", Class: classStable, Desc: "Shut-off domains whose configuration names this card."},
			{Name: "vgpu", Type: "list", Class: classStable, Desc: "placement=vgpu: the domain holding each mediated device, - for one no domain holds."},
			{Name: "telemetry", Type: "form", Form: "in-guest | unavailable | unsupported | in-guest (<why not>)", re: `(in-guest|unavailable|unsupported|in-guest \(.+\))`, Class: classStable,
				Desc: "Present when this line carries NO readings: in-guest = read under the guest's path; in-guest (not readable: …) = it should have been and was not (a blind line says so); unavailable = no driver answers for it; unsupported = not a vendor hauntty reads."},
			{Name: "util", Type: "form", Form: "<n>% | n/a", re: `(\d+%|n/a)`, Class: classVolatile,
				Desc: "GPU utilization. n/a = the driver does not report it (a card in MIG mode): unknown, not idle (--json: info.util_note says why)."},
			{Name: "mem", Type: "form", Form: "<used>/<total>G", re: `\d+/\d+[GM]`, Class: classVolatile, Desc: "Used rounds up: 0 = nothing allocated."},
			{Name: "temp", Type: "form", Form: "<n>C", re: `\d+C`, Class: classVolatile},
			{Name: "slowdown", Type: "form", Form: "<n>C", re: `\d+C`, Class: classVolatile, Desc: "The temperature at which the card slows itself down."},
			{Name: "power", Type: "form", Form: "<draw>/<limit>W", re: `\d+/\d+W`, Class: classVolatile},
			{Name: "default", Type: "form", Form: "<n>W", re: `\d+W`, Class: classVolatile, Desc: "The card's default power limit."},
			{Name: "fan", Type: "form", Form: "<n>% | n/a", re: `(\d+%|n/a)`, Class: classVolatile, Desc: "n/a = the card reports no fan speed (passively cooled). 0% is a fan the card reports stopped."},
			{Name: "pstate", Type: "string", Class: classVolatile},
			{Name: "link", Type: "form", Form: "<gen>[/<max gen>]x<width>[/<max width>]", re: `\d+(/\d+)?(x\d+(/\d+)?)?`, Class: classVolatile, Desc: "PCIe link, current/maximum."},
			{Name: "reasons", Type: "form", Form: "0x<hex>", re: `0x[0-9a-f]+`, Class: classVolatile,
				Desc: "The driver's clocks-throttle-reason mask, raw. A bit no driver header names stays a number (--json: reasons[])."},
			{Name: "procs", Type: "list", Class: classVolatile, Desc: "Who computes on the card: container, vm:<domain>, unit, or process name."},
			{Name: "flags", Type: "flags", Values: []string{"ok", "gpu-throttled", "gpu-hot", "gpu-capped", "gpu-power-max", "gpu-clock-low", "gpu-link-degraded", "gpu-ecc"}, Open: true,
				Class: classStable, NoWild: true, Drift: true, Desc: "ok, or every rule that fired. gpu-clock-low and gpu-link-degraded are raised only above 50% utilization, and never with util=n/a: unknown utilization is not judged. Absent on a line with telemetry=in-guest: the card is judged on the guest's line."},
		},
	},
	{
		Name: "gpu-mig", When: "--health", Facts: factsLine,
		Desc: "One per MIG instance of a card with placement=host+mig.",
		Pos:  []posSpec{{Name: "instance", Form: "<pci>/<n>", Class: classIdentity}},
		Fields: []fieldSpec{
			{Name: "profile", Type: "string", Class: classStable, Desc: "The instance's profile (1g.24gb)."},
			{Name: "mem", Type: "form", Form: "<used>/<total>G", re: `\d+/\d+[GM]`, Class: classVolatile},
		},
	},
	{
		Name: "vm", When: "always", Facts: factsPerField,
		Desc: "One per libvirt domain, on its hypervisor's path. A running guest that was nested also has its own machine line at <path>/<name>.",
		Pos:  []posSpec{{Name: "name", Class: classIdentity, Desc: "The domain's name."}},
		Fields: []fieldSpec{
			{Name: "state", Type: "enum", Values: []string{"running", "shut off", "paused", "shutdown", "pmsuspended", "crashed", "blocked", "unknown"}, Open: true, Class: classStable},
			{Name: "vcpu", Type: "int", Class: classStable},
			{Name: "mem_mib", Type: "int", Unit: "MiB", Class: classStable, Desc: "Maximum memory."},
			{Name: "cur_mib", Type: "int", Unit: "MiB", Class: classStable, Drift: true, Desc: "Current memory, when the balloon makes it differ from mem_mib."},
			{Name: "ips", Type: "list", Class: classStable, Fact: factDropped},
			{Name: "agent", Type: "enum", Values: []string{"ok", "no-exec", "absent"}, Class: classStable,
				Desc: "The qemu guest agent: answers and allows guest-exec; answers and refuses it; does not answer."},
			{Name: "nested", Type: "enum", Values: []string{"no", "guest-agent", "session"}, Open: true, Class: classStable,
				Desc: "How the guest's own census was obtained; no = it was not."},
			{Name: "note", Type: "string", Class: classStable, Fact: factDropped, Desc: "Why the guest was not censused, or what its census lacks."},
			{Name: "info", Type: "string", Class: classStable, Fact: factDropped,
				Desc: "Something about how the guest was censused that is no gap: an older hauntty in the guest that was bypassed because the read-only script answers what it could not. Never a blind line."},
			{Name: "guest_has_gpu", Type: "enum", Values: []string{"yes", "no"}, Class: classStable,
				Desc: "With --health, on a hypervisor: whether the domain's definition gives it a GPU, a display-class PCI card passed whole or a mediated device of one. Read from the definition on the hypervisor, never in the guest, and whether the domain runs or not (state= says which). Absent = not read (a census without --health, a definition libvirt would not give, a blind line over vms/gpu): never no."},
			{Name: "guest_gpu_type", Type: "list", Class: classStable, Fact: factEach,
				Desc: "With guest_has_gpu=yes: the distinct types of those devices. A card's name where a driver on the hypervisor names that vendor:device id, else <vendor>:<device>; for a mediated device its mdev type."},
		},
	},
	{
		Name: "ctr", When: "always", Facts: factsLine,
		Desc: "One per container.",
		Pos: []posSpec{
			{Name: "scope", Form: "<runtime>/<scope>[:<owner>]", Class: classIdentity, Desc: "docker/system, podman/rootless:alice, containerd/k8s, …"},
			{Name: "name", Class: classIdentity},
		},
		Fields: []fieldSpec{
			{Name: "image", Type: "string", Class: classStable, NoWild: true},
			{Name: "state", Type: "enum", Values: []string{"running", "exited", "created", "paused", "restarting", "dead", "unknown"}, Open: true, Class: classStable},
			{Name: "ports", Type: "list", Class: classStable, Fact: factPublished, Desc: "Published ports, as the runtime prints them. On a container that is not up (running or paused) this is the mapping it is configured with (podman prints it, docker prints none): nothing is published until it runs, and bind= is absent."},
			{Name: "ns", Type: "string", Class: classIdentity, Desc: "Kubernetes namespace."},
			{Name: "pod", Type: "string", Class: classIdentity, Desc: "Kubernetes pod."},
			{Name: "infra", Type: "enum", Values: []string{"1"}, Class: classStable, Desc: "A pod's pause/infra container: not counted as a workload."},
			{Name: "os", Type: "string", Class: classStable, Desc: "A running container's image, read out of its root without exec: <id>-<version_id>, or unknown (scratch)."},
			{Name: "pkg", Type: "enum", Values: []string{"dpkg", "rpm", "apk", "pacman", "unknown"}, Open: true, Class: classStable, Desc: "The image's package manager."},
			{Name: "restarts", Type: "int", Unit: "restarts by its restart policy (a pod's container: by the kubelet)", Class: classStable, Fact: factPositive,
				Desc: "The runtime's restart count, read with every container (0 included) by one inspect per scope. Absent = not read: a row read from a container store on disk, a census older than this field, or a blind line over containers/state. --diff reports a count that grew."},
			{Name: "restart", Type: "enum", Values: protocol.RestartPolicies, Open: true, Class: classStable,
				Desc: "The restart policy (a pod's container: its pod's, Always/OnFailure/Never read always/on-failure/no). Absent beside restarts= = the source does not give it (a pod container listed by crictl)."},
			{Name: "exit", Type: "int", Unit: "exit status", Class: classStable,
				Desc: "The last run's exit status, on a container that is not running and has run: exited, dead, stopped, restarting, or a pod's container waiting to run again (its last termination's). Absent on one that is running, never ran, or whose source does not give it (crictl). When it last started and finished is in --json only (started_at, finished_at): it moves on every restart."},
			{Name: "ip", Type: "list", Class: classStable, Fact: factDropped, Drift: true,
				Desc: "Its addresses on its networks (a pod's container: the pod's), IPv6 included, held now: written only while it is up (running or paused). Absent = it holds none: not up, host network, or not read. Drift: a runtime may give a restarted container another address."},
			{Name: "net", Type: "list", Class: classStable,
				Desc: "The networks it is attached to, by name (host = the host's network): its configuration, which a container that is not running keeps, so ask with state=running for the networks in use now. --json pairs each with its address."},
			{Name: "bind", Type: "flags", Values: []string{"addr", "any", "lo"}, Class: classDerived, Of: "ports",
				Desc: "How exposed its published ports are now: the class of each host address in ports=, any (every address: 0.0.0.0, ::), lo (loopback) or addr (one of the machine's own), comma-joined when it has several. Only on a container that is up (running or paused): a stopped one publishes nothing, whatever ports= says it is configured with. Absent = nothing published now."},
		},
	},
	{
		Name: "svc", When: "always (a Kubernetes node)", Facts: factsLine,
		Desc: "One per Kubernetes service.",
		Pos: []posSpec{
			{Name: "platform", Form: "k8s", Class: classIdentity},
			{Name: "service", Form: "<namespace>/<name>", Class: classIdentity},
		},
		Fields: []fieldSpec{
			{Name: "type", Type: "enum", Values: []string{"ClusterIP", "NodePort", "LoadBalancer", "ExternalName"}, Open: true, Class: classStable},
			{Name: "ports", Type: "list", Class: classStable, Desc: "[<nodeport>->]<port>/<proto>."},
			{Name: "ext", Type: "list", Class: classStable, Desc: "External IPs."},
		},
	},
	{
		Name: "port", When: "always", Facts: factsLine,
		Desc: "One per listening (protocol, port, process, owner). tcp6 folds into tcp; every address of the listener is in addrs.",
		Pos: []posSpec{
			{Name: "port", Form: "<tcp|udp>/<port>", Class: classIdentity},
			{Name: "process", Class: classIdentity, Desc: "The listener's process name; ? when it could not be read."},
		},
		Fields: []fieldSpec{
			{Name: "addrs", Type: "list", Class: classStable, Fact: factBind, Desc: "Listening addresses; IPv6 in [brackets]."},
			{Name: "unit", Type: "string", Class: classIdentity, NoWild: true, Desc: "The systemd unit (or container scope) that owns the listener."},
			{Name: "vm", Type: "string", Class: classIdentity, Fact: factAnyVM, Desc: "The libvirt domain whose qemu process listens (its console). Replaces unit."},
			{Name: "user", Type: "list", Class: classStable, Desc: "Who runs the listener: login name, or uid."},
			{Name: "ctr", Type: "list", Class: classDerived, Fact: factAnyPort,
				Desc: "The container(s) of this machine that are up (running or paused) and publish this port: protocol and host port match a ctr line's ports= (a range covers every port in it), and the address agrees — published on every address and listening on every address, or the same one address. Absent = no container of this machine publishes it, on a machine whose census read the containers (a machine line whose collected= leaves them out says nothing about it)."},
			{Name: "owner", Type: "list", Class: classDerived, Desc: "That container's owner, when it is not rootful."},
			{Name: "bind", Type: "flags", Values: []string{"addr", "any", "lo"}, Class: classDerived, Of: "addrs",
				Desc: "How exposed the listener is: the class of each address in addrs, any (every address), lo (loopback) or addr (one of the machine's own), comma-joined when it has several."},
			{Name: "origin", Type: "enum", Values: protocol.OriginValues, Class: classStable,
				Desc: "What started the listening process, from its cgroup: unit (a system service, or a scope a system service registered: a VM's qemu), user-unit (a unit of a user's own systemd manager: rootless podman's included), container (a container's scope or cgroup), socket (a systemd manager itself holds it: socket activation), session (a login session's scope: started by hand), none (a cgroup no systemd manager made). Absent when the process or its cgroup could not be read."},
		},
	},
	{
		Name: "unit", When: "always (running non-stock and failed units); --unit names more", Facts: factsLine,
		Desc: "One per reported systemd unit.",
		Pos: []posSpec{
			{Name: "scope", Form: "system | user:<owner>", Class: classIdentity},
			{Name: "unit", Class: classIdentity},
		},
		Fields: []fieldSpec{
			{Name: "state", Type: "enum", Values: []string{"running", "failed", "active", "inactive", "absent", "unknown"}, Open: true, Class: classStable,
				Desc: "running / failed for units the census found; a unit named with --unit is always listed: active, inactive, failed or absent."},
			{Name: "enabled", Type: "enum", Values: []string{"enabled", "disabled", "static", "masked", "generated", "indirect", "alias", "transient", "enabled-runtime", "linked"}, Open: true, Class: classStable},
			{Name: "desc", Type: "string", Class: classStable},
		},
	},
	{
		Name: "pkg", When: "--pkg", Facts: factsLine,
		Desc: "One per asked package on the machine, and one per running container that could be read (ctr= names it).",
		Pos:  []posSpec{{Name: "name", Class: classIdentity}},
		Fields: []fieldSpec{
			{Name: "version", Type: "string", Class: classStable, NoWild: true},
			{Name: "mgr", Type: "enum", Values: []string{"dpkg", "rpm", "apk", "pacman"}, Open: true, Class: classStable},
			{Name: "status", Type: "enum", Values: []string{"absent", "unsupported"}, Class: classStable,
				Desc: "Absent field = installed. absent = not installed; unsupported = this manager's database cannot be read out of a container (rpm)."},
			{Name: "ctr", Type: "string", Class: classIdentity, NoWild: true, Desc: "The container this line is about; absent = the machine itself."},
			{Name: "scope", Type: "string", Class: classIdentity, Desc: "That container's <runtime>/<scope>."},
			{Name: "owner", Type: "string", Class: classIdentity, Desc: "That container's owner (rootless)."},
			{Name: "ns", Type: "string", Class: classIdentity},
			{Name: "pod", Type: "string", Class: classIdentity},
		},
	},
	{
		Name: "kerr", When: "--kernel", Facts: factsLine,
		Desc: "One per group of this boot's kernel errors, largest first, five at most.",
		Pos:  []posSpec{{Name: "message", Form: "quoted", Class: classIdentity, Desc: "The message with its numbers normalized to <n>."}},
		Fields: []fieldSpec{
			{Name: "count", Type: "int", Unit: "lines", Class: classStable, Drift: true},
			{Name: "prio", Type: "enum", Values: []string{"emerg", "alert", "crit", "err", "warning"}, Open: true, Class: classStable},
			{Name: "injected", Type: "enum", Values: []string{"1"}, Class: classStable, Desc: "Written to the kernel log from userspace (/dev/kmsg), not by the kernel."},
		},
	},
	{
		Name: "bmc", When: "hauntty ask, a bmc/hw/fw question: the newest saved report of `hauntty bmc` joined to this machine", Facts: factsPerField,
		Desc: "The BMC that describes this machine, one line. Joined by the hardware, never by name: the system's SMBIOS UUID, or a MAC the BMC reports for the host's NICs among the machine's physical NICs. Its hw and fw lines are what that BMC reported when it was read (read_at), not a read of the machine now. A root machine only; a machine with no report joined is unread (bmc) for every bmc, hw and fw question.",
		Pos:  []posSpec{{Name: "address", Class: classIdentity, Desc: "The BMC's address, as it was read."}},
		Fields: []fieldSpec{
			{Name: "read_at", Type: "string", Class: classVolatile, Desc: "When the BMC was read (RFC3339)."},
			{Name: "complete", Type: "enum", Values: []string{"yes", "no"}, Class: classStable,
				Desc: "no = a resource of the standard inventory was not read (blind=); a vendor resource the account may not read (oem_unreadable=) leaves it yes."},
			{Name: "join", Type: "enum", Values: []string{"mac", "uuid"}, Class: classStable, Desc: "What joined it: a MAC, or the system UUID."},
			{Name: "redfish", Type: "string", Class: classStable, Desc: "The service's Redfish version."},
			{Name: "secure_boot", Type: "enum", Values: []string{"on", "off"}, Class: classStable, Desc: "Absent = not served."},
			{Name: "cred_bootstrap", Type: "enum", Values: []string{"on", "off"}, Class: classStable,
				Desc: "The host interface's credential bootstrapping: on = software on the host can obtain a BMC account without a password. Absent = not served."},
			{Name: "oem_unreadable", Type: "int", Unit: "vendor resources the account may not read", Class: classStable, Fact: factPositive},
			{Name: "blind", Type: "int", Unit: "resources of the standard inventory not read", Class: classStable, Fact: factPositive},
			{Name: "clock_skew_s", Type: "int", Unit: "seconds, the BMC's clock minus the reader's", Class: classVolatile, Drift: true},
		},
	},
	{
		Name: "hw", When: "with a bmc line", Facts: factsLine,
		Desc: "One per part the BMC reports: CPUs, memory slots, drives, controllers, PCIe devices and slots, NICs, power supplies, fans, temperatures, voltages, sensors, certificates, accounts.",
		Pos: []posSpec{
			{Name: "part", Class: classIdentity, Desc: "What it is: system, chassis, manager, cpu, gpu, accelerator, memory, drive, storage_controller, volume, pcie_device, pcie_function, pcie_slot, network_adapter, network_port, network_function, host_nic, bmc_nic, host_interface, usb_controller, usb_port, graphics_controller, power_supply, power, voltage, fan, temperature, sensor, secure_boot, certificate, account, protocols, other."},
			{Name: "name", Class: classIdentity, Desc: "Its name as the BMC serves it (a slot, a sensor, a DIMM locator)."},
		},
		Fields: []fieldSpec{
			{Name: "state", Type: "enum", Values: []string{"Enabled", "Disabled", "Absent", "StandbyOffline", "StandbySpare", "InTest", "Starting", "Deferring", "Quiesced", "Updating", "UnavailableOffline"}, Open: true, Class: classStable,
				Desc: "Redfish Status.State. Absent = an empty slot or a header with nothing on it."},
			{Name: "health", Type: "enum", Values: []string{"OK", "Warning", "Critical"}, Class: classStable, Desc: "Redfish Status.Health."},
			{Name: "mfr", Type: "string", Class: classStable},
			{Name: "model", Type: "string", Class: classStable},
			{Name: "serial", Type: "string", Class: classStable, NoWild: true},
			{Name: "pn", Type: "string", Class: classStable, Desc: "Part number."},
			{Name: "fw", Type: "string", Class: classStable, Desc: "The part's firmware, where it carries one."},
			{Name: "reading", Type: "string", Class: classVolatile, Drift: true, Desc: "A fan's, temperature's, voltage's or sensor's reading when it was read; absent = none (a fan header with nothing on it)."},
			{Name: "units", Type: "string", Class: classStable, Desc: "The reading's units (RPM, %, C, V)."},
			{Name: "blank", Type: "list", Class: classStable,
				Desc: "Fields the BMC served blank or as a placeholder (N/A, Unknown): a FRU never written, not a value."},
		},
	},
	{
		Name: "fw", When: "with a bmc line", Facts: factsLine,
		Desc: "One per firmware version the BMC reports: its firmware inventory, then versions a part carries (the BIOS, the BMC, a drive's, a controller's, microcode).",
		Pos:  []posSpec{{Name: "component", Class: classIdentity}},
		Fields: []fieldSpec{
			{Name: "version", Type: "string", Class: classStable, NoWild: true, Desc: "Compared in natural order: fw BIOS version<2.05."},
			{Name: "source", Type: "enum", Values: []string{"firmware_inventory", "system", "manager", "cpu", "drive", "storage_controller", "pcie_device", "network_adapter"}, Open: true, Class: classStable,
				Desc: "Where it was read: the firmware inventory, or the kind of part that carries it."},
			{Name: "updateable", Type: "enum", Values: []string{"yes", "no"}, Class: classStable},
		},
	},
	{
		Name: "blind", When: "always", Facts: factsLine,
		Desc: "Something the census could not see on this machine, and why. The only way a gap is expressed.",
		Pos:  []posSpec{{Name: "area", Class: classIdentity, Desc: "What was not seen (units, containers/docker, gpu, census, …); census = the machine as a whole."}},
		Rest: "The reason, in plain language, to the end of the line. Not key=value.",
	},
	{
		Name: "hauntty", Comment: true, Facts: factsNone, When: "always",
		Desc: "The header: the first line of a flat or by-fact view.",
		Pos: []posSpec{
			{Name: "census", Form: "census"},
			{Name: "view", Form: "flat | by-fact | ask"},
			{Name: "version", Form: contractMajor + " | " + factCompactVersion, Desc: "The major version of the view's grammar: v1; v2 for the default by-fact text (§2.2)."},
		},
		Fields: []fieldSpec{
			{Name: "taken", Type: "form", Form: "RFC 3339 | -", Class: classVolatile, Desc: "When the census was taken."},
			{Name: "machines", Type: "int", Class: classStable, Desc: "Machine lines: every machine in scope, read or not."},
			{Name: "complete", Type: "bool", Class: classStable, Desc: "false when there is a blind line anywhere."},
			{Name: "read", Type: "int", Class: classStable, Desc: "by-fact: machines whose contents were read."},
			{Name: "unread", Type: "int", Class: classStable, Desc: "by-fact: machines that were not (they appear in blind facts only)."},
			{Name: "facts", Type: "int", Class: classStable, Desc: "by-fact: distinct facts, all levels."},
			{Name: "saved", Type: "form", Form: "<path> | -", Class: classVolatile, Desc: "The saved flat file of this census: `--from <file> --ask '…'` asks it again, offline."},
			{Name: "reach", Type: "string", Class: classStable,
				Desc: "What was asked: host | nest | agent[:depth], then +match=<globs> +health +kernel +pkg=<names> +unit=<names> +nosudo. A kind that was not asked for is absent — reach= tells that from \"none\". The header of an answer and of the by-fact view writes a list longer than 120 bytes short, as the names that fit then …(+<n>); the flat view and --json write it whole."},
			{Name: "vms_filtered", Type: "int", Class: classStable, Desc: "--vm-match was applied: domains it left out, all hosts."},
			{Name: "guest_parallel", Type: "int", Class: classVolatile, Desc: "Guests in flight per hypervisor."},
			{Name: "guest_parallel_min", Type: "int", Class: classVolatile, Desc: "The lowest the pressure guard took it."},
			{Name: "throttled", Type: "form", Form: "<seconds>", Class: classVolatile, Desc: "How long the guard held the fan-out back."},
			{Name: "pressure_guard", Type: "enum", Values: []string{"off"}, Class: classStable, Desc: "The hypervisor exposes no PSI: the guard could not run."},
			{Name: "deployed", Type: "int", Class: classStable, Desc: "Guests --deploy wrote this build into."},
			{Name: "asks", Type: "int", Class: classStable, Desc: "ask: the queries answered below."},
			{Name: "age", Type: "form", Form: "<n>s | <n>m | <h>h<m>m", re: `(\d+s|\d+m|\d+h\d+m)`, Class: classVolatile, Desc: "--from last (also the default for --ask with no --each): how long ago this census was taken."},
			{Name: "source", Type: "enum", Values: []string{"saved", "collected"}, Class: classVolatile, Desc: "hauntty ask: the answers come from the newest saved census (no machine was contacted) or from one taken by this call."},
			{Name: "collected", Type: "string", Class: classVolatile, Desc: "hauntty ask, source=collected: the parts of the census this call collected, comma-separated (containers,ports,units,vms — what the questions are about; the census is saved as one of those parts, and its reach= says +collect=), or full when it is a whole one (a question about everything a machine reports, or a host whose daemon answered and cannot be narrowed)."},
			{Name: "lines", Type: "int", Class: classVolatile, Desc: "Agent profile: the lines of this view, this one included."},
			{Name: "bytes", Type: "int", Class: classVolatile, Desc: "Agent profile: the bytes of this view."},
		},
	},
	{
		Name: "totals", Facts: factsNone, When: "always",
		Desc: "Counts, so that \"how many\" is never counted by eye. flat: the last line, a comment for the whole census (\"# totals …\", then \" | <path>=<n> <scope>:<n>,…\" per machine with running containers; the count line is the per-machine source). by-fact: one line per machine of a level too small to deduplicate (\"<path> totals …   rest: <how to see its lines>\"), and one comment line per deduplicated level, right after its header (\"# <level> totals …\"): the sums of that level's read machines.",
		Fields: []fieldSpec{
			{Name: "vms", Type: "form", Form: "<running>/<defined>", re: `\d+/\d+`, Class: classStable, Desc: "by-fact: the machine's domains."},
			{Name: "running_ctr", Type: "int", Class: classStable, Desc: "Running containers, pod infra excluded."},
			{Name: "ports", Type: "int", Class: classStable, Desc: "by-fact: port lines."},
			{Name: "units", Type: "int", Class: classStable, Desc: "by-fact: unit lines."},
			{Name: "failed_units", Type: "int", Class: classStable},
			{Name: "pkg", Type: "int", Class: classStable, Desc: "by-fact: pkg lines."},
			{Name: "kerr", Type: "int", Class: classStable, Desc: "by-fact: kernel error lines this boot."},
			{Name: "gpus", Type: "int", Class: classStable, Desc: "by-fact: gpu lines."},
			{Name: "blind", Type: "int", Class: classStable, Desc: "Blind lines."},
			{Name: "read", Type: "int", Class: classStable, Desc: "by-fact level: the machines of the level that were read — every sum on the line is over these."},
			{Name: "unread", Type: "int", Class: classStable, Desc: "by-fact level: the machines that were not read. They are in no sum: never count them as having none."},
			{Name: "with_ctr", Type: "int", Class: classStable, Desc: "by-fact level: read machines with at least one running container."},
			{Name: "by_scope", Type: "list", Class: classStable, Desc: "by-fact level: running containers per <runtime>/<scope>, as <scope>:<n>."},
			{Name: "by_image", Type: "list", Class: classStable, Desc: "by-fact level: running containers per image, as <image>:<n> (the number follows the LAST colon), the 10 most frequent, then +<n>more."},
			{Name: "port_tcp", Type: "int", Class: classStable, Desc: "by-fact level: the sum of the machines' count port.tcp."},
			{Name: "kerr_machines", Type: "int", Class: classStable, Desc: "by-fact level, with --kernel: read machines whose kernel logged an error this boot."},
			{Name: "not_read", Type: "list", Class: classStable, Desc: "by-fact level: read machines with a part of the census that could not be read (a blind line), as <part>:<n> — containers, ports, units. Their known lines are counted (running_ctr, with_ctr are what was seen); what could not be read is in no sum."},
		},
	},
}

var (
	kindIndexOnce sync.Once
	kindByName    map[string]*kindSpec
)

// kindOf returns a kind's spec, or nil for a kind this build does not know.
func kindOf(name string) *kindSpec {
	kindIndexOnce.Do(func() {
		kindByName = map[string]*kindSpec{}
		for _, k := range kinds {
			k.index = map[string]int{}
			for i, f := range k.Fields {
				k.index[f.Name] = i
			}
			kindByName[k.Name] = k
		}
	})
	return kindByName[name]
}

// kindOrder is a kind's place within a machine's lines (unknown kinds last).
func kindOrder(name string) int {
	kindOf(name)
	for i, k := range kinds {
		if k.Name == name {
			return i
		}
	}
	return len(kinds)
}

// Field returns a field's spec, or nil for a field this build does not know.
func (k *kindSpec) Field(name string) *fieldSpec {
	if k == nil {
		return nil
	}
	if i, ok := k.index[name]; ok {
		return &k.Fields[i]
	}
	return nil
}

// positional is how many positional tokens the kind always has, and how
// many optional ones may follow.
func (k *kindSpec) positional() (fixed, optional int) {
	for _, p := range k.Pos {
		if p.Optional {
			optional++
		} else {
			fixed++
		}
	}
	return
}

// orderFields puts a line's fields in the registry's order. A field this
// build does not know (a newer writer's) keeps its place after the known.
func (k *kindSpec) orderFields(fs []FlatField) []FlatField {
	if k == nil || len(fs) < 2 {
		return fs
	}
	rank := func(f FlatField) int {
		if i, ok := k.index[f.K]; ok {
			return i
		}
		return len(k.Fields)
	}
	sorted := true
	for i := 1; i < len(fs); i++ {
		if rank(fs[i-1]) > rank(fs[i]) {
			sorted = false
			break
		}
	}
	if sorted {
		return fs
	}
	out := append([]FlatField{}, fs...)
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// class is a field's class on a kind; a field this build does not know is
// compared like any stable one.
func fieldClassOf(kind, field string) fieldClass {
	if f := kindOf(kind).Field(field); f != nil {
		return f.Class
	}
	return classStable
}

// factRule is how --by-fact treats a field.
func factRule(kind, field string) string {
	f := kindOf(kind).Field(field)
	switch {
	case f == nil:
		return factDefault
	case f.Fact != "":
		return f.Fact
	case f.Class == classVolatile:
		return factDropped
	}
	return factDefault
}

// IsHealthKind: a line whose numbers are readings (health, gpu, gpu-mig).
func isHealthKind(kind string) bool {
	k := kindOf(kind)
	if k == nil || k.Comment {
		return false
	}
	for _, f := range k.Fields {
		if f.Class == classVolatile {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------- validation

var (
	formREOnce sync.Once
	formRE     map[*fieldSpec]*regexp.Regexp
	intRE      = regexp.MustCompile(`^\d+$`)
)

func formOf(f *fieldSpec) *regexp.Regexp {
	formREOnce.Do(func() {
		formRE = map[*fieldSpec]*regexp.Regexp{}
		for _, k := range kinds {
			for i := range k.Fields {
				if f := &k.Fields[i]; f.re != "" {
					formRE[f] = regexp.MustCompile("^" + f.re + "$")
				}
			}
		}
	})
	return formRE[f]
}

// checkValue says whether a value is what the registry says the field holds.
func (f *fieldSpec) checkValue(v string) error {
	in := func(x string) bool {
		for _, a := range f.Values {
			if a == x {
				return true
			}
		}
		return false
	}
	switch f.Type {
	case "int":
		if !intRE.MatchString(v) {
			return fmt.Errorf("%s=%q is not an integer", f.Name, v)
		}
	case "bool":
		if v != "true" && v != "false" {
			return fmt.Errorf("%s=%q is not true|false", f.Name, v)
		}
	case "enum":
		if !f.Open && !in(v) {
			return fmt.Errorf("%s=%q is not one of %s", f.Name, v, strings.Join(f.Values, "|"))
		}
	case "flags":
		for _, x := range strings.Split(v, ",") {
			if x == "" || !f.Open && !in(x) {
				return fmt.Errorf("%s=%q: %q is not one of %s", f.Name, v, x, strings.Join(f.Values, "|"))
			}
		}
	case "form":
		if re := formOf(f); re != nil && !re.MatchString(v) {
			return fmt.Errorf("%s=%q is not of the form %s", f.Name, v, f.Form)
		}
	}
	return nil
}

// validateEntry checks one flat line against the registry: a known kind, its
// positional tokens, known fields in the registry's order, each value of its
// declared type. strict refuses an enum value the registry does not list
// even where the enum is open — what this build's OWN writers must satisfy.
func validateEntry(e FlatEntry, strict bool) error {
	k := kindOf(e.Kind)
	if k == nil || k.Comment {
		return fmt.Errorf("unknown kind %q", e.Kind)
	}
	fixed, optional := k.positional()
	if len(e.ID) < fixed || len(e.ID) > fixed+optional {
		return fmt.Errorf("%s: %d positional token(s), the contract says %d", e.Kind, len(e.ID), fixed)
	}
	if e.Path == "" {
		return fmt.Errorf("%s: no machine path", e.Kind)
	}
	if (k.Rest != "") != (e.Note != "") && k.Rest == "" {
		return fmt.Errorf("%s: free text %q where the contract has none", e.Kind, e.Note)
	}
	last := -1
	seen := map[string]bool{}
	for _, fl := range e.Fields {
		f := k.Field(fl.K)
		if f == nil {
			return fmt.Errorf("%s: field %q is not in the contract", e.Kind, fl.K)
		}
		if f.Of != "" {
			return fmt.Errorf("%s: field %q is computed from %s and never written on a flat line", e.Kind, fl.K, f.Of)
		}
		if seen[fl.K] {
			return fmt.Errorf("%s: field %q twice", e.Kind, fl.K)
		}
		seen[fl.K] = true
		if i := k.index[fl.K]; i < last {
			return fmt.Errorf("%s: field %q is out of the contract's order", e.Kind, fl.K)
		} else {
			last = i
		}
		if fl.V == "" {
			return fmt.Errorf("%s: field %q is empty (an empty value is never written)", e.Kind, fl.K)
		}
		if err := f.checkValue(fl.V); err != nil {
			return fmt.Errorf("%s: %w", e.Kind, err)
		}
		if strict && (f.Type == "enum" || f.Type == "flags") && f.Open {
			closed := *f
			closed.Open = false
			if err := closed.checkValue(fl.V); err != nil {
				return fmt.Errorf("%s: %w — an open enum, but this build's writer must list its own values", e.Kind, err)
			}
		}
	}
	return nil
}

// ValidateCommentLine checks a "# hauntty census …" header or a "# totals …"
// trailer against the registry.
func ValidateCommentLine(line string) error {
	body := strings.TrimSpace(strings.TrimPrefix(line, "#"))
	kind, rest, _ := strings.Cut(body, " ")
	k := kindOf(kind)
	if k == nil {
		return fmt.Errorf("unknown comment line %q", kind)
	}
	if kind == "totals" {
		// The per-machine tail (" | <path>=<n> <scope>:<n>,…") is not key=value.
		rest, _, _ = strings.Cut(rest, " | ")
	}
	for _, p := range k.Pos {
		var tok string
		var err error
		if tok, rest, err = nextToken(rest); err != nil {
			return fmt.Errorf("%s: missing %s", kind, p.Name)
		}
		if p.Form != "" && !strings.Contains(p.Form, "|") && tok != p.Form {
			return fmt.Errorf("%s: %s is %q, the contract says %q", kind, p.Name, tok, p.Form)
		}
	}
	last := -1
	for strings.TrimSpace(rest) != "" {
		rest = strings.TrimLeft(rest, " ")
		name, v, ok := strings.Cut(rest, "=")
		if !ok {
			return fmt.Errorf("%s: expected key=value at %q", kind, rest)
		}
		var err error
		if v, rest, err = nextToken(v); err != nil {
			return err
		}
		f := k.Field(name)
		if f == nil {
			return fmt.Errorf("%s: field %q is not in the contract", kind, name)
		}
		if i := k.index[name]; i < last {
			return fmt.Errorf("%s: field %q is out of the contract's order", kind, name)
		} else {
			last = i
		}
		if err := f.checkValue(v); err != nil {
			return fmt.Errorf("%s: %w", kind, err)
		}
	}
	return nil
}

// headerLine renders a "# <kind> <positional…> key=value…" comment line with
// its fields in the registry's order.
func headerLine(kind string, pos []string, fields []FlatField) string {
	var b strings.Builder
	b.WriteString("# " + kind)
	for _, p := range pos {
		b.WriteString(" " + p)
	}
	for _, f := range kindOf(kind).orderFields(fields) {
		if f.V != "" {
			b.WriteString(" " + f.K + "=" + f.V)
		}
	}
	return b.String()
}

// KindNames are the kinds of the registry, in the order a machine's lines
// are written.
func KindNames() []string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = k.Name
	}
	return names
}

// FieldNames are the fields of a kind, in the order a line writes them
// (nil for a kind the registry does not have).
func FieldNames(kind string) []string {
	k := kindOf(kind)
	if k == nil {
		return nil
	}
	names := make([]string, len(k.Fields))
	for i, f := range k.Fields {
		names[i] = f.Name
	}
	return names
}
