package protocol

import (
	"strings"
	"testing"
)

func TestBuildVisibilityFlagsOnlyWhatCouldNotBeRead(t *testing.T) {
	inv := &InventoryInfo{
		Sources: []SourceInfo{
			{Area: "containers/docker-system", Source: "api", Status: "ok"},
			{Area: "containers/podman-user", Source: "cli", Status: "absent"},
			{Area: "containers/podman-system", Source: "cli", Status: "denied", Note: "needs root or sudo -n"},
			{Area: "vms", Source: "cli", Status: "error", Note: "virsh exited 1"},
			{Area: "cri", Status: "detected", Note: "containerd socket present, no collector"},
			{Area: "units", Source: "systemctl", Status: "ok"},
		},
		Warnings: []string{"guest-agent nesting unavailable: no libvirt socket"},
	}
	BuildVisibility(inv)

	v := inv.Visibility
	if v == nil {
		t.Fatal("BuildVisibility left Visibility nil")
	}
	if v.Complete {
		t.Errorf("census with unreadable areas reported complete: %+v", v)
	}
	if len(v.BlindSpots) != 4 {
		t.Fatalf("got %d blind spots, want 4 (denied + error + detected + warning): %v", len(v.BlindSpots), v.BlindSpots)
	}

	joined := strings.Join(v.BlindSpots, "\n")
	// Each unreadable status is a different claim with a different remedy, so
	// each has to survive into the rollup carrying its own note.
	for _, want := range []string{
		"containers/podman-system",
		"needs root or sudo -n",
		"virsh exited 1",
		"containerd socket present",
		"guest-agent nesting unavailable",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("blind spots never mention %q: %v", want, v.BlindSpots)
		}
	}
	// A probe that succeeded is not a hole; listing it would bury the real ones.
	for _, unwanted := range []string{"docker-system", "podman-user"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("a readable area (%s) was reported as a blind spot: %v", unwanted, v.BlindSpots)
		}
	}
}

func TestBuildVisibilityCompleteCensus(t *testing.T) {
	inv := &InventoryInfo{
		Sources: []SourceInfo{
			{Area: "containers/docker-system", Source: "api", Status: "ok"},
			{Area: "vms", Status: "absent"},
			{Area: "ports", Source: "procfs+ss", Status: "ok"},
			{Area: "units", Source: "systemctl", Status: "ok"},
		},
	}
	BuildVisibility(inv)

	if !inv.Visibility.Complete {
		t.Errorf("census with nothing unreadable reported incomplete: %v", inv.Visibility.BlindSpots)
	}
	// [] rather than null: a parser must not have to tell "no blind spots" from
	// "this daemon does not report blind spots".
	if inv.Visibility.BlindSpots == nil {
		t.Error("BlindSpots is nil, which serialises as null instead of []")
	}
}

// A census from a binary older than the units/k8s collectors carries no units
// area; that is a blind spot (not "no units"), and an empty placeholder
// census (no sources) is not.
func TestBuildVisibilityLegacyCensus(t *testing.T) {
	old := &InventoryInfo{Sources: []SourceInfo{{Area: "ports", Status: "ok"}}}
	BuildVisibility(old)
	if old.Visibility.Complete || len(old.Visibility.BlindSpots) != 1 ||
		!strings.Contains(old.Visibility.BlindSpots[0], "units, kubernetes: not collected") {
		t.Errorf("legacy census: %+v", old.Visibility)
	}
	empty := &InventoryInfo{}
	BuildVisibility(empty)
	if !empty.Visibility.Complete {
		t.Errorf("an empty placeholder census must add no blind spot: %+v", empty.Visibility)
	}
}

