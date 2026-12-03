package daemon

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What each section of a shell-probe reply means: one function per area of
// the census, each handing the section's text to the parser the collectors
// on a host use for the same tool's output.

// parseProcNetAddr decodes the local_address column of /proc/net/{tcp,udp}[6]
// ("0100007F:0035") as the kernel prints it: each 32-bit word of the address
// in the byte order of the machine, which on every platform hauntty runs on
// is little-endian. The reader of a host's own tables and the shell probe of
// a guest both come through here, so both tiers print the same address.
func parseProcNetAddr(field string) (string, int, bool) {
	h, portHex, ok := strings.Cut(field, ":")
	if !ok {
		return "", 0, false
	}
	b, err := hex.DecodeString(h)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return "", 0, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", 0, false
	}
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return ip.String(), int(port), true
}

// listenRow is one listening socket as either form of the ports section
// gives it: its protocol (tcp, tcp6, udp, udp6), address as net.IP prints
// it, port, owner uid and socket inode.
type listenRow struct {
	proto, addr string
	port, uid   int
	inode       string
}

// parseSSListenRow reads one line of `ss -Htlnupe` (the "Q" lines):
//
//	tcp LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=9,fd=3)) ino:4423243 sk:10b0 cgroup:/ <->
//	udp UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:(…) uid:991 ino:20321 sk:1 <->
//	tcp LISTEN 0 5 *:8888 *:* users:(…) ino:4419566 sk:10b3 cgroup:/ v6only:0 <->
//
// The address is the one /proc/net would give: a scope (%lo) dropped, the
// brackets of an IPv6 address removed, ss's "*" (an IPv6 socket on every
// address, IPv4 too) read as "::", and the protocol tcp6 / udp6 for an
// IPv6 socket, as its /proc/net table names it. The uid is the token
// right before the inode (ss prints it only when it is not 0); the inode is
// the ONE token "ino:<digits>" of the line. Text a process chose (its name,
// its cgroup's path) can stand anywhere after the peer address, so a line
// with no such token or with two is refused, not guessed: ok=false.
func parseSSListenRow(line string) (r listenRow, ok bool) {
	f := strings.Fields(line)
	i := 0
	netid := ""
	if len(f) > 0 && (f[0] == "tcp" || f[0] == "udp") {
		netid, i = f[0], 1
	}
	if len(f) < i+5 {
		return r, false
	}
	switch f[i] {
	case "LISTEN":
		if netid == "" {
			netid = "tcp"
		}
	case "UNCONN":
		if netid == "" {
			netid = "udp"
		}
	default:
		return r, false
	}
	if netid == "tcp" && f[i] != "LISTEN" || netid == "udp" && f[i] != "UNCONN" {
		return r, false
	}
	local := f[i+3]
	j := strings.LastIndexByte(local, ':')
	if j < 0 {
		return r, false
	}
	port, err := strconv.Atoi(local[j+1:])
	if err != nil || port < 0 || port > 65535 {
		return r, false
	}
	addr, v6 := local[:j], false
	switch {
	case addr == "*":
		addr, v6 = "::", true
	case strings.HasPrefix(addr, "["):
		k := strings.IndexByte(addr, ']')
		if k < 0 {
			return r, false
		}
		addr, v6 = addr[1:k], true
	default:
		addr, _, _ = strings.Cut(addr, "%")
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return r, false
	}
	if ip.To4() == nil {
		v6 = true
	}
	r = listenRow{proto: netid, addr: ip.String(), port: port}
	if v6 {
		r.proto += "6"
	}
	at := -1
	for k := i + 5; k < len(f); k++ {
		if v, isIno := strings.CutPrefix(f[k], "ino:"); isIno && v != "" && allDigits(v) {
			if at >= 0 {
				return r, false
			}
			at = k
		}
	}
	if at < 0 {
		return r, false
	}
	r.inode = strings.TrimPrefix(f[at], "ino:")
	if v, isUID := strings.CutPrefix(f[at-1], "uid:"); isUID && v != "" && allDigits(v) {
		if r.uid, err = strconv.Atoi(v); err != nil {
			return r, false
		}
	}
	return r, true
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// probePorts builds the port census from the ports section: the listening
// rows (ss's "Q" lines, else /proc/net's "N" lines), the socket-inode → pid
// pairs ("S"), and each pid's comm ("P") and cgroup ("G"). Both forms end
// in the same rows and the same pairs, so they give the same census; the
// source says which one read it.
func probePorts(inv *protocol.InventoryInfo, p *guestProbe, userName func(int) string) {
	s := p.sec("ports")
	if _, err := s.failure(); err != nil {
		addSource(inv, "ports", shellSource, "error", "listening sockets not read: "+err.Error())
		return
	}
	pidOf := map[string]int{} // inode → pid (the highest: the binary tier's last-wins over ascending pids)
	comm := map[int]string{}
	cgroup := map[int][]string{}
	var rows []listenRow
	viaSS, ssUnused, refused := false, false, 0
	for _, l := range s.lines {
		f := strings.SplitN(l, " ", 3)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "Q": // Q <a line of ss -Htlnupe>
			viaSS = true
			if r, ok := parseSSListenRow(strings.TrimPrefix(l, "Q ")); ok {
				rows = append(rows, r)
			} else if strings.TrimSpace(strings.TrimPrefix(l, "Q")) != "" {
				refused++
			}
		case "W": // W ss: ss was on PATH and its listing was not used
			ssUnused = true
		case "N": // N <proto> <hexaddr:port> <uid> <inode>
			g := strings.Fields(l)
			if len(g) != 5 {
				continue
			}
			addr, port, ok := parseProcNetAddr(g[2])
			if !ok {
				continue
			}
			uid, _ := strconv.Atoi(g[3])
			rows = append(rows, listenRow{proto: g[1], addr: addr, port: port, uid: uid, inode: g[4]})
		case "S": // S <inode> <pid>
			if len(f) == 3 {
				if pid, err := strconv.Atoi(strings.TrimSpace(f[2])); err == nil && pid > pidOf[f[1]] {
					pidOf[f[1]] = pid
				}
			}
		case "P": // P <pid> <comm>
			if pid, err := strconv.Atoi(f[1]); err == nil && len(f) == 3 {
				comm[pid] = strings.TrimSpace(f[2])
			}
		case "G": // G <pid> <cgroup line>
			if pid, err := strconv.Atoi(f[1]); err == nil && len(f) == 3 {
				cgroup[pid] = append(cgroup[pid], f[2])
			}
		}
	}
	if refused > 0 {
		// The script sends ss's lines only when each carries exactly one
		// inode; a line that does not is not a listing it vouched for.
		addSource(inv, "ports", "ss", "error", fmt.Sprintf("%d line(s) of the ss listing could not be read as listeners — not used (a partial listing would read as a complete one)", refused))
		return
	}
	var ports []protocol.PortInfo
	for _, r := range rows {
		pi := protocol.PortInfo{Proto: r.proto, Addr: r.addr, Port: r.port, UID: r.uid}
		if r.inode != "0" {
			pi.PID = pidOf[r.inode]
		}
		if pi.PID != 0 {
			cg := strings.Join(cgroup[pi.PID], "\n")
			pi.Comm = comm[pi.PID]
			pi.Unit = unitFromCgroup(cg)
			pi.VM = vmFromUnit(pi.Unit)
			pi.Origin = originFromCgroup(cg)
		}
		ports = append(ports, pi)
	}
	sortPorts(ports)
	stampPortUsers(ports, userName)
	inv.Ports = ports
	source, note := "procfs", ""
	switch {
	case viaSS:
		source = "ss"
	case ssUnused:
		note = "ss is in the guest but printed no usable listing (no -H, no process, or a line it did not write): read from /proc"
	}
	addSource(inv, "ports", source, "ok", note)
}

