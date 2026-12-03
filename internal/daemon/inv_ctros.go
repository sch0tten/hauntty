package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Per-container OS and packages (ADR-0007).
//
// The libraries that need patching live in container images at least as
// often as on the machine: a fleet's python:3.12-slim, redis:7-alpine and
// nginx:alpine each carry their own openssl, and "which machines run
// openssl < X" is incomplete without them.
//
// They are read OUT-OF-BAND, never by exec into the container — which is
// what makes it work for distroless and scratch images that have no shell:
//
//   - a container is mapped to a process by scanning procfs for cgroup paths
//     that name its id (no runtime CLI call); the lowest pid wins;
//   - /proc/<pid>/root is that process's root filesystem: its os-release and
//     its package database (dpkg status, apk installed) are plain text files
//     read through it. An rpm database is not plain text: "unsupported".
//
// Two things are guarded, because the reader may be root and the container
// is not trusted: a process that shares OUR mount namespace is not in a
// container's root at all (a conmon, a host tool in the container's cgroup),
// so it is never read — its "os" would be the host's; and paths are resolved
// INSIDE the container's root (openat2 RESOLVE_IN_ROOT in-process), so an
// absolute symlink in an image points into the image, not at this machine.

const (
	containerOSArea   = "containers/os"
	containerPkgsArea = "packages/containers"

	// ctrFileCap bounds a file read out of a container's root.
	ctrFileCap = 64 << 20
)

// ctrIDPrefixes are what runtimes put before a container id in a cgroup
// scope or directory name.
var ctrIDPrefixes = []string{"libpod-payload-", "libpod-", "docker-", "cri-containerd-", "crio-"}

