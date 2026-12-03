package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Container discovery reads each runtime the way the user asked for it to be
// read: the runtime's own unix socket API first (no CLI dependency, no parsing
// of human output), then the CLI, then the CLI under passwordless sudo for the
// rootful scope. Every target is probed and reported — an absent runtime and a
// denied one must be distinguishable in the result.

// containerTarget is one (runtime, scope) pair to census.
type containerTarget struct {
	runtime  string // "docker" | "podman"
	scope    string // "system" (rootful) | "user" (rootless)
	socket   string // runtime API socket path
	cli      string // CLI binary name
	useSudo  bool   // CLI needs sudo -n for this scope
	hostFlag bool   // pass the socket to the CLI (--host): its default would answer for another scope
}

// dockerSystemSockets are where a rootful dockerd listens (/var/run is /run
// on every current distro, but not on every old one).
var dockerSystemSockets = []string{"/var/run/docker.sock", "/run/docker.sock"}

// containerTargets are the fixed (runtime, scope) pairs. dockerds is the
// process table's dockerd entries: a rootless docker target joins only when
// this user has one running or has left its socket behind — artifacts, never
// a CLI call.
func containerTargets(dockerds []procEntry) []containerTarget {
	uid := os.Getuid()
	ts := []containerTarget{
		// Docker is system-scoped; socket access is granted via the docker
		// group, so try the socket and plain CLI before sudo.
		{runtime: "docker", scope: "system", socket: firstPresent(dockerSystemSockets), cli: "docker", useSudo: true},
	}
	if userSock := fmt.Sprintf("%s/%d/docker.sock", userRuntimeRoot, uid); os.Geteuid() != 0 &&
		(exists(userSock) || dockerdRunning(dockerds, uid)) {
		// Rootless docker: its own daemon and socket. The plain CLI would
		// answer for whichever context is current, so it is pointed at the
		// socket explicitly.
		ts = append(ts, containerTarget{runtime: "docker", scope: "user", socket: userSock, cli: "docker", hostFlag: true})
	}
	return append(ts,
		// Rootful podman: the plain CLI would silently answer for the ROOTLESS
		// view (a classic census lie), so the CLI tier is sudo-only.
		containerTarget{runtime: "podman", scope: "system", socket: "/run/podman/podman.sock", cli: "podman", useSudo: true},
		// Rootless podman: the daemon's own user.
		containerTarget{runtime: "podman", scope: "user", socket: fmt.Sprintf("%s/%d/podman/podman.sock", userRuntimeRoot, uid), cli: "podman"},
	)
}

// firstPresent is the first path that exists, else the first path.
func firstPresent(paths []string) string {
	for _, p := range paths {
		if exists(p) {
			return p
		}
	}
	return paths[0]
}

// dockerdRunning says whether a dockerd owned by uid is running.
func dockerdRunning(dockerds []procEntry, uid int) bool {
	for _, p := range dockerds {
		if p.uid == uid {
			return true
		}
	}
	return false
}

// dockerNoSocket decides a docker target whose API socket does not exist,
// by artifact alone. No socket and no dockerd is "absent" whether or not the
// CLI is installed: a docker CLI with its daemon disabled (docker.service and
// docker.socket both off) runs nothing, and asking it only produces "cannot
// connect": reported as a failed probe, that would be a blind spot over an
// empty host. A dockerd that IS running without the default socket is
// listening somewhere else, so the CLI tiers still ask it (proceed).
func dockerNoSocket(t containerTarget, cliInstalled, dockerdUp bool) (note string, proceed bool) {
	if dockerdUp {
		return "", true
	}
	if t.scope == "user" {
		return "no rootless dockerd running, no socket at " + t.socket, false
	}
	if cliInstalled {
		return "docker CLI installed, daemon not running (no socket at " + t.socket + ")", false
	}
	return "docker not installed, no socket", false
}

