package censustest

import (
	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// FlatFixture is a census with every kind of line: a host with a pod infra
// container, its session user's own rootless container (owner stamped), a
// k8s Service, a denied area (blind), a nested guest over the agent with a
// Kubernetes pod, a running guest nothing could read, and a stopped one.
func FlatFixture() *protocol.InventoryInfo {
	return &protocol.InventoryInfo{
		Hostname: "node03",
		TakenAt:  "2026-12-01T10:00:00Z",
		Access:   &protocol.AccessInfo{Root: false, Sudo: "ok"},
		Via:      "staged-binary",
		Sources: []protocol.SourceInfo{
			{Area: "containers/podman-system", Source: "sudo-cli", Status: "ok"},
			{Area: "containers/docker-system", Status: "denied", Note: "docker.sock: permission denied"},
			{Area: "units", Status: "ok"},
			{Area: "containers/k8s", Status: "ok", Source: "kubectl"},
		},
		VMs: []protocol.VMInfo{
			{Name: "db01", State: "running", VCPU: 4, MemMiB: 8192, IPs: []string{"192.0.2.50", "192.0.2.5"},
				Agent: &protocol.GuestAgent{Present: true, Exec: true}, NestedVia: "guest-agent",
				Nested: &protocol.InventoryInfo{
					Hostname: "db01-os",
					Access:   &protocol.AccessInfo{Root: true, Sudo: "ok"},
					Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "ok"}},
					Containers: []protocol.ContainerInfo{
						{Runtime: "containerd", Scope: "k8s", ID: "abc", Name: "qdrant", Image: "qdrant/qdrant:v1.12", State: "running", Status: "Up 3 hours", Namespace: "vec", Pod: "qdrant-0"},
					},
					K8sServices: []protocol.K8sService{
						{Namespace: "vec", Name: "qdrant", Type: "NodePort", ClusterIP: "203.0.113.9",
							Ports: []protocol.K8sServicePort{{Protocol: "TCP", Port: 6333, NodePort: 30633}, {Protocol: "TCP", Port: 6334}}},
					},
					Ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 6443, PID: 812, Comm: "k3s-server", Unit: "k3s.service"}},
					Units: []protocol.UnitInfo{{Unit: "k3s.service", Scope: "system", State: "running", Desc: "Lightweight Kubernetes"}},
				}},
			{Name: "lab-dark", State: "running", Agent: &protocol.GuestAgent{Present: false, Detail: "agent not connected"}},
			{Name: "lab-old", State: "shut off", VCPU: 2, MemMiB: 2048},
		},
		Containers: []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "system", Name: "redis", Image: "docker.io/library/redis:7", State: "running", Status: "Up 2 days", Ports: []string{"0.0.0.0:6379->6379/tcp"}},
			{Runtime: "podman", Scope: "system", Name: "0123456789ab-infra", Image: "localhost/podman-pause:5.0", State: "running", Status: "Up 2 days"},
			{Runtime: "podman", Scope: "user", Name: "notes", Image: "docker.io/library/nginx:1.27", State: "exited", Status: "Exited (0) 5 minutes ago"},
			{Runtime: "podman", Scope: "user", Owner: "alice", Name: "web app", Image: "ghcr.io/x/web:1", State: "running", Status: "Up 1 hour"},
		},
		Ports: []protocol.PortInfo{
			{Proto: "tcp", Addr: "0.0.0.0", Port: 6379, PID: 4242, Comm: "conmon", Unit: "redis.service"},
			{Proto: "tcp6", Addr: "::", Port: 22, PID: 1, Comm: "sshd", Unit: "ssh.service"},
			{Proto: "tcp", Addr: "127.0.0.1", Port: 5900, PID: 99, Comm: "qemu-system-x86", Unit: `machine-qemu\x2d1\x2dlab.scope`, VM: "db01"},
		},
		Units: []protocol.UnitInfo{
			{Unit: "redis.service", Scope: "system", State: "running", Desc: "Redis = cache"},
			{Unit: "sync.service", Scope: "user", Owner: "alice", State: "failed", Desc: "Nightly sync"},
		},
	}
}

// FacetFixture is the flat fixture with every optional part of a census on
// it: machine facts, a filter, the fan-out, facets, cur_mib, a deploy, and a
// guest whose older binary could not answer the facets.
func FacetFixture() *protocol.InventoryInfo {
	inv := FlatFixture()
	inv.OS = &protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Pretty: "Ubuntu 24.04.1 LTS", Kernel: "6.8.0-88-generic", Arch: "x86_64", Init: "systemd", Pkg: "dpkg"}
	inv.VMMatch, inv.VMsFiltered = []string{"lab-*"}, 7
	throttled := 12.5
	inv.GuestParallel, inv.ParallelMin, inv.ThrottledS = 32, 8, &throttled
	inv.Kernel = &protocol.KernelBrief{Errors: 3812, Injected: 1, RingWrapped: true, Groups: []protocol.KernelBriefGroup{
		{Msg: "nvme nvme<n>: I/O <n> QID <n> timeout, aborting", Count: 3800, Prio: "err"},
		{Msg: "NVRM: Xid (PCI:<pci>): <n>, GPU has fallen off the bus", Count: 1, Prio: "crit", UserspaceInjected: true},
	}}
	inv.Packages = []protocol.PackageInfo{
		{Name: "openssl", Version: "3.0.13-0ubuntu3", Manager: "dpkg", Status: "installed"},
		{Name: "ghost", Manager: "dpkg", Status: "absent"},
	}
	for i := range inv.Ports {
		inv.Ports[i].User = "root"
	}
	inv.Ports[0].UID, inv.Ports[0].User = 997, "redis"
	inv.Units[0].Enabled = "enabled"
	inv.Units = append(inv.Units,
		protocol.UnitInfo{Unit: "metrics-agent.service", Scope: "system", State: "inactive", Sub: "dead", Enabled: "disabled", Named: true, Desc: "Metrics agent"},
		protocol.UnitInfo{Unit: "ghost.service", Scope: "system", State: "absent", Named: true})
	inv.VMs[0].CurMiB = 4096 // the balloon holds half of 8192
	inv.VMs[0].Deployed = true
	inv.VMs[0].NestedTier = protocol.TierGuestBinary
	inv.VMs[2].CurMiB = 2048 // equal to mem_mib: not printed
	n := inv.VMs[0].Nested
	n.OS = &protocol.OSInfo{ID: "alpine", VersionID: "3.20.3", Kernel: "6.6.58-0-virt", Init: "openrc", Pkg: "apk"}
	n.Ports[0].User = "k3s"
	n.Units[0].Enabled = "enabled"
	return inv
}