// isContainerID: 64 lowercase hex characters.
func isContainerID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// containerIDsInCgroup returns the container ids a process's /proc/<pid>/cgroup
// names. Path shapes covered:
//
//	podman, systemd   …/machine.slice/libpod-<id>.scope/container
//	podman, rootless  …/user@1000.service/user.slice/libpod-<id>.scope/container
//	podman, cgroupfs  /libpod_parent/libpod-<id>
//	podman, quadlet   /system.slice/<unit>.service/libpod-payload-<id> (cgroups=split)
//	docker, systemd   /system.slice/docker-<id>.scope
//	docker, cgroupfs  /docker/<id>
//	cri-containerd    …/kubepods-burstable-pod<uid>.slice/cri-containerd-<id>.scope
//	cri-o             …/crio-<id>.scope
//	kubelet cgroupfs  /kubepods/burstable/pod<uid>/<id>
//
// A path with a "conmon" segment (libpod-conmon-<id>.scope,
// crio-conmon-<id>.scope) names the container's MONITOR, a host process: it
// yields nothing.
func containerIDsInCgroup(cgroup string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(cgroup, "\n") {
		if strings.Contains(line, "conmon") {
			continue
		}
		for _, seg := range strings.Split(line, "/") {
			s := strings.TrimSuffix(seg, ".scope")
			for _, p := range ctrIDPrefixes {
				if rest, ok := strings.CutPrefix(s, p); ok {
					s = rest
					break
				}
			}
			if isContainerID(s) && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// lowestPIDs folds (pid, cgroup text) pairs into container id → the lowest
// pid in that container's cgroup.
func lowestPIDs(cgroups map[int]string) map[string]int {
	low := map[string]int{}
	for pid, text := range cgroups {
		for _, id := range containerIDsInCgroup(text) {
			if cur, ok := low[id]; !ok || pid < cur {
				low[id] = pid
			}
		}
	}
	return low
}

// ctrRoot is a container's root filesystem as its facts are read from it.
type ctrRoot interface {
	// open returns a REGULAR file inside the root, symlinks resolved inside
	// the root. fs.ErrNotExist when there is none; fs.ErrPermission when the
	// reader may not look.
	open(rel string) (io.ReadCloser, error)
	// exists says whether anything is at that path inside the root.
	exists(rel string) bool
}

// ctrRootFacts adapts a container root to the machine-fact detectors.
type ctrRootFacts struct{ root ctrRoot }

func (c ctrRootFacts) read(p string) (string, bool) {
	f, err := c.root.open(strings.TrimPrefix(p, "/"))
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	return string(b), err == nil
}
func (c ctrRootFacts) isDir(string) bool              { return false }
func (c ctrRootFacts) exists(p string) bool           { return c.root.exists(strings.TrimPrefix(p, "/")) }
func (c ctrRootFacts) readlink(string) (string, bool) { return "", false }
func (c ctrRootFacts) have(string) bool               { return false }

// ctrFacts is what one container's root said.
type ctrFacts struct {
	os       *protocol.ContainerOS
	packages []protocol.PackageInfo
	// unsupported names why asked-for packages could not be looked up in
	// this container ("" when they were, or none were asked).
	unsupported string
}

// errCtrDenied marks a container whose root this census may not read.
var errCtrDenied = errors.New("not readable")

// containerFacts reads one container's OS and — for the asked-for names —
// its packages, through its root. No os-release (a scratch image) is
// os "unknown": stated, not omitted.
func containerFacts(root ctrRoot, pkgs []string) (*ctrFacts, error) {
	out := &ctrFacts{os: &protocol.ContainerOS{ID: "unknown"}}
	osr := map[string]string{}
	for _, p := range []string{"etc/os-release", "usr/lib/os-release"} {
		f, err := root.open(p)
		if errors.Is(err, fs.ErrPermission) {
			return nil, errCtrDenied
		}
		if err != nil {
			continue
		}
		b, rerr := io.ReadAll(io.LimitReader(f, 1<<20))
		f.Close()
		if rerr != nil {
			continue
		}
		osr = parseOSRelease(string(b))
		break
	}
	if id := strings.ToLower(osr["ID"]); id != "" {
		out.os.ID, out.os.VersionID = id, osr["VERSION_ID"]
	}
	mgr := detectPkg(ctrRootFacts{root}, osr)
	if mgr == "" && root.exists("var/lib/dpkg/status.d") {
		mgr = "dpkg" // distroless: one stanza file per package, no status file
	}
	out.os.Pkg = mgr
	if len(pkgs) == 0 {
		return out, nil
	}

	var found map[string][]string
	switch mgr {
	case "dpkg":
		found = map[string][]string{}
		if f, err := root.open("var/lib/dpkg/status"); err == nil {
			found = parseDpkgStatus(io.LimitReader(f, ctrFileCap), pkgs, false)
			f.Close()
		}
		// distroless keeps each package's stanza in its own file.
		for _, n := range pkgs {
			base, _, _ := strings.Cut(n, ":")
			if f, err := root.open("var/lib/dpkg/status.d/" + base); err == nil {
				for k, vs := range parseDpkgStatus(io.LimitReader(f, 1<<20), pkgs, true) {
					for _, v := range vs {
						addVersion(found, k, v)
					}
				}
				f.Close()
			}
		}
	case "apk":
		found = map[string][]string{}
		for _, p := range []string{"lib/apk/db/installed", "usr/lib/apk/db/installed"} {
			f, err := root.open(p)
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(f, ctrFileCap))
			f.Close()
			found = parseApkInstalled(string(b))
			break
		}
	case "rpm":
		out.unsupported = "an rpm database (sqlite/bdb) is not read out-of-band"
	case "pacman":
		out.unsupported = "a pacman database is not read out-of-band"
	default:
		out.unsupported = "no package database in the image"
	}
	for _, n := range pkgs {
		p := protocol.PackageInfo{Name: n, Manager: mgr}
		switch {
		case out.unsupported != "":
			p.Status = "unsupported"
		case len(found[n]) > 0:
			p.Status, p.Version = "installed", strings.Join(found[n], ",")
		default:
			p.Status = "absent"
		}
		out.packages = append(out.packages, p)
	}
	return out, nil
}

// parseDpkgStatus reads dpkg's status file (stanzas of "Key: value" lines
// separated by an empty line) for the wanted names, streaming: only stanzas
// whose Status ends in " installed" count (not "config-files", not
// "half-installed"). A package answers to its name and to name:arch.
// always: every stanza counts (distroless status.d files, which exist only
// for what is installed).
func parseDpkgStatus(r io.Reader, want []string, always bool) map[string][]string {
	wanted := map[string]bool{}
	for _, n := range want {
		wanted[n] = true
	}
	found := map[string][]string{}
	var pkg, ver, arch string
	installed := always
	flush := func() {
		if pkg != "" && ver != "" && installed {
			if wanted[pkg] {
				addVersion(found, pkg, ver)
			}
			if arch != "" && wanted[pkg+":"+arch] {
				addVersion(found, pkg+":"+arch, ver)
			}
		}
		pkg, ver, arch, installed = "", "", "", always
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case strings.HasPrefix(line, "Package: "):
			pkg = strings.TrimSpace(line[len("Package: "):])
		case strings.HasPrefix(line, "Version: "):
			ver = strings.TrimSpace(line[len("Version: "):])
		case strings.HasPrefix(line, "Architecture: "):
			arch = strings.TrimSpace(line[len("Architecture: "):])
		case strings.HasPrefix(line, "Status: "):
			installed = always || strings.HasSuffix(strings.TrimSpace(line), " installed")
		}
	}
	flush()
	return found
}

// ctrReport collects what a census learned about its containers' roots, for
// the two source entries that say how complete that was.
type ctrReport struct {
	running     int
	read        int
	denied      []string // containers whose root was not readable
	unmapped    []string // running containers no process was found for
	unsupported []string // "<name>: why" — packages asked, database not readable out-of-band
	pkgsAsked   bool
}

// applyContainerFacts stamps one container's facts and accounts for it.
func (r *ctrReport) apply(c *protocol.ContainerInfo, f *ctrFacts, err error) {
	switch {
	case errors.Is(err, errCtrDenied):
		r.denied = append(r.denied, c.Name)
		return
	case err != nil || f == nil:
		r.unmapped = append(r.unmapped, c.Name)
		return
	}
	r.read++
	c.OS, c.Packages = f.os, f.packages
	if f.unsupported != "" {
		r.unsupported = append(r.unsupported, c.Name+" ("+orDefault(f.os.Pkg, "none")+")")
	}
}

// record writes the report as sources. Nothing running: nothing to say.
func (r *ctrReport) record(inv *protocol.InventoryInfo, source string) {
	if r.running == 0 {
		return
	}
	names := func(xs []string) string {
		sort.Strings(xs)
		if len(xs) > 8 {
			return strings.Join(xs[:8], ", ") + fmt.Sprintf(" and %d more", len(xs)-8)
		}
		return strings.Join(xs, ", ")
	}
	switch {
	case len(r.denied) > 0:
		addSource(inv, containerOSArea, source, "denied", fmt.Sprintf(
			"%d of %d running container(s) not readable through /proc/<pid>/root as this identity (needs root or sudo -n): %s",
			len(r.denied), r.running, names(r.denied)))
	case len(r.unmapped) > 0:
		addSource(inv, containerOSArea, source, "detected", fmt.Sprintf(
			"no process found in the cgroup of %d of %d running container(s), so their OS and packages were not read: %s",
			len(r.unmapped), r.running, names(r.unmapped)))
	default:
		addSource(inv, containerOSArea, source, "ok", "")
	}
	if !r.pkgsAsked || r.read == 0 {
		return
	}
	if len(r.unsupported) > 0 {
		addSource(inv, containerPkgsArea, source, "unsupported", fmt.Sprintf(
			"%d container(s) whose package database is not plain text (rpm) or is missing — packages not looked up there: %s",
			len(r.unsupported), names(r.unsupported)))
		return
	}
	addSource(inv, containerPkgsArea, source, "ok", "")
}

// annotateContainers reads the OS and packages of every running container
// of a census. pidOf maps a FULL container id to its lowest pid; rootOf
// opens that pid's root (nil: this container's root may not be read).
func annotateContainers(inv *protocol.InventoryInfo, pkgs []string, pidOf map[string]int,
	factsOf func(pid int) (*ctrFacts, error), source string) {
	rep := &ctrReport{pkgsAsked: len(pkgs) > 0}
	for i := range inv.Containers {
		c := &inv.Containers[i]
		if c.State != "running" {
			continue // a stopped container has no process: no os, no claim
		}
		rep.running++
		pid := 0
		for id, p := range pidOf {
			if c.ID != "" && strings.HasPrefix(id, c.ID) && (pid == 0 || p < pid) {
				pid = p
			}
		}
		if pid == 0 {
			rep.unmapped = append(rep.unmapped, c.Name)
			continue
		}
		f, err := factsOf(pid)
		rep.apply(c, f, err)
	}
	rep.record(inv, source)
}

// ---------------------------------------------------------------- the sh form
//
// The same read, as POSIX sh: what the shell-probe tier runs in a guest, and
// what a non-root census runs under `sudo -n` for containers that are not its
// own. It prints, for one pid:
//
//	E <why>             nothing was read (same mount namespace; not readable)
//	O KEY=value         os-release lines (ID, ID_LIKE, VERSION_ID)
//	X dpkg|dpkg.d|apk|rpm|pacman   a package database present in the image
//	K <name>\t<version> an asked-for package that is installed
//
// A symlink at the END of a path is resolved inside the container's root
// (an absolute target is taken relative to it, ".." is clamped at it); the
// file is then read only if it is a regular file and not a link.

// ctrShFuncs defines __cpath / __cfile (a path resolved inside a root),
// __croot ROOT (the facts of the filesystem at ROOT) and __cfacts PID (the
// guards, then __croot /proc/PID/root).
func ctrShFuncs(pkgs []string) string {
	want := shellQuote(strings.Join(pkgs, " "))
	pkgPart := ""
	if len(pkgs) > 0 {
		dpkgAwk := `BEGIN { k = split(want, a, " "); for (i = 1; i <= k; i++) w[a[i]] = 1; inst = always }
function fl() { if (p != "" && v != "" && inst) { if (p in w) print "K " p "\t" v; if (ar != "" && ((p ":" ar) in w)) print "K " p ":" ar "\t" v } p = ""; v = ""; ar = ""; inst = always }
/^Package: / { p = substr($0, 10) } /^Version: / { v = substr($0, 10) } /^Architecture: / { ar = substr($0, 15) }
/^Status: / { inst = (always || $0 ~ / installed$/) } /^[ \t]*$/ { fl() } END { fl() }`
		apkAwk := `BEGIN { k = split(want, a, " "); for (i = 1; i <= k; i++) w[a[i]] = 1 } /^P:/ { p = substr($0, 3) } /^V:/ { if (p in w) print "K " p "\t" substr($0, 3) } /^$/ { p = "" }`
		pkgPart = `
  [ -n "$__d" ] && awk -v want=` + want + ` -v always=0 '` + dpkgAwk + `' "$__d" 2>/dev/null
  for __n in ` + strings.Join(quoteAll(pkgs), " ") + `; do
    __s=$(__cpath "$__r" "var/lib/dpkg/status.d/${__n%%:*}")
    [ -f "$__s" ] && [ ! -L "$__s" ] && awk -v want=` + want + ` -v always=1 '` + dpkgAwk + `' "$__s" 2>/dev/null
  done
  [ -n "$__a" ] && awk -v want=` + want + ` '` + apkAwk + `' "$__a" 2>/dev/null`
	}
	return `__cpath() {
  __f=$2; __i=0
  while [ -L "$1/$__f" ] && [ "$__i" -lt 10 ]; do
    __t=$(readlink "$1/$__f") || break
    if [ "${__t#/}" != "$__t" ]; then __f=$__t; else __f=$(dirname "$__f")/$__t; fi
    __f=$(printf '%s\n' "$__f" | awk -F/ '{ n = 0; for (i = 1; i <= NF; i++) { if ($i == "" || $i == ".") continue; if ($i == "..") { if (n > 0) n--; continue } p[++n] = $i } s = ""; for (i = 1; i <= n; i++) s = s (i > 1 ? "/" : "") p[i]; print s }')
    __i=$((__i + 1))
  done
  echo "$1/$__f"
}
__cfile() { __p=$(__cpath "$1" "$2"); if [ -f "$__p" ] && [ ! -L "$__p" ]; then echo "$__p"; fi; }
__cfacts() {
  __m=$(readlink "/proc/$1/ns/mnt" 2>/dev/null)
  if [ -z "$__m" ]; then echo "E denied"; return 0; fi
  if [ "$__m" = "$(readlink /proc/self/ns/mnt 2>/dev/null)" ]; then echo "E same-mount-namespace"; return 0; fi
  if ! ls "/proc/$1/root/" >/dev/null 2>&1; then echo "E denied"; return 0; fi
  __croot "/proc/$1/root"
}
__croot() {
  __r=$1
  for __o in etc/os-release usr/lib/os-release; do
    __p=$(__cfile "$__r" "$__o")
    if [ -n "$__p" ]; then grep -E '^(ID|ID_LIKE|VERSION_ID)=' "$__p" 2>/dev/null | sed 's/^/O /'; break; fi
  done
  __d=$(__cfile "$__r" var/lib/dpkg/status); [ -n "$__d" ] && echo "X dpkg"
  if [ -d "$__r/var/lib/dpkg/status.d" ] && [ ! -L "$__r/var/lib/dpkg/status.d" ]; then echo "X dpkg.d"; fi
  __a=$(__cfile "$__r" lib/apk/db/installed); [ -n "$__a" ] || __a=$(__cfile "$__r" usr/lib/apk/db/installed); [ -n "$__a" ] && echo "X apk"
  if [ -e "$__r/var/lib/rpm" ] || [ -L "$__r/var/lib/rpm" ] || [ -e "$__r/usr/lib/sysimage/rpm" ]; then echo "X rpm"; fi
  if [ -e "$__r/var/lib/pacman/local" ]; then echo "X pacman"; fi` + pkgPart + `
  return 0
}
`
}

// ctrCgroupAwk folds `grep -s -H ” /proc/[0-9]*/cgroup` output into
// "<container id> <lowest pid>" lines — containerIDsInCgroup and lowestPIDs
// in awk (no interval expressions: mawk has none).
const ctrCgroupAwk = `{
  i = index($0, "/cgroup:"); if (!i) next
  pid = substr($0, 7, i - 7); path = substr($0, i + 8)
  if (pid !~ /^[0-9]+$/ || path ~ /conmon/) next
  n = split(path, seg, "/")
  for (j = 1; j <= n; j++) {
    s = seg[j]; sub(/\.scope$/, "", s); sub(/^(libpod-payload|libpod|docker|cri-containerd|crio)-/, "", s)
    if (length(s) == 64 && s !~ /[^0-9a-f]/) { if (!(s in low) || pid + 0 < low[s] + 0) low[s] = pid }
  }
}
END { for (s in low) print s " " low[s] }`

// parseCtrFactLines reads __cfacts' output (the E/O/X/K lines) into the
// same ctrFacts the in-process reader builds.
func parseCtrFactLines(lines []string, pkgs []string) (*ctrFacts, error) {
	var osr []string
	dbs := map[string]bool{}
	found := map[string][]string{}
	for _, l := range lines {
		k, v, _ := strings.Cut(l, " ")
		switch k {
		case "E":
			if strings.TrimSpace(v) == "denied" {
				return nil, errCtrDenied
			}
			return nil, fmt.Errorf("%s", strings.TrimSpace(v))
		case "O":
			osr = append(osr, v)
		case "X":
			dbs[strings.TrimSpace(v)] = true
		case "K":
			if name, ver, ok := strings.Cut(v, "\t"); ok && name != "" && ver != "" {
				addVersion(found, name, strings.TrimSpace(ver))
			}
		}
	}
	// The same decisions containerFacts makes, over what the script saw.
	root := &listedRoot{files: map[string]string{}, any: map[string]bool{}}
	if len(osr) > 0 {
		root.files["etc/os-release"] = strings.Join(osr, "\n")
	}
	for db, paths := range map[string][]string{
		"dpkg": {"var/lib/dpkg/status"}, "dpkg.d": {"var/lib/dpkg/status.d"}, "apk": {"lib/apk/db/installed"},
		"rpm": {"var/lib/rpm"}, "pacman": {"var/lib/pacman/local"},
	} {
		if dbs[db] {
			for _, p := range paths {
				root.any[p] = true
			}
		}
	}
	f, err := containerFacts(root, nil)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return f, nil
	}
	switch f.os.Pkg {
	case "dpkg", "apk":
	case "rpm":
		f.unsupported = "an rpm database (sqlite/bdb) is not read out-of-band"
	case "pacman":
		f.unsupported = "a pacman database is not read out-of-band"
	default:
		f.unsupported = "no package database in the image"
	}
	for _, n := range pkgs {
		p := protocol.PackageInfo{Name: n, Manager: f.os.Pkg}
		switch {
		case f.unsupported != "":
			p.Status = "unsupported"
		case len(found[n]) > 0:
			p.Status, p.Version = "installed", strings.Join(found[n], ",")
		default:
			p.Status = "absent"
		}
		f.packages = append(f.packages, p)
	}
	return f, nil
}

// listedRoot is a ctrRoot made of what a script reported: which files it
// read (their text) and which paths exist.
type listedRoot struct {
	files map[string]string
	any   map[string]bool
}

func (r *listedRoot) open(rel string) (io.ReadCloser, error) {
	if s, ok := r.files[rel]; ok {
		return io.NopCloser(strings.NewReader(s)), nil
	}
	return nil, fs.ErrNotExist
}

func (r *listedRoot) exists(rel string) bool {
	_, ok := r.files[rel]
	return ok || r.any[rel]
}

// parseCtrPIDLines reads "<id> <pid>" lines.
func parseCtrPIDLines(lines []string) map[string]int {
	out := map[string]int{}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 2 || !isContainerID(f[0]) {
			continue
		}
		if pid, err := strconv.Atoi(f[1]); err == nil && pid > 0 {
			out[f[0]] = pid
		}
	}
	return out
}
