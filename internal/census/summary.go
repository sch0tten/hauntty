package census

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// inventory --summary: the census flattened to one row per machine — the host
// and every guest, nested ones by path (hv01, hv01/web01) — with counts
// instead of item lists. Computed here, from the census JSON every daemon
// returns, so "count containers by machine and scope" is one call,
// not a walk of vms[].nested by hand.

// invSummaryMachine is one machine's row.
type invSummaryMachine struct {
	Machine         string         `json:"machine"` // path: host, host/vm, host/vm/vm
	Kind            string         `json:"kind"`    // "host" | "vm"
	State           string         `json:"state,omitempty"`
	Censused        bool           `json:"censused"`        // its contents were read (a vm row may only be listed by its host)
	Via             string         `json:"via,omitempty"`   // vm rows: how its census was obtained (session | guest-agent)
	Containers      int            `json:"containers"`      // running, pod infra/pause containers excluded
	Infra           int            `json:"infra,omitempty"` // running pod infra/pause containers (not in containers)
	ContainersTotal int            `json:"containers_total"`
	ByScope         map[string]int `json:"by_scope,omitempty"` // running, keyed runtime/scope[:owner]
	VMsRunning      int            `json:"vms_running"`
	VMsTotal        int            `json:"vms_total"`
	TCPPorts        int            `json:"tcp_ports"`              // distinct listening TCP port numbers
	Units           int            `json:"units"`                  // running non-stock services (system + users' managers)
	UnitsFailed     int            `json:"units_failed,omitempty"` // failed units
	BlindSpots      []string       `json:"blind_spots,omitempty"`  // condensed; the full sentences are in the top-level list
}

type invSummaryTotals struct {
	Machines    int            `json:"machines"`
	Containers  int            `json:"containers"`
	Infra       int            `json:"infra,omitempty"`
	ByScope     map[string]int `json:"by_scope"`
	VMsRunning  int            `json:"vms_running"`
	VMsTotal    int            `json:"vms_total"`
	TCPPorts    int            `json:"tcp_ports"`
	Units       int            `json:"units"`
	UnitsFailed int            `json:"units_failed"`
	BlindSpots  int            `json:"blind_spots"`
}

// Summary is --summary: one row per machine, the totals, and the blind
// spots.
type Summary struct {
	Machines   []invSummaryMachine `json:"machines"`
	Totals     invSummaryTotals    `json:"totals"`
	Complete   bool                `json:"complete"`
	BlindSpots []string            `json:"blind_spots"` // "<machine>: <what> — <why>"
}

// infraImageMarkers identify a pod's infra (pause) container: podman's
// localhost/podman-pause and the k8s pause images. The census carries no
// is-infra flag (that would be a daemon change), so name and image decide.
var infraImageMarkers = []string{"podman-pause", "/pause:", "k8s.gcr.io/pause", "registry.k8s.io/pause"}

// isInfraContainer reports whether a census row is a pod infra container:
// a pause image, or podman's "<podid12>-infra" naming.
func isInfraContainer(name, image string) bool {
	for _, m := range infraImageMarkers {
		if strings.Contains(image, m) {
			return true
		}
	}
	return strings.HasSuffix(name, "-infra") && len(name) == len("0123456789ab-infra")
}

// k8sContainerKeys indexes the census's Kubernetes rows by container ID and
// by namespace/pod/container, so a runtime row for the same container can be
// recognised: under cri-dockerd every pod container is ALSO a Docker
// container (docker/system), and counting both doubled the node's workload.
func k8sContainerKeys(cs []protocol.ContainerInfo) map[string]bool {
	keys := map[string]bool{}
	for _, c := range cs {
		if c.Scope != "k8s" {
			continue
		}
		if c.ID != "" {
			keys["id:"+c.ID] = true
		}
		if c.Pod != "" && c.Name != "" {
			keys["pod:"+c.Namespace+"/"+c.Pod+"/"+c.Name] = true
		}
	}
	return keys
}

