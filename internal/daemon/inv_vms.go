package daemon

import (
	"os/exec"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// VM discovery is tiered like every other collector, and every tier is
// recorded in sources:
//
//	libvirt      native RPC over the read-write socket — UUIDs, vcpu/memory,
//	             and the guest-agent reachability that makes --via-agent possible
//	libvirt-ro   the 0666 read-only socket: enumeration only, no agent commands
//	cli          `virsh list --all`
//	sudo-cli     the same under sudo -n
//
// The native tiers exist because the CLI cannot give two things a fleet needs:
// domain UUIDs (names collide across hosts) and the agent channel.

func (r *censusRun) gatherVMs(inv *protocol.InventoryInfo, sudoOK bool) {
	if c, err := openLibvirt(); err == nil {
		defer c.close()
		if r.gatherVMsOn(c, inv) {
			return
		}
	}
	gatherVMsCLI(inv, sudoOK, r.o.VMMatch)
}

// gatherVMsOn lists the domains of an open libvirt connection into the
// census, with each running guest's addresses and agent reachability. It
// reports false, having recorded nothing, when libvirt would not list them.
func (r *censusRun) gatherVMsOn(c *virtConn, inv *protocol.InventoryInfo) bool {
	vms, err := c.domains()
	if err != nil {
		return false
	}
	// Scope first: a domain outside --vm-match is not listed, and therefore
	// never probed, nested or deployed to.
	vms, inv.VMsFiltered = filterVMs(vms, r.o.VMMatch)
	r.probeAgents(c, vms)
	inv.VMs = append(inv.VMs, vms...)
	note := ""
	if c.readOnly {
		note = "read-only socket " + c.sock + " — domains enumerated, guest agents unreachable (needs the libvirt group)"
	}
	addSource(inv, "vms", c.source(), "ok", note)
	return true
}

// probeAgents fills in each running guest's addresses and agent reachability.
// Guests are probed concurrently — bounded by the call's guest fan-out, at
// most 5 per libvirt connection; each probe is pure I/O wait, so the run
// collapses toward the slowest guest rather than their sum. Results go into
// the caller's slice by index, so census output never depends on goroutine
// scheduling.
func (r *censusRun) probeAgents(c *virtConn, vms []protocol.VMInfo) {
	var idx []int
	for i := range vms {
		if vms[i].State == "running" {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return
	}
	r.guestFan().run(c, idx, func(i int, c *virtConn) {
		dom, err := c.lookup(vms[i].Name)
		if err != nil {
			return
		}
		vms[i].IPs = c.leaseIPs(dom)
		if c.readOnly {
			return
		}
		ga := agentProbeQuick(c.l, dom, censusAgentTimeoutS)
		vms[i].Agent = ga
		if ga.Present && ga.Exec && len(vms[i].IPs) == 0 {
			vms[i].IPs = c.agentIPs(dom)
		}
	})
}

// gatherVMsCLI is the fallback for hosts whose libvirt socket this daemon
// cannot open at all — an older libvirt layout, or a virsh that reaches a
// remote URI we do not know about.
func gatherVMsCLI(inv *protocol.InventoryInfo, sudoOK bool, globs []string) {
	if _, err := exec.LookPath("virsh"); err != nil {
		addSource(inv, "vms", "", "absent", "no readable libvirt socket and virsh not installed")
		return
	}

	listArgs := []string{"-c", "qemu:///system", "list", "--all"}
	out, errb, err := invRun("virsh", listArgs...)
	source := "cli"
	if err != nil {
		if !looksDenied(errb, err) {
			addSource(inv, "vms", "cli", "error", firstLine(errb))
			return
		}
		if !sudoOK {
			addSource(inv, "vms", "cli", "denied", "needs libvirt group or sudo -n")
			return
		}
		out, errb, err = invRun("sudo", append([]string{"-n", "virsh"}, listArgs...)...)
		if err != nil {
			addSource(inv, "vms", "sudo-cli", "denied", firstLine(errb))
			return
		}
		source = "sudo-cli"
	}

	vms, filtered := filterVMs(parseVirshList(out), globs)
	inv.VMsFiltered = filtered

	// Best-effort IPs for running guests: DHCP lease first (no guest agent
	// needed), then the qemu guest agent. Failures are silent per-VM — an IP
	// is a bonus, not a claim.
	for i := range vms {
		if vms[i].State != "running" {
			continue
		}
		vms[i].IPs = virshIPs(vms[i].Name, source == "sudo-cli")
	}

	inv.VMs = append(inv.VMs, vms...)
	addSource(inv, "vms", source, "ok", "no libvirt socket readable — UUIDs and guest-agent reachability unavailable through virsh")
}

// parseVirshList parses `virsh list --all` table output:
//
//	 Id   Name       State
//	--------------------------
//	 1    web01      running
//	 -    db01       shut off
func parseVirshList(out string) []protocol.VMInfo {
	var vms []protocol.VMInfo
	past := false
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "---") {
			past = true
			continue
		}
		if !past {
			continue
		}
		f := strings.Fields(t)
		if len(f) < 3 {
			continue
		}
		vms = append(vms, protocol.VMInfo{
			Name:  f[1],
			State: strings.Join(f[2:], " "),
		})
	}
	return vms
}

// virshIPs collects a running guest's IPv4 addresses via domifaddr.
func virshIPs(name string, useSudo bool) []string {
	var ips []string
	seen := map[string]bool{}
	for _, src := range []string{"lease", "agent"} {
		args := []string{"-c", "qemu:///system", "-q", "domifaddr", name, "--source", src}
		var out string
		var err error
		if useSudo {
			out, _, err = invRun("sudo", append([]string{"-n", "virsh"}, args...)...)
		} else {
			out, _, err = invRun("virsh", args...)
		}
		if err != nil {
			continue
		}
		for _, ip := range parseDomifaddr(out) {
			if !seen[ip] {
				seen[ip] = true
				ips = append(ips, ip)
			}
		}
		if len(ips) > 0 {
			break // lease answered; don't also poke the agent
		}
	}
	return ips
}

// parseDomifaddr extracts IPv4 addresses from `virsh -q domifaddr` lines:
//
//	vnet1      52:54:00:aa:bb:cc    ipv4         192.0.2.10/24
func parseDomifaddr(out string) []string {
	var ips []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "ipv4" {
			continue
		}
		ip := f[3]
		if i := strings.IndexByte(ip, '/'); i > 0 {
			ip = ip[:i]
		}
		if ip != "" && !strings.HasPrefix(ip, "127.") {
			ips = append(ips, ip)
		}
	}
	return ips
}
