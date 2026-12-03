package censustest

import (
	"fmt"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The synthetic fleets: hypervisors and numbered guests built here, in
// code. Nothing is copied from a real host.

// SynthGuest is one guest of the synthetic fleet: a base image (sshd, a
// resolver, one exporter), then whatever its number selects. i is the guest's
// number across the whole fleet, starting at 1.
func SynthGuest(name string, i int) protocol.VMInfo {
	g := &protocol.InventoryInfo{
		Hostname: name,
		Access:   &protocol.AccessInfo{Root: true, Sudo: "ok"},
		OS:       &protocol.OSInfo{ID: "debian", VersionID: "13", Kernel: "6.12.9-amd64", Init: "systemd", Pkg: "dpkg"},
		Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
		Kernel:   &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}},
		Ports: []protocol.PortInfo{
			{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"},
			{Proto: "tcp6", Addr: "::", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"},
			{Proto: "tcp", Addr: "127.0.0.53", Port: 53, Comm: "systemd-resolve", Unit: "systemd-resolved.service", User: "systemd-resolve"},
			{Proto: "tcp", Addr: "0.0.0.0", Port: 9200, Comm: "statsd", Unit: "statsd.service", User: "stats"},
		},
		Units: []protocol.UnitInfo{
			{Unit: "statsd.service", Scope: "system", State: "running", Enabled: "enabled", Desc: "Stats relay"},
			{Unit: "logship.service", Scope: "system", State: "active", Sub: "running", Enabled: "enabled", Named: true, Desc: "Log shipper"},
		},
		Packages: []protocol.PackageInfo{{Name: "zlib1g", Version: "1:1.3.dfsg+really1.3.1-1", Manager: "dpkg", Status: "installed"}},
	}
	vm := protocol.VMInfo{Name: name, State: "running", VCPU: 2, MemMiB: 2048, IPs: []string{fmt.Sprintf("%s.%d", []string{"198.51.100", "203.0.113", "192.0.2"}[i/200%3], 10+i%200)},
		Agent: &protocol.GuestAgent{Present: true, Exec: true}, NestedVia: "guest-agent", NestedTier: protocol.TierShellProbe, Nested: g}
	ctr := func(runtime, scope, owner, cname, image string, ports ...string) {
		g.Containers = append(g.Containers, protocol.ContainerInfo{Runtime: runtime, Scope: scope, Owner: owner, ID: fmt.Sprintf("%06x%06x", i, len(g.Containers)),
			Name: cname, Image: image, State: "running", Ports: ports})
	}
	listen := func(port int, comm, unit, user string) {
		g.Ports = append(g.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: port, Comm: comm, Unit: unit, User: user})
	}
	if i%3 == 0 { // a rootful container, published on a port of its own per guest
		ctr("podman", "system", "", "front", "registry.test/front:2.1", fmt.Sprintf("0.0.0.0:%d->8080/tcp", 8000+i))
		listen(8000+i, "conmon", "front.service", "root")
	}
	if i%4 == 0 { // a rootless one, published; its listener sits in a transient scope
		ctr("podman", "user", "appsvc", "queue", "registry.test/queue:7", "0.0.0.0:5672->5672/tcp")
		listen(5672, "rootlessport", fmt.Sprintf("podman-%d.scope", 1000+i), "appsvc")
	}
	if i%12 == 0 { // a dense guest: two more, unpublished
		ctr("docker", "system", "", "cache", "registry.test/cache:5")
		ctr("docker", "system", "", "worker", "registry.test/worker:1.0.3")
	}
	switch {
	case i%11 == 5: // a listener no container explains, not run by root
		listen(7070, "beacon", "telemetry.service", "nobody")
	case i%13 == 6: // an older build of the package
		g.Packages[0].Version = "1:1.3.dfsg-3.1"
	case i%17 == 7: // a failed unit, and the kernel said why
		g.Units = append(g.Units, protocol.UnitInfo{Unit: "scratch.mount", Scope: "system", State: "failed", Enabled: "generated", Desc: "/scratch"})
		g.Kernel = &protocol.KernelBrief{Errors: 2 + i%5, Groups: []protocol.KernelBriefGroup{{Msg: "XFS (vdc): metadata I/O error in \"xfs_buf_ioend\" at daddr <n>", Count: 2 + i%5, Prio: "err"}}}
	case i%19 == 8: // sshd is not running here
		g.Ports = g.Ports[2:]
	case i%23 == 9: // a guest whose agent does not answer: NOT READ
		vm.Agent = &protocol.GuestAgent{Detail: "agent not answering"}
		vm.Nested, vm.NestedVia, vm.NestedTier = nil, "", ""
	case i%29 == 10: // the shipper was stopped and disabled
		g.Units[1].State, g.Units[1].Sub, g.Units[1].Enabled = "inactive", "dead", "disabled"
	}
	return vm
}

