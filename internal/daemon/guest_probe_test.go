package daemon

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The shell-probe and agent-info tiers (ADR-0007).
//
// The probe replies below are SYNTHESIZED in the probe's line protocol from
// the documented output formats of the tools the script runs (systemctl,
// podman/docker ps with the census template, dpkg-query, /proc/net) — they
// are not recordings of live guests. What they pin down is the parser and
// the parity of the two tiers over the same text.

// sec renders one framed section: data lines, an optional exit status and
// stderr lines.
type probeSec struct {
	name  string
	data  []string
	errs  []string
	rc    int
	hasRC bool
	cut   int
}

func psec(name string, data ...string) probeSec { return probeSec{name: name, data: data} }

func (s probeSec) status(rc int, errs ...string) probeSec {
	s.rc, s.hasRC, s.errs = rc, true, errs
	return s
}

func probeReply(secs ...probeSec) string {
	var b strings.Builder
	b.WriteString(probeHeader + "\n")
	for _, s := range secs {
		b.WriteString("#S " + s.name + "\n")
		for _, l := range s.data {
			b.WriteString(" " + l + "\n")
		}
		if s.cut > 0 {
			fmt.Fprintf(&b, "#T %d\n", s.cut)
		}
		for _, e := range s.errs {
			b.WriteString("!" + e + "\n")
		}
		if s.hasRC {
			fmt.Fprintf(&b, "#R %d\n", s.rc)
		}
		b.WriteString("#E " + s.name + "\n")
	}
	b.WriteString(probeEnd + "\n")
	return b.String()
}

// The raw texts of the Ubuntu fixture, shared by the probe reply and by the
// binary-tier functions in the parity test.
const (
	ubuntuRunning = "cron.service loaded active running Regular background program processing daemon\n" +
		"metrics-agent.service loaded active running Metrics agent\n" +
		"ssh.service loaded active running OpenBSD Secure Shell server\n" +
		"systemd-resolved.service loaded active running Network Name Resolution\n" +
		"user@1000.service loaded active running User Manager for UID 1000"
	ubuntuFailed    = "logrotate.service loaded failed failed Rotate log files"
	aliceRunning    = "pipewire.service loaded active running PipeWire Multimedia Service\nweb1.service loaded active running web1 container"
	podmanRootfulPS = "3f2a9c0d11aa\tredis\tdocker.io/library/redis:7-alpine\trunning\tUp 3 hours\t0.0.0.0:6379->6379/tcp"
	podmanAlicePS   = "9b1c7e2f44bb\tweb1\tdocker.io/library/nginx:alpine\trunning\tUp 3 hours\t0.0.0.0:8080->80/tcp\n" +
		"77aa00ff1122\told-job\tdocker.io/library/python:3.12-slim\texited\tExited (0) 2 days ago\t"
	ubuntuDpkg = "openssl\topenssl\t3.0.13-0ubuntu3.4\tii "
	// The inspect sections, in the shape podman's template prints (its
	// times are Go's time.String; a network word is <name>=<ipv4>/<ipv6>).
	podmanRootfulInspect = "3f2a9c0d11aa" +
		"\t4\talways\trunning\t0\t2026-12-01 09:00:00.5 +0000 UTC\t2026-12-01 08:59:58.1 +0000 UTC\tpodman=198.51.100.20/ "
	podmanAliceInspect = "9b1c7e2f44bb" +
		"\t0\tno\trunning\t0\t2026-12-01 06:00:00 +0000 UTC\t0001-01-01 00:00:00 +0000 UTC\tpasta=/ \n" +
		"77aa00ff1122" +
		"\t0\tno\texited\t0\t2026-11-29 06:00:00 +0000 UTC\t2026-11-29 06:10:00 +0000 UTC\tpasta=/ "
)

// The full ids of the two running containers of the Ubuntu fixture (the
// census rows carry the first 12 characters).
var (
	probeRedisID = "3f2a9c0d11aa" + strings.Repeat("0", 52)
	probeWeb1ID  = "9b1c7e2f44bb" + strings.Repeat("1", 52)
)

// unitBlock is one `systemctl show` block.
func unitBlock(id, load, active, sub, fileState, desc string) string {
	b := "Id=" + id + "\nLoadState=" + load + "\nActiveState=" + active + "\nSubState=" + sub
	if fileState != "" {
		b += "\nUnitFileState=" + fileState
	}
	return b + "\nDescription=" + desc
}

// ubuntuShow answers `systemctl show` for the system manager, by asked name
// (sshd.service is an alias: systemd answers with Id=ssh.service).
var ubuntuShow = map[string]string{
	"metrics-agent.service":    unitBlock("metrics-agent.service", "loaded", "active", "running", "enabled", "Metrics agent"),
	"sshd.service":             unitBlock("ssh.service", "loaded", "active", "running", "enabled", "OpenBSD Secure Shell server"),
	"ghost.service":            unitBlock("ghost.service", "not-found", "inactive", "dead", "", "ghost.service"),
	"cron.service":             unitBlock("cron.service", "loaded", "active", "running", "enabled", "Regular background program processing daemon"),
	"ssh.service":              unitBlock("ssh.service", "loaded", "active", "running", "enabled", "OpenBSD Secure Shell server"),
	"systemd-resolved.service": unitBlock("systemd-resolved.service", "loaded", "active", "running", "enabled", "Network Name Resolution"),
	"user@1000.service":        unitBlock("user@1000.service", "loaded", "active", "running", "static", "User Manager for UID 1000"),
	"logrotate.service":        unitBlock("logrotate.service", "loaded", "failed", "failed", "static", "Rotate log files"),
}

