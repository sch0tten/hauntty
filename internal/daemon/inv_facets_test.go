package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestPortUserFromPasswd(t *testing.T) {
	names := passwdNamesFrom("root:x:0:0:root:/root:/bin/bash\n# a comment\nmetrics:x:997:997::/var/lib/metrics:/usr/sbin/nologin\n" +
		"alice:x:1000:1000:Alice:/home/alice:/bin/zsh\ntoor:x:0:0::/root:/bin/sh\nbroken-line\n")
	if names[0] != "root" || names[997] != "metrics" || names[1000] != "alice" {
		t.Fatalf("names = %v (the first entry of a uid wins)", names)
	}
	lookup := func(uid int) string {
		if n, ok := names[uid]; ok {
			return n
		}
		return fmt.Sprint(uid)
	}
	ports := []protocol.PortInfo{{Port: 22, UID: 0}, {Port: 9100, UID: 997}, {Port: 8080, UID: 4242}}
	stampPortUsers(ports, lookup)
	if ports[0].User != "root" || ports[1].User != "metrics" || ports[2].User != "4242" {
		t.Errorf("users = %q %q %q (an unknown uid falls back to the number)", ports[0].User, ports[1].User, ports[2].User)
	}
	// The real lookup never returns "" either.
	if got := portUserName()(2147483000); got != "2147483000" {
		t.Errorf("portUserName for a uid with no entry = %q", got)
	}
}

const systemctlShowFixture = `Id=mariadb.service
LoadState=loaded
ActiveState=active
SubState=running
UnitFileState=enabled
Description=MariaDB 10.11 database server

Id=logrotate.service
LoadState=loaded
ActiveState=failed
SubState=failed
UnitFileState=static
Description=Rotate log files

Id=metrics-agent.service
LoadState=loaded
ActiveState=inactive
SubState=dead
UnitFileState=disabled
Description=Metrics agent = the fix

Id=ghost.service
LoadState=not-found
ActiveState=inactive
SubState=dead
Description=ghost.service
`

func TestParseUnitShow(t *testing.T) {
	blocks := parseUnitShow(systemctlShowFixture)
	if len(blocks) != 4 {
		t.Fatalf("parsed %d blocks: %+v", len(blocks), blocks)
	}
	if b := blocks[2]; b.ID != "metrics-agent.service" || b.Active != "inactive" || b.Sub != "dead" || b.FileState != "disabled" || b.Desc != "Metrics agent = the fix" {
		t.Errorf("block = %+v (a value may hold '=')", b)
	}
	if blocks[3].Load != "not-found" || blocks[3].FileState != "" {
		t.Errorf("absent unit block = %+v", blocks[3])
	}
}

func TestParseDpkgQuery(t *testing.T) {
	out := "openssl\topenssl\t3.0.13-0ubuntu3.4\tii \n" +
		"libssl3t64\tlibssl3t64:amd64\t3.0.13-0ubuntu3.4\tii \n" +
		"nginx-common\tnginx-common\t1.24.0-2ubuntu7\trc \n" + // removed, config files left
		"held\theld\t1.0\thi \n" +
		"half\thalf\t2.0\tiU \n" + // unpacked, not installed
		"dpkg-query: no packages found matching ghost\n"
	m := parseDpkgQuery(out)
	if got := m["openssl"]; len(got) != 1 || got[0] != "3.0.13-0ubuntu3.4" {
		t.Errorf("openssl = %v", got)
	}
	if m["libssl3t64"] == nil || m["libssl3t64:amd64"] == nil {
		t.Errorf("a multi-arch package answers to both its names: %v", m)
	}
	if m["held"] == nil {
		t.Errorf("a held package is installed: %v", m)
	}
	for _, absent := range []string{"nginx-common", "half", "ghost"} {
		if m[absent] != nil {
			t.Errorf("%s must not count as installed: %v", absent, m[absent])
		}
	}
}

func TestParseRpmQuery(t *testing.T) {
	out := "openssl\t3.0.7-27.el9\npackage ghost is not installed\nkernel\t5.14.0-427.el9\nkernel\t5.14.0-503.el9\n"
	m := parseRpmQuery(out)
	if got := m["openssl"]; len(got) != 1 || got[0] != "3.0.7-27.el9" {
		t.Errorf("openssl = %v", got)
	}
	if got := m["kernel"]; len(got) != 2 {
		t.Errorf("several installed instances are all kept: %v", got)
	}
	if len(m) != 2 {
		t.Errorf("a 'not installed' line is not a package: %v", m)
	}
}

