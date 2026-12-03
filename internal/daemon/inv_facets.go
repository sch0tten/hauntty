package daemon

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Census facets (ADR-0006): four things a caller would otherwise write a
// per-guest probe for, because they sit one step past ports, containers and
// units: who a listener runs as, whether a unit is enabled (and a named
// unit's state even when it is neither running nor failed), a package's
// version, and whether the kernel logged errors. Port users and unit enabled-state are always
// collected; packages, named units and the kernel brief are asked for
// (--pkg, --unit, --kernel), because each costs a command per machine.

const (
	packagesArea = "packages"
	kernelArea   = "kernel"
)

// ------------------------------------------------------------- port users

// portUserName returns the uid → login-name lookup for this machine: its
// /etc/passwd (read as a file), then the system's own lookup, then the
// number itself — a uid with no passwd entry is still an answer.
func portUserName() func(uid int) string {
	names := passwdNames()
	return func(uid int) string {
		if n, ok := names[uid]; ok && n != "" {
			return n
		}
		if u, err := user.LookupId(strconv.Itoa(uid)); err == nil && u.Username != "" {
			names[uid] = u.Username
			return u.Username
		}
		return strconv.Itoa(uid)
	}
}

// passwdNamesFrom parses passwd(5) text into uid → login name; the first
// entry of a uid wins, as getpwuid's does.
func passwdNamesFrom(text string) map[int]string {
	names := map[int]string{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 || strings.HasPrefix(line, "#") {
			continue
		}
		if uid, err := strconv.Atoi(f[2]); err == nil {
			if _, dup := names[uid]; !dup {
				names[uid] = f[0]
			}
		}
	}
	return names
}

// stampPortUsers names each listener's user.
func stampPortUsers(ports []protocol.PortInfo, name func(uid int) string) {
	for i := range ports {
		ports[i].User = name(ports[i].UID)
	}
}

// ------------------------------------------------------------------ units

// unitShow is one unit's block of `systemctl show`.
type unitShow struct {
	ID, Load, Active, Sub, FileState, Desc string
}

// unitShowProps are the properties read per unit.
var unitShowProps = []string{"Id", "LoadState", "ActiveState", "SubState", "UnitFileState", "Description"}

// parseUnitShow reads `systemctl show -p … u1 u2 …`: one KEY=VALUE block per
// unit, blocks separated by an empty line, in argument order.
func parseUnitShow(out string) []unitShow {
	var blocks []unitShow
	var cur unitShow
	open := false
	flush := func() {
		if open {
			blocks = append(blocks, cur)
		}
		cur, open = unitShow{}, false
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		open = true
		switch k {
		case "Id":
			cur.ID = v
		case "LoadState":
			cur.Load = v
		case "ActiveState":
			cur.Active = v
		case "SubState":
			cur.Sub = v
		case "UnitFileState":
			cur.FileState = v
		case "Description":
			cur.Desc = v
		}
	}
	flush()
	return blocks
}

// showUnits asks one manager (prefix = the command up to and including its
// scope flags) for the properties of units, in chunks that keep the command
// line short. The result is keyed by the name ASKED for: a block is matched
// by its Id, else — an alias — by position.
func showUnits(run cmdRunner, prefix []string, units []string) (map[string]unitShow, error) {
	res := map[string]unitShow{}
	const chunk = 80
	for start := 0; start < len(units); start += chunk {
		end := start + chunk
		if end > len(units) {
			end = len(units)
		}
		part := units[start:end]
		args := append([]string{}, prefix[1:]...)
		args = append(args, "show", "--no-pager")
		for _, p := range unitShowProps {
			args = append(args, "-p", p)
		}
		args = append(args, "--")
		args = append(args, part...)
		out, errb, err := run(prefix[0], args...)
		blocks := parseUnitShow(out)
		if err != nil && len(blocks) == 0 {
			return res, fmt.Errorf("%s", firstLine(orDefault(errb, errString(err))))
		}
		for _, b := range blocks {
			if b.ID != "" {
				res[b.ID] = b
			}
		}
		// A name that is an alias answers under another Id (sshd.service is
		// ssh.service on Debian). systemctl prints one block per argument, in
		// order, so when the counts agree the block at a name's position is
		// its answer.
		if len(blocks) == len(part) {
			for i, name := range part {
				if _, ok := res[name]; !ok {
					res[name] = blocks[i]
				}
			}
		}
	}
	return res, nil
}