// sortPorts orders listeners by port, protocol and address — the same order
// whichever way they were read.
func sortPorts(ports []protocol.PortInfo) {
	sort.SliceStable(ports, func(a, b int) bool {
		if ports[a].Port != ports[b].Port {
			return ports[a].Port < ports[b].Port
		}
		if ports[a].Proto != ports[b].Proto {
			return ports[a].Proto < ports[b].Proto
		}
		return ports[a].Addr < ports[b].Addr
	})
}

// probeUnitRunner answers collectUnits' systemctl calls from the probe's
// sections, so the unit census of this tier IS collectUnits — same stock
// filter, same rows, same words for a failure. `show` is answered per asked
// name: the script showed every listed unit in a known order, which is what
// lets a name that is an alias find its block by position.
func probeUnitRunner(p *guestProbe, named []string) cmdRunner {
	firstFields := func(secs ...*probeSection) []string {
		var out []string
		for _, s := range secs {
			if s == nil {
				continue
			}
			for _, l := range s.lines {
				f := strings.Fields(l)
				if len(f) > 1 && (f[0] == "●" || f[0] == "*") {
					f = f[1:]
				}
				if len(f) > 0 {
					out = append(out, f[0])
				}
			}
		}
		return out
	}
	// blocksFor maps each name the script asked `show` about to its block.
	blocksFor := func(show *probeSection, asked []string) map[string]string {
		m := map[string]string{}
		if show == nil {
			return m
		}
		var blocks []string
		var cur []string
		flush := func() {
			if len(cur) > 0 {
				blocks = append(blocks, strings.Join(cur, "\n"))
			}
			cur = nil
		}
		// cap() drops nothing but the one-space prefix; an empty data line
		// is the separator between two units.
		for _, l := range show.lines {
			if strings.TrimSpace(l) == "" {
				flush()
				continue
			}
			cur = append(cur, l)
		}
		flush()
		for _, b := range blocks {
			for _, l := range strings.Split(b, "\n") {
				if id, ok := strings.CutPrefix(l, "Id="); ok && id != "" {
					m[id] = b
				}
			}
		}
		var uniq []string
		seen := map[string]bool{}
		for _, n := range asked {
			if n != "" && !seen[n] {
				seen[n] = true
				uniq = append(uniq, n)
			}
		}
		if len(uniq) == len(blocks) {
			for i, n := range uniq {
				if _, ok := m[n]; !ok {
					m[n] = blocks[i]
				}
			}
		}
		return m
	}
	return func(name string, args ...string) (string, string, error) {
		if name != "systemctl" {
			return "", "the shell probe did not run " + name, fmt.Errorf("not run")
		}
		prefix := "units."
		var asked []string
		rest := args
		if len(rest) >= 2 && rest[0] == "--user" && strings.HasPrefix(rest[1], "--machine=") {
			user := strings.TrimSuffix(strings.TrimPrefix(rest[1], "--machine="), "@")
			prefix = "units.user."
			rest = rest[2:]
			running, failed := p.sec(prefix+"running "+user), p.sec(prefix+"failed "+user)
			asked = firstFields(running, failed)
			return probeSystemctl(rest, running, failed, p.sec(prefix+"show "+user), blocksFor(p.sec(prefix+"show "+user), asked))
		}
		running, failed := p.sec(prefix+"running"), p.sec(prefix+"failed")
		asked = append(append([]string{}, named...), firstFields(running, failed)...)
		return probeSystemctl(rest, running, failed, p.sec(prefix+"show"), blocksFor(p.sec(prefix+"show"), asked))
	}
}

