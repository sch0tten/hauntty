package daemon

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// A census never starts anything, and a runtime's API socket can.
//
// docker.socket, podman.socket (system and per user), cri-docker.socket and
// their kind are socket activation: systemd listens on the path, and the
// first connection to it starts the service behind it. A census that
// connected to such a socket would start podman.service or docker.service
// in the machine it reads, and then report the unit it started. So no
// collector connects to a runtime socket, and no CLI that connects to one
// is run, unless the service behind it already runs.
//
// The tell is who holds the listening socket. A running service holds it
// (systemd passed it the descriptor, or it bound the path itself); a socket
// that only systemd holds (PID 1, or a user's `systemd --user` manager:
// both are named "systemd") is waiting to activate something. It is read
// from /proc, never by connecting: the listening inode of the path in
// /proc/net/unix, and the processes whose descriptors name that inode.
// Where those cannot be read (another account's processes), the process
// table decides: the runtime's own daemon is running, or it is not.
//
// Without systemd as PID 1 nothing activates on a connection (macOS, a
// container, another init), and a socket is used as it is.

// socketNotServed is a runtime socket a census must not connect to.
type socketNotServed struct{ why string }

func (e socketNotServed) Error() string { return e.why }

// dialRuntimeAPI connects to a runtime's API socket, only when the service
// behind it already runs.
func dialRuntimeAPI(ctx context.Context, sock string) (net.Conn, error) {
	if served, why := socketServed(sock); !served {
		return nil, socketNotServed{why}
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", sock)
}

// socketServed says whether the service behind the unix socket at path
// already runs, and when it does not, why it is not to be connected to.
func socketServed(path string) (bool, string) {
	if comm, err := os.ReadFile(filepath.Join(procRoot, "1", "comm")); err != nil || strings.TrimSpace(string(comm)) != "systemd" {
		return true, "" // nothing activates a socket on connection here
	}
	inodes, err := listeningInodes(path)
	if err != nil {
		return runtimeRunning(path)
	}
	if len(inodes) == 0 {
		return false, socketIdleWhy(path, idleNone)
	}
	switch socketHolders(inodes) {
	case holderService:
		return true, ""
	case holderSystemdOnly:
		return false, socketIdleWhy(path, idleSystemd)
	}
	return runtimeRunning(path)
}

// Why a socket is not served, as sockIdleShell names it.
const (
	idleSystemd = "systemd" // only systemd listens on it
	idleNone    = "none"    // nothing listens on it
)

// socketIdleWhy is the note for a socket a census does not connect to, in
// the same words on a host and in a guest.
func socketIdleWhy(path, kind string) string {
	if kind == idleNone {
		return "nothing listens on " + path + " (a socket file left behind)"
	}
	return fmt.Sprintf("only systemd listens on %s: the service behind it is not running, and a connection would start it (socket activation); a census starts nothing", path)
}

// sockIdleShell defines __si for the shell probe (which runs as root, so
// every holder is visible): `__si <path>` prints idleSystemd or idleNone
// when a census must not connect to the socket at path, and nothing when
// the service behind it runs or systemd is not PID 1. It reads /proc and
// connects to nothing, as socketServed.
const sockIdleShell = `__si() {
  [ "$(cat /proc/1/comm 2>/dev/null)" = systemd ] || return 0
  __p=$(readlink -f "$1" 2>/dev/null) || __p=$1
  __i=$(awk -v a="$1" -v b="$__p" 'NR > 1 && $4 == "00010000" && ($8 == a || $8 == b) { printf "%s ", $7 }' /proc/net/unix 2>/dev/null)
  [ -n "$__i" ] || { echo ` + idleNone + `; return 0; }
  ls -l /proc/[0-9]*/fd 2>/dev/null | awk -v want="$__i" '
    BEGIN { k = split(want, a, " "); for (j = 1; j <= k; j++) w["socket:[" a[j] "]"] = 1 }
    /^\/proc\/[0-9]+\/fd:$/ { pid = $0; sub(/^\/proc\//, "", pid); sub(/\/fd:$/, "", pid); next }
    pid != "" && ($NF in w) { c = ""; f = "/proc/" pid "/comm"; getline c < f; close(f); if (c != "systemd") s = 1; h = 1 }
    END { if (h && !s) print "` + idleSystemd + `" }'
}
`

// listeningInodes are the inodes of the listening unix sockets bound at
// path (as given, or with its symlinks resolved: /var/run is /run).
func listeningInodes(path string) (map[string]bool, error) {
	want := map[string]bool{path: true}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		want[r] = true
	}
	f, err := os.Open(filepath.Join(procRoot, "net", "unix"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	inodes := map[string]bool{}
	sc := bufio.NewScanner(f)
	for first := true; sc.Scan(); first = false {
		// Num RefCount Protocol Flags Type St Inode Path; flags 00010000 is
		// __SO_ACCEPTCON, a listening socket.
		fl := strings.Fields(sc.Text())
		if first || len(fl) < 8 || fl[3] != "00010000" || !want[fl[7]] {
			continue
		}
		inodes[fl[6]] = true
	}
	return inodes, sc.Err()
}

type holder int

const (
	holderUnknown     holder = iota // no holder could be seen
	holderService                   // a process other than systemd holds it
	holderSystemdOnly               // only systemd holds it
)

// socketHolders looks for the processes whose descriptors are one of the
// socket inodes.
func socketHolders(inodes map[string]bool) holder {
	links := map[string]bool{}
	for ino := range inodes {
		links["socket:["+ino+"]"] = true
	}
	dirs, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*"))
	systemd := false
	for _, d := range dirs {
		fds, err := os.ReadDir(filepath.Join(d, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			l, err := os.Readlink(filepath.Join(d, "fd", fd.Name()))
			if err != nil || !links[l] {
				continue
			}
			comm, _ := os.ReadFile(filepath.Join(d, "comm"))
			if strings.TrimSpace(string(comm)) != "systemd" {
				return holderService
			}
			systemd = true
			break
		}
	}
	if systemd {
		return holderSystemdOnly
	}
	return holderUnknown
}

// runtimeRunning decides a socket whose holders could not be seen by the
// process table: the runtime that serves such a path runs, or it does not.
func runtimeRunning(path string) (bool, string) {
	base := filepath.Base(path)
	var comm string
	var match func(procEntry) bool
	switch {
	case strings.Contains(base, "cri-dockerd"):
		comm = "cri-dockerd"
	case strings.Contains(base, "docker"):
		comm = "dockerd"
	case strings.Contains(base, "podman"):
		comm = "podman"
		match = func(p procEntry) bool { return hasArgs(p.args, "system", "service") }
	case strings.Contains(base, "containerd"):
		comm = "containerd"
	case strings.Contains(base, "crio"):
		comm = "crio"
	default:
		return false, "the processes that hold " + path + " cannot be read, and no runtime is known for it: not connected (a census starts nothing)"
	}
	for _, p := range procsByComm(comm) {
		if match == nil || match(p) {
			return true, ""
		}
	}
	return false, fmt.Sprintf("no %s is running, and %s may be socket-activated (its holders cannot be read here): not connected, a census starts nothing", comm, path)
}

// hasArgs says whether args holds words, in order, one after the other.
func hasArgs(args []string, words ...string) bool {
	for i := 0; i+len(words) <= len(args); i++ {
		ok := true
		for j, w := range words {
			if args[i+j] != w {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