// seenAsK8s says whether a non-k8s row is a container the census already
// lists as a Kubernetes one: same (short) ID, or the kubelet's labels naming
// the same namespace/pod/container.
func seenAsK8s(c protocol.ContainerInfo, keys map[string]bool) bool {
	if len(keys) == 0 {
		return false
	}
	if c.ID != "" && keys["id:"+c.ID] {
		return true
	}
	pod, name := c.Labels["io.kubernetes.pod.name"], c.Labels["io.kubernetes.container.name"]
	return pod != "" && name != "" && keys["pod:"+c.Labels["io.kubernetes.pod.namespace"]+"/"+pod+"/"+name]
}

// k8sUnitMarkers identify a listener owned by a Kubernetes pod: its systemd
// scope is a CRI container's (cri-containerd-<id>.scope) or sits under the
// kubepods slice. No collector enumerates CRI containers yet, so these are
// the census's only evidence of them.
var k8sUnitMarkers = []string{"cri-containerd-", "kubepods"}

// k8sPorts counts the listening ports attributed to Kubernetes pods.
func k8sPorts(inv *protocol.InventoryInfo) int {
	n := 0
	for _, p := range inv.Ports {
		for _, m := range k8sUnitMarkers {
			if strings.Contains(p.Unit, m) {
				n++
				break
			}
		}
	}
	return n
}

func k8sBlindSpot(n int) string {
	return fmt.Sprintf("kubernetes/CRI: containers present (seen via %d listening ports), not enumerated by this census — use kubectl or crictl", n)
}

// k8sCensused reports whether the census read Kubernetes containers itself
// (the containers/k8s collector): then the port heuristic is moot.
func k8sCensused(inv *protocol.InventoryInfo) bool {
	for _, s := range inv.Sources {
		if s.Area == "containers/k8s" && s.Status != "absent" {
			return true // ok, or already its own blind spot
		}
	}
	return false
}

// ownBlindSpots is the blind-spot list of one machine's census WITHOUT its
// guests' — the wording the daemon's census carries (protocol.BuildVisibility), run on a copy
// whose censused guests are emptied so they contribute nothing.
func ownBlindSpots(inv *protocol.InventoryInfo) []string {
	shallow := *inv
	shallow.VMs = make([]protocol.VMInfo, len(inv.VMs))
	for i, vm := range inv.VMs {
		if vm.Nested != nil {
			vm.Nested = &protocol.InventoryInfo{}
		}
		shallow.VMs[i] = vm
	}
	protocol.BuildVisibility(&shallow)
	return shallow.Visibility.BlindSpots
}

// condenseBlindSpot keeps the "what" of a blind spot — the part before the
// " — why" — capped, for a table cell.
func condenseBlindSpot(s string) string {
	head, _, _ := strings.Cut(s, " — ")
	const max = 72
	if r := []rune(head); len(r) > max {
		head = string(r[:max-1]) + "…"
	}
	return head
}

// BuildSummary flattens a (possibly nested) census.
func BuildSummary(inv *protocol.InventoryInfo) Summary {
	sum := Summary{BlindSpots: []string{}, Totals: invSummaryTotals{ByScope: map[string]int{}}}
	root := inv.Hostname
	if root == "" {
		root = "(host)"
	}
	summarizeMachine(inv, root, "host", nil, nil, &sum)

	for _, m := range sum.Machines {
		sum.Totals.Containers += m.Containers
		sum.Totals.Infra += m.Infra
		for k, v := range m.ByScope {
			sum.Totals.ByScope[k] += v
		}
		sum.Totals.VMsRunning += m.VMsRunning
		sum.Totals.VMsTotal += m.VMsTotal
		sum.Totals.TCPPorts += m.TCPPorts
		sum.Totals.Units += m.Units
		sum.Totals.UnitsFailed += m.UnitsFailed
	}
	sum.Totals.Machines = len(sum.Machines)
	sum.Totals.BlindSpots = len(sum.BlindSpots)
	sum.Complete = len(sum.BlindSpots) == 0
	return sum
}

