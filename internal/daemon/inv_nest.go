package daemon

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Nesting a census into guests over the guest agent.
//
// This is read-only unless the caller asks otherwise. A census must not
// change the thing it measures, so by default it never ships a binary: it
// runs a hauntty that is ALREADY in the guest and, where none is, records
// that as a blind spot naming `--deploy`. With CensusOpts.Deploy — the
// caller's explicit request — it first places this build in each in-scope
// guest that lacks it (the existing guest-deploy mechanics: sha256-guarded,
// arch-checked, /tmp/hauntty-agent) and reports which guests it wrote to.
//
// The guest runs the same collectors as the host — one census implementation,
// so a container seen from inside a guest and one seen on bare metal are
// described by the same code and cannot disagree. It also cascades for free: a
// guest that is itself a hypervisor nests ITS guests the same way, which is
// what --depth bounds.

// guestCensusDeadline bounds one in-guest census. A host census is a few
// seconds; a guest that is itself nesting needs more.
const guestCensusDeadline = 90 * time.Second

// scopedCensusMin is the first release whose `inventory --self` knows the
// scoped-census flags (--vm-match, --guest-parallel, --deploy, --kernel,
// --pkg, --unit). A guest binary older than it is never passed one of them:
// it would refuse an unknown flag, and only its version can say which it is.
// The number is a development build's, not a published release's: 0.2.0 is
// below it and every release from 0.11.4 on is above it (the reason is in
// stagedMinDaemon, internal/cli/staged.go).
var scopedCensusMin = [3]int{0, 11, 2}

// NestViaAgent embeds each running guest's own census under its VM entry,
// reached through the qemu-guest-agent — no session, no sshd, no credentials.
// depth is how many levels of guests to descend; 0 leaves the census alone.
func NestViaAgent(inv *protocol.InventoryInfo, depth int, noSudo bool) {
	run := &censusRun{o: CensusOpts{NoSudo: noSudo, NestDepth: depth}}
	run.nest(inv)
	run.finish(inv)
}

func (r *censusRun) nest(inv *protocol.InventoryInfo) {
	if r.o.NestDepth <= 0 || len(inv.VMs) == 0 {
		return
	}
	c, err := openLibvirt()
	if err != nil {
		inv.Warnings = append(inv.Warnings, "guest-agent nesting unavailable: "+firstLine(err.Error()))
		return
	}
	defer c.close()
	// Read once: the digest that says which guest binaries are this build,
	// and — with --deploy — the bytes placed in the guests that lack it.
	r.nestOn(c, inv, readSelfBinary())
}

// nestOn is nest on an open connection: every running guest in scope is
// visited over its agent and its census embedded under its VM entry.
func (r *censusRun) nestOn(c *virtConn, inv *protocol.InventoryInfo, self *selfBinary) {
	if c.readOnly {
		inv.Warnings = append(inv.Warnings,
			"guest-agent nesting unavailable: connected to the read-only libvirt socket ("+c.sock+"), which cannot issue agent commands")
		return
	}

	var idx []int
	for i := range inv.VMs {
		vm := &inv.VMs[i]
		if vm.State != "running" || vm.Nested != nil {
			continue
		}
		// inv.VMs is already narrowed by --vm-match (gatherVMs); checked
		// again here because this is the loop that reaches into guests and,
		// with --deploy, writes to them.
		if !VMMatches(r.o.VMMatch, vm.Name) {
			continue
		}
		if vm.Agent != nil && !r.anyTierApplies(vm) {
			continue // already recorded honestly by the collector
		}
		idx = append(idx, i)
	}
	if len(idx) == 0 {
		return // no guest to visit: no fan-out, and none reported
	}
	if r.o.needsNothingInside() {
		// The question is about the domain list, which is already read:
		// nothing inside a guest is needed, so none is entered. Each says
		// why it was not, in the words of the census's own narrowing.
		for _, i := range idx {
			inv.VMs[i].NestNote = NotEnteredNote
		}
		protocol.BuildVisibility(inv)
		return
	}
	// Only a guest that holds a card — whole, or a vGPU carved from one — is
	// asked about GPUs (ADR-0008): the host's census says which.
	holders := gpuHolders(inv.GPUs)
	r.guestFan().run(c, idx, func(i int, c *virtConn) {
		nested, note := r.censusGuest(c, &inv.VMs[i], self, holders[inv.VMs[i].Name])
		// The reason lives on the VM, not in a warning: the visibility
		// rollup derives from it, so a miss is stated once.
		inv.VMs[i].NestNote = note
		if nested != nil {
			inv.VMs[i].Nested = nested
			inv.VMs[i].NestedVia = "guest-agent"
		}
	})

	if r.o.Health {
		markUnreadGuestGPUs(inv, r.o.VMMatch)
	}
	protocol.BuildVisibility(inv)
}

