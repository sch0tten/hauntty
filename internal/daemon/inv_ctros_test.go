package daemon

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Per-container OS and packages, read out-of-band.

// dirCtrRoot is a ctrRoot over a fixture directory. Symlinks are resolved
// INSIDE the directory, as openat2(RESOLVE_IN_ROOT) resolves them.
type dirCtrRoot struct {
	dir    string
	denied bool
}

func (r *dirCtrRoot) resolve(rel string) (string, error) {
	if r.denied {
		return "", fs.ErrPermission
	}
	cur := filepath.Clean("/" + rel)
	for i := 0; i < 10; i++ {
		full := filepath.Join(r.dir, cur)
		st, err := os.Lstat(full)
		if err != nil {
			return "", fs.ErrNotExist
		}
		if st.Mode()&os.ModeSymlink == 0 {
			return full, nil
		}
		target, err := os.Readlink(full)
		if err != nil {
			return "", fs.ErrNotExist
		}
		if filepath.IsAbs(target) {
			cur = filepath.Clean(target)
		} else {
			cur = filepath.Clean(filepath.Join(filepath.Dir(cur), target))
		}
	}
	return "", fs.ErrNotExist
}

func (r *dirCtrRoot) open(rel string) (io.ReadCloser, error) {
	p, err := r.resolve(rel)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	return os.Open(p)
}

func (r *dirCtrRoot) exists(rel string) bool {
	_, err := r.resolve(rel)
	return err == nil
}

func ctrRootFixture(t *testing.T, files map[string]string) *dirCtrRoot {
	t.Helper()
	return &dirCtrRoot{dir: osFixture(t, files)}
}

const idA = "3f2a9c0d11aa4bd0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718"
const idB = "9b1c7e2f44bb00112233445566778899aabbccddeeff00112233445566778899"

// cgroup path → container id, for every runtime's path shape.
func TestContainerIDsInCgroup(t *testing.T) {
	for name, tt := range map[string]struct {
		cgroup string
		want   []string
	}{
		"podman rootful, systemd":  {"0::/machine.slice/libpod-" + idA + ".scope/container", []string{idA}},
		"podman rootless, systemd": {"0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-" + idA + ".scope/container", []string{idA}},
		"podman, cgroupfs":         {"0::/libpod_parent/libpod-" + idA, []string{idA}},
		// A quadlet (cgroups=split): the unit's cgroup holds conmon, the
		// container's processes are in libpod-payload-<id> under it.
		"podman quadlet, split":        {"0::/system.slice/redis.service/libpod-payload-" + idA, []string{idA}},
		"podman quadlet's conmon":      {"0::/system.slice/redis.service", nil},
		"docker, systemd":              {"0::/system.slice/docker-" + idA + ".scope", []string{idA}},
		"docker, cgroupfs":             {"0::/docker/" + idA, []string{idA}},
		"docker, cgroup v1":            {"12:pids:/docker/" + idA + "\n11:memory:/docker/" + idA + "\n1:name=systemd:/docker/" + idA, []string{idA}},
		"cri-containerd":               {"0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod7c2f1a90_1d2e_4f3a_8b4c_5d6e7f8091a2.slice/cri-containerd-" + idA + ".scope", []string{idA}},
		"cri-o":                        {"0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod1.slice/crio-" + idA + ".scope", []string{idA}},
		"kubelet, cgroupfs":            {"0::/kubepods/burstable/pod7c2f1a90-1d2e-4f3a-8b4c-5d6e7f8091a2/" + idA, []string{idA}},
		"systemd inside the container": {"0::/machine.slice/libpod-" + idA + ".scope/container/system.slice/nginx.service", []string{idA}},
		"a container in a container":   {"0::/machine.slice/libpod-" + idA + ".scope/container/libpod-" + idB + ".scope/container", []string{idA, idB}},
		// The monitor is a HOST process: its cgroup names the id and must
		// yield nothing, or the "container's os" would be the host's.
		"podman conmon":      {"0::/machine.slice/libpod-conmon-" + idA + ".scope", nil},
		"cri-o conmon":       {"0::/kubepods.slice/crio-conmon-" + idA + ".scope", nil},
		"conmon, cgroupfs":   {"0::/libpod_parent/libpod-" + idA + "/conmon", nil},
		"a host service":     {"0::/system.slice/ssh.service", nil},
		"a session scope":    {"0::/user.slice/user-1000.slice/session-3.scope", nil},
		"a short hex name":   {"0::/system.slice/docker-" + idA[:12] + ".scope", nil},
		"uppercase is no id": {"0::/docker/" + strings.ToUpper(idA), nil},
		"the root cgroup":    {"0::/", nil},
	} {
		if got := containerIDsInCgroup(tt.cgroup); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: ids = %v, want %v", name, got, tt.want)
		}
	}
	// The lowest pid in a container's cgroup is its process.
	low := lowestPIDs(map[int]string{
		4100: "0::/machine.slice/libpod-" + idA + ".scope/container",
		4050: "0::/machine.slice/libpod-" + idA + ".scope/container",
		4000: "0::/machine.slice/libpod-conmon-" + idA + ".scope",
		900:  "0::/system.slice/ssh.service",
		5200: "0::/system.slice/docker-" + idB + ".scope",
	})
	if !reflect.DeepEqual(low, map[string]int{idA: 4050, idB: 5200}) {
		t.Errorf("lowest pids = %v", low)
	}
}

