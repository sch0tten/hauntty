package census

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Fleet is inventory --each's result: every host's census (guests nested
// in it), the targets that could not be censused, and the roll-up.
type Fleet struct {
	TakenAt  string                    `json:"taken_at"`
	Reach    string                    `json:"reach,omitempty"` // how deep it looked: censusReach
	Machines []*protocol.InventoryInfo `json:"machines"`
	Errors   []FleetError              `json:"errors,omitempty"`
	Covered  []Coverage                `json:"covered,omitempty"` // a target that is the same machine as another (censused once)
	Summary  FleetSummary              `json:"summary"`

	// RootOf is, for a census taken in this process, each session's root:
	// the machine path its census (or its failure) is under. It is how a
	// target is matched to its lines without comparing names.
	RootOf map[string]string `json:"-"`
}

// FleetError is a target of a fleet census that could not be censused.
type FleetError struct {
	Target    string `json:"target"`
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
	Hint      string `json:"hint,omitempty"`
}

// FleetSummary is the roll-up of a fleet census.
type FleetSummary struct {
	Targets    int  `json:"targets"`     // session refs asked
	Censused   int  `json:"censused"`    // hosts whose census came back
	Failed     int  `json:"failed"`      // targets with no census (errors[])
	Machines   int  `json:"machines"`    // hosts + guests, as --flat / --summary count them
	BlindSpots int  `json:"blind_spots"` // across the whole tree
	Complete   bool `json:"complete"`    // no blind spot anywhere and no failed target
}

// Doc is what one call produced or loaded: one host's census, or a
// fleet's.
type Doc struct {
	Single *protocol.InventoryInfo
	Fleet  *Fleet
	Reach  string // censusReach of the call that took it ("" = unknown)
	Age    string // --from last: how long ago it was taken, as the header states it
	// Source and Collected are what the header states about where the
	// lines came from (saved, collected) and which parts were collected.
	Source    string
	Collected string

	// Hide leaves lines out of entries(): the ones an agreement covers
	// (agree.go). nil for a census as it is.
	Hide func(FlatEntry) bool

	// BMC holds the saved BMC reports joined to root machines (JoinBMC), by
	// path: their bmc, hw and fw lines. nil = no join was made.
	BMC map[string]*bmcJoined
}

// Reach names how deep a census looked — which flags shaped it — so a
// --diff baseline is only ever a census that looked as deep: comparing a
// --nest --via-agent census with a host-only one would report every guest's
// contents as added. "host" | "nest" | "agent[:depth]" | "nest+agent…",
// plus "+nosudo".
func Reach(nest, viaAgent bool, depth int, noSudo bool) string {
	var parts []string
	if nest {
		parts = append(parts, "nest")
	}
	if viaAgent {
		a := "agent"
		if depth > 1 {
			a += fmt.Sprintf(":%d", depth)
		}
		parts = append(parts, a)
	}
	if len(parts) == 0 {
		parts = append(parts, "host")
	}
	if noSudo {
		parts = append(parts, "nosudo")
	}
	return strings.Join(parts, "+")
}

// Hosts are the top-level censuses of the doc (the hypervisors a guest
// fan-out ran on).
func (d Doc) Hosts() []*protocol.InventoryInfo {
	if d.Single != nil {
		return []*protocol.InventoryInfo{d.Single}
	}
	if d.Fleet != nil {
		return d.Fleet.Machines
	}
	return nil
}

// FlatHdr is the flat header of this doc: when and how deep, then the guest
// scope and fan-out of its hosts — vms_filtered summed, the fan-out's worst
// case (lowest limit, lowest minimum, longest throttle), and how many guests
// --deploy wrote to.
func (d Doc) FlatHdr(saved string) FlatHdr {
	h := FlatHdr{Taken: d.Taken(), Saved: saved, Reach: d.Reach, Age: d.Age, Source: d.Source, Collected: d.Collected}
	var fan *protocol.GuestFanout
	for _, inv := range d.Hosts() {
		if len(inv.VMMatch) > 0 {
			h.Filtered = true
			h.VMsFiltered += inv.VMsFiltered
		}
		if inv.GuestParallel > 0 {
			one := &protocol.GuestFanout{Parallel: inv.GuestParallel, ParallelMin: inv.ParallelMin, Guard: inv.PressureGuard}
			if inv.ThrottledS != nil {
				one.ThrottledS = *inv.ThrottledS
			}
			fan = protocol.MergeFanout(fan, one)
		}
		h.Deployed += countDeployed(inv)
	}
	h.Fanout = fan
	return h
}

// countDeployed counts the guests this census wrote its build into.
func countDeployed(inv *protocol.InventoryInfo) int {
	n := 0
	for _, vm := range inv.VMs {
		if vm.Deployed {
			n++
		}
		if vm.Nested != nil {
			n += countDeployed(vm.Nested)
		}
	}
	return n
}

// Value is what --json prints of the doc: the fleet, or the one census.
func (d Doc) Value() any {
	if d.Fleet != nil {
		return d.Fleet
	}
	return d.Single
}

// Taken is when the census was taken, as it states it ("" when unknown).
func (d Doc) Taken() string {
	if d.Fleet != nil {
		return d.Fleet.TakenAt
	}
	if d.Single != nil {
		return d.Single.TakenAt
	}
	return ""
}

// roots is the doc as flat roots, ordered by path (failed targets after).
func (d Doc) roots() []flatRoot {
	if d.Single != nil {
		p := HostPath(d.Single, "")
		return []flatRoot{{Path: p, Inv: d.Single, BMC: d.BMC[p]}}
	}
	if d.Fleet == nil {
		return nil
	}
	var rs []flatRoot
	for _, m := range d.Fleet.Machines {
		p := HostPath(m, "")
		rs = append(rs, flatRoot{Path: p, Inv: m, BMC: d.BMC[p]})
	}
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].Path < rs[j].Path })
	for _, e := range d.Fleet.Errors {
		rs = append(rs, flatRoot{Path: e.Target, Err: e.ErrorCode + ": " + e.Error})
	}
	return rs
}

