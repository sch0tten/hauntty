package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The guest handlers on a connection whose other end is the test's
// hypervisor (guest_agent_fake_test.go): everything after "open libvirt".

// estate is a hypervisor with one guest of each kind a listing has to tell
// apart. Listings are ordered by name: bare01, db01, old01, quiet01, web01.
func estate(t *testing.T) (*fakeHypervisor, map[string]*fakeGuest) {
	t.Helper()
	h := newFakeHypervisor(t)
	g := map[string]*fakeGuest{}
	for _, name := range []string{"web01", "db01", "old01", "quiet01", "bare01"} {
		g[name] = h.addGuest(name)
	}
	g["web01"].leases = []string{"192.0.2.10", "127.0.0.1"}
	g["db01"].agent.disable(fakeRHELBlocked...) // an image that blocks exec and file commands
	g["old01"].state = libvirt.DomainShutoff
	g["quiet01"].agent.connected = false
	g["bare01"].channel = false
	return h, g
}

func TestListGuests(t *testing.T) {
	t.Parallel()
	h, g := estate(t)
	build := deployBuild(`[ "$1" = version ] && echo "hauntty v0.0.1 (test build)"`)
	if _, err := guestDeploy(h.conn(), g["web01"].dom, "web01", "", build); err != nil {
		t.Fatal(err)
	}

	guests, filtered, stats, err := listGuests(h.conn(), nil, 0, build.sum)
	if err != nil || filtered != 0 || stats == nil {
		t.Fatalf("filtered=%d stats=%v err=%v", filtered, stats, err)
	}
	by := map[string]protocol.GuestInfo{}
	var order []string
	for _, gi := range guests {
		by[gi.Name] = gi
		order = append(order, gi.Name)
	}
	if strings.Join(order, " ") != "bare01 db01 old01 quiet01 web01" {
		t.Errorf("order %v: a listing is ordered by name, whatever finished first", order)
	}

	web := by["web01"]
	if web.Agent == nil || !web.Agent.Present || !web.Agent.Exec || !web.Agent.FileIO || web.Agent.Hostname != "web01" {
		t.Errorf("web01 agent: %+v", web.Agent)
	}
	if len(web.IPs) != 1 || web.IPs[0] != "192.0.2.10" {
		t.Errorf("web01 addresses %v, want its lease without the loopback", web.IPs)
	}
	if web.Hauntty == nil || !web.Hauntty.Current || web.Hauntty.Path != defaultGuestDest {
		t.Errorf("web01 hauntty: %+v", web.Hauntty)
	}
	if web.UUID == "" || web.State != "running" || web.VCPU != 2 || web.MemMiB != 2048 {
		t.Errorf("web01 facts: %+v", web)
	}

	db := by["db01"]
	if db.Agent == nil || !db.Agent.Present || db.Agent.Exec || db.Agent.FileIO || db.Hauntty != nil {
		t.Errorf("db01: agent=%+v hauntty=%+v", db.Agent, db.Hauntty)
	}
	if n := g["db01"].agent.count("guest-exec"); n != 0 {
		t.Errorf("guest-exec was sent %d time(s) to an agent that blocks it", n)
	}
	if old := by["old01"]; old.State != "shut off" || old.Agent != nil {
		t.Errorf("old01: %+v agent=%+v", old, old.Agent)
	}
	if q := by["quiet01"]; q.Agent == nil || q.Agent.Present || !strings.Contains(q.Agent.Detail, "not answering") {
		t.Errorf("quiet01 agent: %+v", q.Agent)
	}
	if b := by["bare01"]; b.Agent == nil || b.Agent.Present || !strings.Contains(b.Agent.Detail, "no guest-agent channel") {
		t.Errorf("bare01 agent: %+v", b.Agent)
	}
	for name, guest := range g {
		if len(guest.agent.unbounded) != 0 {
			t.Errorf("%s: commands without a deadline: %v", name, guest.agent.unbounded)
		}
	}
}

