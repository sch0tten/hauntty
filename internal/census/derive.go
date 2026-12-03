package census

import (
	"sort"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Derived facts (ADR-0010): what an agent used to compute with grep,
// awk and Python over a saved census, computed once here, from one machine's
// own flat lines, and written as flat lines — so the join and the counts are
// under the same contract as everything else and reach every view.
//
//   - a port line gains ctr=<name> (and owner=<user> for a container that is
//     not rootful) when a container of the same machine that is up (ctrUp:
//     running or paused) publishes that port;
//   - one `count` line per machine that was read (ctr.restarted only where
//     every container's restart count was read).
//
// Both are functions of the flat lines alone: nothing is probed, no daemon
// or wire field is involved, and a census saved by an older release gets
// them when this build renders it (--from, --diff). --diff never compares
// them (classDerived): the container that went away is the diff line, not
// the count that followed it.

// publishedPort is one "<host>:<lo>[-<hi>]-><ctr port>/<proto>" entry of a
// container's ports=.
type publishedPort struct {
	proto  string
	lo, hi int
	host   string // "" when the runtime printed none
}

// parsePublished reads one published-port entry as docker and podman print
// it: 0.0.0.0:8080->80/tcp, :::8080->80/tcp, [::]:8080->80/tcp,
// 127.0.0.1:8000-8010->8000-8010/tcp, 8080->80/udp. An entry with no "->"
// (80/tcp: exposed, not published) is not a published port.
func parsePublished(s string) (publishedPort, bool) {
	left, right, ok := strings.Cut(strings.TrimSpace(s), "->")
	if !ok || left == "" {
		return publishedPort{}, false
	}
	p := publishedPort{proto: "tcp"}
	if i := strings.LastIndexByte(right, '/'); i >= 0 && i+1 < len(right) {
		p.proto = strings.ToLower(right[i+1:])
	}
	ports := left
	if i := strings.LastIndexByte(left, ':'); i >= 0 {
		p.host, ports = strings.Trim(left[:i], "[]"), left[i+1:]
	}
	lo, hi, isRange := strings.Cut(ports, "-")
	var err error
	if p.lo, err = strconv.Atoi(lo); err != nil || p.lo <= 0 {
		return publishedPort{}, false
	}
	p.hi = p.lo
	if isRange {
		if p.hi, err = strconv.Atoi(hi); err != nil || p.hi < p.lo {
			return publishedPort{}, false
		}
	}
	return p, true
}

// covers says whether a published port is the listener <proto>/<port> bound
// to addrs (a port line's addrs=, IPv6 in brackets). The protocol and the
// host port must match, and the address must agree: a port published on
// every address is a listener bound to every address (0.0.0.0 or [::]); a
// port published on ONE address is a listener bound to that address. A
// process that merely shares the port number on another address is another
// thing, and naming a container for it would hide exactly the listener an
// operator is looking for. A side with no address (the runtime printed
// none, the listener's could not be read) decides nothing.
func (p publishedPort) covers(proto string, port int, addrs string) bool {
	if p.proto != proto || port < p.lo || port > p.hi {
		return false
	}
	if addrs == "" || p.host == "" {
		return true
	}
	anyHost := addrClass(p.host) == "any"
	for _, a := range strings.Split(addrs, ",") {
		if anyHost && addrClass(a) == "any" || !anyHost && strings.Trim(a, "[]") == p.host {
			return true
		}
	}
	return false
}

// ctrUp says whether a container in this state holds what it is configured
// to have: its published ports and its addresses. A running container does,
// and so does a paused one (its processes are frozen; its network and its
// port forwards stay). One that exited, was created and never started, is
// restarting between two runs or is dead holds neither: its ports= is then
// only the mapping it is configured with, which podman prints whatever the
// state. bind=, ip= and the port lines' ctr= all go by this one rule, so the
// ctr side and the port side of a census name the same machines.
func ctrUp(state string) bool { return state == "running" || state == "paused" }

// ctrScope splits a ctr line's scope token "<runtime>/<scope>[:<owner>]".
func ctrScope(tok string) (runtime, scope, owner string) {
	tok, owner, _ = strings.Cut(tok, ":")
	runtime, scope, _ = strings.Cut(tok, "/")
	return
}

// deriveMachine adds the derived facts to ONE machine's entries, in place:
// ctr= / owner= on its port lines, and — when the machine was read — its
// count line, returned appended. Entries of other paths are left alone.
func deriveMachine(es []FlatEntry) []FlatEntry {
	if len(es) == 0 {
		return es
	}
	type pub struct {
		publishedPort
		ctr, owner string
		infra      bool
	}
	var pubs []pub
	var machine *FlatEntry
	blind := map[string]bool{} // parts of the census not read on this machine
	counts := map[string]int{}
	stateUnread := false // a container whose restart count was not read
	tcp := map[string]bool{}
	for i := range es {
		e := &es[i]
		switch e.Kind {
		case "machine":
			machine = e
		case "blind":
			if len(e.ID) > 0 {
				for _, a := range []string{"containers", "ports", "units", "vms", protocol.ContainerStateArea} {
					if blindCovers(e.ID[0], a) {
						blind[a] = true
					}
				}
			}
		case "count":
			return es // already derived (a .flat written by this release)
		case "ctr":
			// The restart counts, any state (a crash loop that gave up is
			// exited); not known if one line's was not read, as a question
			// about them counts it (ctrStateRead).
			if !ctrStateRead(*e, false) {
				stateUnread = true
			} else if e.Field("infra") == "" && (e.Field("restarts") != "0" || e.Field("state") == "restarting") {
				counts["ctr.restarted"]++
			}
			if !ctrUp(e.Field("state")) || len(e.ID) < 2 {
				continue
			}
			_, scope, owner := ctrScope(e.ID[0])
			infra := e.Field("infra") != ""
			if !infra && e.Field("state") == "running" {
				counts["ctr"]++
				switch scope {
				case "system", "user", "k8s":
					counts["ctr."+scope]++
				}
			}
			if scope == "system" {
				owner = "" // rootful: root owns it, and saying so names nothing
			}
			for _, one := range strings.Split(e.Field("ports"), ",") {
				if p, ok := parsePublished(one); ok {
					pubs = append(pubs, pub{p, e.ID[1], owner, infra})
				}
			}
		case "port":
			if len(e.ID) > 0 && strings.HasPrefix(e.ID[0], "tcp/") {
				tcp[e.ID[0]] = true
			}
		case "unit":
			if e.Field("state") == "failed" {
				counts["unit.failed"]++
			}
		case "vm":
			if e.Field("state") == "running" {
				counts["vm"]++
			}
		}
	}
	if len(pubs) > 0 {
		for i := range es {
			e := &es[i]
			if e.Kind != "port" || len(e.ID) == 0 || e.Field("vm") != "" || e.Field("ctr") != "" {
				continue
			}
			proto, num, _ := strings.Cut(e.ID[0], "/")
			port, err := strconv.Atoi(num)
			if err != nil {
				continue
			}
			var names, owners, infraNames, infraOwners []string
			for _, p := range pubs {
				if !p.covers(proto, port, e.Field("addrs")) {
					continue
				}
				if p.infra {
					infraNames, infraOwners = append(infraNames, p.ctr), append(infraOwners, p.owner)
				} else {
					names, owners = append(names, p.ctr), append(owners, p.owner)
				}
			}
			if len(names) == 0 {
				// Only a pod's infra container holds the port: it is the answer.
				names, owners = infraNames, infraOwners
			}
			e.Set("ctr", sortedJoin(names))
			e.Set("owner", sortedJoin(owners))
		}
	}
	if machine == nil || machine.Field("censused") == "false" {
		return es // not read: no count line, so a missing line is never a zero
	}
	// A part of the census that could not be read on this machine, or that
	// its census was narrowed without (collected=), has no count field: a
	// missing field is never a zero.
	if parts := machine.Field("collected"); parts != "" {
		for _, a := range []string{"containers", "ports", "units", "vms"} {
			if !contains(strings.Split(parts, ","), a) {
				blind[a] = true
			}
		}
	}
	c := FlatEntry{Path: machine.Path, Kind: "count"}
	if !blind["containers"] {
		for _, k := range []string{"ctr", "ctr.system", "ctr.user", "ctr.k8s"} {
			c.Set(k, strconv.Itoa(counts[k]))
		}
	}
	if !blind["ports"] {
		c.Set("port.tcp", strconv.Itoa(len(tcp)))
	}
	if !blind["units"] {
		c.Set("unit.failed", strconv.Itoa(counts["unit.failed"]))
	}
	c.Set("kerr", machine.Field("kerr")) // present only when --kernel asked
	if !blind["vms"] {
		c.Set("vm", strconv.Itoa(counts["vm"]))
	}
	if !blind["containers"] && !blind[protocol.ContainerStateArea] && !stateUnread {
		c.Set("ctr.restarted", strconv.Itoa(counts["ctr.restarted"]))
	}
	return append(es, c)
}

// withDerived applies deriveMachine to every machine of a flat view that
// does not carry its derived facts yet — a .flat file saved without them,
// read back with no JSON beside it. Order is kept; each machine's
// lines are re-sorted so the count line lands after the machine line.
func withDerived(es []FlatEntry) []FlatEntry {
	var out []FlatEntry
	for i := 0; i < len(es); {
		j := i
		for j < len(es) && es[j].Path == es[i].Path {
			j++
		}
		one := deriveMachine(append([]FlatEntry{}, es[i:j]...))
		if len(one) != j-i {
			sort.SliceStable(one, func(a, b int) bool { return kindOrder(one[a].Kind) < kindOrder(one[b].Kind) })
		}
		out = append(out, one...)
		i = j
	}
	return out
}
