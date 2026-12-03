package daemon

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The census's guest listing on a connection to the test's hypervisor
// (guest_agent_fake_test.go).

func TestGatherVMsOverLibvirt(t *testing.T) {
	h, g := estate(t)
	r := &censusRun{o: CensusOpts{}}
	inv := &protocol.InventoryInfo{}
	if !r.gatherVMsOn(h.conn(), inv) {
		t.Fatal("libvirt listed its domains and the census did not take them")
	}
	r.finish(inv)

	by := map[string]protocol.VMInfo{}
	for _, vm := range inv.VMs {
		by[vm.Name] = vm
	}
	if len(inv.VMs) != 5 || inv.VMsFiltered != 0 {
		t.Fatalf("%d guests listed, %d filtered", len(inv.VMs), inv.VMsFiltered)
	}
	if web := by["web01"]; web.Agent == nil || !web.Agent.Present || !web.Agent.Exec || len(web.IPs) != 1 || web.IPs[0] != "192.0.2.10" || web.UUID == "" {
		t.Errorf("web01: %+v agent=%+v", web, web.Agent)
	}
	if db := by["db01"]; db.Agent == nil || !db.Agent.Present || db.Agent.Exec || len(db.IPs) != 0 {
		t.Errorf("db01: %+v agent=%+v", db, db.Agent)
	}
	if old := by["old01"]; old.State != "shut off" || old.Agent != nil {
		t.Errorf("old01: %+v", old)
	}
	if q := by["quiet01"]; q.Agent == nil || q.Agent.Present {
		t.Errorf("quiet01 agent: %+v", q.Agent)
	}
	if src := sourceOf(inv, "vms"); src == nil || src.Source != "libvirt" || src.Status != "ok" {
		t.Errorf("source: %+v", src)
	}
	if inv.GuestParallel == 0 {
		t.Error("the fan-out's bound was not recorded on the census")
	}

	// A listing probes: two commands per guest, under the census deadline,
	// and guest-exec only where an address is still missing.
	for name, guest := range g {
		guest.agent.mu.Lock()
		for _, call := range guest.agent.calls {
			if call.timeout != censusAgentTimeoutS {
				t.Errorf("%s: %s carried timeout %d, want the census deadline %d", name, call.name, call.timeout, censusAgentTimeoutS)
			}
			if call.name == "guest-exec" || strings.HasPrefix(call.name, "guest-file-") {
				t.Errorf("%s: a listing sent %s", name, call.name)
			}
		}
		guest.agent.mu.Unlock()
	}
}

// A guest outside --vm-match is not listed and receives nothing; the
// read-only socket lists and says that it reaches no agent.
func TestGatherVMsScopeAndReadOnly(t *testing.T) {
	h, g := estate(t)
	r := &censusRun{o: CensusOpts{VMMatch: []string{"db*", "web*"}}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(h.conn(), inv)
	r.finish(inv)
	if len(inv.VMs) != 2 || inv.VMsFiltered != 3 {
		t.Errorf("%d listed, %d filtered", len(inv.VMs), inv.VMsFiltered)
	}
	for _, name := range []string{"old01", "quiet01", "bare01"} {
		if calls := g[name].agent.names(); len(calls) != 0 {
			t.Errorf("%s is out of scope and received %v", name, calls)
		}
	}

	h, g = estate(t)
	ro := h.conn()
	ro.readOnly = true
	r = &censusRun{o: CensusOpts{}}
	inv = &protocol.InventoryInfo{}
	r.gatherVMsOn(ro, inv)
	r.finish(inv)
	if src := sourceOf(inv, "vms"); src == nil || src.Source != "libvirt-ro" || !strings.Contains(src.Note, "guest agents unreachable") {
		t.Errorf("source: %+v", src)
	}
	for _, vm := range inv.VMs {
		if vm.Agent != nil {
			t.Errorf("%s has an agent verdict from a connection that cannot reach one: %+v", vm.Name, vm.Agent)
		}
	}
	if ips := inv.VMs[len(inv.VMs)-1].IPs; len(ips) != 1 {
		t.Errorf("web01's lease is readable on the read-only socket: %v", ips)
	}
	for name, guest := range g {
		if calls := guest.agent.names(); len(calls) != 0 {
			t.Errorf("%s received %v over the read-only connection", name, calls)
		}
	}

	// libvirt that will not list: nothing is recorded, so the caller falls
	// back to virsh instead of reporting an empty hypervisor.
	h.listErr = errTest("list refused")
	inv = &protocol.InventoryInfo{}
	if (&censusRun{}).gatherVMsOn(h.conn(), inv) || len(inv.Sources) != 0 || len(inv.VMs) != 0 {
		t.Errorf("a failed listing was recorded: %+v", inv)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