// anyTierApplies says whether any tier can be tried on a guest whose agent
// was already probed — else the guest is not visited at all.
func (r *censusRun) anyTierApplies(vm *protocol.VMInfo) bool {
	g := &guestReach{vm: vm}
	for _, tier := range guestTiers {
		if tier.applies(g) && r.o.tierAllowed(tier.name) {
			return true
		}
	}
	return false
}

// NotEnteredNote is the NestNote of a guest a census did not enter because
// it was narrowed to the domain list (CensusOpts.needsNothingInside).
const NotEnteredNote = "not entered: this census was narrowed to vms (its hypervisor's domain list), which needs nothing from inside a guest"

// guestCensusCommand builds the census invocation for a guest, run under the
// guest-binary trust rule (GuestBinCommand). The remaining depth is spent one
// level per hop, which is what makes a guest that is itself a hypervisor
// report its own guests without any new mechanism.
func guestCensusCommand(bin *protocol.GuestBin, selfSum string, o CensusOpts) (cmd string, notAsked []string) {
	args, notAsked := guestCensusArgs(bin, o)
	return GuestBinCommand(digestList(selfSum), bin, args), notAsked
}

// guestKnowsScopedCensus says whether a guest-side hauntty understands the
// scoped-census flags: it is this very build, or a release at or above
// scopedCensusMin. An unreadable version does not.
func guestKnowsScopedCensus(bin *protocol.GuestBin) bool {
	if bin == nil {
		return false
	}
	if bin.Current {
		return true
	}
	v, ok := releaseOf(bin.Version)
	return ok && !releaseLess(v, scopedCensusMin)
}

// guestCensusArgs is the `inventory --self` invocation for one guest binary.
// A flag is passed only to a binary that knows it; what was asked for and
// could not be passed is returned in notAsked (as the flags' names), so the
// census says what this guest did not answer instead of failing on
// "unknown flag" or — worse — silently answering a different question.
func guestCensusArgs(bin *protocol.GuestBin, o CensusOpts) (args string, notAsked []string) {
	args = "inventory --self --json"
	if o.NoSudo {
		args += " --no-sudo"
	}
	knows := guestKnowsScopedCensus(bin)
	cascade := o.NestDepth > 1
	if cascade && len(o.VMMatch) > 0 && !knows {
		// An older binary would nest EVERY guest of its own: the filter
		// cannot travel, so the cascade does not happen at all.
		cascade = false
		notAsked = append(notAsked, "--depth (its own guests: --vm-match could not be passed down)")
	}
	if cascade {
		args += fmt.Sprintf(" --via-agent --depth %d", o.NestDepth-1)
	}
	if !knows {
		return args, append(notAsked, o.facetsAsked()...)
	}
	// No release number marks when --health was added (builds that report
	// the same release differ on it), so only this very build is passed it.
	if o.Health {
		if bin != nil && bin.Current {
			args += " --health"
			if o.NoGPUs {
				args += " --no-gpu"
			}
		} else {
			notAsked = append(notAsked, "--health")
		}
	}
	if cascade {
		if len(o.VMMatch) > 0 {
			args += " --vm-match " + shellQuote(strings.Join(o.VMMatch, ","))
		}
		if o.GuestParallel > 0 {
			args += fmt.Sprintf(" --guest-parallel %d", o.GuestParallel)
		}
		if o.Deploy {
			args += " --deploy"
		}
		if len(o.Tiers) > 0 {
			args += " --guest-tier " + shellQuote(strings.Join(o.Tiers, ","))
		}
	}
	if o.Kernel {
		args += " --kernel"
	}
	if len(o.Packages) > 0 {
		args += " --pkg " + shellQuote(strings.Join(o.Packages, ","))
	}
	if len(o.Units) > 0 {
		args += " --unit " + shellQuote(strings.Join(o.Units, ","))
	}
	// The parts a question needs: passed only to this very build, which is
	// known to take --collect and every part named. Any other binary takes
	// the whole census, and the client keeps the parts asked (the census is
	// cut to them either way).
	if len(o.Areas) > 0 && bin != nil && bin.Current {
		parts := o.collected()
		if cascade && !protocol.Collects(parts, "vms") {
			parts = append(parts, "vms") // its own guests are found in its domain list
			sort.Strings(parts)
		}
		args += " --collect " + shellQuote(strings.Join(parts, ","))
	}
	return args, notAsked
}