func TestParseApkInstalled(t *testing.T) {
	db := "C:Q1abc=\nP:musl\nV:1.2.5-r0\nA:x86_64\nT:the musl c library\n\n" +
		"C:Q1def=\nP:openssl\nV:3.3.2-r0\nA:x86_64\nD:so:libcrypto.so.3\n\n" +
		"P:busybox\nV:1.36.1-r29\n"
	m := parseApkInstalled(db)
	if m["openssl"][0] != "3.3.2-r0" || m["musl"][0] != "1.2.5-r0" || m["busybox"][0] != "1.36.1-r29" || len(m) != 3 {
		t.Errorf("apk db = %v (the last record needs no trailing blank line)", m)
	}
}

func TestParsePacmanQuery(t *testing.T) {
	m := parsePacmanQuery("openssl 3.3.2-1\nlinux 6.11.5.arch1-1\n")
	if m["openssl"][0] != "3.3.2-1" || m["linux"][0] != "6.11.5.arch1-1" || len(m) != 2 {
		t.Errorf("pacman = %v", m)
	}
}

// gatherPackages dispatches on the machine's manager and records how it read.
func TestGatherPackagesByManager(t *testing.T) {
	var ran []string
	runner := func(name string, args ...string) (string, string, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		switch name {
		case "dpkg-query":
			return "openssl\topenssl\t3.0.13-0ubuntu3\tii \n", "dpkg-query: no packages found matching ghost\n", errors.New("exit status 1")
		case "rpm":
			return "openssl\t3.0.7-27.el9\npackage ghost is not installed\n", "", errors.New("exit status 1")
		case "pacman":
			return "openssl 3.3.2-1\n", "error: package 'ghost' was not found\n", errors.New("exit status 1")
		}
		return "", "", errors.New("unexpected")
	}
	names := []string{"ghost", "openssl"}
	for mgr, source := range map[string]string{"dpkg": "dpkg-query", "rpm": "rpm", "pacman": "pacman"} {
		inv := &protocol.InventoryInfo{OS: &protocol.OSInfo{Pkg: mgr}}
		gatherPackages(inv, names, runner, "/")
		if len(inv.Packages) != 2 {
			t.Fatalf("%s: packages = %+v (sources %+v)", mgr, inv.Packages, inv.Sources)
		}
		if p := inv.Packages[0]; p.Name != "ghost" || p.Status != "absent" || p.Version != "" || p.Manager != mgr {
			t.Errorf("%s: absent package = %+v", mgr, p)
		}
		if p := inv.Packages[1]; p.Name != "openssl" || p.Status != "installed" || p.Version == "" || p.Manager != mgr {
			t.Errorf("%s: installed package = %+v", mgr, p)
		}
		if s := inv.Sources[0]; s.Area != packagesArea || s.Source != source || s.Status != "ok" {
			t.Errorf("%s: source = %+v", mgr, s)
		}
	}
	for _, cmd := range ran {
		if strings.Contains(cmd, "install") || strings.Contains(cmd, "update") || strings.Contains(cmd, "sudo") {
			t.Errorf("a package query must only read: %q", cmd)
		}
	}

	// apk: the installed database is read as a file — nothing is run.
	ran = nil
	root := osFixture(t, map[string]string{"lib/apk/db/installed": "P:openssl\nV:3.3.2-r0\n\n"})
	inv := &protocol.InventoryInfo{OS: &protocol.OSInfo{Pkg: "apk"}}
	gatherPackages(inv, names, runner, root)
	if len(ran) != 0 || inv.Packages[1].Version != "3.3.2-r0" || inv.Packages[0].Status != "absent" || inv.Sources[0].Source != "apk-db" {
		t.Errorf("apk: ran=%v packages=%+v sources=%+v", ran, inv.Packages, inv.Sources)
	}

	// No known manager: unsupported — a blind spot — and no rows that would
	// read as "absent".
	inv = &protocol.InventoryInfo{OS: &protocol.OSInfo{Pkg: ""}}
	gatherPackages(inv, names, runner, "/")
	protocol.BuildVisibility(inv)
	if len(inv.Packages) != 0 || inv.Sources[0].Status != "unsupported" || inv.Visibility.Complete {
		t.Errorf("no manager: packages=%+v sources=%+v visibility=%+v", inv.Packages, inv.Sources, inv.Visibility)
	}

	// The manager's tool failing outright is an error, not "all absent".
	inv = &protocol.InventoryInfo{OS: &protocol.OSInfo{Pkg: "rpm"}}
	gatherPackages(inv, names, func(string, ...string) (string, string, error) {
		return "", "error: rpmdb open failed", errors.New("exit status 1")
	}, "/")
	if len(inv.Packages) != 0 || inv.Sources[0].Status != "error" {
		t.Errorf("rpm db failure: packages=%+v sources=%+v", inv.Packages, inv.Sources)
	}

	// Nothing asked, nothing recorded.
	inv = &protocol.InventoryInfo{OS: &protocol.OSInfo{Pkg: "dpkg"}}
	gatherPackages(inv, nil, runner, "/")
	if len(inv.Sources) != 0 {
		t.Errorf("no --pkg must add no source: %+v", inv.Sources)
	}
}

