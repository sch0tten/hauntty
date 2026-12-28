package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// invCmdTimeout bounds every external command the inventory shells out to
// (virsh, podman, docker, ss, sudo -n …) — same discipline as the nvidia-smi
// fallback: a wedged tool must never wedge the daemon.
const invCmdTimeout = 4 * time.Second

// CensusOpts shapes one census beyond the default areas (ADR-0006).
type CensusOpts struct {
	NoSudo bool // never escalate

	// NestDepth > 0 embeds each in-scope running guest's own census, reached
	// over its qemu-guest-agent, that many levels deep.
	NestDepth int
	// VMMatch narrows "the guests of this hypervisor" to the domains whose
	// name matches one of these globs: only they are listed, probed, nested —
	// and, with Deploy, written to. Canonical form (CleanVMMatch).
	VMMatch []string
	// GuestParallel is the guests in flight on this hypervisor (1–128);
	// 0 = auto, this machine's CPU count clamped to [4, 64].
	GuestParallel int
	// Deploy places this build in every in-scope guest that lacks it before
	// taking its census. The ONE write a census can make, and only when asked.
	Deploy bool

	// Tiers restricts the nested census to these tiers (CleanGuestTiers);
	// empty = every tier, in order. Not combinable with Deploy unless the
	// binary tier is among them.
	Tiers []string

	// Health adds the machine's health line and its GPU census (ADR-0008).
	// NoGPUs keeps the GPU half out: a guest that holds no card is not asked
	// about GPUs at all.
	Health bool
	NoGPUs bool

	Kernel   bool     // embed the kernel-error brief
	Packages []string // report these packages (protocol.CleanPackageNames)
	Units    []string // always report these system units (protocol.CleanUnitNames)

	// HostListOnly: this machine is not itself a target of the question,
	// only its guests are. Its own census is then its domain list (the
	// vms part, which reaching the guests needs anyway): none of its other
	// parts and none of the facets, which Areas and the facet fields still
	// ask of its guests. Set in-process only (inventory --self
	// --host-list-only, the staged run of a question about guests).
	HostListOnly bool

	// Areas narrows the census of THIS machine to these parts ("containers",
	// "ports", "units", "vms"; empty = all of them): the collectors of the
	// others do not run. Set only in-process (`inventory --self --collect`,
	// the staged run of a question that names its kinds); a daemon's
	// inventory op never sets it — there is no request field for it.
	Areas []string

	// resident is the daemon's resident inventory, nil where
	// there is none: a daemon started without it, a staged run, a guest.
	// Set only by the daemon's inventory op. A census takes from it the
	// domain definitions it holds and reads the rest itself.
	resident *residentInventory
}

// The collectors of the parts Areas can name: variables so that a test can
// see which ran without running them.
var (
	collectContainers = func(inv *protocol.InventoryInfo, pkgs []string, sudoOK, images bool) {
		gatherContainers(inv, sudoOK)
		if images {
			gatherContainerFacts(inv, pkgs, sudoOK)
		}
	}
	collectVMs    = func(r *censusRun, inv *protocol.InventoryInfo, sudoOK bool) { r.gatherVMs(inv, sudoOK) }
	collectPorts  = gatherPorts
	unitCollector = gatherUnits
)

// collects says whether the census collects a part of this machine. A part
// read through another (containers/os through containers) needs both.
func (o CensusOpts) collects(area string) bool {
	if area == "containers/os" && !protocol.Collects(o.Areas, "containers") {
		return false
	}
	return protocol.Collects(o.Areas, area)
}

// collected is what a census records it was narrowed to (InventoryInfo.
// Collected): the parts asked, sorted; nil when it was not narrowed.
func (o CensusOpts) collected() []string {
	if len(o.Areas) == 0 {
		return nil
	}
	out := append([]string(nil), o.Areas...)
	sort.Strings(out)
	return out
}

// needsNothingInside says whether a census narrowed to these parts needs
// nothing from inside its guests: only their hypervisor's domain list (a
// question about vm lines), no facet, no deeper level, no deploy. Its
// guests are then not entered at all.
func (o CensusOpts) needsNothingInside() bool {
	if len(o.Areas) == 0 || o.Health || o.Kernel || len(o.Packages) > 0 || len(o.Units) > 0 || o.Deploy || o.NestDepth > 1 {
		return false
	}
	for _, a := range o.Areas {
		if a != "vms" {
			return false
		}
	}
	return true
}

// facetsAsked lists the asked-for facets as the flags that ask for them.
func (o CensusOpts) facetsAsked() []string {
	var f []string
	if o.Health {
		f = append(f, "--health")
	}
	if o.Kernel {
		f = append(f, "--kernel")
	}
	if len(o.Packages) > 0 {
		f = append(f, "--pkg")
	}
	if len(o.Units) > 0 {
		f = append(f, "--unit")
	}
	return f
}

