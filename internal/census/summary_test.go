package census

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestInventorySummary(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node02",
		Sources:  []protocol.SourceInfo{{Area: "containers/podman-system", Source: "sudo-cli", Status: "ok"}, {Area: "units", Status: "ok"}},
		Containers: []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "system", Name: "a", State: "running"},
			{Runtime: "podman", Scope: "user", Owner: "alice", Name: "b", State: "running"},
			{Runtime: "podman", Scope: "user", Owner: "alice", Name: "c", State: "exited"},
			{Runtime: "docker", Scope: "system", Name: "d", State: "running"},
		},
		Ports: []protocol.PortInfo{
			{Proto: "tcp", Port: 22}, {Proto: "tcp6", Port: 22}, {Proto: "tcp", Port: 443}, {Proto: "udp", Port: 53},
		},
		VMs: []protocol.VMInfo{
			{Name: "gw01", State: "running", NestedVia: "guest-agent", Nested: &protocol.InventoryInfo{
				Hostname: "gw01",
				Containers: []protocol.ContainerInfo{
					{Runtime: "docker", Scope: "system", Name: "caddy", State: "running"},
				},
				Ports: []protocol.PortInfo{{Proto: "tcp", Port: 80}},
			}},
			{Name: "k8s01", State: "running", NestedVia: "session", Nested: &protocol.InventoryInfo{
				Hostname: "k8s01",
				Ports: []protocol.PortInfo{
					{Proto: "tcp", Port: 10250, Unit: "kubelet.service"},
					{Proto: "tcp", Port: 8080, Unit: "cri-containerd-0123abcd.scope"},
					{Proto: "tcp", Port: 9090, Unit: "kubepods-burstable-pod1.slice"},
				},
			}},
			{Name: "lonely", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
			{Name: "old", State: "shut off"},
		},
	}
	sum := BuildSummary(inv)

	var paths []string
	for _, m := range sum.Machines {
		paths = append(paths, m.Machine)
	}
	if strings.Join(paths, ",") != "node02,node02/gw01,node02/k8s01,node02/lonely" {
		t.Fatalf("machines = %v", paths)
	}
	host := sum.Machines[0]
	if host.Containers != 3 || host.ContainersTotal != 4 || host.ByScope["podman/user:alice"] != 1 ||
		host.ByScope["podman/system"] != 1 || host.ByScope["docker/system"] != 1 {
		t.Errorf("host containers = %+v", host)
	}
	if host.TCPPorts != 2 || host.VMsRunning != 3 || host.VMsTotal != 4 {
		t.Errorf("host ports/vms = %+v", host)
	}
	if len(host.BlindSpots) != 0 {
		t.Errorf("the guest's not-censused spot belongs on its own row, host has %v", host.BlindSpots)
	}
	if lonely := sum.Machines[3]; lonely.Censused || len(lonely.BlindSpots) != 1 || !strings.Contains(sum.BlindSpots[len(sum.BlindSpots)-1], "--via-agent") {
		t.Errorf("uncensused guest row = %+v / %v", lonely, sum.BlindSpots)
	}
	k8s := sum.Machines[2]
	if len(k8s.BlindSpots) != 1 || !strings.Contains(k8s.BlindSpots[0], "kubernetes/CRI") {
		t.Errorf("k8s guest must carry the CRI blind spot: %+v", k8s)
	}
	found := false
	for _, b := range sum.BlindSpots {
		if strings.HasPrefix(b, "node02/k8s01: kubernetes/CRI: containers present (seen via 2 listening ports)") {
			found = true
		}
	}
	if !found {
		t.Errorf("summary blind spots lack the CRI line: %v", sum.BlindSpots)
	}
	if sum.Complete {
		t.Error("a census with blind spots (CRI, uncensused guest) must not be complete")
	}
	if sum.Totals.Containers != 4 || sum.Totals.ByScope["docker/system"] != 2 || sum.Totals.Machines != 4 || sum.Totals.TCPPorts != 6 {
		t.Errorf("totals = %+v", sum.Totals)
	}

	// The summary is computed from the census as given; it must not touch it.
	if inv.Visibility != nil {
		t.Error("buildInvSummary mutated the census")
	}

	// A clean census is complete.
	clean := BuildSummary(&protocol.InventoryInfo{Hostname: "h", Sources: []protocol.SourceInfo{{Area: "vms", Status: "ok"}, {Area: "units", Status: "ok"}}})
	if !clean.Complete || len(clean.BlindSpots) != 0 {
		t.Errorf("clean census = %+v", clean)
	}
	b, _ := marshalNoEscape(clean)
	if !strings.Contains(string(b), `"blind_spots":[]`) {
		t.Errorf("blind_spots must be [] not null: %s", b)
	}
}

func TestIsInfraContainer(t *testing.T) {
	cases := []struct {
		name, image string
		want        bool
	}{
		{"51e3e50c52ae-infra", "localhost/podman-pause:4.9.3-0", true},
		{"51e3e50c52ae-infra", "", true},
		{"k8s_POD_x", "registry.k8s.io/pause:3.10", true},
		{"mlflow-db", "docker.io/library/postgres:16-alpine", false},
		{"my-infra", "docker.io/library/nginx:alpine", false}, // a workload that merely ends in -infra
	}
	for _, c := range cases {
		if got := isInfraContainer(c.name, c.image); got != c.want {
			t.Errorf("isInfraContainer(%q, %q) = %v, want %v", c.name, c.image, got, c.want)
		}
	}
}

// Under cri-dockerd every pod container is listed twice —
// docker/system (the Docker API) and docker/k8s (crictl or kubectl) — and
// --summary counted both. It is one container, counted as k8s.
func TestInventorySummaryCountsCriDockerdOnce(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node1",
		Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}},
		Containers: []protocol.ContainerInfo{
			{Runtime: "docker", Scope: "system", ID: "6f1c2d3e4f5a", Name: "k8s_redis_cache-5d9_bench_uid_0", State: "running"},
			{Runtime: "docker", Scope: "system", ID: "aaaaaaaaaaaa", Name: "k8s_web_web-1_default_uid_0", State: "running",
				Labels: map[string]string{"io.kubernetes.pod.name": "web-1", "io.kubernetes.pod.namespace": "default", "io.kubernetes.container.name": "web"}},
			{Runtime: "docker", Scope: "system", ID: "bbbbbbbbbbbb", Name: "registry", State: "running"},
			{Runtime: "docker", Scope: "k8s", ID: "6f1c2d3e4f5a", Name: "redis", Pod: "cache-5d9", Namespace: "bench", State: "running"},
			{Runtime: "docker", Scope: "k8s", ID: "", Name: "web", Pod: "web-1", Namespace: "default", State: "running"},
		},
	}
	m := BuildSummary(inv).Machines[0]
	if m.Containers != 3 || m.ContainersTotal != 3 || m.ByScope["docker/k8s"] != 2 || m.ByScope["docker/system"] != 1 {
		t.Errorf("cri-dockerd containers double counted: %+v", m)
	}
}
