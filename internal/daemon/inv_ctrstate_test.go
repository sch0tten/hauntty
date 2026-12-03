package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The containers/state facet against what the runtimes print.
//
// testdata/ctr-state holds real output, captured from podman 6.2.1 and
// docker 29.10.1, each run inside a throwaway container, over the same set
// of containers: web (restart=always), crashy (always, exits 3 a second
// after it starts), onfail (on-failure:2, exits 7), oneshot (exits 1),
// cleanexit (exits 0), neverstarted (created only), multi (on two
// networks, publishes 6379), unless (unless-stopped), hostnet (host
// network). The podman set adds bridged and v6 on its default network.
// Every address was replaced by one of RFC 5737, and each id printed in
// full (64 hex digits) was cut to the 12 the list prints: the parser keys
// on those. *-ps.txt is `<cli> ps -a --format cliTemplate`, *-inspect.txt
// `<cli> container inspect --format inspectTemplate <every id>`, and
// *-api-inspect-*.json the body of GET /containers/<name>/json on the
// runtime's socket, cut to the fields the census reads and a few beside
// them (the environment reduced to PATH).

func ctrStateFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "ctr-state", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rowsByName is the fixture's ps rows stamped with its inspect, by name.
func rowsByName(t *testing.T, runtime string) map[string]protocol.ContainerInfo {
	t.Helper()
	cs := parseCLIContainers(ctrStateFixture(t, runtime+"-ps.txt"), runtime, "system")
	if missing := applyCtrStates(cs, parseInspectLines(ctrStateFixture(t, runtime+"-inspect.txt"))); missing != 0 {
		t.Fatalf("%s: %d rows without an inspect record", runtime, missing)
	}
	m := map[string]protocol.ContainerInfo{}
	for _, c := range cs {
		m[c.Name] = c
	}
	return m
}

type stateWant struct {
	restarts int
	policy   string
	exit     *int // nil: no exit status stated
	ips      []string
	nets     []string
}

func intp(n int) *int { return &n }

func checkState(t *testing.T, runtime string, c protocol.ContainerInfo, w stateWant) {
	t.Helper()
	if c.Restarts == nil || *c.Restarts != w.restarts || c.RestartPolicy != w.policy {
		t.Errorf("%s %s: restarts %v policy %q, want %d %q", runtime, c.Name, c.Restarts, c.RestartPolicy, w.restarts, w.policy)
	}
	if (c.ExitCode == nil) != (w.exit == nil) || c.ExitCode != nil && *c.ExitCode != *w.exit {
		t.Errorf("%s %s (state %s): exit %v, want %v", runtime, c.Name, c.State, c.ExitCode, w.exit)
	}
	var ips, nets []string
	for _, n := range c.Networks {
		nets = append(nets, n.Name)
		if n.IP != "" {
			ips = append(ips, n.IP)
		}
	}
	if !reflect.DeepEqual(ips, w.ips) || !reflect.DeepEqual(nets, w.nets) {
		t.Errorf("%s %s: networks %+v, want ips %v nets %v", runtime, c.Name, c.Networks, w.ips, w.nets)
	}
}

func TestInspectTemplateOutputOfBothRuntimes(t *testing.T) {
	podman := rowsByName(t, "podman")
	for name, w := range map[string]stateWant{
		// podman restarts at once, without backoff: a crash loop is seen
		// running (or exited) with a large count, never "restarting".
		"crashy":       {673, "always", nil, nil, []string{"host"}},
		"web":          {0, "always", nil, nil, []string{"host"}},
		"onfail":       {2, "on-failure", intp(7), nil, []string{"host"}},
		"oneshot":      {0, "no", intp(1), nil, []string{"host"}},
		"cleanexit":    {0, "no", intp(0), nil, []string{"host"}},
		"neverstarted": {0, "no", nil, nil, []string{"host"}},
		"multi":        {0, "no", nil, []string{"198.51.100.12", "192.0.2.14"}, []string{"backnet", "frontnet"}},
		"unless":       {0, "unless-stopped", nil, nil, []string{"host"}},
		"bridged":      {0, "no", nil, []string{"198.51.100.10"}, []string{"podman"}},
	} {
		checkState(t, "podman", podman[name], w)
	}
	docker := rowsByName(t, "docker")
	for name, w := range map[string]stateWant{
		// docker backs off between restarts: caught in between, the state
		// is "restarting" and the exit status is the last run's.
		"crashy":       {20, "always", intp(3), nil, []string{"bridge"}},
		"web":          {0, "always", nil, []string{"198.51.100.2"}, []string{"bridge"}},
		"onfail":       {2, "on-failure", intp(7), nil, []string{"bridge"}},
		"oneshot":      {0, "no", intp(1), nil, []string{"bridge"}},
		"neverstarted": {0, "no", nil, nil, []string{"bridge"}},
		"multi":        {0, "no", nil, []string{"198.51.100.18", "192.0.2.19"}, []string{"backnet", "frontnet"}},
		"hostnet":      {0, "no", nil, nil, []string{"host"}},
	} {
		checkState(t, "docker", docker[name], w)
	}
	if c := docker["crashy"]; c.State != "restarting" {
		t.Errorf("docker crashy state = %q", c.State)
	}
	// Times: RFC 3339 to the second from both formats; never is "".
	if c := podman["oneshot"]; c.StartedAt != "2026-12-02T22:43:36Z" || c.FinishedAt != "2026-12-02T22:43:36Z" {
		t.Errorf("podman times = %q %q", c.StartedAt, c.FinishedAt)
	}
	if c := docker["web"]; c.StartedAt != "2026-12-02T22:43:46Z" || c.FinishedAt != "" {
		t.Errorf("docker times = %q %q", c.StartedAt, c.FinishedAt)
	}
	if c := podman["neverstarted"]; c.StartedAt != "" || c.FinishedAt != "" {
		t.Errorf("a container that never ran has times %q %q", c.StartedAt, c.FinishedAt)
	}
}

