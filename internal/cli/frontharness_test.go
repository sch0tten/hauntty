package cli

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// A fleet for the front door, with no host: each host is a scripted daemon
// carrying one session of the caller's (x-<host>), its guest list and its
// census are what the test says, and a command in a guest returns what the
// test says. Nothing is dialled but the scripted daemons' sockets.

// fakeGuest is one domain of a fake host.
type fakeGuest struct {
	name  string
	state string // "" = running
	// agent: "" = answers with exec; "none" = no agent; "noexec" = guest-exec
	// disabled, and yet read by the census, as from a census taken before it
	// was; "agent-info" = guest-exec disabled as a census of now sees it:
	// machine facts from the agent's own queries, and nothing read.
	agent string
	note  string // set: the census could not read it, and says why (its NestNote)
	inv   *protocol.InventoryInfo
}

// fakeHost is one host of the fleet.
type fakeHost struct {
	name      string // what its session reports as its host
	census    string // its census hostname ("" = name)
	guests    []fakeGuest
	ports     []protocol.PortInfo // the host's own listeners
	listErr   string              // its guest list fails
	censusErr string              // its census fails
	d         *scriptedDaemon
}

func (h *fakeHost) root() string { return firstNonEmpty(h.census, h.name) }

// fakeFleet serves the hosts and points the front door's seams at them.
type fakeFleet struct {
	hosts []*fakeHost
	mu    sync.Mutex
	ran   []string // guests a command ran in, in order
	rc    map[string]int
	durMS map[string]int64 // how long a guest's command took (a slow guest)
	after func(*fakeFleet) // run once after each guest command (a change taking effect)
	// censuses counts the censuses taken, and what each was narrowed to.
	censuses []string
	// entered lists the guests a census entered ("-name": not entered, the
	// census needing only the domain list).
	entered []string
}

// guestInv is a guest's own census: sshd, plus what the test adds.
func guestInv(name string, ports ...int) *protocol.InventoryInfo {
	inv := &protocol.InventoryInfo{Hostname: name, Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
		OS:      &protocol.OSInfo{ID: "debian", VersionID: "13", Kernel: "6.12.9-amd64", Init: "systemd", Pkg: "dpkg"},
		Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
		Kernel:  &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}}}
	for _, p := range ports {
		inv.Ports = append(inv.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: p, Comm: fmt.Sprintf("svc%d", p), User: "root"})
	}
	return inv
}

func newFakeFleet(t *testing.T, hosts ...*fakeHost) *fakeFleet {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	f := &fakeFleet{hosts: hosts, rc: map[string]int{}, durMS: map[string]int64{}}
	for _, h := range hosts {
		d := onceDaemon(t)
		d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: "x-" + h.name, Host: h.name, User: "ops", Primary: true, Alive: true}}
		h.d = d
	}
	bindScriptedDaemons(t)
	savedG, savedC, savedR := frontGuestsFn, frontCensusFn, guestRunFn
	t.Cleanup(func() { frontGuestsFn, frontCensusFn, guestRunFn = savedG, savedC, savedR })
	frontGuestsFn = f.guestLists
	frontCensusFn = f.census
	guestRunFn = f.runGuest
	return f
}

func (f *fakeFleet) bySock(sock string) *fakeHost {
	for _, h := range f.hosts {
		if h.d.Sock == sock {
			return h
		}
	}
	return nil
}

func (f *fakeFleet) byRef(ref string) *fakeHost {
	for _, h := range f.hosts {
		for _, s := range h.d.Sessions {
			if s.Name == ref || s.SID == ref {
				return h
			}
		}
	}
	return nil
}

func (g fakeGuest) info() protocol.GuestInfo {
	gi := protocol.GuestInfo{Name: g.name, State: firstNonEmpty(g.state, "running")}
	switch g.agent {
	case "none":
		gi.Agent = &protocol.GuestAgent{Present: false}
	case "noexec", "agent-info":
		gi.Agent = &protocol.GuestAgent{Present: true, Exec: false}
	default:
		gi.Agent = &protocol.GuestAgent{Present: true, Exec: true}
	}
	return gi
}

// guestLists is the seam frontGuestsFn: each host's list, as a sweep plan.
func (f *fakeFleet) guestLists(ts []eachTarget) *sweepPlan {
	p := &sweepPlan{}
	for _, t := range ts {
		h := f.bySock(t.Sock)
		hyp := &sweepHyp{label: targetHost(t.Info, t.Ref), sock: t.Sock, sid: t.Info.SID}
		if h.listErr != "" {
			hyp.listErr = &eachResult{Target: hyp.label + "/*", ErrorCode: "guest_list_failed", Error: h.listErr}
		} else {
			for _, g := range h.guests {
				hyp.guests = append(hyp.guests, g.info())
			}
			hyp.run, hyp.skipped = eligibleGuests(hyp.label, hyp.guests)
		}
		p.hyps = append(p.hyps, hyp)
	}
	return p
}