// annotateUnits fills Enabled on the rows of one manager (rows[from:], all
// of one scope and owner) and appends the named units of that manager. A
// failed `show` leaves Enabled empty and says so in the returned note.
func annotateUnits(inv *protocol.InventoryInfo, from int, run cmdRunner, prefix []string, named []string) string {
	var ask []string
	seen := map[string]bool{}
	for _, u := range inv.Units[from:] {
		if !seen[u.Unit] {
			seen[u.Unit] = true
			ask = append(ask, u.Unit)
		}
	}
	for _, n := range named {
		if !seen[n] {
			seen[n] = true
			ask = append(ask, n)
		}
	}
	if len(ask) == 0 {
		return ""
	}
	shown, err := showUnits(run, prefix, ask)
	note := ""
	if err != nil {
		note = "enabled state not read: " + err.Error()
	}
	for i := from; i < len(inv.Units); i++ {
		if s, ok := shown[inv.Units[i].Unit]; ok {
			inv.Units[i].Enabled = s.FileState
		}
	}
	for _, n := range named {
		s, ok := shown[n]
		row := protocol.UnitInfo{Unit: n, Scope: "system", Named: true}
		switch {
		case !ok:
			// The manager did not answer for it: its state is unknown, which
			// must not read as "absent".
			row.State = "unknown"
		case s.Load == "not-found" || s.Load == "":
			row.State = "absent"
		default:
			row.State, row.Sub, row.Enabled, row.Desc = orDefault(s.Active, "unknown"), s.Sub, s.FileState, unitDesc(s.Desc)
		}
		inv.Units = append(inv.Units, row)
	}
	return note
}

// --------------------------------------------------------------- packages

// gatherPackages reports each asked-for package by the machine's own manager
// (inv.OS.Pkg). root is the filesystem root the apk database is read from.
func gatherPackages(inv *protocol.InventoryInfo, names []string, run cmdRunner, root string) {
	if len(names) == 0 {
		return
	}
	mgr := ""
	if inv.OS != nil {
		mgr = inv.OS.Pkg
	}
	var found map[string][]string
	var source string
	var err error
	switch mgr {
	case "dpkg":
		source = "dpkg-query"
		out, errb, rerr := run("dpkg-query", append([]string{"-W", "-f", dpkgQueryFormat}, names...)...)
		found = parseDpkgQuery(out)
		if rerr != nil && len(found) == 0 && !strings.Contains(errb, "no packages found") {
			err = fmt.Errorf("%s", firstLine(orDefault(errb, errString(rerr))))
		}
	case "rpm":
		source = "rpm"
		out, errb, rerr := run("rpm", append([]string{"-q", "--qf", rpmQueryFormat}, names...)...)
		found = parseRpmQuery(out)
		if rerr != nil && len(found) == 0 && !strings.Contains(out+errb, "is not installed") {
			err = fmt.Errorf("%s", firstLine(orDefault(errb, errString(rerr))))
		}
	case "apk":
		source = "apk-db"
		var b []byte
		for _, p := range []string{"/lib/apk/db/installed", "/usr/lib/apk/db/installed"} {
			if b, err = os.ReadFile(filepath.Join(root, p)); err == nil {
				break
			}
		}
		if err == nil {
			found = parseApkInstalled(string(b))
		}
	case "pacman":
		source = "pacman"
		out, errb, rerr := run("pacman", append([]string{"-Q"}, names...)...)
		found = parsePacmanQuery(out)
		if rerr != nil && len(found) == 0 && !strings.Contains(errb, "was not found") {
			err = fmt.Errorf("%s", firstLine(orDefault(errb, errString(rerr))))
		}
	default:
		recordPackages(inv, names, "", "", nil, nil)
		return
	}
	recordPackages(inv, names, mgr, source, found, err)
}

// recordPackages turns one manager's answer into rows and a source — the
// same rows and the same words whichever tier asked the manager. mgr "" is
// "no manager this census can query".
func recordPackages(inv *protocol.InventoryInfo, names []string, mgr, source string, found map[string][]string, err error) {
	if mgr == "" {
		addSource(inv, packagesArea, "", "unsupported",
			"no package manager this census can query (dpkg, rpm, apk, pacman) was found on this machine — "+strings.Join(names, ", ")+" not looked up")
		return
	}
	if err != nil {
		addSource(inv, packagesArea, source, "error", err.Error())
		return
	}
	for _, n := range names {
		p := protocol.PackageInfo{Name: n, Manager: mgr, Status: "absent"}
		if vs := found[n]; len(vs) > 0 {
			p.Status, p.Version = "installed", strings.Join(vs, ",")
		}
		inv.Packages = append(inv.Packages, p)
	}
	addSource(inv, packagesArea, source, "ok", "")
}