// A guest with no lease is asked for its addresses through its agent, with
// the loopback left out.
func TestListGuestsAsksTheAgentForAddressesWhenThereIsNoLease(t *testing.T) {
	h := newFakeHypervisor(t)
	g := h.addGuest("web01")
	guests, _, _, err := listGuests(h.conn(), nil, 0, "")
	if err != nil || len(guests) != 1 {
		t.Fatalf("%v %v", guests, err)
	}
	if ips := guests[0].IPs; len(ips) != 1 || ips[0] != "192.0.2.77" {
		t.Errorf("addresses %v", ips)
	}
	g.agent.requireSafe(t)
}

// A filter narrows what is listed AND what is reached: a guest outside it
// receives no command at all.
func TestListGuestsNeverReachesAFilteredGuest(t *testing.T) {
	h, g := estate(t)
	guests, filtered, _, err := listGuests(h.conn(), []string{"web*"}, 0, "")
	if err != nil || len(guests) != 1 || guests[0].Name != "web01" || filtered != 4 {
		t.Fatalf("guests=%v filtered=%d err=%v", guests, filtered, err)
	}
	for name, guest := range g {
		if name != "web01" && len(guest.agent.names()) != 0 {
			t.Errorf("%s is outside the filter and received %v", name, guest.agent.names())
		}
	}
	if len(g["web01"].agent.names()) == 0 {
		t.Error("the guest inside the filter was not probed")
	}
}

// The read-only socket lists domains and cannot reach an agent: that is
// what the listing says, and no command is tried.
func TestListGuestsOnTheReadOnlySocket(t *testing.T) {
	h, g := estate(t)
	c := h.conn()
	c.readOnly = true
	guests, _, stats, err := listGuests(c, nil, 0, "")
	if err != nil || len(guests) != 5 || stats != nil {
		t.Fatalf("guests=%d stats=%v err=%v", len(guests), stats, err)
	}
	for _, gi := range guests {
		if gi.State != "running" {
			continue
		}
		if gi.Agent == nil || gi.Agent.Present || !strings.Contains(gi.Agent.Detail, "read-only libvirt socket") {
			t.Errorf("%s agent: %+v", gi.Name, gi.Agent)
		}
	}
	for name, guest := range g {
		if len(guest.agent.names()) != 0 {
			t.Errorf("%s received %v over a read-only connection", name, guest.agent.names())
		}
	}
}