var aliceShow = map[string]string{
	"pipewire.service": unitBlock("pipewire.service", "loaded", "active", "running", "enabled", "PipeWire Multimedia Service"),
	"web1.service":     unitBlock("web1.service", "loaded", "active", "running", "generated", "web1 container"),
}

// showLines is what the script's `show` section holds for names asked in
// that order: the blocks, an empty data line between two.
func showLines(blocks map[string]string, names ...string) []string {
	var out []string
	for i, n := range names {
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, strings.Split(blocks[n], "\n")...)
	}
	return out
}

var ubuntuNamed = []string{"ghost.service", "metrics-agent.service", "sshd.service"}

// ubuntuProbe: a systemd guest with a rootful podman container, a user's
// rootless ones, a planted listener, and one failed unit.
func ubuntuProbe() string {
	lines := func(s string) []string { return strings.Split(s, "\n") }
	return probeReply(
		psec("facts",
			"I 0", "H app-014", "M 4f6c1d2e3a4b5c6d7e8f901234567890", "K 6.8.0-88-generic", "A x86_64",
			"C systemd", "L ../lib/systemd/systemd",
			"D /run/systemd/system", "D /etc/init.d", "F /var/lib/dpkg/status",
			"B dpkg-query", "B systemctl",
			`O PRETTY_NAME="Ubuntu 24.04.1 LTS"`, `O VERSION_ID="24.04"`, "O ID=ubuntu", "O ID_LIKE=debian"),
		psec("passwd", "0 root", "101 systemd-resolve", "997 metrics", "1000 alice", "0 toor"),
		psec("ports",
			"N tcp 00000000:0016 0 5120",
			"N tcp 3500007F:0035 101 4100",
			"N tcp 00000000:115C 0 7300",
			"N tcp 00000000:1F90 1000 8100",
			"N tcp6 00000000000000000000000000000000:0016 0 5121",
			"N tcp6 00000000000000000000000001000000:18EB 4242 8200",
			"N udp 3500007F:0035 101 4101",
			"N udp 00000000:2118 0 0",
			"S 5120 812", "S 5121 812", "S 4100 640", "S 4101 640",
			"S 7300 1499", "S 7300 1500", "S 8100 2210", "S 8200 3000",
			"P 812 sshd", "G 812 0::/system.slice/ssh.service",
			"P 640 systemd-resolve", "G 640 0::/system.slice/systemd-resolved.service",
			"P 1500 nc", "G 1500 0::/system.slice/metrics-agent.service",
			"P 1499 sh", "G 1499 0::/system.slice/metrics-agent.service",
			"P 2210 rootlessport", "G 2210 0::/user.slice/user-1000.slice/user@1000.service/app.slice/web1.service",
			"P 3000 app with space", "G 3000 0::/user.slice/user-4242.slice/session-9.scope"),
		psec("units.running", lines(ubuntuRunning)...).status(0),
		psec("units.failed", lines(ubuntuFailed)...).status(0),
		psec("units.show", showLines(ubuntuShow, "ghost.service", "metrics-agent.service", "sshd.service",
			"cron.service", "ssh.service", "systemd-resolved.service", "user@1000.service", "logrotate.service")...).status(0),
		psec("units.user.running alice", lines(aliceRunning)...).status(0),
		psec("units.user.failed alice").status(0),
		psec("units.user.show alice", showLines(aliceShow, "pipewire.service", "web1.service")...).status(0),
		psec("ctr", "docker.sock ", "podman.cli 1", "proc conmon 0", "proc conmon 1000", "rundir 1000 state"),
		psec("ctr.podman", lines(podmanRootfulPS)...).status(0),
		psec("ctr.podman.state", lines(podmanRootfulInspect)...).status(0),
		psec("ctr.rootless 1000", lines(podmanAlicePS)...).status(0),
		psec("ctr.rootless.state 1000", lines(podmanAliceInspect)...).status(0),
		psec("ctr.pids", probeRedisID+" 3100", probeWeb1ID+" 3300"),
		psec("ctr.os "+probeRedisID, "O ID=alpine", "O VERSION_ID=3.20.3", "X apk", "K openssl\t3.3.2-r0"),
		psec("ctr.os "+probeWeb1ID, "O ID=alpine", "O VERSION_ID=3.21.0", "X apk", "K openssl\t3.3.2-r1"),
		psec("vms"),
		psec("k8s", "crictl=", "kubectl="),
		psec("pkg.dpkg", lines(ubuntuDpkg)...).status(1, "dpkg-query: no packages found matching ghost"),
		psec("kernel", "R 1500 1500 0 1", "S journal", "T 3 0",
			"G 3\t3\t0\t1764580000000000\t1764583600000000\tEXT4-fs error (device vda<n>): ext<n>_lookup:<n>: inode #<n>\tEXT4-fs error (device vda1): ext4_lookup:1855: inode #2"),
	)
}

