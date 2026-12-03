package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Machine facts (ADR-0006): what kind of machine this census describes, so a
// reader knows the flavor before asking — and so the collectors that only
// speak one flavor (units: systemd; packages: the machine's own manager) can
// say "unsupported" instead of failing or guessing.
//
// Everything here is read from ARTIFACTS: files, directories, /proc. Nothing
// is executed — a package manager is never run to learn that it exists (the
// probe invariant of ADR-0002: a bare `lxc` installs LXD).

// factSource is where machine facts are read from: this machine's filesystem
// (dirFacts), or what a guest's shell probe printed about its own
// (probeFacts, guest_probe.go). One detector over both is what keeps "what
// kind of machine is this" the same answer whichever tier asked.
type factSource interface {
	read(path string) (string, bool)     // a small text file
	isDir(path string) bool              // follows links
	exists(path string) bool             // anything at that path, a dangling link included
	readlink(path string) (string, bool) // the link's target
	have(bin string) bool                // a binary on PATH
}

// dirFacts reads facts from the filesystem at root.
type dirFacts struct {
	root   string
	onPath func(bin string) bool
}

func (d dirFacts) at(p string) string { return filepath.Join(d.root, p) }

func (d dirFacts) read(p string) (string, bool) {
	b, err := os.ReadFile(d.at(p))
	return string(b), err == nil
}

func (d dirFacts) isDir(p string) bool {
	st, err := os.Stat(d.at(p))
	return err == nil && st.IsDir()
}

func (d dirFacts) exists(p string) bool {
	_, err := os.Lstat(d.at(p))
	return err == nil
}

func (d dirFacts) readlink(p string) (string, bool) {
	t, err := os.Readlink(d.at(p))
	return t, err == nil
}

func (d dirFacts) have(bin string) bool { return d.onPath != nil && d.onPath(bin) }

// factPaths are the paths the detectors look at — what a remote fact source
// has to report (the shell probe prints exactly these).
var factPaths = []string{
	"/run/systemd/system", "/sbin/openrc", "/usr/sbin/openrc", "/etc/inittab", "/etc/init.d", "/sbin/launchd",
	"/var/lib/dpkg/status", "/var/lib/rpm", "/usr/lib/sysimage/rpm",
	"/lib/apk/db/installed", "/usr/lib/apk/db/installed", "/var/lib/pacman/local",
}

// machineFacts is detectOS on this machine.
func machineFacts() *protocol.OSInfo {
	return detectOS("/", func(bin string) bool {
		_, err := exec.LookPath(bin)
		return err == nil
	})
}

// detectOS reads the machine facts of the filesystem at root ("/" in
// production, a fixture directory in tests). have reports whether a binary is
// on PATH — the fallback for a package manager whose database is not at a
// known path.
func detectOS(root string, have func(bin string) bool) *protocol.OSInfo {
	o := detectOSFrom(dirFacts{root: root, onPath: have})
	if root == "/" {
		rel, machine := unameFacts()
		if o.Kernel == "" {
			o.Kernel = rel
		}
		o.Arch = machine
	}
	return o
}

// detectOSFrom is the detector itself, over any fact source. Arch is the
// caller's to fill (uname -m): it is not a file.
func detectOSFrom(src factSource) *protocol.OSInfo {
	o := &protocol.OSInfo{}

	osr := map[string]string{}
	for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		if text, ok := src.read(p); ok {
			osr = parseOSRelease(text)
			break
		}
	}
	o.ID, o.VersionID, o.Pretty = strings.ToLower(osr["ID"]), osr["VERSION_ID"], osr["PRETTY_NAME"]
	if o.ID == "" {
		if text, ok := src.read("/System/Library/CoreServices/SystemVersion.plist"); ok {
			o.ID = "macos"
			o.VersionID = plistString(text, "ProductVersion")
			o.Pretty = strings.TrimSpace(firstNonBlank(plistString(text, "ProductName"), "macOS") + " " + o.VersionID)
		}
	}

	if text, ok := src.read("/proc/sys/kernel/osrelease"); ok {
		o.Kernel = strings.TrimSpace(text)
	}
	o.Init = detectInit(src)
	o.Pkg = detectPkg(src, osr)
	return o
}