// census is the seam frontCensusFn: each session's host, its guests nested
// (with --guests) and narrowed by --vm-match, as the staged census does.
func (f *fakeFleet) census(o *inventoryOptions, refs []string) (*census.Fleet, error) {
	f.mu.Lock()
	rec := o.collect + "|" + o.scope.vmMatch
	if o.hostList {
		rec += "|host-list-only"
	}
	f.censuses = append(f.censuses, rec)
	f.mu.Unlock()
	globs, err := expandVMMatch(o.scope.vmMatch)
	if err != nil {
		return nil, err
	}
	fleet := &census.Fleet{TakenAt: time.Now().UTC().Format(time.RFC3339), RootOf: map[string]string{}}
	for _, ref := range refs {
		h := f.byRef(ref)
		if h.censusErr != "" {
			fleet.Errors = append(fleet.Errors, census.FleetError{Target: h.name, ErrorCode: "census_failed", Error: h.censusErr})
			fleet.RootOf[ref] = h.name
			continue
		}
		inv := &protocol.InventoryInfo{Hostname: h.root(), Via: "staged-binary", Access: &protocol.AccessInfo{Sudo: "ok"},
			OS:      &protocol.OSInfo{ID: "debian", VersionID: "13", Kernel: "6.12.9-amd64", Init: "systemd", Pkg: "dpkg"},
			Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
			Kernel:  &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}}, Ports: h.ports, VMMatch: globs}
		for _, g := range h.guests {
			if !daemon.VMMatches(globs, g.name) {
				inv.VMsFiltered++
				continue
			}
			gi := g.info()
			vm := protocol.VMInfo{Name: g.name, State: gi.State, VCPU: 1, MemMiB: 512, Agent: &protocol.GuestAgent{Present: gi.Agent.Present, Exec: gi.Agent.Exec}}
			// A census narrowed to the domain list enters no guest, as the
			// daemon's does (daemon.CensusOpts.needsNothingInside).
			domainsOnly := o.collect == "vms" && !o.kernel && !o.health && o.pkgs == "" && o.units == ""
			switch {
			case g.note != "":
				vm.NestNote, vm.Agent.Detail = g.note, g.note
			case o.nest && gi.State == "running" && g.agent == "agent-info":
				// What daemon.tierAgentInfo leaves.
				vm.Agent.Detail = "agent answers but guest-exec is disabled in this image"
				vm.NestNote = vm.Agent.Detail
				if g.inv != nil && g.inv.OS != nil {
					vm.NestNote += "; machine facts only, from the agent's own queries (guest-get-osinfo)"
					vm.Nested = &protocol.InventoryInfo{Hostname: g.name, OS: &protocol.OSInfo{ID: g.inv.OS.ID, VersionID: g.inv.OS.VersionID, Kernel: g.inv.OS.Kernel}}
					vm.NestedVia, vm.NestedTier = "guest-agent", protocol.TierAgentInfo
				}
			case domainsOnly && gi.State == "running" && g.agent != "none":
				vm.NestNote = daemon.NotEnteredNote
				f.mu.Lock()
				f.entered = append(f.entered, "-"+g.name)
				f.mu.Unlock()
			case o.nest && gi.State == "running" && g.agent != "none" && g.inv != nil:
				f.mu.Lock()
				f.entered = append(f.entered, g.name)
				f.mu.Unlock()
				vm.Nested, vm.NestedVia, vm.NestedTier = cloneInv(g.inv), "guest-agent", protocol.TierShellProbe
			}
			inv.VMs = append(inv.VMs, vm)
		}
		protocol.BuildVisibility(inv)
		fleet.Machines = append(fleet.Machines, inv)
		fleet.RootOf[ref] = h.root()
	}
	fleet.Summary = census.SummarizeFleet(fleet, len(refs))
	return fleet, nil
}

func cloneInv(in *protocol.InventoryInfo) *protocol.InventoryInfo {
	out := *in
	out.Ports = append([]protocol.PortInfo(nil), in.Ports...)
	out.Sources = append([]protocol.SourceInfo(nil), in.Sources...)
	return &out
}

// runGuest is the seam guestRunFn.
func (f *fakeFleet) runGuest(label, sock, sid, vm string, job eachJob, pol inlinePolicy) eachResult {
	f.mu.Lock()
	f.ran = append(f.ran, label+"/"+vm)
	rc := f.rc[label+"/"+vm]
	dur := f.durMS[label+"/"+vm]
	after := f.after
	f.mu.Unlock()
	if after != nil {
		after(f)
	}
	return eachResult{Target: label + "/" + vm, Via: "guest-agent", RC: &rc, Stdout: []string{"done in " + vm}, StdoutLines: 1, DurationMS: dur}
}

// ranIn is the guests a command ran in, sorted.
func (f *fakeFleet) ranIn() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.ran...)
	census.SortMachines(out)
	return strings.Join(out, " ")
}

// guest finds a guest of the fleet by path.
func (f *fakeFleet) guest(path string) *fakeGuest {
	host, name, _ := strings.Cut(path, "/")
	for _, h := range f.hosts {
		if h.root() != host && h.name != host {
			continue
		}
		for i := range h.guests {
			if h.guests[i].name == name {
				return &h.guests[i]
			}
		}
	}
	return nil
}