// censusOptsFromRequest reads an inventory request's options, validating
// every list the way the CLI does (a daemon is asked by clients it did not
// build): a malformed glob, package or unit name is refused, never guessed.
func censusOptsFromRequest(req *protocol.Request) (CensusOpts, error) {
	o := CensusOpts{NoSudo: req.NoSudo, GuestParallel: req.GuestParallel, Deploy: req.NestDeploy, Kernel: req.FacetKernel, Health: req.FacetHealth}
	var terr error
	if o.Tiers, terr = CleanGuestTiers(req.NestTiers); terr != nil {
		return o, terr
	}
	if req.NestAgent {
		o.NestDepth = req.NestDepth
		if o.NestDepth <= 0 {
			o.NestDepth = 1
		}
	}
	var err error
	if o.VMMatch, err = CleanVMMatch(req.VMMatch); err != nil {
		return o, err
	}
	if err = CheckGuestParallel(req.GuestParallel); err != nil {
		return o, err
	}
	if o.Packages, err = protocol.CleanPackageNames(req.FacetPkgs); err != nil {
		return o, err
	}
	if o.Units, err = protocol.CleanUnitNames(req.FacetUnits); err != nil {
		return o, err
	}
	if o.Deploy && o.NestDepth == 0 {
		return o, fmt.Errorf("nest_deploy needs nest_agent: a census only deploys into the guests it nests")
	}
	if o.Deploy && !o.tierAllowed(protocol.TierGuestBinary) {
		return o, fmt.Errorf("nest_deploy places a hauntty for the %s tier, which nest_tiers excludes", protocol.TierGuestBinary)
	}
	return o, nil
}

// Census takes a census of this host. Exported so the same collectors can
// run without a daemon at all — `hauntty inventory --self` is what a guest
// executes when a hypervisor reaches it over the guest agent and what a
// staged run executes on a host (ADR-0005), and it is the reason there is
// exactly one collector rather than a second, weaker probe for machines
// hauntty cannot hold a session to.
func Census(o CensusOpts) *protocol.InventoryInfo {
	run := &censusRun{o: o}
	inv := run.host()
	if o.NestDepth > 0 {
		run.nest(inv)
	}
	run.finish(inv)
	return inv
}

// Inventory is the default census of this host: no nesting, no facets.
func Inventory(noSudo bool) *protocol.InventoryInfo {
	return Census(CensusOpts{NoSudo: noSudo})
}

// censusRun is one Census call: its options and the guest fan-out its phases
// share (probing the agents, then nesting), created on first use so a host
// with no guests never starts a pressure guard.
type censusRun struct {
	o   CensusOpts
	fan *guestFan
}

func (r *censusRun) guestFan() *guestFan {
	if r.fan == nil {
		r.fan = newGuestFan(r.o.GuestParallel)
	}
	return r.fan
}

// finish stops the fan-out's guard and records how it ran.
func (r *censusRun) finish(inv *protocol.InventoryInfo) {
	if r.fan == nil {
		return
	}
	applyFanout(inv, r.fan.stop())
	if len(r.fan.notes) > 0 {
		for i := range inv.Sources {
			if inv.Sources[i].Area == "vms" {
				inv.Sources[i].Note = strings.TrimSpace(inv.Sources[i].Note + " " + strings.Join(r.fan.notes, "; "))
			}
		}
	}
}

// host takes a live census of this machine: libvirt guests, containers
// (docker + podman, system + user scope), listening ports with process
// attribution, systemd units, and the asked-for facets. Every probe is
// recorded in Sources with an honest status — "no containers" without a
// source entry saying WHY is how drift oracles lie. Nothing is cached;
// nothing is governed.
func (r *censusRun) host() *protocol.InventoryInfo {
	inv := &protocol.InventoryInfo{
		TakenAt: time.Now().UTC().Format(time.RFC3339),
	}
	inv.Hostname, _ = os.Hostname()
	inv.MachineID = machineID()
	inv.NICMACs, inv.HWUUID = hardwareIdentity("/sys")
	inv.Access = probeAccess(r.o.NoSudo)
	inv.OS = machineFacts()
	var health *healthSampler
	if r.o.Health {
		// The first CPU sample now; the second when everything else is
		// collected — steal over the census's own duration, at least a second.
		health = startHealthSampler()
	}
	// The echo is what proves to the asker that the filter was applied by
	// code that knows it — set before anything is listed.
	inv.VMMatch = append([]string(nil), r.o.VMMatch...)

	sudoOK := inv.Access.Sudo == "ok"

	if r.o.HostListOnly {
		return r.hostDomains(inv, sudoOK, health)
	}
	if r.o.collects("containers") {
		collectContainers(inv, r.o.Packages, sudoOK, r.o.collects("containers/os"))
	}
	if r.o.collects("vms") {
		collectVMs(r, inv, sudoOK)
	}
	if r.o.collects("ports") {
		collectPorts(inv, sudoOK)
	}
	if r.o.collects("units") || len(r.o.Units) > 0 {
		unitCollector(inv, sudoOK, r.o.Units)
	}
	gatherPackages(inv, r.o.Packages, invRun, "/")
	if r.o.Kernel {
		gatherKernelBrief(inv, r.o.NoSudo)
	}
	if r.o.Health {
		if !r.o.NoGPUs {
			censusGPUs(inv, sysRootDefault, hostDomainDevicesVia(r.o.resident))
		}
		recordHealth(inv, health.finish(), "procfs")
	}
	inv.Collected = r.o.collected()
	protocol.BuildVisibility(inv)
	return inv
}

