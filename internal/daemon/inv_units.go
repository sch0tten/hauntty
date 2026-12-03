package daemon

import (
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// systemd units in the census. What runs as a service is half of what a
// machine runs, and a census that stops at ports and containers leaves its
// reader to write `systemctl` scripts per host and per guest.
//
// Reported, compactly:
//   - running system services that are NOT stock OS plumbing (stockUnit);
//     the stock ones are only counted (units_stock),
//   - running services in each user manager that is up (user@<uid>.service
//     running — lingering users and logged-in ones), same filter,
//   - every failed unit, stock or not: a failure is news either way.
//
// Tiers per user manager: `systemctl --user -M <user>@` as is (works for the
// running identity and for root), then under `sudo -n`, else "denied" — a
// blind spot, never an empty list.

const unitsArea = "units"

// stockUnitNames are services a stock Debian/Ubuntu/RHEL/Fedora install runs
// on its own. Exact names, without the .service suffix.
var stockUnitNames = map[string]bool{
	"accounts-daemon": true, "acpid": true, "apparmor": true, "apport": true, "atd": true,
	"auditd": true, "avahi-daemon": true, "bluetooth": true, "chrony": true, "chronyd": true,
	"colord": true, "console-setup": true, "cron": true, "crond": true, "cups": true,
	"cups-browsed": true, "dbus": true, "dbus-broker": true, "firewalld": true, "fwupd": true,
	"gdm": true, "gdm3": true, "haveged": true, "irqbalance": true, "iscsid": true,
	"kerneloops": true, "keyboard-setup": true, "lvm2-lvmpolld": true, "lvm2-monitor": true, "mdmonitor": true,
	"ModemManager": true, "multipathd": true, "networkd-dispatcher": true, "NetworkManager": true,
	"NetworkManager-dispatcher": true, "nscd": true, "open-vm-tools": true, "packagekit": true,
	"polkit": true, "power-profiles-daemon": true, "qemu-guest-agent": true, "rngd": true,
	"rsyslog": true, "rtkit-daemon": true, "snapd": true, "ssh": true, "sshd": true,
	"switcheroo-control": true, "thermald": true, "tuned": true, "udisks2": true, "ufw": true,
	"unattended-upgrades": true, "upower": true, "uuidd": true, "vgauth": true, "whoopsie": true,
	"wpa_supplicant": true, "getty@tty1": true, "lxd-agent": true, "serial-getty@ttyS0": true,
	"cloud-init": true, "cloud-init-local": true, "cloud-config": true, "cloud-final": true,
	"plymouth-start": true, "low-memory-monitor": true, "kmod-static-nodes": true,
}

// stockUnitPrefixes cover families of stock services.
var stockUnitPrefixes = []string{
	"systemd-", "getty@", "serial-getty@", "user@", "user-runtime-dir@", "plymouth-", "lvm2-",
	"dm-event", "blk-availability", "cloud-init",
}

// stockUserUnitNames / prefixes: what a desktop or a bare user manager runs
// for every user.
var stockUserUnitNames = map[string]bool{
	"dbus": true, "dbus-broker": true, "pipewire": true, "pipewire-pulse": true, "wireplumber": true,
	"filter-chain": true, "mpris-proxy": true, "pulseaudio": true, "obex": true, "dconf": true,
	"gpg-agent": true, "ssh-agent": true, "p11-kit-server": true, "speech-dispatcher": true,
	"snapd.session-agent": true, "xdg-permission-store": true, "xdg-document-portal": true,
	"xdg-desktop-portal": true, "xdg-desktop-portal-gtk": true, "xdg-desktop-portal-gnome": true,
	"at-spi-dbus-bus": true, "evolution-source-registry": true, "evolution-calendar-factory": true,
	"evolution-addressbook-factory": true, "tracker-miner-fs-3": true, "localsearch-3": true,
	"tinysparql-3": true, "gvfs-daemon": true, "gcr-ssh-agent": true,
}

var stockUserUnitPrefixes = []string{"gvfs-", "gnome-", "org.gnome.", "org.freedesktop.", "xdg-", "goa-", "evolution-", "tracker-", "at-spi"}

// stockUnit reports whether a running service is stock plumbing for its scope.
func stockUnit(unit, scope string) bool {
	name := strings.TrimSuffix(unit, ".service")
	names, prefixes := stockUnitNames, stockUnitPrefixes
	if scope == "user" {
		names, prefixes = stockUserUnitNames, stockUserUnitPrefixes
	}
	if names[name] {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// unitLine is one row of `systemctl list-units --no-legend --plain`.
type unitLine struct {
	Unit, Load, Active, Sub, Desc string
}

// parseListUnits reads `systemctl list-units --no-legend --plain` output:
// UNIT LOAD ACTIVE SUB DESCRIPTION..., whitespace-separated, a leading "●"
// marker on failed rows in some versions.
func parseListUnits(out string) []unitLine {
	var rows []unitLine
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "●")))
		if len(f) < 4 {
			continue
		}
		rows = append(rows, unitLine{Unit: f[0], Load: f[1], Active: f[2], Sub: f[3], Desc: strings.Join(f[4:], " ")})
	}
	return rows
}