// guestNeedsDeploy says whether --deploy should place this build in a guest:
// no hauntty there, one that may not run as root, or an OLDER build. A guest
// already holding a NEWER release is left alone — a census must not
// downgrade it — and is censused with what it has.
func guestNeedsDeploy(bin *protocol.GuestBin) bool {
	switch {
	case bin == nil, bin.Trust == protocol.TrustUntrusted:
		return true
	case bin.Current:
		return false
	}
	theirs, ok := releaseOf(bin.Version)
	mine, okMine := releaseOf(Version)
	if ok && okMine && releaseLess(mine, theirs) {
		return false
	}
	return true
}

// releaseOf reads the release triple out of a version string: "hauntty
// v1.2.3 (abc, date)", "v1.2.3", or git-describe's "v1.2.3-3-gabc".
func releaseOf(v string) ([3]int, bool) {
	var out [3]int
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(v), "hauntty"))
	if len(f) == 0 {
		return out, false
	}
	core, _, _ := strings.Cut(strings.TrimPrefix(f[0], "v"), "-")
	nums := strings.Split(core, ".")
	if len(nums) != 3 {
		return out, false
	}
	for i, n := range nums {
		x, err := strconv.Atoi(n)
		if err != nil || x < 0 {
			return out, false
		}
		out[i] = x
	}
	return out, true
}

func releaseLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// GuestTierNames are the tiers of a guest census (protocol.TierGuestBinary
// and the rest) in the order censusGuest tries them; it records which one
// answered.
var GuestTierNames = []string{protocol.TierGuestBinary, protocol.TierShellProbe, protocol.TierAgentInfo}

