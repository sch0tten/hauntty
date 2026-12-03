package cli

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// guest deploy's help named /tmp/hauntty, which is
// connect's path; the default is /tmp/hauntty-agent.
func TestGuestDeployHelpNamesItsDefault(t *testing.T) {
	guestDeployCmd := newGuestDeployCmd(&guestOptions{})
	if !strings.Contains(guestDeployCmd.Long, "defaults to /tmp/hauntty-agent") {
		t.Error("deploy help does not name /tmp/hauntty-agent")
	}
	if f := guestDeployCmd.Flags().Lookup("dest"); f == nil || !strings.Contains(f.Usage, "/tmp/hauntty-agent") {
		t.Error("--dest usage does not name /tmp/hauntty-agent")
	}
}

// guest deploy --vm-match: the set is resolved client-side and each guest is
// asked for by name. all_vms is NEVER sent — an old daemon would drop the
// filter beside it and write into every running guest.
func TestGuestDeployMatchSendsExplicitVMs(t *testing.T) {
	var sf guestScopeFlags
	d := &scopeDaemon{ver: oldDaemonVer, guests: fleetGuests(), ncpu: 8}
	sock := d.serve(t)
	sf = withScope(t, "qa-*", "")
	sid := testSID(t) // SID-shaped: only such a ref is ever turned into a socket path
	link := protocol.SocketPath(sid)
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(link) })
	o := &guestOptions{session: sid, json: true, all: true} // --all narrowed by --vm-match

	var derr error
	out := censustest.CaptureStdout(t, func() { derr = o.deployMatching(sf.scopeOrNone()) })
	if derr != nil {
		t.Fatalf("deploy: %v", derr)
	}
	reqs := d.sent(protocol.OpGuestDeploy)
	for _, r := range reqs {
		if r.AllVMs || r.VM == "" || len(r.VMMatch) != 0 {
			t.Fatalf("a deploy request relied on the daemon to scope it: %+v", r)
		}
	}
	if got := d.vmsOf(protocol.OpGuestDeploy); !reflect.DeepEqual(got, []string{"qa-001", "qa-002"}) {
		t.Fatalf("deploy reached %v, want the matching running guests whose agent takes a binary", got)
	}
	var results []protocol.GuestResult
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("output is not the result array: %v\n%s", err, out)
	}
	if len(results) != 3 || results[0].VM != "qa-001" || !results[0].Deployed || results[2].VM != "qa-004" || !results[2].Skipped {
		t.Errorf("results = %+v (qa-003 is stopped: no row; qa-004 cannot take a binary: skipped)", results)
	}

	// Zero matches: an error, and no deploy request at all.
	d.mu.Lock()
	d.reqs = nil
	d.mu.Unlock()
	sf = withScope(t, "zz-*", "")
	err := o.deployMatching(sf.scopeOrNone())
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "vm_match_no_match" || !strings.Contains(ce.Msg, "6 domain(s) exist") {
		t.Errorf("zero matches: %v", err)
	}
	if len(d.sent(protocol.OpGuestDeploy)) != 0 {
		t.Error("a deploy was sent with zero matches")
	}
}

// --json names the scope and the fan-out with the field names of the wire protocol.
func TestCensusJSONFieldNames(t *testing.T) {
	b, _ := json.Marshal(censustest.FacetFixture())
	js := string(b)
	for _, key := range []string{
		`"os":{"id":"ubuntu","version_id":"24.04","pretty":"Ubuntu 24.04.1 LTS","kernel":"6.8.0-88-generic","arch":"x86_64","init":"systemd","pkg":"dpkg"}`,
		`"vm_match":["lab-*"]`, `"vms_filtered":7`, `"guest_parallel":32`, `"guest_parallel_min":8`, `"throttled":12.5`,
		`"packages":[{"name":"openssl","version":"3.0.13-0ubuntu3","manager":"dpkg","status":"installed"},{"name":"ghost","manager":"dpkg","status":"absent"}]`,
		`"kernel":{"errors":3812,"injected":1,"ring_wrapped":true,"groups":[{"msg":"nvme nvme\u003cn\u003e: I/O \u003cn\u003e QID \u003cn\u003e timeout, aborting","count":3800,"prio":"err"}`,
		`"userspace_injected":true`, `"user":"redis"`, `"enabled":"enabled"`, `"cur_mib":4096`, `"deployed":true`, `"nested_tier":"guest-binary"`,
	} {
		if !strings.Contains(js, key) {
			t.Errorf("census JSON lacks %s\n%s", key, js)
		}
	}
	// guest ls rows carry cur_mib beside mem_mib.
	g, _ := json.Marshal(fleetGuests()[1])
	if !strings.Contains(string(g), `"mem_mib":4096,"cur_mib":2048`) {
		t.Errorf("guest row = %s", g)
	}
	if line := guestSpecLine(fleetGuests()[1]); !strings.Contains(line, "2048/4096 MiB") {
		t.Errorf("guest ls line = %q", line)
	}
}

// The listing's hauntty line prints the version, or why it was not read;
// a binary that was never asked (untrusted) prints neither.
func TestGuestBinLineSaysWhyAVersionIsMissing(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		bin  protocol.GuestBin
		want string
	}{
		"read":      {protocol.GuestBin{Path: "/tmp/hauntty-agent", SHA256: sum, Version: "hauntty v0.11.4 (abc, 2026-12-01)", Current: true, Trust: protocol.TrustDigest}, "   hauntty: /tmp/hauntty-agent hauntty v0.11.4 (abc, 2026-12-01) (current)"},
		"not read":  {protocol.GuestBin{Path: "/tmp/hauntty-agent", SHA256: sum, VersionNote: "version not read: command did not finish within 15s", Current: true, Trust: protocol.TrustDigest}, "   hauntty: /tmp/hauntty-agent (version not read: command did not finish within 15s) (current)"},
		"untrusted": {protocol.GuestBin{Path: "/tmp/hauntty", SHA256: sum, Trust: protocol.TrustUntrusted}, "   hauntty: /tmp/hauntty  (stale — 'hauntty guest deploy' replaces it)"},
	} {
		if got := guestBinLine(&tc.bin); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}