// probeSystemctl answers one systemctl invocation of collectUnits.
func probeSystemctl(args []string, running, failed, show *probeSection, blocks map[string]string) (string, string, error) {
	if len(args) == 0 {
		return "", "", fmt.Errorf("not run")
	}
	switch args[0] {
	case "list-units":
		s := running
		for _, a := range args {
			if a == "--state=failed" {
				s = failed
			}
		}
		stderr, err := s.failure()
		return s.text(), stderr, err
	case "show":
		if stderr, err := show.failure(); err != nil && len(blocks) == 0 {
			return "", stderr, err
		}
		var out []string
		units := false
		for _, a := range args[1:] {
			if a == "--" {
				units = true
				continue
			}
			if !units {
				continue
			}
			if b, ok := blocks[a]; ok {
				out = append(out, b)
			}
		}
		return strings.Join(out, "\n\n") + "\n", "", nil
	}
	return "", "the shell probe did not run systemctl " + args[0], fmt.Errorf("not run")
}

// probeRuntimes is what the "ctr" section says about the container runtimes
// of a guest: the artifacts each one leaves, without asking any of them.
type probeRuntimes struct {
	dockerSock  string // the docker socket found, if any
	dockerCLI   bool
	dockerdRoot bool   // a dockerd runs as root
	dockerIdle  string // the socket is not to be connected to (sockIdleShell): idleSystemd or idleNone
	podmanSock  bool
	podmanCLI   bool
	// rootless are the uids, in order, that have rootless podman state: a
	// runtime directory with podman in it, or a conmon of their own.
	rootless []int
}

