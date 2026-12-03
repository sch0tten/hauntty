package daemon

import (
	"sort"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A census narrowed to some parts runs the collectors of those parts and no
// other; with no Areas every collector runs, as before.
func TestCensusAreasRunOnlyTheirCollectors(t *testing.T) {
	saved := []any{collectContainers, collectVMs, collectPorts, unitCollector}
	t.Cleanup(func() {
		collectContainers = saved[0].(func(*protocol.InventoryInfo, []string, bool, bool))
		collectVMs = saved[1].(func(*censusRun, *protocol.InventoryInfo, bool))
		collectPorts = saved[2].(func(*protocol.InventoryInfo, bool))
		unitCollector = saved[3].(func(*protocol.InventoryInfo, bool, []string))
	})
	var ran []string
	collectContainers = func(_ *protocol.InventoryInfo, _ []string, _, images bool) {
		ran = append(ran, "containers")
		if images {
			ran = append(ran, "containers/os")
		}
	}
	collectVMs = func(*censusRun, *protocol.InventoryInfo, bool) { ran = append(ran, "vms") }
	collectPorts = func(*protocol.InventoryInfo, bool) { ran = append(ran, "ports") }
	unitCollector = func(*protocol.InventoryInfo, bool, []string) { ran = append(ran, "units") }
	for _, c := range []struct {
		areas, units []string
		want         string
	}{
		{nil, nil, "containers containers/os ports units vms"},
		{[]string{"ports", "containers"}, nil, "containers ports"},
		{[]string{"containers", "containers/os"}, nil, "containers containers/os"},
		{[]string{"containers/os"}, nil, ""}, // read through the containers: never without them
		{[]string{"vms"}, nil, "vms"},
		{[]string{"ports"}, []string{"x.service"}, "ports units"}, // a unit asked by name is collected
	} {
		ran = nil
		inv := Census(CensusOpts{NoSudo: true, Areas: c.areas, Units: c.units})
		sort.Strings(ran)
		if got := strings.Join(ran, " "); got != c.want {
			t.Errorf("Areas %v: ran %q, want %q", c.areas, got, c.want)
		}
		// The census says what it was narrowed to; a whole one says nothing.
		want := append([]string(nil), c.areas...)
		sort.Strings(want)
		if strings.Join(inv.Collected, ",") != strings.Join(want, ",") {
			t.Errorf("Areas %v: collected = %v", c.areas, inv.Collected)
		}
		// A census without its units part is not mistaken for one taken by a
		// build that predates the unit collector.
		for _, b := range inv.Visibility.BlindSpots {
			if strings.Contains(b, "predates") {
				t.Errorf("Areas %v: %s", c.areas, b)
			}
		}
	}
}

// A hypervisor that is not itself a target collects only its domain list:
// none of its own parts or facets, whatever its guests are asked.
func TestAHostThatIsNotATargetListsOnlyItsDomains(t *testing.T) {
	saved := []any{collectContainers, collectVMs, collectPorts, unitCollector}
	t.Cleanup(func() {
		collectContainers = saved[0].(func(*protocol.InventoryInfo, []string, bool, bool))
		collectVMs = saved[1].(func(*censusRun, *protocol.InventoryInfo, bool))
		collectPorts = saved[2].(func(*protocol.InventoryInfo, bool))
		unitCollector = saved[3].(func(*protocol.InventoryInfo, bool, []string))
	})
	var ran []string
	collectContainers = func(*protocol.InventoryInfo, []string, bool, bool) { ran = append(ran, "containers") }
	collectVMs = func(*censusRun, *protocol.InventoryInfo, bool) { ran = append(ran, "vms") }
	collectPorts = func(*protocol.InventoryInfo, bool) { ran = append(ran, "ports") }
	unitCollector = func(*protocol.InventoryInfo, bool, []string) { ran = append(ran, "units") }
	inv := Census(CensusOpts{NoSudo: true, Areas: []string{"containers", "ports", "units", "vms"}, Units: []string{"x.service"}, HostListOnly: true})
	if strings.Join(ran, " ") != "vms" || strings.Join(inv.Collected, ",") != "vms" {
		t.Errorf("ran %v, collected %v", ran, inv.Collected)
	}
}