// SynthHosts are the two hypervisors of the synthetic fleet, hv1 and hv2,
// with n guests each (vm-001 … vm-<2n>, numbered across the fleet) and a
// shut-off domain on each; their visibility is built.
func SynthHosts(n int) []*protocol.InventoryInfo {
	var hosts []*protocol.InventoryInfo
	for h, host := range []string{"hv1", "hv2"} {
		inv := &protocol.InventoryInfo{
			Hostname: host, Via: "staged-binary",
			Access:  &protocol.AccessInfo{Sudo: "ok"},
			OS:      &protocol.OSInfo{ID: "debian", VersionID: "13", Kernel: "6.12.9-amd64", Init: "systemd", Pkg: "dpkg"},
			Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
			Kernel:  &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}},
			Ports:   []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"}},
		}
		for i := 1; i <= n; i++ {
			num := h*n + i
			inv.VMs = append(inv.VMs, SynthGuest(fmt.Sprintf("vm-%03d", num), num))
		}
		inv.VMs = append(inv.VMs, protocol.VMInfo{Name: "spare-" + host, State: "shut off", VCPU: 2, MemMiB: 2048})
		protocol.BuildVisibility(inv)
		hosts = append(hosts, inv)
	}
	return hosts
}

// SynthReach is the reach of a census of the synthetic fleet: its guests
// over the agent, with the kernel brief and two named facets.
const SynthReach = "nest+agent+kernel+pkg=zlib1g+unit=logship.service"

// Shift is what an operator's shift does to SynthHosts(30), in place: a
// unit stopped and disabled on every fifth guest, a container removed, a
// listener that appeared — and, on its own, a guest that shut off, an
// agent that stopped answering, a guest that came back, balloons that moved
// and a kernel counter that grew.
func Shift(hosts []*protocol.InventoryInfo) {
	guest := func(n int) *protocol.VMInfo {
		hv := hosts[(n-1)/30]
		return &hv.VMs[(n-1)%30]
	}
	for n := 5; n <= 60; n += 5 { // the change that was rolled out
		if g := guest(n).Nested; g != nil {
			g.Units[1].State, g.Units[1].Sub, g.Units[1].Enabled = "inactive", "dead", "disabled"
		}
	}
	// vm-020 was shut off: it had the change coming, and nobody can say it landed.
	off := guest(20)
	off.State, off.Nested, off.NestedVia, off.NestedTier, off.Agent = "shut off", nil, "", "", nil
	// vm-033's agent stopped answering.
	dark := guest(33)
	dark.Agent, dark.Nested, dark.NestedVia, dark.NestedTier = &protocol.GuestAgent{Detail: "agent not answering"}, nil, "", ""
	// vm-009 answers again.
	*guest(9) = SynthGuest("vm-009", 109) // a guest with no special case: readable, plain
	guest(9).Name = "vm-009"
	// vm-003 lost its container and the listener it published.
	g := guest(3).Nested
	g.Containers, g.Ports = nil, g.Ports[:len(g.Ports)-1]
	// vm-040 and vm-044 gained a listener.
	for _, n := range []int{40, 44} {
		guest(n).Nested.Ports = append(guest(n).Nested.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 2222, Comm: "dropbear", Unit: "dropbear.service", User: "root"})
	}
	// What moves by itself: balloons, a kernel counter.
	for n, cur := range map[int]uint64{1: 1025, 2: 1026, 4: 1028, 6: 1030} {
		guest(n).CurMiB = cur
	}
	k := guest(7).Nested.Kernel
	k.Errors, k.Groups[0].Count = k.Errors+3, k.Groups[0].Count+3
	for _, hv := range hosts {
		protocol.BuildVisibility(hv)
	}
}