// readProbeRuntimes reads the "ctr" section. A line it does not know, or
// one whose uid is not a number, is skipped: the section is guest text.
func readProbeRuntimes(meta *probeSection) probeRuntimes {
	var rt probeRuntimes
	seen := map[int]bool{}
	rootless := func(uid int) {
		if uid != 0 && !seen[uid] {
			seen[uid] = true
			rt.rootless = append(rt.rootless, uid)
		}
	}
	for _, l := range meta.linesOrNil() {
		f := strings.Fields(l)
		switch {
		case len(f) >= 2 && f[0] == "docker.sock":
			rt.dockerSock = f[1]
		case len(f) == 2 && f[0] == "docker.idle" && (f[1] == idleSystemd || f[1] == idleNone):
			rt.dockerIdle = f[1]
		case len(f) == 2 && f[0] == "docker.cli":
			rt.dockerCLI = true
		case len(f) == 2 && f[0] == "podman.sock":
			rt.podmanSock = true
		case len(f) == 2 && f[0] == "podman.cli":
			rt.podmanCLI = true
		case len(f) == 3 && f[0] == "proc":
			uid, err := strconv.Atoi(f[2])
			if err != nil {
				continue
			}
			if f[1] == "dockerd" && uid == 0 {
				rt.dockerdRoot = true
			}
			if f[1] == "conmon" {
				rootless(uid)
			}
		case len(f) == 3 && f[0] == "rundir":
			if uid, err := strconv.Atoi(f[1]); err == nil {
				rootless(uid)
			}
		}
	}
	sort.Ints(rt.rootless)
	return rt
}

// probeNoAPI is why a runtime with a socket and no CLI is out of the
// probe's reach.
const probeNoAPI = "the shell probe does not speak the runtime API; --deploy reads the socket"

// probeContainerList records one runtime's `ps` section under area: its
// containers, or the reason the command gave for not listing them — and
// stamps them with the inspect section that follows it (state).
func probeContainerList(inv *protocol.InventoryInfo, area string, s, state *probeSection, runtime, scope, owner string) {
	stderr, err := s.failure()
	if err != nil {
		status := "error"
		if looksDenied(stderr, err) {
			status = "denied"
		}
		note := firstLine(orDefault(stderr, err.Error()))
		if scope == "user" && usernsFailure(stderr) {
			note += "; the shell probe does not read the container store on disk (--deploy does)"
		}
		addSource(inv, area, shellSource, status, note)
		return
	}
	cs := parseCLIContainers(s.text(), runtime, scope)
	readCtrStates(inv, area, shellSource, cs, func([]string) (map[string]ctrState, error) {
		if state == nil {
			return nil, errors.New("the probe printed no inspect of them")
		}
		msg, err := state.failure()
		if err != nil {
			err = errors.New(firstLine(orDefault(msg, err.Error())))
		}
		return parseInspectLines(state.text()), err
	})
	if owner != "" {
		cs = withOwner(cs, owner)
	}
	inv.Containers = append(inv.Containers, cs...)
	addSource(inv, area, shellSource, "ok", "")
}

// probeContainers censuses docker and podman from the probe's artifact list
// and CLI output, deciding by artifact exactly as gatherContainers does, in
// the same words where the cause is the same.
func probeContainers(inv *protocol.InventoryInfo, p *guestProbe, names map[int]string) {
	rt := readProbeRuntimes(p.sec("ctr"))

	// docker, rootful.
	target := containerTarget{runtime: "docker", scope: "system", socket: orDefault(rt.dockerSock, dockerSystemSockets[0])}
	switch {
	case rt.dockerSock == "" && !rt.dockerdRoot:
		note, _ := dockerNoSocket(target, rt.dockerCLI, false)
		addSource(inv, "containers/docker-system", "", "absent", note)
	case rt.dockerIdle != "":
		addSource(inv, "containers/docker-system", "", "absent", socketIdleWhy(target.socket, rt.dockerIdle))
	case !rt.dockerCLI:
		addSource(inv, "containers/docker-system", "", "denied", "docker is running here but there is no docker CLI in the guest to ask ("+probeNoAPI+")")
	default:
		probeContainerList(inv, "containers/docker-system", p.sec("ctr.docker"), p.sec("ctr.docker.state"), "docker", "system", "")
	}

	// podman, rootful: the probe runs as root, so plain `podman ps` IS the
	// rootful view.
	switch {
	case rt.podmanCLI:
		probeContainerList(inv, "containers/podman-system", p.sec("ctr.podman"), p.sec("ctr.podman.state"), "podman", "system", "")
	case rt.podmanSock:
		addSource(inv, "containers/podman-system", "", "denied", "socket present and no podman CLI in the guest ("+probeNoAPI+")")
	default:
		addSource(inv, "containers/podman-system", "", "absent", "podman not installed, no socket")
	}
	addSource(inv, "containers/podman-user", "", "absent",
		"running as root: this scope is the rootful store, already censused as containers/podman-system")

	// Other users' rootless podman.
	for _, uid := range rt.rootless {
		label := orDefault(names[uid], strconv.Itoa(uid))
		area := "containers/podman-user-" + label
		if !rt.podmanCLI {
			addSource(inv, area, "", "denied", fmt.Sprintf(
				"uid %d has rootless podman state in %s/%d but no podman CLI is installed to read it; the shell probe does not read the container store on disk (--deploy does)",
				uid, userRuntimeRoot, uid))
			continue
		}
		probeContainerList(inv, area, p.sec("ctr.rootless "+strconv.Itoa(uid)), p.sec("ctr.rootless.state "+strconv.Itoa(uid)), "podman", "user", label)
	}
}