var ubuntuAsk = CensusOpts{NestDepth: 1, Kernel: true, Packages: []string{"ghost", "openssl"}, Units: ubuntuNamed}

func mustProbe(t *testing.T, reply string, o CensusOpts) *protocol.InventoryInfo {
	t.Helper()
	inv, err := shellProbeCensus(reply, o, nil)
	if err != nil {
		t.Fatalf("probe reply refused: %v", err)
	}
	return inv
}

func sourceOf(inv *protocol.InventoryInfo, area string) *protocol.SourceInfo {
	for i := range inv.Sources {
		if inv.Sources[i].Area == area {
			return &inv.Sources[i]
		}
	}
	return nil
}

// The Ubuntu guest, end to end through the parser.
func TestShellProbeUbuntuGuest(t *testing.T) {
	inv := mustProbe(t, ubuntuProbe(), ubuntuAsk)

	if inv.Hostname != "app-014" || inv.MachineID != "4f6c1d2e3a4b5c6d7e8f901234567890" || inv.Access == nil || !inv.Access.Root {
		t.Errorf("identity: host=%q id=%q access=%+v", inv.Hostname, inv.MachineID, inv.Access)
	}
	want := protocol.OSInfo{ID: "ubuntu", VersionID: "24.04", Pretty: "Ubuntu 24.04.1 LTS", Kernel: "6.8.0-88-generic", Arch: "x86_64", Init: "systemd", Pkg: "dpkg"}
	if *inv.OS != want {
		t.Errorf("os = %+v", *inv.OS)
	}

	// Ports: addresses decoded as the kernel prints them, the listener with
	// the HIGHEST pid on a shared socket, unit from the cgroup, user by name
	// (first passwd entry of a uid) or number, a kernel socket unattributed.
	type port struct {
		proto, addr string
		port        int
		comm, unit  string
		user        string
	}
	var got []port
	for _, p := range inv.Ports {
		got = append(got, port{p.Proto, p.Addr, p.Port, p.Comm, p.Unit, p.User})
	}
	wantPorts := []port{
		{"tcp", "0.0.0.0", 22, "sshd", "ssh.service", "root"},
		{"tcp6", "::", 22, "sshd", "ssh.service", "root"},
		{"tcp", "127.0.0.53", 53, "systemd-resolve", "systemd-resolved.service", "systemd-resolve"},
		{"udp", "127.0.0.53", 53, "systemd-resolve", "systemd-resolved.service", "systemd-resolve"},
		{"tcp", "0.0.0.0", 4444, "nc", "metrics-agent.service", "root"},
		{"tcp6", "::1", 6379, "app with space", "session-9.scope", "4242"},
		{"tcp", "0.0.0.0", 8080, "rootlessport", "web1.service", "alice"},
		{"udp", "0.0.0.0", 8472, "", "", "root"},
	}
	if !reflect.DeepEqual(got, wantPorts) {
		t.Errorf("ports:\n got %+v\nwant %+v", got, wantPorts)
	}

	// Units: the stock filter, enabled, the failed unit, the user manager,
	// and the three named units — one absent, one found through its alias.
	by := map[string]protocol.UnitInfo{}
	for _, u := range inv.Units {
		by[u.Scope+":"+u.Owner+":"+u.Unit] = u
	}
	if u := by["system::metrics-agent.service"]; u.State != "active" || u.Sub != "running" || u.Enabled != "enabled" || !u.Named {
		t.Errorf("named running unit = %+v", u)
	}
	if u := by["system::sshd.service"]; u.State != "active" || u.Enabled != "enabled" || !u.Named {
		t.Errorf("a named unit asked by its alias must find its block by position: %+v", u)
	}
	if u := by["system::ghost.service"]; u.State != "absent" || !u.Named {
		t.Errorf("named absent unit = %+v", u)
	}
	if u := by["system::logrotate.service"]; u.State != "failed" || u.Enabled != "static" {
		t.Errorf("failed unit = %+v", u)
	}
	if u := by["user:alice:web1.service"]; u.State != "running" || u.Enabled != "generated" {
		t.Errorf("user unit = %+v (units: %+v)", u, inv.Units)
	}
	if _, listed := by["system::cron.service"]; listed {
		t.Error("a stock unit was listed")
	}
	if inv.UnitsStock != 4 { // cron, ssh, systemd-resolved, user@1000
		t.Errorf("units_stock = %d", inv.UnitsStock)
	}

	// Containers: rootful podman, and alice's rootless ones with their owner.
	if len(inv.Containers) != 3 {
		t.Fatalf("containers = %+v", inv.Containers)
	}
	if c := inv.Containers[0]; c.Runtime != "podman" || c.Scope != "system" || c.Name != "redis" || c.State != "running" || c.Owner != "" ||
		!reflect.DeepEqual(c.Ports, []string{"0.0.0.0:6379->6379/tcp"}) {
		t.Errorf("rootful container = %+v", c)
	}
	if c := inv.Containers[1]; c.Scope != "user" || c.Owner != "alice" || c.Name != "web1" || c.Image != "docker.io/library/nginx:alpine" {
		t.Errorf("rootless container = %+v", c)
	}
	if c := inv.Containers[2]; c.State != "exited" || c.Owner != "alice" || c.OS != nil || c.Packages != nil {
		t.Errorf("exited rootless container = %+v (a stopped container has no process: no os, no claim)", c)
	}
	// The state facet, from each scope's one inspect: a restart count and
	// policy for every row, an exit status for the exited one only, the
	// address on its network.
	if c := inv.Containers[0]; c.Restarts == nil || *c.Restarts != 4 || c.RestartPolicy != "always" || c.ExitCode != nil ||
		c.StartedAt != "2026-12-01T09:00:00Z" || !reflect.DeepEqual(c.Networks, []protocol.ContainerNet{{Name: "podman", IP: "198.51.100.20"}}) {
		t.Errorf("rootful state = restarts %v policy %q exit %v started %q nets %+v", c.Restarts, c.RestartPolicy, c.ExitCode, c.StartedAt, c.Networks)
	}
	if c := inv.Containers[2]; c.Restarts == nil || *c.Restarts != 0 || c.RestartPolicy != "no" || c.ExitCode == nil || *c.ExitCode != 0 ||
		c.FinishedAt != "2026-11-29T06:10:00Z" {
		t.Errorf("exited rootless state = restarts %v policy %q exit %v finished %q", c.Restarts, c.RestartPolicy, c.ExitCode, c.FinishedAt)
	}
	// Each running container's image, read out of its root: its OS, and the
	// asked-for packages from ITS database — not the guest's dpkg.
	if c := inv.Containers[0]; c.OS == nil || *c.OS != (protocol.ContainerOS{ID: "alpine", VersionID: "3.20.3", Pkg: "apk"}) ||
		len(c.Packages) != 2 || c.Packages[0] != (protocol.PackageInfo{Name: "ghost", Manager: "apk", Status: "absent"}) ||
		c.Packages[1] != (protocol.PackageInfo{Name: "openssl", Version: "3.3.2-r0", Manager: "apk", Status: "installed"}) {
		t.Errorf("redis image facts = os %+v packages %+v", c.OS, c.Packages)
	}
	if c := inv.Containers[1]; c.OS == nil || c.OS.VersionID != "3.21.0" || c.Packages[1].Version != "3.3.2-r1" {
		t.Errorf("web1 image facts = os %+v packages %+v", c.OS, c.Packages)
	}

	// Facets.
	if len(inv.Packages) != 2 || inv.Packages[0] != (protocol.PackageInfo{Name: "ghost", Manager: "dpkg", Status: "absent"}) ||
		inv.Packages[1] != (protocol.PackageInfo{Name: "openssl", Version: "3.0.13-0ubuntu3.4", Manager: "dpkg", Status: "installed"}) {
		t.Errorf("packages = %+v", inv.Packages)
	}
	if inv.Kernel == nil || inv.Kernel.Errors != 3 || len(inv.Kernel.Groups) != 1 || inv.Kernel.Groups[0].Prio != "err" ||
		!strings.HasPrefix(inv.Kernel.Groups[0].Msg, "EXT4-fs error (device vda<n>)") {
		t.Errorf("kernel = %+v", inv.Kernel)
	}

	// Every source is marked shell, each with an honest status, and nothing
	// is a blind spot on this guest.
	for _, s := range inv.Sources {
		if s.Source != shellSource {
			t.Errorf("source %+v is not marked shell", s)
		}
	}
	for area, status := range map[string]string{
		"ports": "ok", "units": "ok", "units/user-alice": "ok", "containers/podman-system": "ok",
		"containers/podman-user-alice": "ok", "containers/docker-system": "absent", "containers/podman-user": "absent",
		"containers/k8s": "absent", "vms": "absent", "packages": "ok", "kernel": "ok",
		"containers/os": "ok", "packages/containers": "ok",
	} {
		if s := sourceOf(inv, area); s == nil || s.Status != status {
			t.Errorf("source %s = %+v, want status %s", area, s, status)
		}
	}
	if !inv.Visibility.Complete {
		t.Errorf("blind spots on a guest the probe read in full: %v", inv.Visibility.BlindSpots)
	}
}