// CleanGuestTiers validates a --guest-tier list (the tiers a census may
// use; empty = all, in order) and returns it in canonical order.
func CleanGuestTiers(names []string) ([]string, error) {
	want := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		known := false
		for _, t := range GuestTierNames {
			known = known || t == n
		}
		if !known {
			return nil, fmt.Errorf("--guest-tier %q: use %s", n, strings.Join(GuestTierNames, ", "))
		}
		want[n] = true
	}
	var out []string
	for _, t := range GuestTierNames {
		if want[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

// tierAllowed says whether a census restricted to o.Tiers may use a tier.
func (o CensusOpts) tierAllowed(name string) bool {
	if len(o.Tiers) == 0 {
		return true
	}
	for _, t := range o.Tiers {
		if t == name {
			return true
		}
	}
	return false
}

// guestReach is one guest as a tier sees it: the connection that carries its
// agent RPCs, what its agent honours, and what is known about a hauntty
// inside it. Filled by censusGuest before the tiers run.
type guestReach struct {
	c    *virtConn
	dom  libvirt.Domain
	vm   *protocol.VMInfo
	self *selfBinary
	// bin is the hauntty found in the guest (nil: none) AFTER any --deploy;
	// deployNote says why a --deploy that was asked for did not place one.
	bin        *protocol.GuestBin
	deployNote string
	// opts is the ask for THIS guest (guestOpts); the zero value means the
	// census's own.
	opts *CensusOpts
}

// ask is the options this guest is censused with.
func (g *guestReach) ask(r *censusRun) CensusOpts {
	if g.opts != nil {
		return *g.opts
	}
	return r.o
}

// guestTier is one way of taking a guest's census over its agent.
type guestTier struct {
	name string
	// applies says whether this tier can be tried on this guest at all
	// (what its agent honours). A tier that does not apply is skipped
	// silently: the collector already recorded what the agent lacks.
	applies func(g *guestReach) bool
	// census takes the guest's census. ok=false: this tier could not answer
	// (note says why, in the words that name the fix) and the next tier is
	// tried. ok=true with a note: answered, but not everything asked.
	census func(r *censusRun, g *guestReach) (inv *protocol.InventoryInfo, note string, ok bool)
}

// guestTiers is the order in which a guest's census is attempted.
var guestTiers = []guestTier{
	{name: protocol.TierGuestBinary, applies: agentRuns, census: (*censusRun).tierGuestBinary},
	{name: protocol.TierShellProbe, applies: agentRuns, census: (*censusRun).tierShellProbe},
	{name: protocol.TierAgentInfo, applies: func(g *guestReach) bool { return g.vm.Agent != nil && g.vm.Agent.Present && !g.vm.Agent.Exec }, census: (*censusRun).tierAgentInfo},
}

// agentRuns: the agent answers and honours guest-exec.
func agentRuns(g *guestReach) bool { return g.vm.Agent != nil && g.vm.Agent.Present && g.vm.Agent.Exec }

// censusGuest takes one guest's census: the tiers in order, the first that
// answers wins and is named on the VM (NestedTier). The returned note
// explains a miss — or, beside a census, what that census could not answer —
// in the words the operator needs to act on.
func (r *censusRun) censusGuest(c *virtConn, vm *protocol.VMInfo, self *selfBinary, holdsGPU bool) (*protocol.InventoryInfo, string) {
	dom, err := c.lookup(vm.Name)
	if err != nil {
		return nil, firstLine(err.Error())
	}
	if vm.Agent == nil {
		vm.Agent = agentProbeQuick(c.l, dom, censusAgentTimeoutS)
	}
	return r.censusByTiers(&guestReach{c: c, dom: dom, vm: vm, self: self, opts: ptrOpts(r.guestOpts(holdsGPU))})
}

func ptrOpts(o CensusOpts) *CensusOpts { return &o }

// guestOpts is this census's ask as ONE guest gets it: the same, except that
// the GPU half of --health goes only to a guest that holds a card.
func (r *censusRun) guestOpts(holdsGPU bool) CensusOpts {
	o := r.o
	o.NoGPUs = !holdsGPU
	return o
}

// censusByTiers is censusGuest once the guest is resolved and its agent
// probed: prepare (find a hauntty there; --deploy), then the tiers in order.
func (r *censusRun) censusByTiers(g *guestReach) (*protocol.InventoryInfo, string) {
	vm := g.vm
	r.prepareGuest(g)

	// An older hauntty in the guest must not shadow the script: the binary
	// tier applies only when that binary can answer everything asked. When
	// it cannot it steps aside — and is kept as the last resort, should the
	// script not answer either.
	bypassed := r.staleGuestBinary(g)
	var held *guestTier
	var misses []string
	for i := range guestTiers {
		tier := &guestTiers[i]
		if !tier.applies(g) || !r.o.tierAllowed(tier.name) {
			continue
		}
		if tier.name == protocol.TierGuestBinary && bypassed != "" {
			vm.Hauntty = g.bin // it is there, and the census says so
			held = tier
			continue
		}
		inv, note, ok := tier.census(r, g)
		if ok {
			vm.NestedTier = tier.name
			if held != nil {
				vm.NestInfo = bypassed // a note, not a gap: this census lacks nothing for it
			}
			return inv, note
		}
		misses = append(misses, note)
	}
	if held != nil {
		// Nothing else answered: the older binary, with what it knows (its
		// note names what it was not asked — a blind spot, as before).
		inv, note, ok := held.census(r, g)
		if ok {
			vm.NestedTier = held.name
			return inv, joinNotes(append([]string{note}, misses...)...)
		}
		misses = append(misses, note)
	}
	// No tier answered. With none even applicable the collector already
	// recorded why (no agent, guest-exec disabled): nothing to add.
	return nil, joinNotes(misses...)
}

// staleGuestBinary decides whether the hauntty found in a guest is bypassed:
// it is trusted, it is not this build, it would have to leave a facet of
// this census unasked (guestCensusArgs), and the read-only script — which
// answers every facet — is allowed. It returns the note that says so, or ""
// when the binary tier applies as usual: no binary there, this build (also
// right after --deploy), nothing asked beyond what the binary knows, or
// --guest-tier leaving the script out.
func (r *censusRun) staleGuestBinary(g *guestReach) string {
	bin := g.bin
	if bin == nil || bin.Current || bin.Trust == protocol.TrustUntrusted || !r.o.tierAllowed(protocol.TierShellProbe) {
		return ""
	}
	_, notAsked := guestCensusArgs(bin, g.ask(r))
	var facets []string
	for _, f := range notAsked {
		// A cascade the filter cannot travel down is lost to the script too.
		if !strings.HasPrefix(f, "--depth") {
			facets = append(facets, f)
		}
	}
	if len(facets) == 0 {
		return ""
	}
	return "a hauntty is in this guest (" + orDefault(shortRelease(bin.Version), "version unknown") + " at " + bin.Path + ") and predates " +
		strings.Join(facets, ", ") + ": bypassed — the read-only script answered instead (--deploy places this build)"
}

// prepareGuest learns what is inside the guest before the tiers run: the
// hauntty there, if any — and, when the caller asked for --deploy and the
// guest lacks this build, places it (the ONE write a census makes).
func (r *censusRun) prepareGuest(g *guestReach) {
	if !agentRuns(g) {
		return // nothing can be looked for, or placed, without guest-exec
	}
	if !r.o.tierAllowed(protocol.TierGuestBinary) {
		return // the binary tier is not in play: no binary is even looked for
	}
	g.bin = findGuestHauntty(g.c.l, g.dom, g.self.sum)
	if !r.o.Deploy || !guestNeedsDeploy(g.bin) {
		return
	}
	res, err := guestDeploy(g.c, g.dom, g.vm.Name, "", g.self)
	if err != nil {
		g.deployNote = "--deploy could not place this build: " + firstLine(err.Error())
		return
	}
	g.vm.Deployed = res.Deployed
	g.bin = findGuestHauntty(g.c.l, g.dom, g.self.sum)
}

// tierGuestBinary runs a hauntty that is in the guest — found there, or just
// placed by --deploy — as `inventory --self`, under the guest-binary trust
// rule. It is the most precise tier: the same collectors as on a host.
func (r *censusRun) tierGuestBinary(g *guestReach) (*protocol.InventoryInfo, string, bool) {
	vm, bin := g.vm, g.bin
	if bin == nil {
		// No hauntty in the guest is the ordinary case, not a failure: the
		// next tier looks without one. Only when the caller restricted the
		// census to this tier is there something to say.
		if !r.o.tierAllowed(protocol.TierShellProbe) {
			return nil, joinNotes("no hauntty in this guest and --guest-tier allows only "+protocol.TierGuestBinary+" — add --deploy, or allow "+protocol.TierShellProbe, g.deployNote), false
		}
		return nil, "", false
	}
	vm.Hauntty = bin
	if bin.Trust == protocol.TrustUntrusted {
		return nil, "the hauntty at " + bin.Path + " is neither this daemon's build nor root-owned and unwritable by others, so it is not run as root", false
	}

	ask := g.ask(r)
	script, notAsked := guestCensusCommand(bin, g.self.sum, ask)
	deadline := guestCensusDeadline
	if ask.Kernel && len(notAsked) == 0 {
		deadline += KernelSelfWorstCase
	}
	out, errOut, rc, truncated, err := g.sh(script, deadline)
	if err != nil {
		return nil, firstLine(err.Error()), false
	}
	if truncated {
		return nil, fmt.Sprintf("the guest's census was cut at the guest reply bound (%d bytes)", protocol.MaxGuestReply), false
	}
	if rc != 0 {
		detail := firstLine(strings.TrimSpace(errOut + " " + out))
		if strings.Contains(detail, "unknown flag") {
			return nil, "the hauntty in this guest predates --self (" + bin.Version + ") — redeploy it: add --deploy, or hauntty guest deploy --vm " + vm.Name, false
		}
		return nil, fmt.Sprintf("in-guest census exited %d: %s", rc, detail), false
	}

	var nested protocol.InventoryInfo
	if err := json.Unmarshal([]byte(out), &nested); err != nil {
		return nil, "could not parse the guest's census: " + firstLine(err.Error()), false
	}
	supplementGuestCensus(&nested, guestRunner(g.c, g.dom))
	note := ""
	if len(notAsked) > 0 {
		note = "its hauntty (" + orDefault(shortRelease(bin.Version), "version unknown") + " at " + bin.Path + ") predates " +
			strings.Join(notAsked, ", ") + ", so that was not asked of it — add --deploy to place this build"
	}
	return &nested, joinNotes(note, g.deployNote), true
}

// shortRelease is the version token of "hauntty v1.2.3 (abc, date)".
func shortRelease(v string) string {
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(v), "hauntty"))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "; ")
}