// parseOSRelease reads os-release's KEY=value lines (values optionally
// single- or double-quoted, shell style).
func parseOSRelease(s string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			quote := v[0]
			v = v[1 : len(v)-1]
			if quote == '"' {
				v = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\$`, `$`, "\\`", "`").Replace(v)
			}
		}
		m[strings.TrimSpace(k)] = v
	}
	return m
}

var plistKeyRE = regexp.MustCompile(`<key>([^<]+)</key>\s*<string>([^<]*)</string>`)

// plistString is the <string> value of a key in an XML property list.
func plistString(plist, key string) string {
	for _, m := range plistKeyRE.FindAllStringSubmatch(plist, -1) {
		if m[1] == key {
			return m[2]
		}
	}
	return ""
}

func firstNonBlank(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// detectInit names the init system from artifacts:
//
//	systemd   /run/systemd/system exists (systemd's own "booted" test), or pid 1 is systemd
//	openrc    pid 1 is openrc-init, or an init/busybox pid 1 beside /sbin/openrc (Alpine, Gentoo)
//	busybox   pid 1 is busybox, or /sbin/init is a link to busybox, with no OpenRC
//	sysvinit  pid 1 is "init" with /etc/inittab or /etc/init.d
//	launchd   darwin
//	unknown   anything else (a container whose pid 1 is the workload)
func detectInit(src factSource) string {
	if src.isDir("/run/systemd/system") {
		return "systemd"
	}
	comm := ""
	if text, ok := src.read("/proc/1/comm"); ok {
		comm = strings.TrimSpace(text)
	}
	openrc := src.exists("/sbin/openrc") || src.exists("/usr/sbin/openrc")
	switch comm {
	case "systemd":
		return "systemd"
	case "openrc-init":
		return "openrc"
	case "launchd":
		return "launchd"
	case "busybox":
		if openrc {
			return "openrc"
		}
		return "busybox"
	case "init":
		if openrc {
			return "openrc"
		}
		if target, ok := src.readlink("/sbin/init"); ok && strings.Contains(filepath.Base(target), "busybox") {
			return "busybox"
		}
		if src.exists("/etc/inittab") || src.exists("/etc/init.d") {
			return "sysvinit"
		}
	case "":
		if src.exists("/sbin/launchd") {
			return "launchd"
		}
	}
	return "unknown"
}

// pkgManagers are the package managers the census can query, each with the
// database paths that prove it manages this machine and the binary that
// reads it. Order is the tie-break when os-release names no family.
var pkgManagers = []struct {
	name string
	db   []string
	bin  string
	ids  []string // os-release ID / ID_LIKE words of the family
}{
	{"dpkg", []string{"/var/lib/dpkg/status"}, "dpkg-query", []string{"debian", "ubuntu", "raspbian", "linuxmint", "pop"}},
	{"rpm", []string{"/var/lib/rpm", "/usr/lib/sysimage/rpm"}, "rpm", []string{"rhel", "fedora", "centos", "rocky", "almalinux", "ol", "amzn", "suse", "opensuse", "sles"}},
	{"apk", []string{"/lib/apk/db/installed", "/usr/lib/apk/db/installed"}, "apk", []string{"alpine"}},
	{"pacman", []string{"/var/lib/pacman/local"}, "pacman", []string{"arch", "archlinux", "manjaro"}},
}

// detectPkg names the machine's package manager: the one of its os-release
// family when that manager's database is here (a Debian box with the rpm
// tool installed is still dpkg's), else the first whose database exists,
// else the first whose binary is on PATH, else "".
func detectPkg(src factSource, osr map[string]string) string {
	hasDB := func(paths []string) bool {
		for _, p := range paths {
			if src.exists(p) {
				return true
			}
		}
		return false
	}
	family := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(osr["ID"] + " " + osr["ID_LIKE"])) {
		family[w] = true
	}
	for _, m := range pkgManagers {
		for _, id := range m.ids {
			if family[id] && hasDB(m.db) {
				return m.name
			}
		}
	}
	for _, m := range pkgManagers {
		if hasDB(m.db) {
			return m.name
		}
	}
	for _, m := range pkgManagers {
		if src.have(m.bin) {
			return m.name
		}
	}
	return ""
}

// initRunsServices says whether an init of this name supervises services the
// unit census cannot list (anything but systemd that is a real init).
func initRunsServices(init string) bool {
	switch init {
	case "openrc", "sysvinit", "busybox":
		return true
	}
	return false
}