// An Alpine/OpenRC-shaped guest: busybox init beside OpenRC, apk, no
// systemctl, no container runtime. Its services are a blind spot, not an
// empty answer; its packages come from the apk database section.
func TestShellProbeAlpineGuest(t *testing.T) {
	reply := probeReply(
		psec("facts", "I 0", "H edge-alp", "M ", "K 6.6.58-0-virt", "A x86_64", "C init", "L /bin/busybox",
			"F /sbin/openrc", "D /etc/init.d", "F /etc/inittab", "F /lib/apk/db/installed", "B apk",
			"O ID=alpine", "O VERSION_ID=3.20.3", `O PRETTY_NAME="Alpine Linux v3.20"`),
		psec("passwd", "0 root", "100 nginx"),
		psec("ports", "N tcp 00000000:0050 100 2001", "N tcp 00000000:0016 0 2000",
			"S 2000 310", "S 2001 402", "S 2001 400",
			"P 310 sshd", "G 310 0::/", "P 402 nginx", "G 402 0::/", "P 400 nginx", "G 400 0::/"),
		psec("ctr", "docker.sock "),
		psec("vms"),
		psec("k8s", "crictl=", "kubectl="),
		psec("pkg.apk", "P:openssl", "V:3.3.2-r0", "").status(0),
	)
	inv := mustProbe(t, reply, CensusOpts{Packages: []string{"ghost", "openssl"}, Units: []string{"nginx.service"}})
	if o := inv.OS; o.ID != "alpine" || o.Init != "openrc" || o.Pkg != "apk" || o.Kernel != "6.6.58-0-virt" {
		t.Errorf("os = %+v", *o)
	}
	if u := sourceOf(inv, unitsArea); u == nil || u.Status != "unsupported" || !strings.Contains(u.Note, "openrc") {
		t.Errorf("units source = %+v", u)
	}
	if len(inv.Units) != 0 {
		t.Errorf("no unit row may be invented on OpenRC: %+v", inv.Units)
	}
	if len(inv.Packages) != 2 || inv.Packages[1].Version != "3.3.2-r0" || inv.Packages[1].Manager != "apk" || inv.Packages[0].Status != "absent" {
		t.Errorf("packages = %+v", inv.Packages)
	}
	if len(inv.Ports) != 2 || inv.Ports[0].Comm != "sshd" || inv.Ports[1].Comm != "nginx" || inv.Ports[1].User != "nginx" || inv.Ports[1].PID != 402 || inv.Ports[1].Unit != "" {
		t.Errorf("ports = %+v", inv.Ports)
	}
	for _, area := range []string{"containers/docker-system", "containers/podman-system"} {
		if s := sourceOf(inv, area); s == nil || s.Status != "absent" {
			t.Errorf("%s = %+v", area, s)
		}
	}
	if inv.Visibility.Complete || len(inv.Visibility.BlindSpots) != 1 || !strings.Contains(inv.Visibility.BlindSpots[0], "units: not supported on this machine") {
		t.Errorf("visibility = %+v (the one blind spot is the OpenRC services)", inv.Visibility)
	}
}