// dpkgQueryFormat prints, per package: name, arch-qualified name, version and
// the 3-letter status (its 2nd letter is the installed state).
const dpkgQueryFormat = `${Package}\t${binary:Package}\t${Version}\t${db:Status-Abbrev}\n`

// parseDpkgQuery reads dpkgQueryFormat lines into name → versions, for
// packages that are installed ("ii", "hi" — not "rc", config files only). A
// package is keyed by both its plain and its arch-qualified name.
func parseDpkgQuery(out string) map[string][]string {
	m := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 || len(f[3]) < 2 || f[3][1] != 'i' || f[2] == "" {
			continue
		}
		addVersion(m, f[0], f[2])
		if f[1] != f[0] {
			addVersion(m, f[1], f[2])
		}
	}
	return m
}

// rpmQueryFormat prints name and version-release per installed instance.
const rpmQueryFormat = `%{NAME}\t%{VERSION}-%{RELEASE}\n`

// parseRpmQuery reads rpmQueryFormat lines ("package X is not installed"
// lines carry no tab and are skipped).
func parseRpmQuery(out string) map[string][]string {
	m := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) != 2 || f[0] == "" || f[1] == "" || strings.Contains(f[0], " ") {
			continue
		}
		addVersion(m, f[0], f[1])
	}
	return m
}

// parseApkInstalled reads apk's installed database: records separated by an
// empty line, "P:<name>" and "V:<version>" among their fields.
func parseApkInstalled(db string) map[string][]string {
	m := map[string][]string{}
	name, ver := "", ""
	flush := func() {
		if name != "" && ver != "" {
			addVersion(m, name, ver)
		}
		name, ver = "", ""
	}
	for _, line := range strings.Split(db, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case strings.HasPrefix(line, "P:"):
			name = strings.TrimSpace(line[2:])
		case strings.HasPrefix(line, "V:"):
			ver = strings.TrimSpace(line[2:])
		}
	}
	flush()
	return m
}

// parsePacmanQuery reads `pacman -Q` lines: "<name> <version>".
func parsePacmanQuery(out string) map[string][]string {
	m := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			addVersion(m, f[0], f[1])
		}
	}
	return m
}

func addVersion(m map[string][]string, name, ver string) {
	for _, v := range m[name] {
		if v == ver {
			return
		}
	}
	m[name] = append(m[name], ver)
}

// ----------------------------------------------------------------- kernel

// kernelBriefGroups is how many groups a census's kernel brief lists.
const kernelBriefGroups = 5

// kernelSelf is KernelSelf, swappable in tests.
var kernelSelf = KernelSelf

// gatherKernelBrief embeds the short form of `hauntty kernel` for this
// machine: this boot, priority err and worse. A log that could not be read is
// a source with status error — a blind spot — never "0 errors".
func gatherKernelBrief(inv *protocol.InventoryInfo, noSudo bool) {
	recordKernelBrief(inv, kernelSelf(3, time.Time{}, noSudo))
}

// recordKernelBrief turns a kernel report into the census's brief and source.
func recordKernelBrief(inv *protocol.InventoryInfo, r *protocol.KernelReport) {
	if r.ErrorCode != "" {
		addSource(inv, kernelArea, r.Source, "error", orDefault(r.Error, r.ErrorCode))
		return
	}
	inv.Kernel = BriefKernel(r)
	note := ""
	if r.RingWrapped && !strings.Contains(r.Source, "journal") {
		note = "ring buffer wrapped and no journal: the count is a lower bound"
	}
	addSource(inv, kernelArea, r.Source, "ok", note)
}

// BriefKernel reduces a kernel report to the census's brief: the count of
// lines the kernel itself logged, the ring state and the largest groups.
func BriefKernel(r *protocol.KernelReport) *protocol.KernelBrief {
	b := &protocol.KernelBrief{
		Errors:          r.Total - r.Injected,
		Injected:        r.Injected,
		RingWrapped:     r.RingWrapped,
		Groups:          []protocol.KernelBriefGroup{},
		GroupsTruncated: r.GroupsTruncated,
	}
	for i, g := range r.Groups {
		if i >= kernelBriefGroups {
			b.GroupsTruncated += len(r.Groups) - kernelBriefGroups
			break
		}
		b.Groups = append(b.Groups, protocol.KernelBriefGroup{
			Msg: g.Pattern, Count: g.Count, Prio: g.Priority, UserspaceInjected: g.UserspaceInjected,
		})
	}
	return b
}
