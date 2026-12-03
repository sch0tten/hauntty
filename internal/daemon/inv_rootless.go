package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Rootless podman belonging to OTHER users.
//
// The fixed container targets cover the rootful scope and the daemon's own
// rootless scope. That is the whole picture only when the census runs as the
// user who owns the containers — which is exactly what stops being true when a
// hypervisor reaches into a guest, because guest-exec runs as root and root
// typically owns no rootless containers at all. Without this collector such a
// guest censuses as empty while a service runs in it, and the visibility block
// calls the census complete. That is the one failure the honesty model exists
// to prevent.
//
// Discovery is by artifact, never by invocation (ADR-0002): a live rootless
// podman leaves /run/user/<uid>/{podman/podman.sock,containers,libpod} behind,
// and those are stat-ed. No user is guessed at from /etc/passwd, so a user who
// has never run podman is never probed.

const userRuntimeRoot = "/run/user"

// rootlessUser is one uid with rootless podman state on this machine.
type rootlessUser struct {
	uid        int
	name       string // login name, or the uid as text when /etc/passwd has no entry
	runtimeDir string
	sock       string // API socket, when the user has podman.socket running
}

func (u rootlessUser) label() string {
	if u.name != "" {
		return u.name
	}
	return strconv.Itoa(u.uid)
}

// discoverRootlessPodman lists uids other than our own that have left rootless
// podman state in their runtime directory.
func discoverRootlessPodman() []rootlessUser {
	entries, err := os.ReadDir(userRuntimeRoot)
	if err != nil {
		return nil
	}
	self := os.Getuid()
	names := passwdNames()

	var out []rootlessUser
	for _, e := range entries {
		uid, err := strconv.Atoi(e.Name())
		if err != nil || uid == self {
			continue
		}
		dir := filepath.Join(userRuntimeRoot, e.Name())
		sock := filepath.Join(dir, "podman", "podman.sock")
		hasState := false
		if _, err := os.Stat(sock); err == nil {
			hasState = true
		} else {
			sock = ""
			for _, marker := range []string{"containers", "libpod"} {
				if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
					hasState = true
					break
				}
			}
		}
		if !hasState {
			continue
		}
		out = append(out, rootlessUser{uid: uid, name: names[uid], runtimeDir: dir, sock: sock})
	}
	return out
}

// otherStoreUser is another user's identity for reading their store: their
// home from /etc/passwd, XDG defaults (their environment is not ours to know),
// and the runtime directory their state was discovered in.
func otherStoreUser(u rootlessUser) storeUser {
	return storeUser{uid: u.uid, name: u.name, home: passwdHome(u.uid), runtimeDir: u.runtimeDir}
}

// passwdHome is uid's home directory from /etc/passwd ("" unknown).
func passwdHome(uid int) string {
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 6 && f[2] == strconv.Itoa(uid) {
			return f[5]
		}
	}
	return ""
}

// passwdNames maps uid to login name by reading /etc/passwd directly. os/user
// would do it too, but its cgo path changes what this binary links against for
// a lookup that is three fields of a text file.
func passwdNames() map[int]string {
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return map[int]string{}
	}
	return passwdNamesFrom(string(b))
}

// gatherRootlessPodman censuses each other user's rootless podman, tiered the
// same way as every other runtime: the user's API socket first (root can read
// any of them), then their CLI run as that user, then honestly denied.
func gatherRootlessPodman(inv *protocol.InventoryInfo, sudoOK bool) {
	users := discoverRootlessPodman()
	if len(users) == 0 {
		return
	}
	root := os.Geteuid() == 0
	podmanPath := lookPathOK("podman")

	for _, u := range users {
		area := "containers/podman-user-" + u.label()

		if u.sock != "" {
			get := unixGetter(u.sock)
			if body, err := get("/containers/json?all=true"); err == nil {
				if cs, perr := parseAPIContainers(body, "podman", "user"); perr == nil {
					readCtrStates(inv, area, "api", cs, apiStateFetch(get))
					inv.Containers = append(inv.Containers, withOwner(cs, u.label())...)
					addSource(inv, area, "api", "ok", "")
					continue
				}
			}
		}

		if !podmanPath {
			note := fmt.Sprintf("uid %d has rootless podman state in %s but no podman CLI is installed to read it", u.uid, u.runtimeDir)
			if root {
				// Root can still read the store itself (inv_store.go).
				ok, why := censusRootlessStore(inv, area, u.label(), otherStoreUser(u), "no podman CLI installed")
				if ok {
					continue
				}
				note += "; " + why
			}
			addSource(inv, area, "", "denied", note)
			continue
		}
		if !root && !sudoOK {
			addSource(inv, area, "", "denied",
				fmt.Sprintf("rootless containers of %s need root or sudo -n to read", u.label()))
			continue
		}

		// su, not sudo -u: a rootless podman needs its owner's XDG_RUNTIME_DIR
		// and login session, which su -s reproduces and sudo -u does not
		// reliably supply.
		asUser := func(podmanArgs ...string) (string, []string) {
			inner := fmt.Sprintf("XDG_RUNTIME_DIR=%s podman %s", shellQuote(u.runtimeDir), strings.Join(quoteAll(podmanArgs), " "))
			args := []string{"-s", "/bin/sh", u.label(), "-c", inner}
			if !root {
				return "sudo", append([]string{"-n", "su"}, args...)
			}
			return "su", args
		}
		source := "su"
		if !root {
			source = "sudo-su"
		}

		name, args := asUser("ps", "-a", "--format", cliTemplate)
		out, errb, err := invRun(name, args...)
		if err != nil {
			note := firstLine(errb)
			// Their podman cannot enter its user namespace either: read the
			// store. Only as root — reading another user's files through sudo
			// would mean running a reader as root, and the census does not
			// grow privilege it was not started with.
			if root && usernsFailure(errb) {
				ok, why := censusRootlessStore(inv, area, u.label(), otherStoreUser(u), usernsReason(errb))
				if ok {
					continue
				}
				note += "; " + why
			}
			status := "error"
			if looksDenied(errb, err) {
				status = "denied"
			}
			addSource(inv, area, source, status, note)
			continue
		}
		cs := parseCLIContainers(out, "podman", "user")
		// The inspect, as the same user, over the ids just listed (each
		// checked to be hex before it reaches the shell line).
		readCtrStates(inv, area, source, cs, func(ids []string) (map[string]ctrState, error) {
			name, args := asUser(inspectArgs(ids)...)
			return runInspect(invRun, name, args)
		})
		inv.Containers = append(inv.Containers, withOwner(cs, u.label())...)
		addSource(inv, area, source, "ok", "")
	}
}

// withOwner stamps the owning user onto rootless rows. Two users can run a
// container with the same name, so the owner is part of its identity.
func withOwner(cs []protocol.ContainerInfo, owner string) []protocol.ContainerInfo {
	for i := range cs {
		cs[i].Owner = owner
	}
	return cs
}
