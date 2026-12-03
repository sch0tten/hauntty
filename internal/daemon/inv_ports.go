package daemon

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Port-census parsers shared by every platform. The collectors themselves are
// per-OS: inv_ports_procfs.go (Linux /proc + ss) and inv_ports_darwin.go
// (netstat -anv).

var ssUsersRe = regexp.MustCompile(`pid=(\d+)`)

// parseSSListeners parses `ss -H -tlnp` / `-ulnp` lines into addr:port → pid.
//
//	LISTEN 0 4096  0.0.0.0:22   0.0.0.0:*  users:(("sshd",pid=1234,fd=3))
//	UNCONN 0 0     127.0.0.53%lo:53 0.0.0.0:*  users:(("resolved",pid=800,fd=13))
//
// The quoted process name is chosen by the process (any local user can set
// it), and ss prints it as it is, before the pid. A name such as `pid=1`
// must not decide which process the census says holds the port, so the pid
// taken is the LAST one on the line: everything after the last name is
// written by ss. A socket held by several processes is therefore reported
// under the last holder ss lists. A line that does not begin with a socket
// state is not a listing line, whatever follows on it.
func parseSSListeners(out string) map[string]int {
	m := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || (f[0] != "LISTEN" && f[0] != "UNCONN") {
			continue
		}
		// Local address is field 3 for -t/-u listings (State Recv Send Local Peer …).
		local := f[3]
		i := strings.LastIndexByte(local, ':')
		if i < 0 {
			continue
		}
		addr, portStr := local[:i], local[i+1:]
		port, err := strconv.Atoi(portStr)
		if err != nil {
			continue
		}
		// Strip interface scoping like "127.0.0.53%lo" and brackets of "[::]".
		if j := strings.IndexByte(addr, '%'); j >= 0 {
			addr = addr[:j]
		}
		addr = strings.Trim(addr, "[]")
		pms := ssUsersRe.FindAllStringSubmatch(line, -1)
		if pms == nil {
			continue
		}
		pid, err := strconv.Atoi(pms[len(pms)-1][1])
		if err != nil || pid <= 0 {
			continue // not a pid: a number too large to be one
		}
		proto := "tcp"
		if f[0] == "UNCONN" {
			proto = "udp"
		}
		m[ssKey(proto, addr, port)] = pid
		m[ssKey(proto, "", port)] = pid // port-only fallback key
	}
	return m
}

func ssKey(proto, addr string, port int) string {
	// Collapse the wildcard spellings so /proc's "0.0.0.0"/"::" match ss's "*".
	switch addr {
	case "*", "::", "0.0.0.0":
		addr = ""
	}
	return fmt.Sprintf("%s/%s/%d", proto, addr, port)
}

// vmFromUnit extracts the libvirt domain name from a machine scope unit like
// "machine-qemu\x2d5\x2dphotos\x2d01.scope" → "photos-01" (first field after
// the prefix is the numeric domain id; the rest is the name). This makes a
// VNC console port mechanically attributable to its VM — libvirt's autoport
// reassigns VNC ports at every VM restart, so a registry diff needs the
// domain, not the escaped scope string.
func vmFromUnit(unit string) string {
	const pfx = "machine-qemu"
	if !strings.HasPrefix(unit, pfx) || !strings.HasSuffix(unit, ".scope") {
		return ""
	}
	un := unescapeSystemd(strings.TrimSuffix(strings.TrimPrefix(unit, pfx), ".scope"))
	un = strings.TrimPrefix(un, "-")
	if i := strings.IndexByte(un, '-'); i > 0 {
		if _, err := strconv.Atoi(un[:i]); err == nil {
			return un[i+1:]
		}
	}
	return un
}