// NKGuest is one same-image guest of the fleet fixture.
func NKGuest(name string, i int) protocol.VMInfo {
	ip := fmt.Sprintf("198.51.100.%d", 10+i)
	nested := &protocol.InventoryInfo{
		Hostname: name,
		Access:   &protocol.AccessInfo{Root: true, Sudo: "ok"},
		OS:       &protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Kernel: "6.8.0-88-generic", Init: "systemd", Pkg: "dpkg"},
		Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
		Kernel:   &protocol.KernelBrief{Groups: []protocol.KernelBriefGroup{}},
		Ports: []protocol.PortInfo{
			{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"},
			{Proto: "tcp6", Addr: "::", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"},
			{Proto: "tcp", Addr: "127.0.0.53", Port: 53, Comm: "systemd-resolve", Unit: "systemd-resolved.service", User: "systemd-resolve"},
			{Proto: "tcp", Addr: ip, Port: 9100, Comm: "node_exporter", Unit: "node-exporter.service", User: "prometheus"},
		},
		Units: []protocol.UnitInfo{
			{Unit: "node-exporter.service", Scope: "system", State: "running", Enabled: "enabled", Desc: "Node exporter"},
			{Unit: "metrics-agent.service", Scope: "system", State: "active", Sub: "running", Enabled: "enabled", Named: true, Desc: "Metrics agent"},
		},
		Packages: []protocol.PackageInfo{{Name: "openssl", Version: "3.0.13-0ubuntu3.11", Manager: "dpkg", Status: "installed"}},
		Containers: []protocol.ContainerInfo{
			{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("%012x", i), Name: "web1", Image: "docker.io/library/nginx:alpine", State: "running",
				Status: fmt.Sprintf("Up %d hours", i), Ports: []string{fmt.Sprintf("%s:%d->80/tcp", ip, 8000+i)}},
		},
	}
	return protocol.VMInfo{Name: name, State: "running", VCPU: 2, MemMiB: 4096, IPs: []string{ip},
		Agent: &protocol.GuestAgent{Present: true, Exec: true}, NestedVia: "guest-agent", NestedTier: protocol.TierShellProbe, Nested: nested}
}

// NKHosts are two hypervisors, n02 and n03, with n same-image guests each,
// plus the anomalies an operator is looking for: a planted listener, an old
// openssl, a failed unit, kernel errors, unreachable guests, a stopped
// domain. Their visibility is built.
func NKHosts(n int) []*protocol.InventoryInfo {
	var hosts []*protocol.InventoryInfo
	for h, host := range []string{"n02", "n03"} {
		inv := &protocol.InventoryInfo{
			Hostname: host, Via: "staged-binary",
			Access:  &protocol.AccessInfo{Sudo: "ok"},
			OS:      &protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Kernel: "6.8.0-88-generic", Init: "systemd", Pkg: "dpkg"},
			Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}},
			Ports:   []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root"}},
		}
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("qa-%s-%03d", host, i+1)
			vm := NKGuest(name, h*n+i)
			g := vm.Nested
			switch {
			case i%13 == 5: // a planted listener
				g.Ports = append(g.Ports, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 4444, Comm: "nc", Unit: "metrics-agent.service", User: "root"})
			case i%17 == 3: // an image that was never patched
				g.Packages[0].Version = "3.0.13-0ubuntu3.4"
			case i%29 == 7: // a failed unit, and the kernel said why
				g.Units = append(g.Units, protocol.UnitInfo{Unit: "data.mount", Scope: "system", State: "failed", Enabled: "generated", Desc: "/data"})
				g.Kernel = &protocol.KernelBrief{Errors: 3 + i, Groups: []protocol.KernelBriefGroup{{Msg: "EXT4-fs error (device vdb<n>): ext<n>_find_entry:<n>", Count: 3 + i, Prio: "err"}}}
			case i%41 == 9: // a guest whose agent does not answer
				vm.Agent = &protocol.GuestAgent{Detail: "agent not answering"}
				vm.Nested, vm.NestedVia, vm.NestedTier = nil, "", ""
			}
			// Every domain has its console on the hypervisor.
			inv.Ports = append(inv.Ports, protocol.PortInfo{Proto: "tcp", Addr: "127.0.0.1", Port: 5900 + i, Comm: "qemu-system-x86", VM: name})
			inv.VMs = append(inv.VMs, vm)
		}
		inv.VMs = append(inv.VMs, protocol.VMInfo{Name: "qa-" + host + "-template", State: "shut off", VCPU: 2, MemMiB: 4096})
		protocol.BuildVisibility(inv)
		hosts = append(hosts, inv)
	}
	return hosts
}