// A guest with no container runtime at all: every container area is absent
// with the reason, and the census is complete.
func TestShellProbeGuestWithoutContainers(t *testing.T) {
	reply := probeReply(
		psec("facts", "I 0", "H plain01", "K 6.1.0-28-amd64", "A x86_64", "C systemd", "D /run/systemd/system",
			"F /var/lib/dpkg/status", "B dpkg-query", "B systemctl", "O ID=debian", `O VERSION_ID="12"`),
		psec("passwd", "0 root"),
		psec("ports", "N tcp 00000000:0016 0 900", "S 900 500", "P 500 sshd", "G 500 0::/system.slice/ssh.service"),
		psec("units.running", "ssh.service loaded active running OpenBSD Secure Shell server").status(0),
		psec("units.failed").status(0),
		psec("units.show", showLines(ubuntuShow, "ssh.service")...).status(0),
		psec("ctr", "docker.sock "),
		psec("vms"),
		psec("k8s", "crictl=", "kubectl="),
	)
	inv := mustProbe(t, reply, CensusOpts{})
	if len(inv.Containers) != 0 || len(inv.Units) != 0 || inv.UnitsStock != 1 {
		t.Errorf("containers=%v units=%v stock=%d", inv.Containers, inv.Units, inv.UnitsStock)
	}
	if s := sourceOf(inv, "containers/docker-system"); s == nil || s.Status != "absent" || s.Note != "docker not installed, no socket" {
		t.Errorf("docker = %+v (the binary tier's words)", s)
	}
	if s := sourceOf(inv, "containers/podman-system"); s == nil || s.Status != "absent" || s.Note != "podman not installed, no socket" {
		t.Errorf("podman = %+v", s)
	}
	if sourceOf(inv, packagesArea) != nil || sourceOf(inv, kernelArea) != nil || inv.Kernel != nil {
		t.Error("facets that were not asked must add nothing")
	}
	if !inv.Visibility.Complete {
		t.Errorf("blind spots: %v", inv.Visibility.BlindSpots)
	}
}