// probeContainerFacts stamps each running container with the OS and the
// asked-for packages the script read out of its root (/proc/<pid>/root) —
// the same read the binary tier does in-process, parsed into the same facts.
func probeContainerFacts(inv *protocol.InventoryInfo, p *guestProbe, pkgs []string) {
	pids := parseCtrPIDLines(p.sec("ctr.pids").linesOrNil())
	idOf := map[int]string{}
	for id, pid := range pids {
		idOf[pid] = id
	}
	annotateContainers(inv, pkgs, pids, func(pid int) (*ctrFacts, error) {
		s := p.sec("ctr.os " + idOf[pid])
		if _, err := s.failure(); err != nil {
			return nil, err
		}
		return parseCtrFactLines(s.lines, pkgs)
	}, shellSource)
}

// probeVMs records whether the guest is itself a hypervisor. The script does
// not census nested guests: a libvirt it finds is "detected" — a blind spot
// naming the tier that can look.
func probeVMs(inv *protocol.InventoryInfo, p *guestProbe) {
	s := p.sec("vms")
	if s == nil || len(s.lines) == 0 {
		addSource(inv, "vms", "", "absent", "no libvirt socket, no virsh, no qemu process")
		return
	}
	what := map[string]bool{}
	for _, l := range s.lines {
		if f := strings.Fields(l); len(f) > 0 { // a line of blanks names nothing
			what[f[0]] = true
		}
	}
	if !what["sock"] && !what["qemu"] {
		addSource(inv, "vms", "", "absent", "virsh installed, but no libvirt socket and no qemu process")
		return
	}
	addSource(inv, "vms", shellSource, "detected",
		"this guest runs libvirt/qemu itself; the shell probe does not census nested guests — add --deploy (the binary tier lists them, and --depth descends)")
}

// probeK8s builds the Kubernetes collectors' environment from the probe's
// artifact list and runs them over the agent only on a guest that is a
// Kubernetes node — on every other guest this costs nothing.
func probeK8s(inv *protocol.InventoryInfo, p *guestProbe, run cmdRunner) {
	e := k8sEnvFromProbe(inv.Hostname, p.sec("k8s").text(), run)
	if e.relevant() && run == nil {
		addSource(inv, k8sArea, "", "detected", "a Kubernetes node; its pods were not enumerated by this probe")
		return
	}
	collectK8s(inv, e)
	collectK8sServices(inv, e)
}