// The script's awk makes the same mapping as the Go code, over the same
// `grep -H` lines.
func TestCgroupAwkMatchesGo(t *testing.T) {
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("no awk")
	}
	cgroups := map[int]string{
		4100: "0::/machine.slice/libpod-" + idA + ".scope/container",
		4050: "0::/machine.slice/libpod-" + idA + ".scope/container/system.slice/x.service",
		4000: "0::/machine.slice/libpod-conmon-" + idA + ".scope",
		900:  "0::/system.slice/ssh.service",
		5200: "12:pids:/docker/" + idB + "\n1:name=systemd:/docker/" + idB,
		5100: "0::/kubepods/burstable/podabc/" + idB,
		77:   "0::/libpod_parent/libpod-" + idB + "/conmon",
		3000: "0::/system.slice/redis.service/libpod-payload-" + idA,
		2900: "0::/system.slice/redis.service",
	}
	var in strings.Builder
	for pid, text := range cgroups {
		for _, l := range strings.Split(text, "\n") {
			in.WriteString("/proc/" + strconv.Itoa(pid) + "/cgroup:" + l + "\n")
		}
	}
	cmd := exec.Command("awk", ctrCgroupAwk)
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("awk: %v", err)
	}
	got := parseCtrPIDLines(strings.Split(strings.TrimSpace(string(out)), "\n"))
	if want := lowestPIDs(cgroups); !reflect.DeepEqual(got, want) {
		t.Errorf("awk %v, go %v", got, want)
	}
}

const debianStatus = `Package: libssl3
Status: install ok installed
Architecture: amd64
Version: 3.0.15-1~deb12u1
Description: Secure Sockets Layer toolkit - shared libraries
 This package is part of the OpenSSL project's implementation.

Package: openssl
Status: install ok installed
Architecture: amd64
Version: 3.0.15-1~deb12u1

Package: curl
Status: deinstall ok config-files
Architecture: amd64
Version: 7.88.1-10

Package: halfway
Status: install ok half-installed
Version: 1.0
`