// What the probe could not read is a blind spot of that guest, in the binary
// tier's words where the cause is the same — never a wrong "nothing here".
func TestShellProbeBlindSpots(t *testing.T) {
	base := []probeSec{
		psec("facts", "I 0", "H g", "C systemd", "D /run/systemd/system", "F /var/lib/dpkg/status", "B systemctl", "O ID=ubuntu", "O ID_LIKE=debian"),
		psec("passwd", "0 root", "1000 alice"),
		psec("ports"),
		psec("vms"),
		psec("k8s", "crictl=", "kubectl="),
	}
	with := func(extra ...probeSec) *protocol.InventoryInfo {
		return mustProbe(t, probeReply(append(append([]probeSec{}, base...), extra...)...), CensusOpts{Kernel: true, Packages: []string{"openssl"}})
	}

	// A docker daemon with no CLI in the guest; a podman socket with no CLI;
	// a user with rootless state and no podman to read it.
	inv := with(psec("ctr", "docker.sock /run/docker.sock", "podman.sock 1", "rundir 1000 sock"),
		psec("units.running").status(1, "Failed to connect to bus: No such file or directory"))
	for area, word := range map[string]string{
		"containers/docker-system":     "no docker CLI",
		"containers/podman-system":     "no podman CLI",
		"containers/podman-user-alice": "no podman CLI is installed to read it",
	} {
		if s := sourceOf(inv, area); s == nil || s.Status != "denied" || !strings.Contains(s.Note, word) {
			t.Errorf("%s = %+v", area, s)
		}
	}
	if s := sourceOf(inv, unitsArea); s == nil || s.Status != "error" || !strings.Contains(s.Note, "Failed to connect to bus") {
		t.Errorf("units = %+v", s)
	}
	// dpkg manages the machine but its query tool is not there: an error,
	// not "absent" rows.
	if s := sourceOf(inv, packagesArea); s == nil || s.Status != "error" || len(inv.Packages) != 0 {
		t.Errorf("packages = %+v rows=%v", s, inv.Packages)
	}
	// The kernel section never came: an error, never "0 errors".
	if s := sourceOf(inv, kernelArea); s == nil || s.Status != "error" || inv.Kernel != nil {
		t.Errorf("kernel = %+v brief=%v", s, inv.Kernel)
	}
	if inv.Visibility.Complete || len(inv.Visibility.BlindSpots) < 6 {
		t.Errorf("visibility = %+v", inv.Visibility)
	}

	// A rootless podman that cannot enter its user namespace: the binary
	// tier would read the store; this tier says it cannot.
	inv = with(psec("ctr", "docker.sock ", "podman.cli 1", "rundir 1000 state"),
		psec("ctr.podman").status(0),
		psec("ctr.rootless 1000").status(125, "cannot clone: Operation not permitted", "Error: cannot re-exec process"))
	if s := sourceOf(inv, "containers/podman-user-alice"); s == nil || s.Status == "ok" || !strings.Contains(s.Note, "cannot clone") || !strings.Contains(s.Note, "--deploy") {
		t.Errorf("userns failure = %+v", s)
	}
	// A command that timed out in the guest.
	inv = with(psec("ctr", "docker.sock /run/docker.sock", "docker.cli 1"), psec("ctr.docker").status(124))
	if s := sourceOf(inv, "containers/docker-system"); s == nil || s.Status != "error" || !strings.Contains(s.Note, "timed out") {
		t.Errorf("timeout = %+v", s)
	}
	// A section cut at its cap is not a complete answer for its area.
	cut := psec("ctr.podman", strings.Split(podmanRootfulPS, "\n")...).status(0)
	cut.cut = 50000
	inv = with(psec("ctr", "docker.sock ", "podman.cli 1"), cut)
	if s := sourceOf(inv, "containers/podman-system"); s == nil || s.Status != "error" || !strings.Contains(s.Note, "cut") || len(inv.Containers) != 0 {
		t.Errorf("a capped section became rows: %+v containers=%v", s, inv.Containers)
	}
	// A guest that is itself a hypervisor: detected, not censused.
	inv = mustProbe(t, probeReply(base[0], base[1], base[2], psec("ctr", "docker.sock "),
		psec("vms", "sock /run/libvirt/libvirt-sock", "qemu 1"), base[4]), CensusOpts{})
	if s := sourceOf(inv, "vms"); s == nil || s.Status != "detected" || !strings.Contains(s.Note, "--deploy") {
		t.Errorf("nested hypervisor = %+v", s)
	}
	if inv.Visibility.Complete {
		t.Error("a nested hypervisor's guests are a blind spot of this tier")
	}
}