// A fan-out wider than one connection carries opens more of the same kind,
// and closes the ones it opened: the caller's stays the caller's.
func TestGuestFanOutOpensAndClosesItsOwnConnections(t *testing.T) {
	h := newFakeHypervisor(t)
	const n = 3 * libvirtConnRequests
	for i := 0; i < n; i++ {
		h.addGuest(fmt.Sprintf("web%02d", i))
	}
	first := h.conn()
	guests, _, stats, err := listGuests(first, nil, n, "")
	if err != nil || len(guests) != n || stats == nil {
		t.Fatalf("guests=%d stats=%v err=%v", len(guests), stats, err)
	}
	for _, gi := range guests {
		if gi.Agent == nil || !gi.Agent.Present {
			t.Errorf("%s was not probed: %+v", gi.Name, gi.Agent)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if want := poolSize(n); h.connections != want {
		t.Errorf("%d connections for %d guests in flight, want %d (%d per connection)", h.connections, n, want, libvirtConnRequests)
	}
	if h.closed != h.connections-1 {
		t.Errorf("%d of %d connections closed, want every one the fan-out opened and not the caller's", h.closed, h.connections)
	}
}

func TestExecInGuest(t *testing.T) {
	h, g := estate(t)
	c := h.conn()
	res, err := execInGuest(c, &protocol.Request{VM: "web01", Cmd: `echo one; echo two; echo oops >&2; exit 3`})
	if err != nil {
		t.Fatal(err)
	}
	if res.VM != "web01" || res.Transport != "guest-agent" || res.RC != 3 || res.Truncated ||
		strings.Join(res.Stdout, "|") != "one|two" || strings.Join(res.Stderr, "|") != "oops" {
		t.Errorf("result: %+v", res)
	}
	// By UUID, the name that is unique across hypervisors.
	if res, err := execInGuest(c, &protocol.Request{VM: uuidString(g["web01"].dom.UUID), Cmd: "echo by-uuid"}); err != nil || strings.Join(res.Stdout, "") != "by-uuid" {
		t.Errorf("by UUID: %+v %v", res, err)
	}

	if _, err := execInGuest(c, &protocol.Request{VM: "web01", Cmd: "  "}); err == nil || !strings.Contains(err.Error(), "no command") {
		t.Errorf("empty command: %v", err)
	}
	if n := g["web01"].agent.count("guest-exec"); n != 4 {
		// The two commands above, each after a probe (hostname; uname -m).
		t.Errorf("%d guest-exec calls, want 4: an empty command must not reach the guest", n)
	}
	for _, name := range []string{"db01", "quiet01", "bare01", "old01"} {
		if _, err := execInGuest(c, &protocol.Request{VM: name, Cmd: "true"}); !isAgentUnusable(err) {
			t.Errorf("%s: %v, want the guest reported out of reach", name, err)
		}
	}
	if _, err := execInGuest(c, &protocol.Request{VM: "nosuch", Cmd: "true"}); err == nil || !strings.Contains(err.Error(), "hauntty guest ls") {
		t.Errorf("unknown guest: %v", err)
	}
	if _, err := execInGuest(c, &protocol.Request{Cmd: "true"}); !errors.Is(err, errNoGuestNamed) {
		t.Errorf("no guest named: %v", err)
	}
	ro := h.conn()
	ro.readOnly = true
	before := len(g["web01"].agent.names())
	if _, err := execInGuest(ro, &protocol.Request{VM: "web01", Cmd: "true"}); err == nil || !strings.Contains(err.Error(), "read-only libvirt socket") {
		t.Errorf("read-only: %v", err)
	}
	if len(g["web01"].agent.names()) != before {
		t.Error("a command was tried over the read-only connection")
	}
	g["web01"].agent.requireSafe(t)
}

// --all writes to every running guest that can take the build, says which
// it could not reach without calling the run a failure, and with a filter
// never writes outside it.
func TestDeployToGuests(t *testing.T) {
	t.Parallel()
	build := deployBuild("echo a build")
	holds := func(guest *fakeGuest) bool {
		got, err := os.ReadFile(guest.agent.hostPath(defaultGuestDest))
		return err == nil && bytes.Equal(got, build.data)
	}
	wroteTo := func(guest *fakeGuest) bool {
		return guest.agent.count("guest-file-open") != 0 || guest.agent.count("guest-file-write") != 0
	}

	t.Run("every running guest", func(t *testing.T) {
		h, g := estate(t)
		out, stats, err := deployToGuests(h.conn(), &protocol.Request{AllVMs: true}, nil, build)
		if err != nil || stats == nil || len(out) != 4 {
			t.Fatalf("out=%+v stats=%v err=%v", out, stats, err)
		}
		by := map[string]protocol.GuestResult{}
		for _, r := range out {
			by[r.VM] = r
		}
		if r := by["web01"]; r.RC != 0 || !r.Deployed || r.Skipped || !holds(g["web01"]) {
			t.Errorf("web01: %+v", r)
		}
		for _, name := range []string{"db01", "quiet01", "bare01"} {
			if r := by[name]; !r.Skipped || r.Deployed || r.Note == "" || r.RC != 0 || wroteTo(g[name]) {
				t.Errorf("%s: %+v wrote=%v, want skipped with the reason", name, r, wroteTo(g[name]))
			}
		}
		if _, listed := by["old01"]; listed || wroteTo(g["old01"]) {
			t.Error("a guest that is shut off was a target")
		}
	})
	t.Run("one guest named", func(t *testing.T) {
		h, g := estate(t)
		out, _, err := deployToGuests(h.conn(), &protocol.Request{VM: "db01"}, nil, build)
		if err != nil || len(out) != 1 {
			t.Fatalf("%+v %v", out, err)
		}
		// Named, a guest that cannot take it is a failure, not a skip.
		if r := out[0]; r.RC != -1 || r.Skipped || r.Note == "" || wroteTo(g["db01"]) {
			t.Errorf("db01: %+v", r)
		}
		if wroteTo(g["web01"]) {
			t.Error("a guest that was not named was written to")
		}
		if out, _, err := deployToGuests(h.conn(), &protocol.Request{VM: "nosuch"}, nil, build); err != nil || out[0].RC != -1 || !strings.Contains(out[0].Note, "no domain named") {
			t.Errorf("unknown guest: %+v %v", out, err)
		}
	})
	t.Run("a filter never widens", func(t *testing.T) {
		h, g := estate(t)
		for i := 2; i <= 4; i++ {
			name := fmt.Sprintf("web%02d", i)
			g[name] = h.addGuest(name)
		}
		out, _, err := deployToGuests(h.conn(), &protocol.Request{AllVMs: true}, []string{"web0[12]"}, build)
		if err != nil || len(out) != 2 {
			t.Fatalf("%+v %v", out, err)
		}
		for name, guest := range g {
			inside := name == "web01" || name == "web02"
			if holds(guest) != inside || (!inside && len(guest.agent.names()) != 0) {
				t.Errorf("%s: holds the build=%v, received %v", name, holds(guest), guest.agent.names())
			}
		}
		if _, _, err := deployToGuests(h.conn(), &protocol.Request{AllVMs: true}, []string{"mail*"}, build); err == nil || !strings.Contains(err.Error(), "no domain matches") {
			t.Errorf("a filter that matches nothing: %v", err)
		}
	})
	t.Run("refused before any guest is looked at", func(t *testing.T) {
		h, g := estate(t)
		if _, _, err := deployToGuests(h.conn(), &protocol.Request{}, nil, build); err == nil || !strings.Contains(err.Error(), "--vm") {
			t.Errorf("neither a guest nor --all: %v", err)
		}
		ro := h.conn()
		ro.readOnly = true
		if _, _, err := deployToGuests(ro, &protocol.Request{AllVMs: true}, nil, build); err == nil || !strings.Contains(err.Error(), "read-only libvirt socket") {
			t.Errorf("read-only: %v", err)
		}
		for name, guest := range g {
			if len(guest.agent.names()) != 0 {
				t.Errorf("%s received %v", name, guest.agent.names())
			}
		}
		g["old01"].state, g["web01"].state = libvirt.DomainShutoff, libvirt.DomainShutoff
		for _, name := range []string{"db01", "quiet01", "bare01"} {
			g[name].state = libvirt.DomainPaused
		}
		if _, _, err := deployToGuests(h.conn(), &protocol.Request{AllVMs: true}, nil, build); err == nil || !strings.Contains(err.Error(), "no running guests") {
			t.Errorf("nothing running: %v", err)
		}
	})
}

// A push arrives whole, with the mode asked for, through a file that mktemp
// made beside the destination; where the image blocks guest-exec it is
// written in place and the result says so.
func TestPushToGuest(t *testing.T) {
	t.Parallel()
	data := payload(2*protocol.GuestFileChunk + 17)
	opened := func(agent *fakeAgent) []string {
		var paths []string
		for _, call := range agent.calls {
			if call.name == "guest-file-open" {
				var in struct{ Path string }
				json.Unmarshal(call.args, &in)
				paths = append(paths, in.Path)
			}
		}
		return paths
	}

	t.Run("renamed into place", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		dest := agent.hostPath("/srv/app.conf")
		if err := os.WriteFile(dest, []byte("the previous one"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/app.conf", Data: data, Mode: 0o640})
		if err != nil {
			t.Fatal(err)
		}
		if res.File == nil || res.File.Path != "/srv/app.conf" || res.File.Size != int64(len(data)) || res.File.Mode != 0o640 || res.File.SHA256 != hashBytes(data) || res.Note != "" {
			t.Errorf("result: %+v file=%+v", res, res.File)
		}
		got, err := os.ReadFile(dest)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("the guest holds %d bytes (%v)", len(got), err)
		}
		if st, _ := os.Stat(dest); st.Mode().Perm() != 0o640 {
			t.Errorf("mode %v, want 0640", st.Mode().Perm())
		}
		if paths := opened(agent); len(paths) != 1 || !strings.HasPrefix(paths[0], "/srv/"+guestTempName) {
			t.Errorf("opened %v, want one mktemp file beside the destination", paths)
		}
		if extra := leftovers(t, filepath.Dir(dest), "app.conf"); len(extra) != 0 {
			t.Errorf("left beside the destination: %v", extra)
		}
		if agent.largestData > protocol.GuestFileChunk {
			t.Errorf("a write carried %d bytes", agent.largestData)
		}
		agent.requireSafe(t)
	})
	t.Run("the default mode", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		res, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/notes", Data: []byte("x")})
		if err != nil || res.File.Mode != 0o644 {
			t.Fatalf("%+v %v", res, err)
		}
		if st, _ := os.Stat(agent.hostPath("/srv/notes")); st.Mode().Perm() != 0o644 {
			t.Errorf("mode %v, want 0644", st.Mode().Perm())
		}
	})
	t.Run("guest-exec blocked: in place, and said", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		agent.disable("guest-exec")
		res, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/app.conf", Data: data, Mode: 0o600})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Note, "not atomically") {
			t.Errorf("note %q does not say the write was not atomic", res.Note)
		}
		if got, _ := os.ReadFile(agent.hostPath("/srv/app.conf")); !bytes.Equal(got, data) {
			t.Errorf("the guest holds %d bytes", len(got))
		}
		if paths := opened(agent); len(paths) != 1 || paths[0] != "/srv/app.conf" {
			t.Errorf("opened %v", paths)
		}
	})
	t.Run("bytes that arrived changed", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		agent.corrupt = true
		if _, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/app.conf", Data: data}); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
			t.Errorf("err=%v", err)
		}
	})
	t.Run("file commands blocked", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		agent.disable(fakeRHELBlocked...)
		if _, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/app.conf", Data: data}); !isAgentUnusable(err) {
			t.Errorf("err=%v", err)
		}
	})
	t.Run("a destination that is a directory", func(t *testing.T) {
		h := newFakeHypervisor(t)
		agent := h.addGuest("web01").agent
		if err := os.Mkdir(agent.hostPath("/srv/app"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := pushToGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/app", Data: []byte("x")})
		if err == nil || !strings.Contains(err.Error(), "directory") {
			t.Errorf("err=%v", err)
		}
		// Not moved into the directory under its temporary name, and not
		// left beside it.
		if extra := leftovers(t, agent.hostPath("/srv/app")); len(extra) != 0 {
			t.Errorf("put inside the directory: %v", extra)
		}
		if extra := leftovers(t, agent.hostPath("/srv"), "app"); len(extra) != 0 {
			t.Errorf("left in /srv: %v", extra)
		}
	})
}

// What a request may not ask is refused before libvirt is opened.
func TestGuestPushAndPullRefuseBeforeOpening(t *testing.T) {
	if _, err := handleGuestPush(&protocol.Request{VM: "web01", Path: "relative/path", Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative push: %v", err)
	}
	if _, err := handleGuestPush(&protocol.Request{VM: "web01", Path: "/srv/x", Data: make([]byte, protocol.MaxTransferBytes+1)}); err == nil || !strings.Contains(err.Error(), "operational files") {
		t.Errorf("oversized push: %v", err)
	}
	if _, _, err := handleGuestPull(&protocol.Request{VM: "web01", Path: ""}); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("pull without a path: %v", err)
	}
	if _, err := handleGuestExec(&protocol.Request{Cmd: "true"}); !errors.Is(err, errNoGuestNamed) {
		t.Errorf("exec without a guest: %v", err)
	}
}

func TestPullFromGuest(t *testing.T) {
	t.Parallel()
	h := newFakeHypervisor(t)
	agent := h.addGuest("web01").agent
	data := payload(3*protocol.GuestFileChunk + 5)
	if err := os.WriteFile(agent.hostPath("/srv/dump"), data, 0o640); err != nil {
		t.Fatal(err)
	}
	res, got, err := pullFromGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/dump"})
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("pulled %d bytes (%v)", len(got), err)
	}
	if res.File == nil || res.File.Path != "/srv/dump" || res.File.Size != int64(len(data)) || res.File.SHA256 != hashBytes(data) {
		t.Errorf("result: %+v", res.File)
	}
	// The mode is read with GNU stat; where the guest's stat is another
	// one, the result carries no mode instead of a wrong one.
	if want := uint32(0o640); runtime.GOOS == "linux" && res.File.Mode != want {
		t.Errorf("mode %o, want %o", res.File.Mode, want)
	} else if runtime.GOOS != "linux" && res.File.Mode != 0 && res.File.Mode != want {
		t.Errorf("mode %o is neither the file's nor absent", res.File.Mode)
	}
	agent.requireSafe(t)

	if _, _, err := pullFromGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/absent"}); err == nil {
		t.Error("a file that is not there was pulled")
	}

	// One byte over the cap is refused, and the daemon does not hold it.
	if err := os.WriteFile(agent.hostPath("/srv/big"), make([]byte, protocol.MaxTransferBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got, err := pullFromGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/big"}); err == nil || got != nil || !strings.Contains(err.Error(), "transfer cap") {
		t.Errorf("over the cap: %d bytes, %v", len(got), err)
	}
	if agent.openHandles() != 0 {
		t.Error("a handle was left open")
	}

	blocked := h.addGuest("db01")
	blocked.agent.disable(fakeRHELBlocked...)
	if _, _, err := pullFromGuest(h.conn(), &protocol.Request{VM: "db01", Path: "/srv/dump"}); !isAgentUnusable(err) {
		t.Errorf("file commands blocked: %v", err)
	}
}