// hostDomains is the census of a host that is not a target: its domain
// list, and — with --health — its GPUs, which say which guest holds a
// card (only such a guest is asked about GPUs).
func (r *censusRun) hostDomains(inv *protocol.InventoryInfo, sudoOK bool, health *healthSampler) *protocol.InventoryInfo {
	collectVMs(r, inv, sudoOK)
	if r.o.Health && !r.o.NoGPUs {
		censusGPUs(inv, sysRootDefault, hostDomainDevicesVia(r.o.resident))
	}
	if health != nil {
		health.finish()
	}
	inv.Collected = []string{"vms"}
	protocol.BuildVisibility(inv)
	return inv
}

// recordHealth attaches a machine's health line, or says why there is none.
func recordHealth(inv *protocol.InventoryInfo, h *protocol.MachineHealth, source string) {
	inv.HealthThresholds = Thresholds()
	if h == nil || h.MemTotalKB == 0 && len(h.Load) == 0 {
		addSource(inv, healthArea, source, "unsupported", "no /proc/loadavg or /proc/meminfo on this machine: health is read from Linux /proc")
		return
	}
	inv.Health = h
	addSource(inv, healthArea, source, "ok", "")
}

const healthArea = "health"

var (
	machineIDOnce sync.Once
	machineIDVal  string
)

// cachedMachineID is machineID read once per daemon (list answers it on
// every call; on a Mac it is an ioreg run).
func cachedMachineID() string {
	machineIDOnce.Do(func() { machineIDVal = machineID() })
	return machineIDVal
}

// machineID is the node's stable identity. Hostnames collide across a fleet
// and get reused; /etc/machine-id does not, which is what makes two censuses
// comparable when a name has moved.
func machineID() string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil {
			if id := strings.TrimSpace(string(b)); id != "" {
				return id
			}
		}
	}
	return platformMachineID()
}

// probeAccess records the privilege this census ran with. It is not decoration:
// "no rootful containers" means something different from an unprivileged probe
// than from a root one, and a reader cannot tell which they are holding
// without this.
func probeAccess(noSudo bool) *protocol.AccessInfo {
	a := &protocol.AccessInfo{Root: os.Geteuid() == 0}
	switch {
	case a.Root:
		a.Sudo = "ok"
	case noSudo:
		a.Sudo = "disabled"
	case !sudoInstalled():
		a.Sudo = "absent"
	case sudoAvailable():
		a.Sudo = "ok"
	default:
		a.Sudo = "denied"
	}
	return a
}

func sudoInstalled() bool {
	_, err := exec.LookPath("sudo")
	return err == nil
}

// sudoAvailable reports whether passwordless sudo works right now. Probed once
// per census (deliberately not cached across censuses — sudoers can change);
// -n guarantees we never hang on a password prompt.
func sudoAvailable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), invCmdTimeout)
	defer cancel()
	return commandContext(ctx, "sudo", "-n", "true").Run() == nil
}

func orDefault(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// invRun runs one external command under the inventory timeout and returns
// stdout. stderr is captured for error classification.
func invRun(name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), invCmdTimeout)
	defer cancel()
	cmd := commandContext(ctx, name, args...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

// looksDenied classifies an external tool's failure as a permission problem
// (worth escalating to sudo -n) rather than absence or breakage.
func looksDenied(stderr string, err error) bool {
	s := strings.ToLower(stderr + " " + errString(err))
	return strings.Contains(s, "permission denied") ||
		strings.Contains(s, "access denied") ||
		strings.Contains(s, "authentication") ||
		strings.Contains(s, "operation not permitted") ||
		strings.Contains(s, "a password is required")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func addSource(inv *protocol.InventoryInfo, area, source, status, note string) {
	inv.Sources = append(inv.Sources, protocol.SourceInfo{
		Area: area, Source: source, Status: status, Note: note,
	})
}