func TestParseDpkgStatus(t *testing.T) {
	got := parseDpkgStatus(strings.NewReader(debianStatus), []string{"openssl", "libssl3:amd64", "curl", "halfway", "ghost"}, false)
	want := map[string][]string{"openssl": {"3.0.15-1~deb12u1"}, "libssl3:amd64": {"3.0.15-1~deb12u1"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dpkg status = %v, want %v (config-files and half-installed are not installed)", got, want)
	}
	// A distroless status.d file is one stanza, with or without a Status line.
	if got := parseDpkgStatus(strings.NewReader("Package: openssl\nVersion: 3.0.11-1~deb12u2\nArchitecture: amd64\n"), []string{"openssl"}, true); got["openssl"][0] != "3.0.11-1~deb12u2" {
		t.Errorf("status.d stanza = %v", got)
	}
}

// The image facts, from fixture roots: Debian, Alpine, a scratch image,
// distroless, an rpm image, and symlinks that must stay inside the root.
func TestContainerFacts(t *testing.T) {
	pkgs := []string{"ghost", "openssl"}
	rows := func(mgr string, ghost, openssl protocol.PackageInfo) []protocol.PackageInfo {
		ghost.Name, ghost.Manager, openssl.Name, openssl.Manager = "ghost", mgr, "openssl", mgr
		return []protocol.PackageInfo{ghost, openssl}
	}
	for name, tt := range map[string]struct {
		files       map[string]string
		os          protocol.ContainerOS
		packages    []protocol.PackageInfo
		unsupported bool
	}{
		"python:3.12-slim (debian; os-release a relative link, as Debian ships it)": {
			files: map[string]string{"usr/lib/os-release": "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n",
				"etc/os-release": "->../usr/lib/os-release", "var/lib/dpkg/status": debianStatus},
			os:       protocol.ContainerOS{ID: "debian", VersionID: "12", Pkg: "dpkg"},
			packages: rows("dpkg", protocol.PackageInfo{Status: "absent"}, protocol.PackageInfo{Status: "installed", Version: "3.0.15-1~deb12u1"}),
		},
		"redis:7-alpine": {
			files:    map[string]string{"etc/os-release": "ID=alpine\nVERSION_ID=3.20.3\n", "lib/apk/db/installed": "P:musl\nV:1.2.5-r0\n\nP:openssl\nV:3.3.2-r0\n\n"},
			os:       protocol.ContainerOS{ID: "alpine", VersionID: "3.20.3", Pkg: "apk"},
			packages: rows("apk", protocol.PackageInfo{Status: "absent"}, protocol.PackageInfo{Status: "installed", Version: "3.3.2-r0"}),
		},
		"scratch: no os-release, no database": {
			files:       map[string]string{"app": "binary"},
			os:          protocol.ContainerOS{ID: "unknown"},
			packages:    rows("", protocol.PackageInfo{Status: "unsupported"}, protocol.PackageInfo{Status: "unsupported"}),
			unsupported: true,
		},
		"distroless: status.d, one file per package": {
			files: map[string]string{"etc/os-release": "ID=debian\nVERSION_ID=\"12\"\n",
				"var/lib/dpkg/status.d/openssl": "Package: openssl\nVersion: 3.0.11-1~deb12u2\nArchitecture: amd64\n"},
			os:       protocol.ContainerOS{ID: "debian", VersionID: "12", Pkg: "dpkg"},
			packages: rows("dpkg", protocol.PackageInfo{Status: "absent"}, protocol.PackageInfo{Status: "installed", Version: "3.0.11-1~deb12u2"}),
		},
		"ubi9: rpm is recorded as unsupported, never as absent": {
			files:       map[string]string{"etc/os-release": "ID=\"rhel\"\nVERSION_ID=\"9.4\"\n", "var/lib/rpm/rpmdb.sqlite": "SQLite format 3"},
			os:          protocol.ContainerOS{ID: "rhel", VersionID: "9.4", Pkg: "rpm"},
			packages:    rows("rpm", protocol.PackageInfo{Status: "unsupported"}, protocol.PackageInfo{Status: "unsupported"}),
			unsupported: true,
		},
		"an ABSOLUTE os-release link points into the image, not at this machine": {
			files: map[string]string{"usr/lib/os-release": "ID=wolfi\nVERSION_ID=20230201\n", "etc/os-release": "->/usr/lib/os-release",
				"lib/apk/db/installed": "P:openssl\nV:3.4.0-r2\n\n"},
			os:       protocol.ContainerOS{ID: "wolfi", VersionID: "20230201", Pkg: "apk"},
			packages: rows("apk", protocol.PackageInfo{Status: "absent"}, protocol.PackageInfo{Status: "installed", Version: "3.4.0-r2"}),
		},
		"a link that climbs out of the image reads nothing": {
			files:       map[string]string{"etc/os-release": "->../../../../../../etc/hostname"},
			os:          protocol.ContainerOS{ID: "unknown"},
			packages:    rows("", protocol.PackageInfo{Status: "unsupported"}, protocol.PackageInfo{Status: "unsupported"}),
			unsupported: true,
		},
	} {
		f, err := containerFacts(ctrRootFixture(t, tt.files), pkgs)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if *f.os != tt.os {
			t.Errorf("%s: os = %+v, want %+v", name, *f.os, tt.os)
		}
		if !reflect.DeepEqual(f.packages, tt.packages) {
			t.Errorf("%s: packages = %+v, want %+v", name, f.packages, tt.packages)
		}
		if (f.unsupported != "") != tt.unsupported {
			t.Errorf("%s: unsupported = %q", name, f.unsupported)
		}
		// Without --pkg nothing is looked up and nothing is claimed.
		if bare, _ := containerFacts(ctrRootFixture(t, tt.files), nil); bare.packages != nil || bare.unsupported != "" || *bare.os != tt.os {
			t.Errorf("%s: without --pkg = %+v", name, bare)
		}
	}
	// A root this identity may not read is "denied", not "unknown".
	if _, err := containerFacts(&dirCtrRoot{dir: t.TempDir(), denied: true}, pkgs); !errors.Is(err, errCtrDenied) {
		t.Errorf("unreadable root: %v", err)
	}
}

// The sh form of the same read — what the shell-probe tier runs in a guest —
// gives the same facts as the in-process reader, over the same fixture roots.
func TestContainerFactsShMatchesGo(t *testing.T) {
	for _, tool := range []string{"sh", "awk", "readlink", "grep", "sed", "dirname"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	pkgs := []string{"ghost", "libssl3:amd64", "openssl"}
	fixtures := map[string]map[string]string{
		"debian":     {"usr/lib/os-release": "ID=debian\nVERSION_ID=\"12\"\nPRETTY_NAME=\"Debian GNU/Linux 12\"\n", "etc/os-release": "->../usr/lib/os-release", "var/lib/dpkg/status": debianStatus},
		"alpine":     {"etc/os-release": "ID=alpine\nVERSION_ID=3.20.3\n", "lib/apk/db/installed": "P:musl\nV:1.2.5-r0\n\nP:openssl\nV:3.3.2-r0\n\n"},
		"scratch":    {"app": "binary"},
		"distroless": {"etc/os-release": "ID=debian\nVERSION_ID=\"12\"\n", "var/lib/dpkg/status.d/openssl": "Package: openssl\nVersion: 3.0.11-1~deb12u2\nArchitecture: amd64\n"},
		"rpm":        {"etc/os-release": "ID=\"rhel\"\nVERSION_ID=\"9.4\"\n", "var/lib/rpm/rpmdb.sqlite": "x"},
		"abs-link":   {"usr/lib/os-release": "ID=wolfi\nVERSION_ID=20230201\n", "etc/os-release": "->/usr/lib/os-release", "lib/apk/db/installed": "P:openssl\nV:3.4.0-r2\n\n"},
		"escape":     {"etc/os-release": "->../../../../../../etc/hostname"},
	}
	shells := []string{"sh"}
	if _, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, "dash")
	}
	names := make([]string, 0, len(fixtures))
	for n := range fixtures {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, sh := range shells {
		for _, name := range names {
			root := ctrRootFixture(t, fixtures[name])
			want, err := containerFacts(root, pkgs)
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(sh, "-c", ctrShFuncs(pkgs)+`__croot "$1"`, "sh", root.dir).Output()
			if err != nil {
				t.Fatalf("%s %s: %v", sh, name, err)
			}
			got, err := parseCtrFactLines(strings.Split(strings.TrimRight(string(out), "\n"), "\n"), pkgs)
			if err != nil {
				t.Fatalf("%s %s: %v\n%s", sh, name, err, out)
			}
			if *got.os != *want.os || !reflect.DeepEqual(got.packages, want.packages) || (got.unsupported != "") != (want.unsupported != "") {
				t.Errorf("%s %s:\n sh %+v %+v %q\n go %+v %+v %q\n%s", sh, name, *got.os, got.packages, got.unsupported, *want.os, want.packages, want.unsupported, out)
			}
		}
	}
	// A guard line is a verdict, not facts.
	if _, err := parseCtrFactLines([]string{"E denied"}, pkgs); !errors.Is(err, errCtrDenied) {
		t.Errorf("E denied: %v", err)
	}
	if f, err := parseCtrFactLines([]string{"E same-mount-namespace"}, pkgs); err == nil || f != nil {
		t.Errorf("a process in our own mount namespace must yield nothing: %+v %v", f, err)
	}
}

// annotateContainers: running containers only, matched by id prefix, with
// what could not be read said once per census.
func TestAnnotateContainers(t *testing.T) {
	inv := &protocol.InventoryInfo{Containers: []protocol.ContainerInfo{
		{Name: "redis", ID: idA[:12], State: "running"},
		{Name: "old", ID: "ffffffffffff", State: "exited"},
		{Name: "ubi", ID: idB[:12], State: "running"},
		{Name: "ghost-proc", ID: "aaaaaaaaaaaa", State: "running"},
		{Name: "theirs", ID: "bbbbbbbbbbbb", State: "running"},
	}}
	pids := map[string]int{idA: 4050, idB: 5200, "bbbbbbbbbbbb" + strings.Repeat("0", 52): 6000}
	roots := map[int]*dirCtrRoot{
		4050: ctrRootFixture(t, map[string]string{"etc/os-release": "ID=alpine\nVERSION_ID=3.20.3\n", "lib/apk/db/installed": "P:openssl\nV:3.3.2-r0\n\n"}),
		5200: ctrRootFixture(t, map[string]string{"etc/os-release": "ID=rhel\nVERSION_ID=9.4\n", "var/lib/rpm/rpmdb.sqlite": "x"}),
		6000: {dir: t.TempDir(), denied: true},
	}
	annotateContainers(inv, []string{"openssl"}, pids, func(pid int) (*ctrFacts, error) {
		return containerFacts(roots[pid], []string{"openssl"})
	}, "procfs")

	if c := inv.Containers[0]; c.OS == nil || c.OS.ID != "alpine" || c.Packages[0].Version != "3.3.2-r0" {
		t.Errorf("redis = %+v %+v", c.OS, c.Packages)
	}
	if c := inv.Containers[1]; c.OS != nil || c.Packages != nil {
		t.Errorf("a stopped container was given an OS: %+v", c)
	}
	if c := inv.Containers[2]; c.OS == nil || c.OS.Pkg != "rpm" || c.Packages[0].Status != "unsupported" {
		t.Errorf("ubi = %+v %+v", c.OS, c.Packages)
	}
	for _, i := range []int{3, 4} {
		if c := inv.Containers[i]; c.OS != nil {
			t.Errorf("%s was given an OS it was not read from: %+v", c.Name, c.OS)
		}
	}
	osSrc, pkgSrc := sourceOf(inv, containerOSArea), sourceOf(inv, containerPkgsArea)
	if osSrc == nil || osSrc.Status != "denied" || !strings.Contains(osSrc.Note, "theirs") {
		t.Errorf("containers/os = %+v", osSrc)
	}
	if pkgSrc == nil || pkgSrc.Status != "unsupported" || !strings.Contains(pkgSrc.Note, "ubi (rpm)") {
		t.Errorf("packages/containers = %+v", pkgSrc)
	}
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete {
		t.Error("an unreadable container and an rpm image are blind spots")
	}

	// No process found for a running container: said, not guessed.
	inv = &protocol.InventoryInfo{Containers: []protocol.ContainerInfo{{Name: "lost", ID: "cccccccccccc", State: "running"}}}
	annotateContainers(inv, nil, map[string]int{}, func(int) (*ctrFacts, error) { return nil, errors.New("unreachable") }, "procfs")
	if s := sourceOf(inv, containerOSArea); s == nil || s.Status != "detected" || !strings.Contains(s.Note, "lost") || sourceOf(inv, containerPkgsArea) != nil {
		t.Errorf("unmapped container: %+v", inv.Sources)
	}
	// Nothing running: nothing said.
	inv = &protocol.InventoryInfo{Containers: []protocol.ContainerInfo{{Name: "old", ID: "ffffffffffff", State: "exited"}}}
	annotateContainers(inv, []string{"openssl"}, pids, func(int) (*ctrFacts, error) { return nil, nil }, "procfs")
	if len(inv.Sources) != 0 {
		t.Errorf("sources for a machine with no running container: %+v", inv.Sources)
	}
}
