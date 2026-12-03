package daemon

import (
	"strings"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A census narrowed to the parts a question needs (CensusOpts.Areas) asks a
// guest only for those: the script holds their sections and no other, the
// census parses only them and records what it was narrowed to, and a guest
// is not entered at all when the question needs only the domain list.

func TestProbeScriptHoldsOnlyTheAskedSections(t *testing.T) {
	marks := map[string]string{
		"ports": "#S ports", "units": "out units.running", "containers": "#S ctr'",
		"containers/os": "#S ctr.pids", "vms": "#S vms", "k8s": "#S k8s",
	}
	for _, c := range []struct {
		areas []string
		units []string
		want  string
	}{
		{nil, nil, "containers containers/os k8s ports units vms"},
		{[]string{"ports"}, nil, "ports"},
		{[]string{"ports", "containers", "vms"}, nil, "containers k8s ports vms"},
		{[]string{"containers", "containers/os"}, nil, "containers containers/os k8s"},
		{[]string{"vms"}, []string{"app.service"}, "units vms"}, // a unit asked by name is read
		{[]string{"vms"}, nil, "vms"},
	} {
		script := GuestProbeScript(CensusOpts{Areas: c.areas, Units: c.units})
		var got []string
		for _, part := range []string{"containers", "containers/os", "k8s", "ports", "units", "vms"} {
			if strings.Contains(script, marks[part]) {
				got = append(got, part)
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("Areas %v units %v: sections %v, want %s", c.areas, c.units, got, c.want)
		}
		if !strings.Contains(script, "#S facts") || !strings.Contains(script, "echo '"+probeEnd+"'") {
			t.Errorf("Areas %v: the machine facts and the end marker are always there", c.areas)
		}
	}
}

// The reply of a narrowed script: only what was asked is parsed, nothing
// else is recorded as failed or as a blind spot, and the census says what it
// was narrowed to.
func TestNarrowedProbeRecordsOnlyWhatItRead(t *testing.T) {
	reply := probeReply(
		psec("facts", "I 0", "H app01", "C systemd", "D /run/systemd/system", "B systemctl", "O ID=debian"),
		psec("passwd", "0 root"),
		psec("ports", "N tcp 00000000:0016 0 5120", "S 5120 812", "P 812 sshd", "G 812 0::/system.slice/ssh.service"),
		psec("vms"),
	)
	o := CensusOpts{Areas: []string{"ports", "vms"}}
	inv := mustProbe(t, reply, o)
	if got := strings.Join(sortedAreas(inv), " "); got != "ports vms" {
		t.Errorf("sources: %s", got)
	}
	if strings.Join(inv.Collected, ",") != "ports,vms" {
		t.Errorf("collected = %v", inv.Collected)
	}
	if !inv.Visibility.Complete {
		t.Errorf("blind spots on a narrowed census that read everything it was asked: %v", inv.Visibility.BlindSpots)
	}
	if len(inv.Ports) != 1 || inv.Ports[0].Unit != "ssh.service" || inv.Ports[0].Origin != protocol.OriginUnit {
		t.Errorf("ports = %+v", inv.Ports)
	}
	// The same reply read as a whole census: what it lacks is said.
	if whole := mustProbe(t, reply, CensusOpts{}); whole.Visibility.Complete || whole.Collected != nil {
		t.Errorf("a whole census of a reply without the units and containers is complete: %+v", whole.Visibility)
	}
}

// A question about vm lines needs only the domain list: no guest is
// entered, no command is sent to any agent, and each running guest says
// why it was not.
func TestNestEntersNoGuestForTheDomainList(t *testing.T) {
	h := newFakeHypervisor(t)
	web, db := h.addGuest("web01"), h.addGuest("db01")
	answerProbe(web.agent, ubuntuProbe())
	answerProbe(db.agent, ubuntuProbe())
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1, Areas: []string{"vms"}}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(c, inv)
	r.nestOn(c, inv, deployBuild("echo a build"))
	r.finish(inv)
	for _, vm := range inv.VMs {
		if vm.Nested != nil || vm.NestNote != NotEnteredNote {
			t.Errorf("%s: nested=%v note=%q", vm.Name, vm.Nested != nil, vm.NestNote)
		}
	}
	for _, g := range []*fakeGuest{web, db} {
		for _, name := range g.agent.names() {
			if name == "guest-exec" || strings.HasPrefix(name, "guest-file-") {
				t.Errorf("an agent was sent %s for a question about the domain list", name)
			}
		}
	}
	// With anything more than the domain list asked, the guests are entered.
	for _, o := range []CensusOpts{
		{NestDepth: 1, Areas: []string{"vms"}, Health: true},
		{NestDepth: 1, Areas: []string{"vms"}, Packages: []string{"openssl"}},
		{NestDepth: 2, Areas: []string{"vms"}},
		{NestDepth: 1, Areas: []string{"ports", "vms"}},
		{NestDepth: 1},
	} {
		if o.needsNothingInside() {
			t.Errorf("%+v: guests not entered", o)
		}
	}
}

// A narrowed census sends each guest the narrowed script.
func TestNestSendsTheNarrowedScript(t *testing.T) {
	h := newFakeHypervisor(t)
	web := h.addGuest("web01")
	var mu sync.Mutex
	var sent string
	web.agent.script = func(script string) (string, string, int, bool) {
		if !strings.Contains(script, probeHeader) {
			return "", "", 0, false
		}
		mu.Lock()
		sent = script
		mu.Unlock()
		return probeReply(
			psec("facts", "I 0", "H web01", "O ID=debian"), psec("passwd", "0 root"),
			psec("ports", "N tcp 00000000:0016 0 5120", "S 5120 812", "P 812 sshd", "G 812 0::/system.slice/ssh.service"),
			psec("vms"),
		), "", 0, true
	}
	c := h.conn()
	r := &censusRun{o: CensusOpts{NestDepth: 1, Areas: []string{"ports", "vms"}}}
	inv := &protocol.InventoryInfo{}
	r.gatherVMsOn(c, inv)
	r.nestOn(c, inv, deployBuild("echo a build"))
	r.finish(inv)
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(sent, "#S ports") || strings.Contains(sent, "out units.running") || strings.Contains(sent, "#S ctr") {
		t.Errorf("the script sent is not the narrowed one")
	}
	vm := inv.VMs[0]
	if vm.Nested == nil || strings.Join(vm.Nested.Collected, ",") != "ports,vms" || len(vm.Nested.Ports) != 1 || !vm.Nested.Visibility.Complete {
		t.Fatalf("nested = %+v note %q", vm.Nested, vm.NestNote)
	}
}

// The parts are passed to a guest-side hauntty only when it is this very
// build; any other takes the whole census (the client keeps the parts).
func TestGuestCensusArgsNarrowOnlyThisBuild(t *testing.T) {
	o := CensusOpts{NestDepth: 1, Areas: []string{"vms", "ports"}}
	if args, _ := guestCensusArgs(&protocol.GuestBin{Current: true}, o); !strings.Contains(args, "--collect 'ports,vms'") {
		t.Errorf("this build: %s", args)
	}
	if args, _ := guestCensusArgs(&protocol.GuestBin{Version: "hauntty v0.11.3 (x, y)"}, o); strings.Contains(args, "--collect") {
		t.Errorf("another build was passed --collect: %s", args)
	}
	if args, _ := guestCensusArgs(&protocol.GuestBin{Current: true}, CensusOpts{NestDepth: 1}); strings.Contains(args, "--collect") {
		t.Errorf("a whole census was narrowed: %s", args)
	}
	// A guest that nests its own guests reads its domain list, whatever the
	// question.
	if args, _ := guestCensusArgs(&protocol.GuestBin{Current: true}, CensusOpts{NestDepth: 2, Areas: []string{"ports"}}); !strings.Contains(args, "--collect 'ports,vms'") {
		t.Errorf("cascade: %s", args)
	}
}