func TestIsAgentUnusable(t *testing.T) {
	base := agentUnusableError{"guest svc-vm: the guest agent is not answering"}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"direct", base, true},
		// 'deploy --all' wraps each guest's failure before deciding whether the
		// run failed. A guest this transport cannot reach is not a failed
		// deploy, and it has to stay recognisable through the wrapping — which
		// is why this is a type and not a message the caller greps for.
		{"wrapped once", fmt.Errorf("deploy svc-vm: %w", base), true},
		{"wrapped twice", fmt.Errorf("fleet: %w", fmt.Errorf("deploy svc-vm: %w", base)), true},
		{"same text, ordinary error", errors.New("guest svc-vm: the guest agent is not answering"), false},
		// The same words around base's text, not around base: the chain is
		// broken on purpose, and the type must not be found through it.
		{"text only, chain broken", fmt.Errorf("deploy svc-vm: %s", base.Error()), false},
		{"no error", nil, false},
	}
	for _, c := range cases {
		if got := isAgentUnusable(c.err); got != c.want {
			t.Errorf("%s: isAgentUnusable(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}

	// agentUnavailable is where these errors are minted; it must produce the
	// type, name the guest, and pass the collector's plain-language detail on.
	err := agentUnavailable("svc-vm", &protocol.GuestAgent{
		Detail: "agent answers but guest-exec is disabled in this image",
	})
	if !isAgentUnusable(err) {
		t.Errorf("agentUnavailable produced %T, which a fleet run will report as a failure", err)
	}
	if !strings.Contains(err.Error(), "svc-vm") || !strings.Contains(err.Error(), "guest-exec is disabled") {
		t.Errorf("agentUnavailable message loses the guest or the reason: %v", err)
	}
}

func TestSplitLines(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		// nil, not an empty slice: the field is omitempty on the wire, so "no
		// output" and "an empty line of output" stay distinguishable.
		{"empty", "", nil},
		{"only a newline", "\n", nil},
		{"one line, unterminated", "ok", []string{"ok"}},
		{"trailing newline adds no phantom line", "one\ntwo\n", []string{"one", "two"}},
		{"unterminated last line is kept", "one\ntwo", []string{"one", "two"}},
		{"interior blank line is kept", "one\n\ntwo\n", []string{"one", "", "two"}},
	}
	for _, c := range cases {
		got := splitLines(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: splitLines(%q) = %#v, want %#v", c.name, c.in, got, c.want)
		}
	}
}