// Parity: the shell tier and the binary tier, fed the same text, produce the
// same units, containers, packages and machine facts — and, for ports, the
// rows the binary tier's rules give. Only `source` differs.
func TestShellTierMatchesBinaryTier(t *testing.T) {
	shell := mustProbe(t, ubuntuProbe(), ubuntuAsk)

	// --- units: collectUnits against a systemctl that answers as the real
	// one does (show: one block per asked unit, in order).
	systemctl := func(name string, args ...string) (string, string, error) {
		if name != "systemctl" {
			return "", "not found", errors.New("not found")
		}
		running, failed, show := ubuntuRunning, ubuntuFailed, ubuntuShow
		if len(args) > 1 && args[0] == "--user" {
			if args[1] != "--machine=alice@" {
				return "", "Access denied", errors.New("exit status 1")
			}
			running, failed, show, args = aliceRunning, "", aliceShow, args[2:]
		}
		line := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(line, "list-units --type=service --state=running"):
			return running + "\n", "", nil
		case strings.HasPrefix(line, "list-units --state=failed"):
			return failed + "\n", "", nil
		case args[0] == "show":
			var blocks []string
			after := false
			for _, a := range args {
				if after {
					blocks = append(blocks, show[a])
				}
				after = after || a == "--"
			}
			return strings.Join(blocks, "\n\n") + "\n", "", nil
		}
		return "", "unknown", errors.New("unknown")
	}
	binary := &protocol.InventoryInfo{OS: &protocol.OSInfo{Init: "systemd", Pkg: "dpkg"}}
	collectUnits(binary, systemctl, false, true, func(uid string) string { return map[string]string{"1000": "alice"}[uid] }, ubuntuNamed)
	if !reflect.DeepEqual(shell.Units, binary.Units) {
		t.Errorf("units differ:\n shell  %+v\n binary %+v", shell.Units, binary.Units)
	}
	if shell.UnitsStock != binary.UnitsStock {
		t.Errorf("units_stock: shell %d, binary %d", shell.UnitsStock, binary.UnitsStock)
	}

	// --- containers: the CLI tier's parser over the same `ps` lines.
	rootful, alice := parseCLIContainers(podmanRootfulPS, "podman", "system"), parseCLIContainers(podmanAlicePS, "podman", "user")
	applyCtrStates(rootful, parseInspectLines(podmanRootfulInspect))
	applyCtrStates(alice, parseInspectLines(podmanAliceInspect))
	want := append(rootful, withOwner(alice, "alice")...)
	// …and each image's facts: the in-process reader over a root holding
	// the same files the script read.
	images := map[string]*dirCtrRoot{
		"redis": ctrRootFixture(t, map[string]string{"etc/os-release": "ID=alpine\nVERSION_ID=3.20.3\n", "lib/apk/db/installed": "P:openssl\nV:3.3.2-r0\n\n"}),
		"web1":  ctrRootFixture(t, map[string]string{"etc/os-release": "ID=alpine\nVERSION_ID=3.21.0\n", "lib/apk/db/installed": "P:openssl\nV:3.3.2-r1\n\n"}),
	}
	for i := range want {
		if root := images[want[i].Name]; root != nil && want[i].State == "running" {
			f, err := containerFacts(root, ubuntuAsk.Packages)
			if err != nil {
				t.Fatal(err)
			}
			want[i].OS, want[i].Packages = f.os, f.packages
		}
	}
	if !reflect.DeepEqual(shell.Containers, want) {
		t.Errorf("containers differ:\n shell  %+v\n binary %+v", shell.Containers, want)
	}

	// --- packages: gatherPackages against a dpkg-query that answers alike.
	gatherPackages(binary, ubuntuAsk.Packages, func(name string, args ...string) (string, string, error) {
		if name != "dpkg-query" {
			return "", "", errors.New("unexpected " + name)
		}
		return ubuntuDpkg + "\n", "dpkg-query: no packages found matching ghost\n", errors.New("exit status 1")
	}, "/")
	if !reflect.DeepEqual(shell.Packages, binary.Packages) {
		t.Errorf("packages differ:\n shell  %+v\n binary %+v", shell.Packages, binary.Packages)
	}

	// --- machine facts: the same detector over a directory with the same
	// artifacts (arch is uname's, not a file).
	fromDir := detectOS(osFixture(t, map[string]string{
		"etc/os-release":      "PRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\nVERSION_ID=\"24.04\"\nID=ubuntu\nID_LIKE=debian\n",
		"run/systemd/system/": "", "etc/init.d/": "", "proc/1/comm": "systemd\n",
		"proc/sys/kernel/osrelease": "6.8.0-88-generic\n", "var/lib/dpkg/status": "",
	}), func(string) bool { return false })
	fromDir.Arch = shell.OS.Arch
	if *shell.OS != *fromDir {
		t.Errorf("machine facts differ:\n shell  %+v\n binary %+v", *shell.OS, *fromDir)
	}

	// --- ports: the binary tier reads the same /proc/net rows through
	// procfs (Linux only, so not runnable here); these are the rows its
	// rules give — address as net.IP prints the kernel's words, the highest
	// pid on a shared socket, unit and origin from the cgroup, vm from a
	// machine scope, sorted by port, protocol and address.
	wantPorts := []protocol.PortInfo{
		{Proto: "tcp", Addr: "0.0.0.0", Port: 22, UID: 0, User: "root", PID: 812, Comm: "sshd", Unit: "ssh.service", Origin: "unit"},
		{Proto: "tcp6", Addr: "::", Port: 22, UID: 0, User: "root", PID: 812, Comm: "sshd", Unit: "ssh.service", Origin: "unit"},
		{Proto: "tcp", Addr: "127.0.0.53", Port: 53, UID: 101, User: "systemd-resolve", PID: 640, Comm: "systemd-resolve", Unit: "systemd-resolved.service", Origin: "unit"},
		{Proto: "udp", Addr: "127.0.0.53", Port: 53, UID: 101, User: "systemd-resolve", PID: 640, Comm: "systemd-resolve", Unit: "systemd-resolved.service", Origin: "unit"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 4444, UID: 0, User: "root", PID: 1500, Comm: "nc", Unit: "metrics-agent.service", Origin: "unit"},
		{Proto: "tcp6", Addr: "::1", Port: 6379, UID: 4242, User: "4242", PID: 3000, Comm: "app with space", Unit: "session-9.scope", Origin: "session"},
		{Proto: "tcp", Addr: "0.0.0.0", Port: 8080, UID: 1000, User: "alice", PID: 2210, Comm: "rootlessport", Unit: "web1.service", Origin: "user-unit"},
		{Proto: "udp", Addr: "0.0.0.0", Port: 8472, UID: 0, User: "root"},
	}
	if !reflect.DeepEqual(shell.Ports, wantPorts) {
		t.Errorf("ports differ:\n shell  %+v\n binary %+v", shell.Ports, wantPorts)
	}

	// --- the kernel brief: the same reduction of the same report.
	r, err := ParseKernelShell("R 1500 1500 0 1\nS journal\nT 3 0\nG 3\t3\t0\t1764580000000000\t1764583600000000\tEXT4-fs error (device vda<n>): ext<n>_lookup:<n>: inode #<n>\tEXT4-fs error (device vda1): ext4_lookup:1855: inode #2", 3, time.Time{})
	if err != nil || !reflect.DeepEqual(shell.Kernel, BriefKernel(r)) {
		t.Errorf("kernel brief differs: %+v vs %+v (%v)", shell.Kernel, r, err)
	}
}

