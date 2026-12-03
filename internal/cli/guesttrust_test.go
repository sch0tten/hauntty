package cli

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// The guest-binary trust rule lives in the daemon, so a current client
// still drives a daemon without it into probing (and running) guest
// /tmp/hauntty* binaries as root. The versions below sit on either side of
// guestTrustMin. Every --guests sweep names
// such a hypervisor daemon in warnings[].
func TestGuestSweepWarnsAboutPreTrustDaemons(t *testing.T) {
	for ver, has := range map[string]bool{
		"hauntty v0.11.0 (abc1234, 2026-11-30)":    true,
		"hauntty v0.11.2-3-gabc1234 (abc1234, x)":  true,
		"hauntty v1.0.0 (abc1234, x)":              true,
		"hauntty v0.10.0 (abc1234, x)":             false,
		"hauntty v0.10.9-40-gdeadbee (deadbee, x)": false,
		"":              false,
		"hauntty weird": false,
		VersionString(): true, // this client's own build
	} {
		if got := daemonHasGuestTrust(ver); got != has {
			t.Errorf("daemonHasGuestTrust(%q) = %v, want %v", ver, got, has)
		}
	}

	sock := fakeDaemon(t, "")
	old := []eachTarget{{Ref: "x-node02", Sock: sock, DaemonVer: "hauntty v0.10.0 (abc1234, x)",
		Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02"}}}
	_, _, _, warns := guestSweep(old, eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{}, unscoped())
	if len(warns) != 1 || !strings.Contains(warns[0], "daemon v0.10.0 on node02 probes guest binaries without the guest-binary trust rule") ||
		!strings.Contains(warns[0], "ends its sessions") {
		t.Errorf("warnings = %q", warns)
	}
	cur := []eachTarget{{Ref: "x-node02", Sock: sock, DaemonVer: "hauntty v0.11.0 (abc1234, x)",
		Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02"}}}
	if _, _, _, warns := guestSweep(cur, eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{}, unscoped()); len(warns) != 0 {
		t.Errorf("a daemon with the trust rule warned: %q", warns)
	}
	// The JSON objects carry it.
	for _, v := range []any{eachOutput{Warnings: warns[:0:0]}, kernelFleet{}, untilOutput{}} {
		b, _ := json.Marshal(v)
		if strings.Contains(string(b), "warnings") {
			t.Errorf("empty warnings must be omitted: %s", b)
		}
	}
	b, _ := json.Marshal(kernelFleet{Warnings: []string{"w"}})
	if !strings.Contains(string(b), `"warnings":["w"]`) {
		t.Errorf("kernel fleet JSON: %s", b)
	}
}

// invFakeDaemon answers list (as daemon ver) and inventory, recording whether
// the inventory request asked for the --via-agent census.
func invFakeDaemon(t *testing.T, ver string) (string, *[]bool) {
	t.Helper()
	dir := testenv.ShortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	asked := &[]bool{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				enc, dec := protocol.NewEncoder(c), protocol.NewDecoder(c)
				for {
					var req protocol.Request
					if dec.Decode(&req) != nil {
						return
					}
					switch req.Op {
					case protocol.OpList:
						enc.Encode(&protocol.Response{Op: protocol.OpList, DaemonVersion: ver,
							Sessions: []protocol.SessionInfo{{SID: "aaaa1111", Name: "x-node02", Host: "node02", Primary: true, Alive: true}}})
					case protocol.OpInventory:
						mu.Lock()
						*asked = append(*asked, req.NestAgent)
						mu.Unlock()
						enc.Encode(&protocol.Response{Op: protocol.OpInventory, Inventory: &protocol.InventoryInfo{Hostname: "node02",
							Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}})
					default:
						enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
					}
				}
			}(c)
		}
	}()
	return sock, asked
}

// With staging unavailable, inventory --via-agent fell back
// to the daemon's OWN --via-agent census — on a daemon without the trust
// rule, one that runs any guest binary it finds. It now takes that daemon's host census
// only and reports the guests as a blind spot; logs --vm refuses outright.
func TestViaAgentNeverDelegatedToPreTrustDaemon(t *testing.T) {
	o := withCensusFlags(t)
	o.viaAgent, o.noStaged = true, true

	sock, asked := invFakeDaemon(t, "hauntty v0.10.0 (abc1234, 2026-10-01)")
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	inv, err := o.censusFor(conn, "aaaa1111", resolution{Via: "name", Sock: sock})
	if err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 1 || (*asked)[0] {
		t.Fatalf("a daemon without the trust rule was asked for an --via-agent census: %v", *asked)
	}
	want := "guests not censused over the agent: daemon v0.10.0 lacks the guest-binary trust rule (upgrade the daemon, or fix staging: "
	found := false
	for _, b := range inv.Visibility.BlindSpots {
		found = found || strings.HasPrefix(b, want)
	}
	if !found || inv.Visibility.Complete {
		t.Errorf("blind spots = %q", inv.Visibility.BlindSpots)
	}

	// A daemon with the trust rule is trusted with it.
	sock2, asked2 := invFakeDaemon(t, "hauntty v0.11.0 (abc1234, 2026-11-30)")
	conn2, _ := net.Dial("unix", sock2)
	defer conn2.Close()
	if _, err := o.censusFor(conn2, "aaaa1111", resolution{Via: "name", Sock: sock2}); err != nil || len(*asked2) != 1 || !(*asked2)[0] {
		t.Errorf("daemon with the trust rule: err=%v asked=%v", err, *asked2)
	}

	// logs --vm through a daemon without the rule: refused, no census asked.
	n := len(*asked)
	conn3, _ := net.Dial("unix", sock)
	defer conn3.Close()
	_, err = logsCensus(conn3, "aaaa1111", "web01")
	if ce := (*codedError)(nil); !errors.As(err, &ce) || ce.Code != "daemon_lacks_guest_trust" || !strings.Contains(ce.Msg, "v0.10.0 on node02") {
		t.Errorf("logs --vm: %v", err)
	}
	if len(*asked) != n {
		t.Error("logs --vm asked a daemon without the trust rule for a census")
	}

	if ok, blind := viaAgentThroughDaemon(true, "", "", ""); ok || !strings.Contains(blind, "(version unknown)") || !strings.Contains(blind, "no staged census was taken") {
		t.Errorf("unknown daemon: %v %q", ok, blind)
	}
}