// summarizeMachine appends the row for the machine whose census is inv (nil
// for a guest that was listed but not censused, with reasons saying why), then
// a row per running guest.
func summarizeMachine(inv *protocol.InventoryInfo, path, kind string, vm *protocol.VMInfo, reasons []string, sum *Summary) {
	row := invSummaryMachine{Machine: path, Kind: kind}
	if vm != nil {
		row.State, row.Via = vm.State, vm.NestedVia
	} else if inv != nil {
		row.Via = inv.Via // the host row: daemon | staged-binary
	}
	addSpot := func(full, condensed string) {
		sum.BlindSpots = append(sum.BlindSpots, path+": "+full)
		row.BlindSpots = append(row.BlindSpots, condensed)
	}
	idx := len(sum.Machines)
	sum.Machines = append(sum.Machines, row)

	// A guest whose contents were not read: its host's census carries the
	// reason ("vm X: contents not censused — why"); it is reported here, on
	// the row it is about.
	if inv == nil {
		if len(reasons) == 0 {
			reasons = []string{"contents not censused"}
		}
		seen := map[string]bool{}
		for _, r := range reasons {
			c := condenseBlindSpot(r)
			sum.BlindSpots = append(sum.BlindSpots, path+": "+r)
			if !seen[c] {
				seen[c] = true
				row.BlindSpots = append(row.BlindSpots, c)
			}
		}
		sum.Machines[idx] = row
		return
	}

	// A guest known only by its agent's own queries (agent-info) was not
	// looked into: its machine facts are there, its contents are not.
	row.Censused = vm == nil || vm.NestedTier != protocol.TierAgentInfo
	// What its host's census says about THIS guest's census (it could not
	// answer everything asked; only machine facts were read) is reported on
	// the guest's own row.
	seenReason := map[string]bool{}
	for _, r := range reasons {
		if !seenReason[r] {
			seenReason[r] = true
			addSpot(r, condenseBlindSpot(r))
		}
	}
	row.ByScope = map[string]int{}
	k8sSeen := k8sContainerKeys(inv.Containers)
	for _, c := range inv.Containers {
		if c.Scope != "k8s" && seenAsK8s(c, k8sSeen) {
			continue // cri-dockerd: the same container, listed by docker AND by the CRI — counted once, as k8s
		}
		row.ContainersTotal++
		if c.State != "running" {
			continue
		}
		if isInfraContainer(c.Name, c.Image) {
			row.Infra++ // a pod's sandbox holder, not a workload: counted apart
			continue
		}
		row.Containers++
		key := c.Runtime + "/" + c.Scope
		if c.Owner != "" {
			key += ":" + c.Owner
		}
		row.ByScope[key]++
	}
	if len(row.ByScope) == 0 {
		row.ByScope = nil
	}
	tcp := map[int]bool{}
	for _, p := range inv.Ports {
		if strings.HasPrefix(p.Proto, "tcp") {
			tcp[p.Port] = true
		}
	}
	row.TCPPorts = len(tcp)
	row.VMsTotal = len(inv.VMs)
	row.Units, row.UnitsFailed = protocol.UnitCounts(inv)

	// Own blind spots, minus the per-guest "not censused" ones, which move
	// to the guest's row.
	uncensused := map[string][]string{}
	for _, b := range ownBlindSpots(inv) {
		moved := false
		for _, g := range inv.VMs {
			prefix := "vm " + g.Name + ": "
			if (g.State == "running" || g.Nested != nil) && strings.HasPrefix(b, prefix) {
				uncensused[g.Name] = append(uncensused[g.Name], strings.TrimPrefix(b, prefix))
				moved = true
				break
			}
		}
		if !moved {
			addSpot(b, condenseBlindSpot(b))
		}
	}
	if n := k8sPorts(inv); n > 0 && !k8sCensused(inv) {
		addSpot(k8sBlindSpot(n), fmt.Sprintf("kubernetes/CRI: not enumerated (%d ports)", n))
	}
	sum.Machines[idx] = row

	guests := append([]protocol.VMInfo{}, inv.VMs...)
	sort.SliceStable(guests, func(i, j int) bool { return guests[i].Name < guests[j].Name })
	for i := range guests {
		g := &guests[i]
		if g.State == "running" {
			sum.Machines[idx].VMsRunning++
		}
		if g.State != "running" && g.Nested == nil {
			continue // a stopped guest is counted on its host, not given a row
		}
		summarizeMachine(g.Nested, path+"/"+g.Name, "vm", g, uncensused[g.Name], sum)
	}
}
