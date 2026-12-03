//go:build darwin

package daemon

import (
	"regexp"
	"sort"

	"golang.org/x/sys/unix"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// gatherPorts on darwin reads `netstat -anv`, which — unlike lsof — lists
// every process's sockets with process:pid attribution without privilege, so
// the census is complete with no sudo. There is no systemd: Unit stays empty
// (launchd labels are not derivable from a pid without launchctl).
//
// macOS can withhold that list: run as a descendant of the ad-hoc-signed
// hauntty binary, netstat's pcblist sysctl answers with the header only (no
// sockets at all), while the same netstat from an ssh shell sees everything.
// The census then falls back to lsof, which shows the daemon user's own
// listeners only, and says so as a blind spot.
func gatherPorts(inv *protocol.InventoryInfo, sudoOK bool) {
	var ports []protocol.PortInfo
	rows := 0
	for _, proto := range []string{"tcp", "udp"} {
		out, errb, err := invRun("netstat", "-anv", "-p", proto)
		if err != nil {
			addSource(inv, "ports", "netstat", "error", firstLine(errb+" "+errString(err)))
			return
		}
		rows += netstatSocketRows(out)
		ports = append(ports, parseNetstatListeners(out)...)
	}
	source, status, note := "netstat", "ok", ""
	if rows == 0 {
		out, errb, err := invRun("lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-iUDP", "-F", "pcuPtn")
		if err != nil && out == "" {
			addSource(inv, "ports", "netstat", "denied",
				"macOS withheld the socket list from this process (netstat saw no sockets) and lsof failed: "+firstLine(errb+" "+errString(err)))
			return
		}
		ports = parseLsofListeners(out)
		source, status = "lsof", "denied"
		note = "partial — macOS withheld the system socket list from this process (netstat saw no sockets); only the daemon user's own listeners are listed"
	}
	userName := portUserName()
	for i := range ports {
		if k, err := unix.SysctlKinfoProc("kern.proc.pid", ports[i].PID); err == nil && int(k.Proc.P_pid) == ports[i].PID {
			ports[i].UID = int(k.Eproc.Ucred.Uid)
			// Named only where the uid was actually read: an unattributed
			// row's zero uid is "unknown", not root.
			ports[i].User = userName(ports[i].UID)
		}
	}
	sort.SliceStable(ports, func(a, b int) bool {
		if ports[a].Port != ports[b].Port {
			return ports[a].Port < ports[b].Port
		}
		return ports[a].Proto < ports[b].Proto
	})
	inv.Ports = ports
	addSource(inv, "ports", source, status, note)
}

var ioregUUIDRe = regexp.MustCompile(`"IOPlatformUUID" = "([0-9A-Fa-f-]+)"`)

// platformMachineID is the hardware UUID (IOPlatformUUID). kern.uuid is NOT
// it — that is the kernel build's UUID, shared by every Mac on the same build.
func platformMachineID() string {
	out, _, err := invRun("ioreg", "-rd1", "-c", "IOPlatformExpertDevice")
	if err != nil {
		return ""
	}
	if m := ioregUUIDRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}
