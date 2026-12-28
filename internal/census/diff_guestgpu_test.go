package census

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guest GPU fields of a vm line between two looks: read on both sides,
// a domain that gained or lost a GPU is a change; where only one census read
// them (taken without --health, or a definition libvirt would not give),
// their appearance or disappearance is a change of the census and is not
// reported.

// contractHost is a machine of the contract fleet, found by hostname.
func contractHost(t *testing.T, f *Fleet, hostname string) *protocol.InventoryInfo {
	t.Helper()
	for _, m := range f.Machines {
		if m.Hostname == hostname {
			return m
		}
	}
	t.Fatalf("the contract fleet has no machine %q", hostname)
	return nil
}

// vmOf is a domain of an inventory, by name.
func vmOf(t *testing.T, inv *protocol.InventoryInfo, name string) *protocol.VMInfo {
	t.Helper()
	for i := range inv.VMs {
		if inv.VMs[i].Name == name {
			return &inv.VMs[i]
		}
	}
	t.Fatalf("%s has no vm %q", inv.Hostname, name)
	return nil
}

// guestGPUFleet is a census of the contract fleet with node02 changed: every
// call builds its fleet anew, so the two sides of a diff never share one.
func guestGPUFleet(t *testing.T, mutate func(node02 *protocol.InventoryInfo)) []FlatEntry {
	t.Helper()
	f := contractFleet()
	if mutate != nil {
		mutate(contractHost(t, f, "node02"))
	}
	return (Doc{Fleet: f, Reach: contractReach}).Entries()
}

// noGuestGPURead clears the guest GPU fact on every domain: a census taken
// without --health, which states nothing about them.
func noGuestGPURead(node02 *protocol.InventoryInfo) {
	for i := range node02.VMs {
		node02.VMs[i].GuestHasGPU, node02.VMs[i].GuestGPUType = "", nil
	}
}

// assertGuestGPUNotCompared says no change of the diff compares the two
// fields, and no vm line came or went with them.
func assertGuestGPUNotCompared(t *testing.T, d FlatDiff) {
	t.Helper()
	for _, c := range d.Changed {
		for _, f := range []string{"guest_has_gpu", "guest_gpu_type"} {
			if _, ok := c.From[f]; ok {
				t.Errorf("%s: %s compared where one side did not read it: %+v", c.Key, f, c)
			}
			if _, ok := c.To[f]; ok {
				t.Errorf("%s: %s compared where one side did not read it: %+v", c.Key, f, c)
			}
		}
	}
	for _, l := range append(append([]string{}, d.Added...), d.Removed...) {
		if strings.HasPrefix(l, "node02 vm ") {
			t.Errorf("a vm line is %s where only the census changed: %s", l[:1], l)
		}
	}
}

// Read on both looks, the field is compared: the GPU given to a domain is
// the change it makes.
func TestDiffGuestGPUChangeWhenReadOnBothSides(t *testing.T) {
	old := guestGPUFleet(t, nil)
	cur := guestGPUFleet(t, func(node02 *protocol.InventoryInfo) {
		vm := vmOf(t, node02, "qa-n02-002")
		vm.GuestHasGPU, vm.GuestGPUType = protocol.GuestGPUYes, []string{"nvidia-558"}
	})
	d := DiffFlat(old, cur)
	var hits []FlatChange
	for _, c := range d.Changed {
		if strings.HasPrefix(c.Key, "node02 vm qa-n02-002") {
			hits = append(hits, c)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("changes on that vm = %+v of %+v", hits, d.Changed)
	}
	if c := hits[0]; c.From["guest_has_gpu"] != "no" || c.To["guest_has_gpu"] != "yes" || c.To["guest_gpu_type"] != "nvidia-558" {
		t.Errorf("change = %+v", c)
	}
}

// The field appearing because the other census did not read it is not a
// change of the domain — neither one way nor the other.
func TestDiffGuestGPUUnreadOnOneSide(t *testing.T) {
	t.Run("the old census did not read it", func(t *testing.T) {
		assertGuestGPUNotCompared(t, DiffFlat(guestGPUFleet(t, noGuestGPURead), guestGPUFleet(t, nil)))
	})
	t.Run("the new census did not read it", func(t *testing.T) {
		assertGuestGPUNotCompared(t, DiffFlat(guestGPUFleet(t, nil), guestGPUFleet(t, noGuestGPURead)))
	})
}

// Dropping them leaves the rest of the line compared: a domain that was
// paused while its definition stopped being read is still paused.
func TestDiffGuestGPUUnreadOnOneSideKeepsTheRest(t *testing.T) {
	old := guestGPUFleet(t, nil)
	cur := guestGPUFleet(t, func(node02 *protocol.InventoryInfo) {
		vm := vmOf(t, node02, "qa-n02-001")
		vm.GuestHasGPU, vm.GuestGPUType, vm.State = "", nil, "paused"
	})
	d := DiffFlat(old, cur)
	var hits []FlatChange
	for _, c := range d.Changed {
		if strings.HasPrefix(c.Key, "node02 vm qa-n02-001") {
			hits = append(hits, c)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("changes on that vm = %+v of %+v", hits, d.Changed)
	}
	c := hits[0]
	if c.From["state"] != "running" || c.To["state"] != "paused" {
		t.Errorf("the state change is not compared: %+v", c)
	}
	assertGuestGPUNotCompared(t, FlatDiff{Changed: hits})
}