var userManagerRE = regexp.MustCompile(`^user@(\d+)\.service$`)

func unitDesc(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:59]) + "…"
	}
	return s
}

// gatherUnits dispatches on the machine's init (inv.OS): the unit census
// speaks systemd. A machine run by another real init (OpenRC, sysvinit,
// busybox) has services this census cannot list, which is recorded as
// "unsupported" — a blind spot — rather than as an empty, complete answer.
// named are the --unit names to report whatever their state.
func gatherUnits(inv *protocol.InventoryInfo, sudoOK bool, named []string) {
	_, lookErr := exec.LookPath("systemctl")
	dispatchUnits(inv, lookErr == nil, named, func() {
		collectUnits(inv, invRun, sudoOK, os.Geteuid() == 0, lookupUserName, named)
	})
}

// dispatchUnits is the init dispatch itself, shared by every tier that
// censuses units (the collectors here; the shell probe's parser): collect
// runs only on a machine whose services systemd runs.
func dispatchUnits(inv *protocol.InventoryInfo, haveSystemctl bool, named []string, collect func()) {
	init := ""
	if inv.OS != nil {
		init = inv.OS.Init
	}
	switch {
	case initRunsServices(init):
		addSource(inv, unitsArea, "", "unsupported", "init is "+init+": its services are not listed (the unit census reads systemd only)")
	case !haveSystemctl:
		note := "no systemctl (not a systemd machine)"
		if len(named) > 0 {
			// Asked for by name and not answerable: that is a blind spot.
			addSource(inv, unitsArea, "", "unsupported", note+" — --unit "+strings.Join(named, ",")+" not looked up")
			return
		}
		addSource(inv, unitsArea, "", "absent", note)
	default:
		collect()
	}
}

func lookupUserName(uid string) string {
	if u, err := user.LookupId(uid); err == nil {
		return u.Username
	}
	return ""
}

// cmdRunner runs one command and returns stdout, stderr, error: invRun here,
// a guest-agent shell when a hypervisor fills in for an older guest binary.
type cmdRunner func(name string, args ...string) (string, string, error)

