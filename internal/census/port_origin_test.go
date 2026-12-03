package census

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// originFleet is three guests whose listeners were started in each way the
// census tells apart, and one whose holder could not be read.
func originFleet() Doc {
	guest := func(name string, ports ...protocol.PortInfo) protocol.VMInfo {
		return protocol.VMInfo{Name: name, State: "running", NestedVia: "guest-agent", NestedTier: protocol.TierShellProbe,
			Nested: &protocol.InventoryInfo{Hostname: name, Ports: ports, Access: &protocol.AccessInfo{Root: true, Sudo: "ok"},
				Sources: []protocol.SourceInfo{{Area: "ports", Source: "shell", Status: "ok"}, {Area: "units", Source: "shell", Status: "ok"}}}}
	}
	sshd := protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 22, PID: 800, Comm: "sshd", Unit: "ssh.service", User: "root", Origin: protocol.OriginUnit}
	hv := &protocol.InventoryInfo{Hostname: "node01", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}, VMs: []protocol.VMInfo{
		guest("app01", sshd, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 8000, PID: 3100, Comm: "python3", Unit: "session-3.scope", User: "ops", Origin: protocol.OriginSession}),
		guest("db01", sshd, protocol.PortInfo{Proto: "tcp", Addr: "127.0.0.1", Port: 5432, PID: 900, Comm: "postgres", Unit: "postgresql.service", User: "postgres", Origin: protocol.OriginUnit}),
		guest("gw01", sshd, protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 9090, PID: 1, Comm: "systemd", Unit: "init.scope", User: "root", Origin: protocol.OriginSocket},
			protocol.PortInfo{Proto: "udp", Addr: "0.0.0.0", Port: 8472, User: "root"}),
	}}
	protocol.BuildVisibility(hv)
	return Doc{Single: hv, Reach: "nest+agent"}
}

// origin= is a key of the port line, and a query can ask for it and group by
// it; a listener whose holder was not read has no origin and matches no
// value of it.
func TestPortOriginIsQueryable(t *testing.T) {
	doc := originFleet()
	var flat strings.Builder
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	for _, want := range []string{
		"node01/app01 port tcp/8000 python3 addrs=0.0.0.0 unit=session-3.scope user=ops origin=session",
		"node01/gw01 port tcp/9090 systemd addrs=0.0.0.0 unit=init.scope user=root origin=socket",
		"node01/gw01 port udp/8472 ? addrs=0.0.0.0 user=root\n",
	} {
		if !strings.Contains(flat.String(), want) {
			t.Errorf("flat lacks %q:\n%s", want, flat.String())
		}
	}
	if a := answerOf(t, doc, "port origin=session"); a.Error != "" || strings.Join(matchedOf(a), " ") != "node01/app01" {
		t.Errorf("port origin=session: %+v", a)
	}
	a := answerOf(t, doc, "port origin!=unit by origin")
	if a.Error != "" {
		t.Fatalf("port origin!=unit by origin: %s", a.Error)
	}
	by := map[string]string{}
	for _, l := range a.Answers {
		by[l.Fact] = strings.Join(l.Machines, " ")
	}
	if !strings.Contains(strings.Join(keysOf(by), " "), "session") || !strings.Contains(strings.Join(keysOf(by), " "), "socket") {
		t.Errorf("by origin: %v", by)
	}
	for fact, on := range by {
		if strings.Contains(fact, "unit") && !strings.Contains(fact, "session") && !strings.Contains(fact, "socket") || strings.Contains(on, "db01") {
			t.Errorf("by origin: a listener started by a unit is in %q on %s", fact, on)
		}
	}
	if _, err := ParseAsk("port origin=sessoin"); err == nil {
		if a := answerOf(t, doc, "port origin=sessoin"); a.Error == "" && len(matchedOf(a)) > 0 {
			t.Errorf("a value the key does not have matched: %+v", a)
		}
	}
}

func keysOf(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A baseline taken before origin existed (or that could not read a
// listener's holder) is not "changed" by a census that now has it; a real
// change of origin between two readings is.
func TestPortOriginChangesOnlyBetweenTwoReadings(t *testing.T) {
	line := func(origin string) FlatEntry {
		e := FlatEntry{Path: "node01/app01", Kind: "port", ID: []string{"tcp/8000", "python3"}}
		e.Set("addrs", "0.0.0.0")
		e.Set("user", "ops")
		e.Set("origin", origin)
		return e
	}
	if d := DiffFlat([]FlatEntry{line("")}, []FlatEntry{line("session")}); len(d.Changed) != 0 {
		t.Errorf("a baseline without origin: %+v", d.Changed)
	}
	if d := DiffFlat([]FlatEntry{line("session")}, []FlatEntry{line("")}); len(d.Changed) != 0 {
		t.Errorf("a listener whose holder is not read now: %+v", d.Changed)
	}
	if d := DiffFlat([]FlatEntry{line("session")}, []FlatEntry{line("socket")}); len(d.Changed) != 1 {
		t.Errorf("session → socket: %+v", d.Changed)
	}
}
