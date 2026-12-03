//go:build !darwin

package daemon

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/procfs"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Port discovery reads /proc/net directly (inv_ports_procnet.go), with no
// command run for the list itself. Process attribution is best-effort and
// says how far it reached:
//
//   - the socket-inode → PID map from /proc/<pid>/fd covers the daemon's own
//     processes (fd directories are owner-only);
//   - `sudo -n ss -p` (when passwordless sudo exists) covers everyone else;
//   - when a PID is known, comm (/proc/<pid>/comm) and the systemd unit
//     (/proc/<pid>/cgroup) are world-readable.

func gatherPorts(inv *protocol.InventoryInfo, sudoOK bool) {
	listeners, read := procNetListeners("/proc/net")
	if !read {
		addSource(inv, "ports", "procfs", "error", "none of /proc/net/{tcp,tcp6,udp,udp6} could be opened")
		return
	}

	// Own-process attribution: socket inode → pid. It may be 0 for a
	// listener of another account; ss fills those in below when it can.
	inodePIDs := ownSocketInodes()
	ports := make([]protocol.PortInfo, 0, len(listeners))
	for _, l := range listeners {
		ports = append(ports, protocol.PortInfo{Proto: l.proto, Addr: l.addr, Port: l.port, UID: l.uid, PID: inodePIDs[l.inode]})
	}

	source := "procfs"
	attribution := "own processes only"

	// Full attribution via ss -p under sudo, when available.
	if sudoOK {
		ssPids := map[string]int{}
		okAny := false
		for _, flag := range []string{"-Htlnp", "-Hulnp"} {
			out, _, err := invRun("sudo", "-n", "ss", flag)
			if err != nil {
				continue
			}
			okAny = true
			for k, v := range parseSSListeners(out) {
				ssPids[k] = v
			}
		}
		if okAny {
			source = "procfs+ss"
			attribution = ""
			for i := range ports {
				if ports[i].PID != 0 {
					continue
				}
				proto := strings.TrimSuffix(ports[i].Proto, "6")
				if pid, ok := ssPids[ssKey(proto, ports[i].Addr, ports[i].Port)]; ok {
					ports[i].PID = pid
				} else if pid, ok := ssPids[ssKey(proto, "", ports[i].Port)]; ok {
					ports[i].PID = pid
				}
			}
		}
	}

	// PID → comm + systemd unit (world-readable once the PID is known).
	for i := range ports {
		if ports[i].PID == 0 {
			continue
		}
		ports[i].Comm = readComm(ports[i].PID)
		cg := readCgroup(ports[i].PID)
		ports[i].Unit = unitFromCgroup(cg)
		ports[i].VM = vmFromUnit(ports[i].Unit)
		ports[i].Origin = originFromCgroup(cg)
	}

	sortPorts(ports)

	// ss ran, but that does not mean it could read every process: root in a
	// container without CAP_SYS_PTRACE sees other users' sockets and not who
	// holds them. A listener left without a process is said so, so that
	// "attributed everything" and "attributed what could be read" differ.
	if attribution == "" {
		attribution = unattributedNote(ports)
	}

	stampPortUsers(ports, portUserName())
	inv.Ports = ports
	addSource(inv, "ports", source, "ok", attribution)
}

// ownSocketInodes maps socket inodes to PIDs by walking /proc/<pid>/fd —
// which only succeeds for processes we own (or everything, if root).
func ownSocketInodes() map[uint64]int {
	m := map[uint64]int{}
	procs, err := procfs.AllProcs()
	if err != nil {
		return m
	}
	for _, p := range procs {
		targets, err := p.FileDescriptorTargets()
		if err != nil {
			continue // not ours — ss covers these when sudo exists
		}
		for _, t := range targets {
			ino, ok := strings.CutPrefix(t, "socket:[")
			if !ok {
				continue
			}
			if n, err := strconv.ParseUint(strings.TrimSuffix(ino, "]"), 10, 64); err == nil {
				m[n] = p.PID
			}
		}
	}
	return m
}

func readComm(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readCgroup reads /proc/<pid>/cgroup ("" when it cannot), which names the
// listener's systemd unit ("0::/system.slice/caddy.service" →
// "caddy.service") and its origin. World-readable.
func readCgroup(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	return string(b)
}

// platformMachineID: on Linux /etc/machine-id is the identity; nothing else.
func platformMachineID() string { return "" }

// unattributedNote is the ports source note for listeners that have no
// process although full attribution was attempted, or "" when there is none.
func unattributedNote(ports []protocol.PortInfo) string {
	n := 0
	for i := range ports {
		if ports[i].PID == 0 {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d of %d listener(s) not attributed to a process (ss could not read them)", n, len(ports))
}
