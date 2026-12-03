package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The containers/state facet: what the runtime records about each
// container's runs — how often its restart policy restarted it, the policy,
// the last exit status, when it last started and finished, and its networks
// with its addresses on them. `ps` does not carry these (docker's has no
// restart count at all), so after a scope is listed its containers are
// inspected, ALL of them in one call: one `<cli> container inspect` over
// every id, or — on the API tier — one request per container over the socket
// already open (the Docker API has no bulk inspect; a request is not a
// process). Never one process per container.
//
// Only the template's fields reach the census: an inspect also carries the
// container's environment, and the template keeps it out of every pipe.

// inspectTemplate is a Go template docker and podman both evaluate over
// their inspect data: tab-separated id, restart count, restart policy,
// status, exit code, started-at, finished-at, then one
// "<network>=<ipv4>/<ipv6>" word per network. The `$n`/`$e` of the range are
// template variables: the template is always passed as one argument (or
// single-quoted in a shell), never expanded by a shell.
const inspectTemplate = "{{.Id}}\t{{.RestartCount}}\t{{.HostConfig.RestartPolicy.Name}}\t{{.State.Status}}\t{{.State.ExitCode}}\t{{.State.StartedAt}}\t{{.State.FinishedAt}}\t" +
	"{{range $n, $e := .NetworkSettings.Networks}}{{$n}}={{$e.IPAddress}}/{{$e.GlobalIPv6Address}} {{end}}"

// inspectArgs are the CLI words that inspect ids with the template.
func inspectArgs(ids []string) []string {
	return append([]string{"container", "inspect", "--format", inspectTemplate}, ids...)
}

// ctrState is one container's inspect record, as the census keeps it.
type ctrState struct {
	restarts int
	policy   string
	status   string // the runtime's state when inspected
	exit     int
	started  string // RFC 3339, "" = never
	finished string
	nets     []protocol.ContainerNet
}

// exitStates are the states in which a container's last exit status is the
// fact about it: it is not running, and it has run.
var exitStates = map[string]bool{"exited": true, "dead": true, "stopped": true, "restarting": true}

// restartPolicy reads a runtime's restart policy name in the census's
// words: "" (an old docker's "none") is no, and Kubernetes' Always,
// OnFailure and Never read always, on-failure and no. Anything else is
// passed through, lower-cased (the contract's enum is open).
func restartPolicy(name string) string {
	switch n := strings.ToLower(strings.TrimSpace(name)); n {
	case "", "never":
		return "no"
	case "onfailure":
		return "on-failure"
	default:
		return n
	}
}