// Entries are the doc's flat lines, without the ones Hide leaves out.
func (d Doc) Entries() []FlatEntry {
	es := flatEntries(d.roots())
	if d.Hide == nil {
		return es
	}
	kept := es[:0:0]
	for _, e := range es {
		if !d.Hide(e) {
			kept = append(kept, e)
		}
	}
	return kept
}

// HostPath is a census's root machine path: its hostname, as --summary names it.
func HostPath(inv *protocol.InventoryInfo, fallback string) string {
	return firstNonEmpty(inv.Hostname, fallback, "(host)")
}

// MachineCount is how many machines a census covers: every machine line,
// read or not.
func (d Doc) MachineCount() int {
	n := 0
	for _, e := range d.Entries() {
		if e.Kind == "machine" {
			n++
		}
	}
	return n
}

// SummarizeFleet rolls up a fleet: machines and blind spots as --flat counts
// them, complete only when every target answered with no blind spot.
func SummarizeFleet(f *Fleet, targets int) FleetSummary {
	s := FleetSummary{Targets: targets, Censused: len(f.Machines), Failed: len(f.Errors)}
	for _, e := range (Doc{Fleet: f}).Entries() {
		switch e.Kind {
		case "machine":
			s.Machines++
		case "blind":
			s.BlindSpots++
		}
	}
	s.Complete = s.BlindSpots == 0 && s.Failed == 0
	return s
}

// SummaryOfFleet is --each --summary: every host's summary rows, one total.
func SummaryOfFleet(f *Fleet) Summary {
	sum := Summary{BlindSpots: []string{}, Totals: invSummaryTotals{ByScope: map[string]int{}}}
	for _, m := range f.Machines {
		one := BuildSummary(m)
		sum.Machines = append(sum.Machines, one.Machines...)
		sum.BlindSpots = append(sum.BlindSpots, one.BlindSpots...)
		t := one.Totals
		sum.Totals.Containers += t.Containers
		sum.Totals.Infra += t.Infra
		for k, v := range t.ByScope {
			sum.Totals.ByScope[k] += v
		}
		sum.Totals.VMsRunning += t.VMsRunning
		sum.Totals.VMsTotal += t.VMsTotal
		sum.Totals.TCPPorts += t.TCPPorts
		sum.Totals.Units += t.Units
		sum.Totals.UnitsFailed += t.UnitsFailed
	}
	for _, e := range f.Errors {
		why := e.ErrorCode + ": " + e.Error
		sum.Machines = append(sum.Machines, invSummaryMachine{Machine: e.Target, Kind: "host", BlindSpots: []string{condenseBlindSpot("census failed — " + why)}})
		sum.BlindSpots = append(sum.BlindSpots, e.Target+": census failed — "+why)
	}
	sum.Totals.Machines = len(sum.Machines)
	sum.Totals.BlindSpots = len(sum.BlindSpots)
	sum.Complete = len(sum.BlindSpots) == 0
	return sum
}

// StampOwnRootless names the owner of the census identity's own rootless
// containers. The collectors stamp OTHER users' rows (inv_rootless.go) but
// leave the running user's own blank, which --summary rendered as a bare
// "podman/user" beside "podman/user:alice", as if ownerless. The census was taken as
// the session's user, which the client knows.
func StampOwnRootless(inv *protocol.InventoryInfo, user string) {
	if inv == nil || user == "" {
		return
	}
	for i := range inv.Containers {
		c := &inv.Containers[i]
		if c.Scope == "user" && c.Owner == "" {
			c.Owner = user
		}
	}
}

// DecodeDoc reads a census JSON: an --each object (it has "machines") or
// one host's census (inventory --json). The reach of a fleet is in its
// JSON; one host's is in the header of its flat file, which the caller
// reads.
func DecodeDoc(data []byte) (Doc, error) {
	var probe struct {
		Machines json.RawMessage `json:"machines"`
		Hostname *string         `json:"hostname"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return Doc{}, fmt.Errorf("not a census JSON: %w", err)
	}
	if probe.Machines != nil && probe.Hostname == nil {
		var f Fleet
		if err := json.Unmarshal(data, &f); err != nil {
			return Doc{}, err
		}
		return Doc{Fleet: &f, Reach: f.Reach}, nil
	}
	var inv protocol.InventoryInfo
	if err := json.Unmarshal(data, &inv); err != nil {
		return Doc{}, err
	}
	return Doc{Single: &inv}, nil
}