func TestInspectAPIBodiesOfBothRuntimes(t *testing.T) {
	for _, tc := range []struct {
		file string
		want stateWant
	}{
		{"docker-api-inspect-crashy.json", stateWant{9, "always", intp(3), nil, []string{"bridge"}}},
		{"docker-api-inspect-multi.json", stateWant{0, "no", nil, []string{"198.51.100.18", "192.0.2.19"}, []string{"backnet", "frontnet"}}},
		{"podman-api-inspect-onfail.json", stateWant{2, "on-failure", intp(7), nil, []string{"host"}}},
		{"podman-api-inspect-multi.json", stateWant{0, "no", nil, []string{"198.51.100.12", "192.0.2.14"}, []string{"backnet", "frontnet"}}},
	} {
		st, err := parseInspectJSON([]byte(ctrStateFixture(t, tc.file)))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		// A row in the state its list gave (the exit status needs both).
		state := map[bool]string{true: "running", false: "exited"}[tc.want.exit == nil]
		if strings.Contains(tc.file, "crashy") {
			state = "restarting"
		}
		cs := []protocol.ContainerInfo{{ID: "x", Name: tc.file, State: state}}
		applyCtrStates(cs, map[string]ctrState{"x": st})
		checkState(t, "api", cs[0], tc.want)
	}
	if _, err := parseInspectJSON([]byte(`{"RestartCount": 1}`)); err == nil {
		t.Error("an inspect body without an id must be refused")
	}
}

// The exit status is stated only where the list and the inspect agree that
// the container is not running: between the two calls it may have started
// again.
func TestExitOnlyWhereListAndInspectAgree(t *testing.T) {
	st := map[string]ctrState{"aaaaaaaaaaaa": {restarts: 1, policy: "always", status: "running", exit: 3}}
	cs := []protocol.ContainerInfo{{ID: "aaaaaaaaaaaa", State: "exited"}}
	applyCtrStates(cs, st)
	if cs[0].ExitCode != nil || cs[0].Restarts == nil || *cs[0].Restarts != 1 {
		t.Errorf("row = exit %v restarts %v", cs[0].ExitCode, cs[0].Restarts)
	}
}

// One inspect process per scope, whatever the number of containers, and
// only hex ids reach it.
func TestCLIStateFetchIsOneCallForEveryID(t *testing.T) {
	var calls [][]string
	run := func(name string, args ...string) (string, string, error) {
		calls = append(calls, append([]string{name}, args...))
		return ctrStateFixture(t, "docker-inspect.txt"), "", nil
	}
	cs := parseCLIContainers(ctrStateFixture(t, "docker-ps.txt"), "docker", "system")
	cs = append(cs, protocol.ContainerInfo{ID: "not;an;id", Name: "odd"})
	inv := &protocol.InventoryInfo{}
	readCtrStates(inv, "containers/docker-system", "sudo-cli", cs, cliStateFetch(run, "sudo", "-n", "docker"))
	if len(calls) != 1 {
		t.Fatalf("%d calls, want 1: %v", len(calls), calls)
	}
	c := calls[0]
	if strings.Join(c[:6], " ") != "sudo -n docker container inspect --format" || c[6] != inspectTemplate || len(c) != 7+len(cs)-1 {
		t.Errorf("call = %q", c)
	}
	for _, a := range c[7:] {
		if !isHexID(a) {
			t.Errorf("a non-id reached the inspect: %q", a)
		}
	}
	// The row with no id it could inspect is the one blind spot.
	if len(inv.Sources) != 1 || inv.Sources[0].Area != protocol.ContainerStateArea || inv.Sources[0].Status != "error" ||
		inv.Sources[0].Note != "docker-system: 1 of 10 containers not inspected" {
		t.Errorf("sources = %+v", inv.Sources)
	}
}