func sortedAreas(inv *protocol.InventoryInfo) []string {
	var a []string
	for _, s := range inv.Sources {
		a = append(a, s.Area)
	}
	sort.Strings(a)
	return a
}

// One source per area, no area reported twice by the probe.
func TestShellProbeSourcesAreUnique(t *testing.T) {
	areas := sortedAreas(mustProbe(t, ubuntuProbe(), ubuntuAsk))
	for i := 1; i < len(areas); i++ {
		if areas[i] == areas[i-1] {
			t.Errorf("area %s reported twice: %v", areas[i], areas)
		}
	}
}

// fuzzNoParserFault fails on the error shellProbeCensus returns when one of
// its parsers panicked. The census recovers such a panic so that it costs
// one guest and not the daemon; it is still a bug, and to a fuzz target it
// is the finding.
func fuzzNoParserFault(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), "a fault in hauntty's parser") {
		t.Fatalf("a parser panicked on a guest's reply: %v", err)
	}
}

// FuzzShellProbeCensus runs a whole reply through the census the shell tier
// builds from it: the framing, then every per-section parser (units,
// containers, packages, ports, the kernel brief, health). A guest's text
// must never fault a parser, and a reply that is refused yields no census
// at all, never a partial one.
func FuzzShellProbeCensus(f *testing.F) {
	full := ubuntuProbe()
	f.Add(full, true, true)
	f.Add(full, false, false)
	f.Add(full[:len(full)/3], true, false)
	f.Add(probeReply(psec("facts", "I 0", "H node01", "C systemd", "B systemctl", "O ID=debian"), psec("passwd", "0 root"), psec("ports")), false, true)
	f.Add(probeReply(psec("facts", "I 0", "H app01", "O ID=debian"), psec("passwd", "0 root"),
		psec("ports", `Q tcp LISTEN 0 128 [::]:22 [::]:* users:(("sshd",pid=9,fd=4)) ino:4423245 sk:10b4 cgroup:/ v6only:1 <->`,
			`Q udp UNCONN 0 0 127.0.0.53%lo:53 0.0.0.0:* users:(("resolved",pid=11,fd=5)) uid:991 ino:4440864 sk:10b5 <->`,
			"S 4423245 9", "S 4440864 11", "P 9 sshd", "G 9 0::/init.scope", "G 11 0::/system.slice/systemd-resolved.service")), false, false)
	f.Add(probeReply(psec("facts", "I 1000")), true, true)
	f.Add(probeReply(psec("facts")), false, false)
	f.Add(probeFailed+" no awk in this guest\n", false, false)

	f.Fuzz(func(t *testing.T, reply string, kernel, health bool) {
		o := CensusOpts{NestDepth: 1, Kernel: kernel, Health: health, Packages: []string{"openssl"}, Units: []string{"ssh.service"}}
		inv, err := shellProbeCensus(reply, o, nil)
		fuzzNoParserFault(t, err)
		if err != nil {
			if inv != nil {
				t.Fatalf("a refused reply produced a census: %v", err)
			}
			return
		}
		if inv == nil {
			t.Fatal("an accepted reply produced no census and no error")
		}
		// An accepted reply is a complete frame (FuzzParseProbe) that also
		// carries the machine facts.
		if _, perr := parseProbe(reply); perr != nil {
			t.Fatalf("a census was built from a reply the framing refuses: %v", perr)
		}
		if inv.Access == nil || inv.TakenAt == "" {
			t.Fatalf("census without its vantage or its time: %+v", inv)
		}
		for _, s := range inv.Sources {
			if s.Area == "" || s.Status == "" {
				t.Fatalf("a probe recorded no area or no status: %+v", s)
			}
		}
	})
}

// A fault in any parser a guest's reply can reach is that guest's blind
// spot, not the end of the process. The runner stands in for such a fault.
func TestAParserFaultOnAGuestReplyIsAnErrorNotAPanic(t *testing.T) {
	fault := func(name string, args ...string) (string, string, error) {
		panic("index out of range [0] with length 0")
	}
	reply := probeReply(
		psec("facts", "I 0", "H h", "C systemd", "B systemctl", "O ID=debian"),
		psec("k8s", "crictl=/usr/bin/crictl", "kubectl=/usr/bin/kubectl", "/run/crio/crio.sock", "/var/lib/kubelet/config.yaml", "/etc/kubernetes/admin.conf"))
	called := false
	inv, err := shellProbeCensus(reply, CensusOpts{}, func(name string, args ...string) (string, string, error) {
		called = true
		return fault(name, args...)
	})
	if !called {
		t.Fatal("this reply no longer reaches the runner, so the test proves nothing: pick a reply that does")
	}
	if err == nil || inv != nil || !strings.Contains(err.Error(), "could not be parsed") {
		t.Fatalf("census %v, err %v; want the fault reported as the reply's error", inv != nil, err)
	}
}