// inspectTime reads a runtime's timestamp — docker's RFC 3339
// ("2026-12-02T22:43:46.84Z") or what podman's template prints, Go's
// time.String ("2026-12-02 22:43:36.43 +0000 UTC") — as RFC 3339 in UTC,
// to the second. The zero time (never started, never finished) and
// anything unreadable are "".
func inspectTime(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " m="); i >= 0 {
		s = s[:i] // a monotonic clock reading
	}
	var t time.Time
	var err error
	if len(s) > 10 && s[10] == 'T' {
		t, err = time.Parse(time.RFC3339Nano, s)
	} else {
		t, err = time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", s)
	}
	if err != nil || t.IsZero() || t.Year() <= 1 {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// isHexID says whether s is a container id as docker and podman print one:
// 12 to 64 lower-case hex digits. Nothing else is passed to an inspect.
func isHexID(s string) bool {
	if len(s) < 12 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseInspectLines reads inspectTemplate's output: one container per line,
// keyed by its short id. A line that does not have the template's shape is
// skipped — the text may come from a guest.
func parseInspectLines(out string) map[string]ctrState {
	m := map[string]ctrState{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, " \r"), "\t")
		if len(f) < 7 || !isHexID(f[0]) {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 0 {
			continue
		}
		exit, err := strconv.Atoi(f[4])
		if err != nil {
			continue
		}
		st := ctrState{restarts: n, policy: restartPolicy(f[2]), status: strings.ToLower(f[3]), exit: exit,
			started: inspectTime(f[5]), finished: inspectTime(f[6])}
		if len(f) >= 8 {
			for _, w := range strings.Fields(f[7]) {
				name, addrs, ok := strings.Cut(w, "=")
				if !ok || name == "" {
					continue
				}
				v4, v6, _ := strings.Cut(addrs, "/")
				st.nets = append(st.nets, protocol.ContainerNet{Name: name, IP: v4, IPv6: v6})
			}
		}
		sortNets(st.nets)
		m[shortID(f[0])] = st
	}
	return m
}

func sortNets(ns []protocol.ContainerNet) {
	sort.SliceStable(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
}

// apiInspect is the subset of the Docker-compatible GET /containers/<id>/json
// the census reads (podman's socket serves the same endpoint).
type apiInspect struct {
	ID           string `json:"Id"`
	RestartCount int    `json:"RestartCount"`
	HostConfig   struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	State struct {
		Status     string `json:"Status"`
		ExitCode   int    `json:"ExitCode"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress         string `json:"IPAddress"`
			GlobalIPv6Address string `json:"GlobalIPv6Address"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// parseInspectJSON reads one container's inspect body from the API.
func parseInspectJSON(body []byte) (ctrState, error) {
	var a apiInspect
	if err := json.Unmarshal(body, &a); err != nil {
		return ctrState{}, err
	}
	if !isHexID(a.ID) {
		return ctrState{}, errors.New("inspect answer without a container id")
	}
	st := ctrState{restarts: a.RestartCount, policy: restartPolicy(a.HostConfig.RestartPolicy.Name),
		status: strings.ToLower(a.State.Status), exit: a.State.ExitCode,
		started: inspectTime(a.State.StartedAt), finished: inspectTime(a.State.FinishedAt)}
	for name, n := range a.NetworkSettings.Networks {
		st.nets = append(st.nets, protocol.ContainerNet{Name: name, IP: n.IPAddress, IPv6: n.GlobalIPv6Address})
	}
	sortNets(st.nets)
	return st, nil
}

// applyCtrStates stamps each row with its inspect record and returns how
// many rows have none. The exit status is stated only where the row's state
// (from the list) and the inspect's agree that the container is not running:
// between the two calls it may have started again, and then neither the old
// status nor the new is the row's.
func applyCtrStates(cs []protocol.ContainerInfo, states map[string]ctrState) (missing int) {
	for i := range cs {
		c := &cs[i]
		st, ok := states[shortID(c.ID)]
		if !ok {
			missing++
			continue
		}
		n := st.restarts
		c.Restarts = &n
		c.RestartPolicy = st.policy
		if exitStates[strings.ToLower(c.State)] && exitStates[st.status] {
			e := st.exit
			c.ExitCode = &e
		}
		c.StartedAt, c.FinishedAt = st.started, st.finished
		c.Networks = st.nets
	}
	return missing
}

// stateFetch inspects the given ids in one call: the records it read, and
// why it failed (a failure can still have read some: podman prints every
// container it found and fails on the one that went away).
type stateFetch func(ids []string) (map[string]ctrState, error)

// cliStateFetch is one `<name> <prefix…> container inspect` over every id.
func cliStateFetch(run cmdRunner, name string, prefix ...string) stateFetch {
	return func(ids []string) (map[string]ctrState, error) {
		return runInspect(run, name, append(append([]string{}, prefix...), inspectArgs(ids)...))
	}
}

// runInspect runs one inspect command line and reads what it printed, also
// when it failed.
func runInspect(run cmdRunner, name string, args []string) (map[string]ctrState, error) {
	out, errb, err := run(name, args...)
	if err != nil {
		err = errors.New(firstLine(orDefault(errb, err.Error())))
	}
	return parseInspectLines(out), err
}

// apiStateFetch inspects each id over the runtime's API socket (get is one
// GET on it). The first request that fails ends the round: a socket that
// stopped answering is not asked again per container.
func apiStateFetch(get func(path string) ([]byte, error)) stateFetch {
	return func(ids []string) (map[string]ctrState, error) {
		m := map[string]ctrState{}
		for _, id := range ids {
			body, err := get("/containers/" + id + "/json")
			if err == nil {
				var st ctrState
				if st, err = parseInspectJSON(body); err == nil {
					m[shortID(id)] = st
					continue
				}
			}
			return m, err
		}
		return m, nil
	}
}

// readCtrStates stamps a scope's rows with the runtime's record of their
// runs, fetched in one call. Rows it could not stamp are a blind spot over
// this facet alone (protocol.ContainerStateArea), named by the scope's area:
// the containers were listed, their state fields were not read. (A source
// that carries none or part of the facet — a store read from disk: nothing,
// crictl's list: the restart count — is no blind spot: a field it does not
// give is absent, and an absent restart count, or an absent policy beside a
// restart count, is what every reader takes for "not read".)
func readCtrStates(inv *protocol.InventoryInfo, area, source string, cs []protocol.ContainerInfo, fetch stateFetch) {
	if len(cs) == 0 {
		return
	}
	var ids []string
	for _, c := range cs {
		if isHexID(c.ID) {
			ids = append(ids, c.ID)
		}
	}
	var states map[string]ctrState
	var err error
	if len(ids) > 0 {
		states, err = fetch(ids)
	}
	missing := applyCtrStates(cs, states)
	if missing == 0 {
		return
	}
	status, why := "error", "not inspected"
	if err != nil {
		why += ": " + err.Error()
		if looksDenied(err.Error(), nil) {
			status = "denied"
		}
	}
	note := fmt.Sprintf("%s: %d of %d containers %s", strings.TrimPrefix(area, "containers/"), missing, len(cs), why)
	// One source per area: a second scope that could not be inspected
	// joins the first's note (denied, the more specific, wins the status).
	for i := range inv.Sources {
		if s := &inv.Sources[i]; s.Area == protocol.ContainerStateArea {
			s.Note += "; " + note
			if status == "denied" {
				s.Status = status
			}
			return
		}
	}
	addSource(inv, protocol.ContainerStateArea, source, status, note)
}