// apiContainer is the Docker-compatible /containers/json shape. Podman's
// socket serves the same compat endpoint, so ONE parser covers both runtimes —
// that is why the API tier queries /containers/json and not /libpod/….
type apiContainer struct {
	ID     string   `json:"Id"`
	Names  []string `json:"Names"`
	Image  string   `json:"Image"`
	State  string   `json:"State"`
	Status string   `json:"Status"`
	Ports  []struct {
		IP          string `json:"IP"`
		PrivatePort int    `json:"PrivatePort"`
		PublicPort  int    `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
	Labels map[string]string `json:"Labels"`
}

func gatherContainers(inv *protocol.InventoryInfo, sudoOK bool) {
	// Kubernetes pods' containers first in the source list: when a node runs
	// them, they are usually most of what it runs (inv_k8s.go).
	gatherK8s(inv, sudoOK)
	gatherRootlessPodman(inv, sudoOK)
	dockerds := procsByComm("dockerd")
	for _, t := range containerTargets(dockerds) {
		area := fmt.Sprintf("containers/%s-%s", t.runtime, t.scope)

		// Docker with no socket: decided by artifact before any CLI runs.
		if _, err := os.Stat(t.socket); t.runtime == "docker" && errors.Is(err, os.ErrNotExist) {
			owner := 0
			if t.scope == "user" {
				owner = os.Getuid()
			}
			if note, proceed := dockerNoSocket(t, lookPathOK(t.cli), dockerdRunning(dockerds, owner)); !proceed {
				addSource(inv, area, "", "absent", note)
				continue
			}
		}

		// A docker socket only systemd listens on: dockerd is not running,
		// and the API tier and the CLI would both start it (inv_sockact.go).
		if t.runtime == "docker" && exists(t.socket) {
			if served, why := socketServed(t.socket); !served {
				addSource(inv, area, "", "absent", why)
				continue
			}
		}

		// Tier 1: the runtime's API socket, read directly.
		if _, err := os.Stat(t.socket); err == nil {
			get := unixGetter(t.socket)
			body, err := get("/containers/json?all=true")
			if err == nil {
				if cs, perr := parseAPIContainers(body, t.runtime, t.scope); perr == nil {
					readCtrStates(inv, area, "api", cs, apiStateFetch(get))
					inv.Containers = append(inv.Containers, cs...)
					addSource(inv, area, "api", "ok", "")
					continue
				}
			}
			// Socket exists but did not answer usefully (EACCES, stale, old
			// API) — fall through to the CLI tiers rather than concluding.
		}

		// The rootful-podman trap, inverted. Plain `podman ps` answers for
		// whoever runs it, so as ROOT the rootless target would return the
		// ROOTFUL store — the same containers again, under the wrong scope.
		// This never showed while the daemon ran as a user; it appears the
		// moment a census runs as root, which is every guest-agent census.
		if t.runtime == "podman" && t.scope == "user" && os.Geteuid() == 0 {
			addSource(inv, area, "", "absent",
				"running as root: this scope is the rootful store, already censused as containers/podman-system")
			continue
		}

		// Tier 2/3: CLI, plain or under sudo -n.
		if _, err := exec.LookPath(t.cli); err != nil {
			if _, serr := os.Stat(t.socket); serr != nil {
				addSource(inv, area, "", "absent", t.cli+" not installed, no socket")
				continue
			}
			addSource(inv, area, "", "denied", "socket present but unreadable and no "+t.cli+" CLI")
			continue
		}

		psArgs := []string{"ps", "-a", "--format", cliTemplate}
		var hostArgs []string
		if t.hostFlag {
			hostArgs = []string{"--host", "unix://" + t.socket}
			psArgs = append(append([]string{}, hostArgs...), psArgs...)
		}
		if t.useSudo {
			if !sudoOK {
				// Rootful view without sudo would be a lie (podman) or a
				// guaranteed EACCES (docker w/o group) — report, don't guess.
				if t.runtime == "docker" {
					if cs, src, ok := tryPlainDockerCLI(t, psArgs); ok {
						readCtrStates(inv, area, src, cs, cliStateFetch(invRun, t.cli, hostArgs...))
						inv.Containers = append(inv.Containers, cs...)
						addSource(inv, area, src, "ok", "")
						continue
					}
				}
				addSource(inv, area, "", "denied", "needs sudo -n (unavailable)")
				continue
			}
			out, errb, err := invRun("sudo", append([]string{"-n", t.cli}, psArgs...)...)
			if err != nil {
				status := "error"
				if looksDenied(errb, err) {
					status = "denied"
				}
				addSource(inv, area, "sudo-cli", status, firstLine(errb))
				continue
			}
			cs := parseCLIContainers(out, t.runtime, t.scope)
			readCtrStates(inv, area, "sudo-cli", cs, cliStateFetch(invRun, "sudo", append([]string{"-n", t.cli}, hostArgs...)...))
			inv.Containers = append(inv.Containers, cs...)
			addSource(inv, area, "sudo-cli", "ok", "")
			continue
		}

		out, errb, err := invRun(t.cli, psArgs...)
		if err != nil {
			note := firstLine(errb)
			// Rootless podman that cannot get its user namespace answers
			// nothing at all; its store on disk still says what exists.
			if t.runtime == "podman" && t.scope == "user" && usernsFailure(errb) {
				ok, why := censusRootlessStore(inv, area, "", selfStoreUser(), usernsReason(errb))
				if ok {
					continue
				}
				note += "; " + why
			}
			status := "error"
			if looksDenied(errb, err) {
				status = "denied"
			}
			addSource(inv, area, "cli", status, note)
			continue
		}
		cs := parseCLIContainers(out, t.runtime, t.scope)
		readCtrStates(inv, area, "cli", cs, cliStateFetch(invRun, t.cli, hostArgs...))
		inv.Containers = append(inv.Containers, cs...)
		addSource(inv, area, "cli", "ok", "")
	}
}

// selfStoreUser is the daemon's own identity, for reading its own store.
func selfStoreUser() storeUser {
	uid := os.Getuid()
	u := storeUser{
		uid:        uid,
		name:       orDefault(passwdNames()[uid], os.Getenv("USER")),
		xdgData:    os.Getenv("XDG_DATA_HOME"),
		xdgConfig:  os.Getenv("XDG_CONFIG_HOME"),
		runtimeDir: os.Getenv("XDG_RUNTIME_DIR"),
	}
	u.home, _ = os.UserHomeDir()
	return u
}

// tryPlainDockerCLI handles the docker-group case: no sudo available, but the
// user's plain `docker ps` may still reach the system daemon via group access.
func tryPlainDockerCLI(t containerTarget, psArgs []string) ([]protocol.ContainerInfo, string, bool) {
	out, _, err := invRun(t.cli, psArgs...)
	if err != nil {
		return nil, "", false
	}
	return parseCLIContainers(out, t.runtime, t.scope), "cli", true
}

// cliTemplate is a Go template both docker and podman accept, emitting
// tab-separated fields — uniform across runtimes and versions, unlike their
// diverging `--format json` shapes.
const cliTemplate = "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.State}}\t{{.Status}}\t{{.Ports}}"

// parseCLIContainers parses the tab-separated cliTemplate output.
func parseCLIContainers(out, runtime, scope string) []protocol.ContainerInfo {
	var cs []protocol.ContainerInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 5 {
			continue
		}
		c := protocol.ContainerInfo{
			Runtime: runtime,
			Scope:   scope,
			ID:      shortID(f[0]),
			Name:    strings.TrimPrefix(strings.Split(f[1], ",")[0], "/"),
			Image:   f[2],
			State:   f[3],
			Status:  f[4],
		}
		if len(f) >= 6 && strings.TrimSpace(f[5]) != "" {
			for _, p := range strings.Split(f[5], ",") {
				c.Ports = append(c.Ports, strings.TrimSpace(p))
			}
		}
		cs = append(cs, c)
	}
	return cs
}

// parseAPIContainers parses the Docker-compat /containers/json body.
func parseAPIContainers(body []byte, runtime, scope string) ([]protocol.ContainerInfo, error) {
	var raw []apiContainer
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	cs := make([]protocol.ContainerInfo, 0, len(raw))
	for _, a := range raw {
		c := protocol.ContainerInfo{
			Runtime: runtime,
			Scope:   scope,
			ID:      shortID(a.ID),
			Image:   a.Image,
			State:   a.State,
			Status:  a.Status,
			Labels:  a.Labels,
		}
		if len(a.Names) > 0 {
			c.Name = strings.TrimPrefix(a.Names[0], "/")
		}
		seen := map[string]bool{}
		for _, p := range a.Ports {
			var s string
			if p.PublicPort > 0 {
				ip := p.IP
				if ip == "" {
					ip = "0.0.0.0"
				}
				s = fmt.Sprintf("%s:%d->%d/%s", ip, p.PublicPort, p.PrivatePort, p.Type)
			} else {
				s = fmt.Sprintf("%d/%s", p.PrivatePort, p.Type)
			}
			if !seen[s] {
				seen[s] = true
				c.Ports = append(c.Ports, s)
			}
		}
		cs = append(cs, c)
	}
	return cs, nil
}

// unixGetter returns one HTTP GET over a unix socket (how docker/podman
// expose their APIs), each request under the inventory timeout, with one
// client: the requests of one scope (its list, then each container's
// inspect) share a connection. Pure stdlib — no client libraries, per
// ADR-0001's "shell out; do not link" (an HTTP GET links even less).
func unixGetter(sock string) func(path string) ([]byte, error) {
	client := &http.Client{
		Timeout: invCmdTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialRuntimeAPI(ctx, sock) // never a socket that would start a service (inv_sockact.go)
			},
		},
	}
	return func(path string) ([]byte, error) {
		resp, err := client.Get("http://localhost" + path)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("api status %d", resp.StatusCode)
		}
		// Bounded read: a containers list is KBs; a runaway body must not
		// balloon the daemon.
		const maxBody = 8 << 20
		return io.ReadAll(io.LimitReader(resp.Body, maxBody))
	}
}

// lookPathOK reports whether a binary exists WITHOUT running it — the probe
// invariant in one call: on some distros an absent container tool is a shim
// that installs the runtime the moment it is invoked.
func lookPathOK(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}