func TestBriefKernel(t *testing.T) {
	r := &protocol.KernelReport{Total: 4012, Injected: 12, RingWrapped: true, GroupsTruncated: 3}
	for i := 0; i < 8; i++ {
		r.Groups = append(r.Groups, protocol.KernelGroup{Pattern: fmt.Sprintf("nvme nvme<n>: I/O error %d", i), Count: 100 - i,
			Priority: "err", UserspaceInjected: i == 1, Sample: "nvme nvme0: I/O error"})
	}
	b := BriefKernel(r)
	if b.Errors != 4000 || b.Injected != 12 || !b.RingWrapped {
		t.Errorf("brief = %+v (errors counts what the KERNEL logged)", b)
	}
	if len(b.Groups) != 5 || b.GroupsTruncated != 3+3 {
		t.Errorf("groups = %d, truncated = %d (5 listed at most)", len(b.Groups), b.GroupsTruncated)
	}
	if g := b.Groups[1]; g.Msg != "nvme nvme<n>: I/O error 1" || g.Count != 99 || g.Prio != "err" || !g.UserspaceInjected {
		t.Errorf("group = %+v", g)
	}
	// A clean machine has an empty list, never null.
	if c := BriefKernel(&protocol.KernelReport{}); c.Groups == nil || c.Errors != 0 {
		t.Errorf("clean brief = %+v", c)
	}
}

// --kernel reuses the kernel report; an unreadable log is a blind spot,
// never "0 errors".
func TestGatherKernelBrief(t *testing.T) {
	saved := kernelSelf
	t.Cleanup(func() { kernelSelf = saved })

	kernelSelf = func(prio int, since time.Time, noSudo bool) *protocol.KernelReport {
		if prio != 3 || !since.IsZero() {
			t.Errorf("the brief is this boot, err and worse: prio=%d since=%v", prio, since)
		}
		return &protocol.KernelReport{Source: "journal", Total: 2, Groups: []protocol.KernelGroup{{Pattern: "EXT4-fs error", Count: 2, Priority: "crit"}}}
	}
	inv := &protocol.InventoryInfo{}
	gatherKernelBrief(inv, false)
	if inv.Kernel == nil || inv.Kernel.Errors != 2 || inv.Sources[0].Area != kernelArea || inv.Sources[0].Source != "journal" || inv.Sources[0].Status != "ok" {
		t.Fatalf("kernel=%+v sources=%+v", inv.Kernel, inv.Sources)
	}

	kernelSelf = func(int, time.Time, bool) *protocol.KernelReport {
		return &protocol.KernelReport{Source: "none", ErrorCode: "kernel_log_unreadable", Error: "neither the journal nor dmesg could be read"}
	}
	inv = &protocol.InventoryInfo{}
	gatherKernelBrief(inv, true)
	protocol.BuildVisibility(inv)
	if inv.Kernel != nil || inv.Sources[0].Status != "error" || inv.Visibility.Complete {
		t.Errorf("unreadable log: kernel=%+v sources=%+v visibility=%+v", inv.Kernel, inv.Sources, inv.Visibility)
	}
}