// probePackages reports the asked-for packages from the section of the
// manager the machine facts name.
func probePackages(inv *protocol.InventoryInfo, p *guestProbe, names []string) {
	if len(names) == 0 {
		return
	}
	mgr := ""
	if inv.OS != nil {
		mgr = inv.OS.Pkg
	}
	if mgr == "" {
		recordPackages(inv, names, "", "", nil, nil)
		return
	}
	s := p.sec("pkg." + mgr)
	if s == nil {
		recordPackages(inv, names, mgr, shellSource, nil, fmt.Errorf("%s manages this machine, but its query tool is not in the guest", mgr))
		return
	}
	if s.cut > 0 || s.rc == probeStatusUnread {
		_, err := s.failure()
		recordPackages(inv, names, mgr, shellSource, nil, err)
		return
	}
	text, stderr := s.text(), strings.Join(s.errs, "\n")
	var found map[string][]string
	benign := ""
	switch mgr {
	case "dpkg":
		found, benign = parseDpkgQuery(text), "no packages found"
	case "rpm":
		found, benign = parseRpmQuery(text), "is not installed"
	case "apk":
		found = parseApkInstalled(text)
	case "pacman":
		found, benign = parsePacmanQuery(text), "was not found"
	}
	var err error
	if s.rc != 0 && len(found) == 0 && (benign == "" || !strings.Contains(text+stderr, benign)) {
		err = fmt.Errorf("%s", firstLine(orDefault(stderr, fmt.Sprintf("exit status %d", s.rc))))
	}
	recordPackages(inv, names, mgr, shellSource, found, err)
}

// probeKernel reads the kernel brief out of the embedded kernel shell query
// (the fallback `hauntty kernel --guests` already uses).
func probeKernel(inv *protocol.InventoryInfo, p *guestProbe) {
	s := p.sec("kernel")
	if _, err := s.failure(); err != nil {
		addSource(inv, kernelArea, shellSource, "error", "kernel log not read: "+err.Error())
		return
	}
	r, err := ParseKernelShell(s.text(), 3, time.Time{})
	if err != nil {
		addSource(inv, kernelArea, shellSource, "error", err.Error())
		return
	}
	recordKernelBrief(inv, r)
}

// probeHealth parses the health section with the binary tier's parser.
func probeHealth(inv *protocol.InventoryInfo, p *guestProbe) {
	s := p.sec("health")
	if _, err := s.failure(); err != nil {
		inv.HealthThresholds = Thresholds()
		addSource(inv, healthArea, shellSource, "error", "health not read: "+err.Error())
		return
	}
	var ph procHealth
	psi := map[string]*string{"cpu": &ph.psiCPU, "memory": &ph.psiMem, "io": &ph.psiIO}
	var mem, stat1, stat2 []string
	for _, l := range s.lines {
		k, v, _ := strings.Cut(l, " ")
		switch k {
		case "U":
			ph.uptime = v
		case "L":
			ph.loadavg = v
		case "P":
			if res, rest, ok := strings.Cut(v, " "); ok && psi[res] != nil {
				*psi[res] = "some " + rest
			}
		case "M":
			mem = append(mem, v)
		case "1":
			stat1 = append(stat1, v)
		case "2":
			stat2 = append(stat2, v)
		}
	}
	ph.meminfo, ph.stat1, ph.stat2 = strings.Join(mem, "\n"), strings.Join(stat1, "\n"), strings.Join(stat2, "\n")
	recordHealth(inv, healthFromProc(ph), shellSource)
}

// probeGPUs builds the GPU census of a guest that holds a card: the cards
// its PCI bus lists, and nvidia-smi's telemetry where the guest has the
// driver's tool. The same placement and flag code as on a host.
func probeGPUs(inv *protocol.InventoryInfo, p *guestProbe) {
	s := p.sec("gpu.pci")
	if _, err := s.failure(); err != nil {
		addSource(inv, gpuArea, shellSource, "error", "PCI devices not read: "+err.Error())
		return
	}
	var cards []pciGPU
	for _, l := range s.lines {
		f := strings.Fields(l)
		if len(f) != 4 {
			continue
		}
		cards = append(cards, pciGPU{addr: f[0], vendor: strings.TrimPrefix(f[1], "0x"), device: strings.TrimPrefix(f[2], "0x"), driver: f[3]})
	}
	if len(cards) == 0 {
		addSource(inv, gpuArea, shellSource, "absent", "no display-class PCI device")
		return
	}
	var telemetry []protocol.GPUInfo
	source := ""
	if smi := p.sec("gpu.smi"); smi != nil && smi.rc == 0 && smi.cut == 0 {
		telemetry, source = parseSmiCensus(smi.text(), smiCensusFields), "nvidia-smi"
	} else if basic := p.sec("gpu.smi.basic"); basic != nil && basic.rc == 0 && basic.cut == 0 {
		telemetry, source = parseSmiCensus(basic.text(), smiCensusBasic), "nvidia-smi"
	}
	inv.GPUs = placeGPUs(cards, hostDomains{}, telemetry, source)
	recordGPUSource(inv, "")
}