// collectUnits is gatherUnits after the systemctl check (testable, and
// runnable over the guest agent).
//
// Every listed unit also gets its enabled state (systemctl show, one call per
// manager), and each name in named — system units — is reported whether or
// not it runs: state active | inactive | failed | … | absent.
func collectUnits(inv *protocol.InventoryInfo, unitRunner cmdRunner, sudoOK, root bool, userName func(string) string, named []string) {
	listArgs := []string{"list-units", "--type=service", "--state=running", "--no-legend", "--plain", "--no-pager"}
	failedArgs := []string{"list-units", "--state=failed", "--no-legend", "--plain", "--no-pager"}

	out, errb, err := unitRunner("systemctl", listArgs...)
	if err != nil {
		addSource(inv, unitsArea, "systemctl", "error", firstLine(orDefault(errb, errString(err))))
		return
	}
	isNamed := map[string]bool{}
	for _, n := range named {
		isNamed[n] = true
	}
	sysFrom := len(inv.Units)
	running := parseListUnits(out)
	var users []string // uids with a running user manager
	for _, u := range running {
		if m := userManagerRE.FindStringSubmatch(u.Unit); m != nil {
			users = append(users, m[1])
		}
		if isNamed[u.Unit] {
			continue // reported once, by its --unit row below
		}
		if stockUnit(u.Unit, "system") {
			inv.UnitsStock++
			continue
		}
		inv.Units = append(inv.Units, protocol.UnitInfo{Unit: u.Unit, Scope: "system", State: "running", Desc: unitDesc(u.Desc)})
	}
	if fout, _, ferr := unitRunner("systemctl", failedArgs...); ferr == nil {
		for _, u := range parseListUnits(fout) {
			if isNamed[u.Unit] {
				continue
			}
			inv.Units = append(inv.Units, protocol.UnitInfo{Unit: u.Unit, Scope: "system", State: "failed", Desc: unitDesc(u.Desc)})
		}
	}
	addSource(inv, unitsArea, "systemctl", "ok", annotateUnits(inv, sysFrom, unitRunner, []string{"systemctl"}, named))

	sort.Slice(users, func(i, j int) bool { a, _ := strconv.Atoi(users[i]); b, _ := strconv.Atoi(users[j]); return a < b })
	for _, uid := range users {
		name := userName(uid)
		area := "units/user-" + orDefault(name, uid)
		if name == "" {
			addSource(inv, area, "", "error", "uid "+uid+" has a user manager but no passwd entry")
			continue
		}
		machine := "--machine=" + name + "@"
		args := append([]string{"--user", machine}, listArgs...)
		fargs := append([]string{"--user", machine}, failedArgs...)
		src := "systemctl"
		out, errb, err := unitRunner("systemctl", args...)
		if err != nil && !root && sudoOK {
			src = "sudo-systemctl"
			out, errb, err = unitRunner("sudo", append([]string{"-n", "systemctl"}, args...)...)
			fargs = append([]string{"-n", "systemctl"}, fargs...)
		}
		if err != nil {
			status := "error"
			if looksDenied(errb, err) || !root {
				// Another user's manager without root or sudo is a
				// permission boundary, whatever words systemctl used.
				status = "denied"
			}
			addSource(inv, area, src, status, firstLine(orDefault(errb, errString(err))))
			continue
		}
		userFrom := len(inv.Units)
		for _, u := range parseListUnits(out) {
			if stockUnit(u.Unit, "user") {
				continue
			}
			inv.Units = append(inv.Units, protocol.UnitInfo{Unit: u.Unit, Scope: "user", Owner: name, State: "running", Desc: unitDesc(u.Desc)})
		}
		fname := "systemctl"
		prefix := []string{"systemctl", "--user", machine}
		if src == "sudo-systemctl" {
			fname = "sudo"
			prefix = []string{"sudo", "-n", "systemctl", "--user", machine}
		}
		if fout, _, ferr := unitRunner(fname, fargs...); ferr == nil {
			for _, u := range parseListUnits(fout) {
				inv.Units = append(inv.Units, protocol.UnitInfo{Unit: u.Unit, Scope: "user", Owner: name, State: "failed", Desc: unitDesc(u.Desc)})
			}
		}
		addSource(inv, area, src, "ok", annotateUnits(inv, userFrom, unitRunner, prefix, nil))
	}
}