func TestBuildVisibilityRollsUpNestedGuests(t *testing.T) {
	inv := &InventoryInfo{
		Hostname: "node02",
		VMs: []VMInfo{{
			Name: "svc-vm", State: "running", NestedVia: "guest-agent",
			Nested: &InventoryInfo{
				Hostname: "svc-vm",
				Sources: []SourceInfo{
					{Area: "containers/docker-system", Source: "api", Status: "ok"},
					{Area: "containers/podman-system", Status: "denied", Note: "needs root or sudo -n"},
					{Area: "units", Status: "ok"},
				},
				VMs: []VMInfo{{
					Name: "inner", State: "running",
					Nested: &InventoryInfo{
						Sources: []SourceInfo{{Area: "ports", Status: "denied", Note: "no sudo"}, {Area: "units", Status: "absent"}},
					},
				}},
			},
		}},
	}
	BuildVisibility(inv)

	v := inv.Visibility
	if v.Complete {
		t.Errorf("a hole inside a guest left the parent census complete: %+v", v)
	}
	if len(v.BlindSpots) != 2 {
		t.Fatalf("got %d blind spots, want 2 (one per nesting level): %v", len(v.BlindSpots), v.BlindSpots)
	}
	// A guest that WAS reached is not itself a blind spot, but what it could not
	// read still is — named with the guest, so the reader knows which machine to
	// go fix. Depth accumulates in the prefix for the same reason.
	if !strings.HasPrefix(v.BlindSpots[0], "vm svc-vm › ") || !strings.Contains(v.BlindSpots[0], "containers/podman-system") {
		t.Errorf("guest blind spot not attributed to its guest: %q", v.BlindSpots[0])
	}
	if !strings.HasPrefix(v.BlindSpots[1], "vm svc-vm › vm inner › ") {
		t.Errorf("second-level blind spot lost its path: %q", v.BlindSpots[1])
	}
}

func TestBuildVisibilityStatesEachVMsReasonOnce(t *testing.T) {
	inv := &InventoryInfo{VMs: []VMInfo{
		{
			// A note AND a ready agent: the note is the specific reason, and
			// emitting the generic suggestion beside it reads as two separate
			// problems with one guest.
			Name: "with-note", State: "running",
			NestNote: "hauntty is not deployed there; run 'hauntty guest deploy --vm with-note'",
			Agent:    &GuestAgent{Present: true, Exec: true, FileIO: true},
		},
		{Name: "agent-ready", State: "running", Agent: &GuestAgent{Present: true, Exec: true, FileIO: true}},
		{Name: "agent-silent", State: "running", Agent: &GuestAgent{Present: false, Detail: "no qemu-guest-agent answering"}},
		{Name: "no-agent-info", State: "running"},
		{Name: "powered-off", State: "shut off"},
		{Name: "already-nested", State: "running", Nested: &InventoryInfo{}},
	}}
	BuildVisibility(inv)

	spots := inv.Visibility.BlindSpots
	count := func(name string) int {
		n := 0
		for _, s := range spots {
			if strings.Contains(s, "vm "+name+":") {
				n++
			}
		}
		return n
	}
	find := func(name string) string {
		for _, s := range spots {
			if strings.Contains(s, "vm "+name+":") {
				return s
			}
		}
		return ""
	}

	for _, name := range []string{"with-note", "agent-ready", "agent-silent", "no-agent-info"} {
		if n := count(name); n != 1 {
			t.Errorf("vm %s produced %d blind spots, want exactly 1: %v", name, n, spots)
		}
	}
	// A stopped domain runs nothing, and a guest already censused is not a hole.
	for _, name := range []string{"powered-off", "already-nested"} {
		if n := count(name); n != 0 {
			t.Errorf("vm %s should not be a blind spot, got %d: %v", name, n, spots)
		}
	}

	if got := find("with-note"); !strings.Contains(got, "guest deploy --vm with-note") || strings.Contains(got, "--via-agent") {
		t.Errorf("the explicit note was replaced or duplicated by the generic suggestion: %q", got)
	}
	if got := find("agent-ready"); !strings.Contains(got, "--via-agent") {
		t.Errorf("a guest whose agent is ready does not say how to reach it: %q", got)
	}
	if got := find("agent-silent"); !strings.Contains(got, "no qemu-guest-agent answering") {
		t.Errorf("the agent's own detail was dropped: %q", got)
	}
	if got := find("no-agent-info"); !strings.Contains(got, "no live session") {
		t.Errorf("a guest read without agent access should say so: %q", got)
	}
}

func TestMergeFanoutIsTheWorstCase(t *testing.T) {
	a := &GuestFanout{Parallel: 32, ParallelMin: 32}
	b := &GuestFanout{Parallel: 16, ParallelMin: 2, ThrottledS: 7.5, Guard: "off: x"}
	m := MergeFanout(a, b)
	if m.Parallel != 16 || m.ParallelMin != 2 || m.ThrottledS != 7.5 || m.Guard != "off: x" {
		t.Errorf("merged = %+v", m)
	}
	if MergeFanout(nil, nil) != nil || MergeFanout(a, nil) != a {
		t.Error("nil handling")
	}
}