// unescapeSystemd decodes systemd's \xNN name escaping (e.g. \x2d → '-') as
// it appears literally in /proc/<pid>/cgroup paths.
func unescapeSystemd(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unitFromCgroup(cg string) string {
	unit := ""
	for _, line := range strings.Split(cg, "\n") {
		i := strings.LastIndexByte(line, ':')
		if i < 0 {
			continue
		}
		for _, seg := range strings.Split(line[i+1:], "/") {
			if strings.HasSuffix(seg, ".service") || strings.HasSuffix(seg, ".scope") {
				unit = seg // keep the deepest match
			}
		}
		if unit != "" {
			break
		}
	}
	return unit
}

// originFromCgroup classifies what started a process from its cgroup file
// (/proc/<pid>/cgroup: one "0::/path" line on cgroup v2, one line per
// hierarchy on v1). The path read is systemd's: the v1 name=systemd line,
// else the v2 line, else the first. The first rule that matches decides:
//
//  1. a container's cgroup — a segment libpod-*, docker-*.scope, crio-*,
//     cri-containerd-*, kubepods*, lxc.payload*, or docker/<id> and lxc/<name>
//     (cgroupfs drivers): container. A rootful container's conmon scope
//     (libpod-conmon-*) is the container's too.
//  2. the last segment is init.scope — the system manager (PID 1), or a
//     user's manager inside user@<uid>.service: socket (the manager itself
//     holds the socket: socket activation).
//  3. a segment session-*.scope: session (a login session: started by hand).
//  4. a segment user@*.service: user-unit (anything a user's own manager
//     runs; rootless podman's podman-*.scope included).
//  5. a segment that is a .service or a .scope: unit (machine-qemu-*.scope,
//     a VM's qemu, included: libvirt registered it).
//  6. anything else ("/", a slice with no unit under it): none.
//
// "" when there is no cgroup line to read.
func originFromCgroup(cg string) string {
	var systemd, unified, first string
	var haveSystemd, haveUnified, haveFirst bool
	for _, line := range strings.Split(cg, "\n") {
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(f) != 3 {
			continue
		}
		switch {
		case f[1] == "name=systemd" && !haveSystemd:
			systemd, haveSystemd = f[2], true
		case f[0] == "0" && f[1] == "" && !haveUnified:
			unified, haveUnified = f[2], true
		}
		if !haveFirst {
			first, haveFirst = f[2], true
		}
	}
	switch {
	case haveSystemd:
		return originOfPath(systemd)
	case haveUnified:
		return originOfPath(unified)
	case haveFirst:
		return originOfPath(first)
	}
	return ""
}

// originOfPath is originFromCgroup's rules over one cgroup path.
func originOfPath(path string) string {
	var segs []string
	for _, s := range strings.Split(strings.TrimSpace(path), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	isHexID := func(s string) bool {
		if len(s) < 12 {
			return false
		}
		for _, c := range s {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
		return true
	}
	for i, s := range segs {
		switch {
		case strings.HasPrefix(s, "libpod-"), strings.HasPrefix(s, "docker-") && strings.HasSuffix(s, ".scope"),
			strings.HasPrefix(s, "crio-"), strings.HasPrefix(s, "cri-containerd-"),
			strings.HasPrefix(s, "kubepods"), strings.HasPrefix(s, "lxc.payload"):
			return protocol.OriginContainer
		case (s == "docker" && i+1 < len(segs) && isHexID(segs[i+1])) || (s == "lxc" && i+1 < len(segs)):
			return protocol.OriginContainer
		}
	}
	if len(segs) > 0 && segs[len(segs)-1] == "init.scope" {
		return protocol.OriginSocket
	}
	for _, s := range segs {
		if strings.HasPrefix(s, "session-") && strings.HasSuffix(s, ".scope") {
			return protocol.OriginSession
		}
	}
	for _, s := range segs {
		if strings.HasPrefix(s, "user@") && strings.HasSuffix(s, ".service") {
			return protocol.OriginUserUnit
		}
	}
	for _, s := range segs {
		if strings.HasSuffix(s, ".service") || strings.HasSuffix(s, ".scope") {
			return protocol.OriginUnit
		}
	}
	return protocol.OriginNone
}

// netstatTailRe matches what follows the foreign address on a `netstat -anv`
// row: an optional TCP state, rxbytes txbytes rhiwat shiwat, then the
// right-aligned "process:pid" (the name may contain spaces and is truncated
// by netstat), then the hex state column.
//
//	tcp4  0 0  127.0.0.1.30001  *.*  LISTEN  0 0 131072 131072  python3.12:11760  00000 …
//	udp46 0 0  *.5353           *.*          5940 60 786896 9216 Google Chrome He:955 00100 …
var netstatTailRe = regexp.MustCompile(`^\s+(?:([A-Z_0-9]+)\s+)?\d+\s+\d+\s+\d+\s+\d+\s+(.+?):(\d+)\s+[0-9a-f]+\s`)

// parseNetstatListeners returns TCP sockets in LISTEN and UDP sockets bound
// with no peer (foreign "*.*") — the same set Linux's census reads from
// /proc/net (TCP_LISTEN, unconnected UDP). Wildcards are spelled the way
// procfs spells them ("0.0.0.0" / "::") so censuses diff across platforms.
func parseNetstatListeners(out string) []protocol.PortInfo {
	var ports []protocol.PortInfo
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || !(strings.HasPrefix(f[0], "tcp") || strings.HasPrefix(f[0], "udp")) {
			continue
		}
		local, foreign := f[3], f[4]
		// Re-anchor on the foreign address to parse the tail with the regexp.
		idx := strings.Index(line, " "+foreign+" ")
		if idx < 0 {
			continue
		}
		m := netstatTailRe.FindStringSubmatch(line[idx+len(foreign)+1:])
		if m == nil {
			continue
		}
		isTCP := strings.HasPrefix(f[0], "tcp")
		if isTCP && m[1] != "LISTEN" || !isTCP && (m[1] != "" || foreign != "*.*") {
			continue
		}
		i := strings.LastIndexByte(local, '.')
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(local[i+1:])
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(m[3])
		v6 := strings.HasSuffix(f[0], "6") // tcp6, udp6, tcp46, udp46
		proto := f[0][:3]
		if v6 {
			proto += "6"
		}
		addr := local[:i]
		if j := strings.IndexByte(addr, '%'); j >= 0 {
			addr = addr[:j]
		}
		if addr == "*" {
			addr = "0.0.0.0"
			if v6 {
				addr = "::"
			}
		}
		ports = append(ports, protocol.PortInfo{
			Proto: proto,
			Addr:  addr,
			Port:  port,
			PID:   pid,
			Comm:  strings.TrimSpace(m[2]),
		})
	}
	return ports
}

// netstatSocketRows counts every tcp/udp row in `netstat -anv` output,
// listening or not. Zero means the socket list was withheld from us — a host
// reached over TCP always has at least that connection.
func netstatSocketRows(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && (strings.HasPrefix(f[0], "tcp") || strings.HasPrefix(f[0], "udp")) {
			n++
		}
	}
	return n
}

// parseLsofListeners parses `lsof -nP -iTCP -sTCP:LISTEN -iUDP -F pcuPtn`:
// one p/c/u record per process, then t/P/n per socket. lsof only reaches the
// caller's own processes, so this is the partial fallback, not the census.
// UDP sockets with a peer ("a->b") or no bound port ("*:*") are skipped.
func parseLsofListeners(out string) []protocol.PortInfo {
	var ports []protocol.PortInfo
	var pid, uid int
	var comm, ipType, proto string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		v := line[1:]
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(v)
			comm, uid = "", 0
		case 'c':
			comm = v
		case 'u':
			uid, _ = strconv.Atoi(v)
		case 't':
			ipType = v
		case 'P':
			proto = strings.ToLower(v)
		case 'n':
			if strings.Contains(v, "->") {
				continue
			}
			i := strings.LastIndexByte(v, ':')
			if i < 0 {
				continue
			}
			port, err := strconv.Atoi(v[i+1:])
			if err != nil {
				continue // "*:*" — no bound port
			}
			addr := strings.Trim(v[:i], "[]")
			v6 := ipType == "IPv6"
			if addr == "*" {
				addr = "0.0.0.0"
				if v6 {
					addr = "::"
				}
			}
			p := proto
			if v6 {
				p += "6"
			}
			ports = append(ports, protocol.PortInfo{Proto: p, Addr: addr, Port: port, PID: pid, UID: uid, Comm: comm})
		}
	}
	return ports
}
