package protocol

import (
	"fmt"
	"strings"
)

// What is derived from a census rather than read on a machine. The daemon
// derives it when it takes a census, and the client derives it again after
// it has nested or narrowed one, so both sides compute it here.

// BuildVisibility derives the consolidated honesty rollup from everything the
// census recorded, including guests nested inside it. It exists so a caller
// has ONE thing to check before concluding "nothing runs here", instead of
// having to know which source statuses mean can't-see. Call it again after
// nesting: a blind spot inside a guest is a blind spot in the whole census.
func BuildVisibility(inv *InventoryInfo) {
	v := &Visibility{Complete: true, BlindSpots: []string{}}
	collectBlindSpots(inv, "", v)
	if len(v.BlindSpots) > 0 {
		v.Complete = false
	}
	inv.Visibility = v
}

func collectBlindSpots(inv *InventoryInfo, prefix string, v *Visibility) {
	add := func(format string, args ...any) {
		v.BlindSpots = append(v.BlindSpots, prefix+fmt.Sprintf(format, args...))
	}
	for _, s := range inv.Sources {
		switch s.Status {
		case "denied":
			add("%s: not readable — %s", s.Area, orDefault(s.Note, "permission denied"))
		case "error":
			add("%s: probe failed — %s", s.Area, orDefault(s.Note, "unknown error"))
		case "detected":
			add("%s: present but not censused — %s", s.Area, orDefault(s.Note, "no collector"))
		case "unsupported":
			add("%s: not supported on this machine — %s", s.Area, orDefault(s.Note, "no collector for this flavor"))
		}
	}
	// A census with sources but no units area was taken by a hauntty older
	// than the units and Kubernetes collectors: those areas were not
	// looked at, which is a blind spot, not an empty answer. (An empty
	// census — no sources at all — is a placeholder, not a census.)
	if len(inv.Sources) > 0 && !unitsCollected(inv) && Collects(inv.Collected, unitsArea) {
		add("units, kubernetes: not collected — %s", LegacyCensusNote)
	}
	for _, w := range inv.Warnings {
		add("%s", w)
	}
	for _, g := range gpuBlindSpots(inv) {
		add("%s", g)
	}
	for _, vm := range inv.VMs {
		switch {
		case vm.Nested != nil && vm.NestedTier == TierAgentInfo:
			// Only its machine facts are known: its contents were not read,
			// in the words a guest that was not reached at all gets.
			add("vm %s: contents not censused — %s", vm.Name, orDefault(vm.NestNote, "the guest agent refuses guest-exec"))
		case vm.Nested != nil && vm.NestNote != "":
			// Censused, but not everything asked of it was answered (an
			// older guest binary and the facets it predates; a --deploy
			// that failed).
			add("vm %s: census incomplete — %s", vm.Name, vm.NestNote)
		}
		if vm.State != "running" || vm.Nested != nil {
			continue
		}
		switch {
		case vm.NestNote != "":
			add("vm %s: contents not censused — %s", vm.Name, vm.NestNote)
		case vm.Agent != nil && vm.Agent.Present && vm.Agent.Exec:
			add("vm %s: contents not censused — no session; its guest agent is ready, so 'inventory --via-agent' can reach it", vm.Name)
		case vm.Agent != nil:
			add("vm %s: contents not censused — %s", vm.Name, orDefault(vm.Agent.Detail, "no guest agent"))
		default:
			add("vm %s: contents not censused — no live session to it", vm.Name)
		}
	}
	for _, vm := range inv.VMs {
		if vm.Nested != nil {
			collectBlindSpots(vm.Nested, prefix+"vm "+vm.Name+" › ", v)
		}
	}
}

// Collects says whether a census narrowed to these parts (empty = every
// part) collected one of them. A part read through another (containers/os
// through containers) is collected only with it.
func Collects(collected []string, part string) bool {
	if len(collected) == 0 {
		return true
	}
	for _, c := range collected {
		if c == part {
			return true
		}
	}
	return false
}

// LegacyCensusNote is the "why" of a census taken by a binary that predates
// the units and Kubernetes collectors, naming both ways to a newer one.
const LegacyCensusNote = "taken by a hauntty that predates these collectors (hosts: a client-matching binary runs staged through your session, ADR-0005; guests: put a current binary at /tmp/hauntty-agent with 'hauntty guest push' or a current daemon's 'guest deploy')"

// unitsCollected says whether this census carries the units area at all — a
// census taken by a hauntty older than the collector does not.
func unitsCollected(inv *InventoryInfo) bool {
	for _, s := range inv.Sources {
		if s.Area == unitsArea {
			return true
		}
	}
	return false
}

// gpuBlindSpots are the cards whose telemetry should have been read in a
// guest and was not.
func gpuBlindSpots(inv *InventoryInfo) []string {
	var out []string
	for _, g := range inv.GPUs {
		if strings.HasPrefix(g.Telemetry, TelemetryInGuest+" (not readable") {
			out = append(out, fmt.Sprintf("gpu %s: held by %s — telemetry %s", g.PCI, g.Placement, strings.TrimPrefix(g.Telemetry, TelemetryInGuest+" ")))
		}
	}
	return out
}

func orDefault(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// UnitCounts is the summary of a census's units: running non-stock services
// (system + user) and failed units.
func UnitCounts(inv *InventoryInfo) (running, failed int) {
	for _, u := range inv.Units {
		switch {
		case u.State == "running", u.Named && u.Sub == "running":
			running++
		case u.State == "failed":
			failed++
		}
	}
	return
}

// MergeFanout folds b into a: the worst case of two fan-outs (the lower
// limit, the lower minimum, the longer throttle), for a result that reports
// several hypervisors in one line.
func MergeFanout(a, b *GuestFanout) *GuestFanout {
	if b == nil || b.Parallel == 0 {
		return a
	}
	if a == nil || a.Parallel == 0 {
		c := *b
		return &c
	}
	c := *a
	if b.Parallel < c.Parallel {
		c.Parallel = b.Parallel
	}
	if b.ParallelMin < c.ParallelMin {
		c.ParallelMin = b.ParallelMin
	}
	if b.ThrottledS > c.ThrottledS {
		c.ThrottledS = b.ThrottledS
	}
	if c.Guard == "" {
		c.Guard = b.Guard
	}
	return &c
}