// What could not be inspected is a blind spot over the facet alone — one
// source per machine, every scope's reason in it — and what could, is
// stamped.
func TestReadCtrStatesBlindSpot(t *testing.T) {
	inv := &protocol.InventoryInfo{}
	ps := parseCLIContainers(ctrStateFixture(t, "podman-ps.txt"), "podman", "system")
	partial := strings.SplitN(ctrStateFixture(t, "podman-inspect.txt"), "\n", 3)
	readCtrStates(inv, "containers/podman-system", "cli", ps, func([]string) (map[string]ctrState, error) {
		return parseInspectLines(partial[0] + "\n" + partial[1]), errors.New("Error: no such container 52dd667b0ea3")
	})
	stamped := 0
	for _, c := range ps {
		if c.Restarts != nil {
			stamped++
		}
	}
	if stamped != 2 {
		t.Errorf("%d rows stamped, want the 2 the inspect printed", stamped)
	}
	docker := parseCLIContainers(ctrStateFixture(t, "docker-ps.txt"), "docker", "system")
	readCtrStates(inv, "containers/docker-system", "sudo-cli", docker, func([]string) (map[string]ctrState, error) {
		return nil, errors.New("sudo: a password is required")
	})
	if len(inv.Sources) != 1 {
		t.Fatalf("sources = %+v", inv.Sources)
	}
	s := inv.Sources[0]
	if s.Area != protocol.ContainerStateArea || s.Status != "denied" ||
		s.Note != "podman-system: 9 of 11 containers not inspected: Error: no such container 52dd667b0ea3; docker-system: 9 of 9 containers not inspected: sudo: a password is required" {
		t.Errorf("source = %+v", s)
	}
	// Nothing listed: nothing asked, nothing recorded.
	empty := &protocol.InventoryInfo{}
	readCtrStates(empty, "containers/podman-system", "cli", nil, func([]string) (map[string]ctrState, error) {
		t.Error("an inspect over no containers")
		return nil, nil
	})
	if len(empty.Sources) != 0 {
		t.Errorf("sources = %+v", empty.Sources)
	}
}

// The API tier asks the socket it listed from, one request per container,
// and stops at the first that fails.
func TestAPIStateFetchStopsAtTheFirstFailure(t *testing.T) {
	body := ctrStateFixture(t, "docker-api-inspect-multi.json")
	var asked []string
	get := func(path string) ([]byte, error) {
		asked = append(asked, path)
		if len(asked) == 2 {
			return nil, errors.New("api status 500")
		}
		return []byte(body), nil
	}
	m, err := apiStateFetch(get)([]string{"9cbf9cbab3e6", "aaaaaaaaaaaa", "bbbbbbbbbbbb"})
	if err == nil || len(asked) != 2 || asked[0] != "/containers/9cbf9cbab3e6/json" || len(m) != 1 {
		t.Errorf("asked %v, got %d records, err %v", asked, len(m), err)
	}
}

func TestInspectTime(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-02T22:43:46.847746546Z":                  "2026-12-02T22:43:46Z",
		"2026-12-02 22:43:36.435126792 +0000 UTC":         "2026-12-02T22:43:36Z",
		"2026-12-02 23:43:36 +0100 CET":                   "2026-12-02T22:43:36Z",
		"2026-12-02 22:43:36.4 +0000 UTC m=+12.000000001": "2026-12-02T22:43:36Z",
		"0001-01-01T00:00:00Z":                            "",
		"0001-01-01 00:00:00 +0000 UTC":                   "",
		"":                                                "",
		"yesterday":                                       "",
		"2026-12-02T22:43:46.847746546+02:00":             "2026-12-02T20:43:46Z",
	} {
		if got := inspectTime(in); got != want {
			t.Errorf("inspectTime(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"": "no", "no": "no", "Always": "always", "OnFailure": "on-failure", "Never": "no", "unless-stopped": "unless-stopped"} {
		if got := restartPolicy(in); got != want {
			t.Errorf("restartPolicy(%q) = %q, want %q", in, got, want)
		}
	}
}

// A line of guest text that is not the template's shape states nothing.
func TestParseInspectLinesSkipsForeignText(t *testing.T) {
	m := parseInspectLines("hello\n" +
		"zzzzzzzzzzzz\t1\talways\trunning\t0\t\t\t\n" + // not an id
		"aaaaaaaaaaaa\t-1\talways\trunning\t0\t\t\t\n" + // not a count
		"bbbbbbbbbbbb\tx\talways\trunning\t0\t\t\t\n" +
		"cccccccccccc\t3\talways\texited\t137\t\t\tnet=198.51.100.7/2001:db8::7 bad-word =x \n")
	if len(m) != 1 {
		t.Fatalf("records = %+v", m)
	}
	if st := m["cccccccccccc"]; st.restarts != 3 || st.exit != 137 ||
		!reflect.DeepEqual(st.nets, []protocol.ContainerNet{{Name: "net", IP: "198.51.100.7", IPv6: "2001:db8::7"}}) {
		t.Errorf("record = %+v", st)
	}
}
