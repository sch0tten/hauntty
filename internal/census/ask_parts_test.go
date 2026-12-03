package census

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The parts a question needs: a container's OS is a part of its own, read
// through the containers, and a package inside a container needs both.
func TestCensusPartsReadThroughTheirParts(t *testing.T) {
	for raw, want := range map[string]string{
		"port tcp/22":             "ports",
		"port origin=session":     "ports",
		"ctr state=running":       "containers",
		"ctr os=alpine":           "containers,containers/os",
		"ctr by os":               "containers,containers/os",
		"pkg openssl ctr=*":       "containers/os,containers",
		"pkg openssl ctr=":        "",
		"unit nginx.service":      "units",
		"vm state!=running":       "", // collectFor adds vms for a vm question
		"health flags=steal-high": "",
	} {
		if got := strings.Join(mustAsk(t, raw).CensusParts(), ","); got != want {
			t.Errorf("CensusParts(%q) = %q, want %q", raw, got, want)
		}
	}
	// A census narrowed without the containers' OS is refused for a question
	// about it — whatever an older build meant by "containers".
	narrowed := FacetsOfReach("nest+agent+collect=containers,vms")
	if err := AskFacetError(mustAsk(t, "ctr os=alpine"), narrowed, false); err == nil {
		t.Error("a census narrowed without the containers' OS answers a question about it")
	}
	if err := AskFacetError(mustAsk(t, "ctr state=running"), narrowed, false); err != nil {
		t.Errorf("the containers themselves: %v", err)
	}
}

// A machine whose census was narrowed says so on its machine line, and its
// count line has no key of a part that was not collected: never a 0 for
// something nobody looked at.
func TestANarrowedMachineCountsOnlyWhatItRead(t *testing.T) {
	inv := &protocol.InventoryInfo{Hostname: "app01", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
		Sources:   []protocol.SourceInfo{{Area: "units", Status: "ok"}},
		Units:     []protocol.UnitInfo{{Unit: "data.mount", Scope: "system", State: "failed"}},
		Collected: []string{"units", "vms"}}
	protocol.BuildVisibility(inv)
	var flat strings.Builder
	doc := Doc{Single: inv, Reach: "nest+agent+collect=units,vms"}
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	out := flat.String()
	for _, want := range []string{"app01 machine complete=true root=true sudo=ok collected=units,vms", "app01 count unit.failed=1 vm=0\n",
		"# totals failed_units=1 blind=0"} {
		if !strings.Contains(out, want) {
			t.Errorf("flat lacks %q:\n%s", want, out)
		}
	}
	for _, never := range []string{"ctr=0", "port.tcp=0"} {
		if strings.Contains(out, never) {
			t.Errorf("a part that was not collected is counted (%s):\n%s", never, out)
		}
	}
	// A count question about a part it did not collect is refused as not
	// collected, never answered 0.
	if err := AskFacetError(mustAsk(t, "count ctr=0"), FacetsOfReach(doc.Reach), false); err == nil {
		t.Error("count ctr=0 answered from a census narrowed to the units")
	}
}

// A machine whose own census did not collect a part a question reads is
// not read for it — named, never counted as none — whatever the census as
// a whole collected (a hypervisor that is not a target collects only its
// domain list).
func TestAMachineThatDidNotCollectAPartIsUnreadForIt(t *testing.T) {
	host := &protocol.InventoryInfo{Hostname: "node01", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
		Sources: []protocol.SourceInfo{{Area: "vms", Status: "ok"}}, Collected: []string{"vms"},
		VMs: []protocol.VMInfo{{Name: "app01", State: "running", NestedVia: "guest-agent", NestedTier: protocol.TierShellProbe,
			Nested: &protocol.InventoryInfo{Hostname: "app01", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"}, Collected: []string{"ports", "vms"},
				Sources: []protocol.SourceInfo{{Area: "ports", Status: "ok"}},
				Ports:   []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", User: "root"}}}}}}
	protocol.BuildVisibility(host)
	doc := Doc{Single: host, Reach: "nest+agent+collect=ports,vms"}
	a := answerOf(t, doc, "not port tcp/22")
	if a.Error != "" || strings.Join(matchedOf(a), " ") != "" || len(a.NotRead) != 1 || a.NotRead[0].Area != "ports" ||
		strings.Join(a.NotRead[0].Machines, " ") != "node01" {
		t.Errorf("not port tcp/22: matched %v not read %+v (%s)", matchedOf(a), a.NotRead, a.Error)
	}
}