// HealthFixture is a hypervisor with one card on the host, one MIG card,
// one passed to a running guest (which has no driver for it), one reserved
// for shut-off domains, and a non-NVIDIA console card.
func HealthFixture() *protocol.InventoryInfo {
	idle := protocol.GPUInfo{Index: 0, Name: "Example GPU 96G", UtilGPU: protocol.Ptr(0), UtilMem: protocol.Ptr(0), MemUsedMiB: protocol.Ptr(1), MemTotalMiB: protocol.Ptr(97887),
		TempC: 35, TempSlowdownC: 95, PowerW: 32.4, PowerLimitW: 600, PowerDefaultLimitW: 600, PerfState: "P8",
		PCIeGen: 1, PCIeMaxGen: 5, PCIeWidth: 16, PCIeMaxWidth: 16, ThrottleMask: 0x400, ThrottleMaskRead: true}
	capped := idle
	capped.PowerLimitW, capped.MIGEnabled = 300, true
	guest := &protocol.InventoryInfo{
		Hostname: "app01", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
		Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "gpus", Source: "shell", Status: "ok"}},
		Health: &protocol.MachineHealth{UptimeS: 300, Load: []float64{0, 0.01, 0}, CPUs: 4, MemAvailKB: 143360, MemTotalKB: 344064,
			StealPct: F64(12.5), Flags: []string{"steal-high"}},
		GPUs: []protocol.GPUCard{{PCI: "0000:07:00.0", Vendor: "10de", Device: "2bb5", Driver: "none", Telemetry: "unavailable", Flags: []string{}}},
	}
	return &protocol.InventoryInfo{
		Hostname: "node03", TakenAt: "2026-12-01T18:00:00Z", Via: "staged-binary",
		Access:  &protocol.AccessInfo{Sudo: "ok"},
		Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "gpus", Source: "sysfs", Status: "ok"}},
		Health: &protocol.MachineHealth{UptimeS: 64140, Load: []float64{0.49, 0.98, 1.17}, CPUs: 32, PSI: &protocol.PressureTriple{},
			MemAvailKB: 37748736, MemTotalKB: 97517568, SwapTotalKB: 8388608, StealPct: F64(0), Flags: []string{}},
		HealthThresholds: Thresholds(),
		GPUs: []protocol.GPUCard{
			{PCI: "0000:01:00.0", Vendor: "10de", Device: "2bb5", Name: idle.Name, Driver: "nvidia", Placement: "host", Source: "nvml",
				Info: &idle, Reasons: []string{"0x400"}, Procs: []string{"appd"}, Flags: []string{}},
			{PCI: "0000:41:00.0", Vendor: "10de", Device: "2bb5", Name: idle.Name, Driver: "nvidia", Placement: "host+mig", Source: "nvml",
				Info: &capped, Flags: []string{"gpu-capped"},
				MIG: []protocol.GPUInstance{{Index: 0, Profile: "1g.24gb", MemUsedMiB: protocol.Ptr(0), MemTotalMiB: protocol.Ptr(24576)}, {Index: 1, Profile: "1g.24gb", MemUsedMiB: protocol.Ptr(2048), MemTotalMiB: protocol.Ptr(24576)}}},
			{PCI: "0000:81:00.0", Vendor: "10de", Device: "2bb5", Name: idle.Name, Driver: "vfio-pci", Placement: "vm:app01", Telemetry: "in-guest", Flags: []string{}},
			{PCI: "0000:c1:00.0", Vendor: "10de", Device: "1eb8", Driver: "vfio-pci", Placement: "unbound", Telemetry: "unavailable",
				ReservedFor: []string{"cvm-a", "cvm-b"}, Flags: []string{}},
			{PCI: "0000:c4:00.0", Vendor: "1a03", Device: "2000", Driver: "ast", Placement: "host", Telemetry: "unsupported", Flags: []string{}},
		},
		VMs: []protocol.VMInfo{{Name: "app01", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true},
			NestedVia: "guest-agent", NestedTier: protocol.TierShellProbe, Nested: guest}},
	}
}

// F64 is a pointer to v, for the readings a census carries as pointers.
func F64(v float64) *float64 { return &v }

// Thresholds are the health thresholds a census carries
// (health_thresholds): the daemon's own.
func Thresholds() *protocol.HealthThresholds { return daemon.Thresholds() }
