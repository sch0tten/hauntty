package census

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// publishFleet is four guests whose redis is configured to publish 6379 on
// every address. Only on app01 and gw01 does it run (gw01's is paused, and
// still holds its address and its port); on db01 it exited and on qa-001 it
// never started, so nothing listens there. A podman row keeps its configured
// mapping in ports= whatever its state, and a runtime may keep the last
// address of a container that stopped.
func publishFleet() Doc {
	guest := func(name string, ports []protocol.PortInfo, cs ...protocol.ContainerInfo) protocol.VMInfo {
		return protocol.VMInfo{Name: name, State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}, NestedVia: "guest-agent",
			Nested: &protocol.InventoryInfo{Hostname: name, Access: &protocol.AccessInfo{Root: true, Sudo: "ok"}, Ports: ports, Containers: cs,
				Sources: []protocol.SourceInfo{{Area: "ports", Status: "ok"}, {Area: "units", Status: "ok"}, {Area: "containers/podman-system", Status: "ok"}}}}
	}
	redis := func(state, addr string, exit *int) protocol.ContainerInfo {
		return protocol.ContainerInfo{Runtime: "podman", Scope: "system", Name: "cache", Image: "docker.io/library/redis:7", State: state,
			Ports: []string{"0.0.0.0:6379->6379/tcp"}, Restarts: ip(0), RestartPolicy: "no", ExitCode: exit,
			Networks: []protocol.ContainerNet{{Name: "podman", IP: addr}}}
	}
	sshd := protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", Unit: "ssh.service", User: "root", Origin: protocol.OriginUnit}
	conmon := protocol.PortInfo{Proto: "tcp", Addr: "0.0.0.0", Port: 6379, Comm: "conmon", Unit: "cache.service", User: "root", Origin: protocol.OriginUnit}
	hv := &protocol.InventoryInfo{Hostname: "node01", Access: &protocol.AccessInfo{Root: true, Sudo: "ok"}, Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	hv.VMs = []protocol.VMInfo{
		guest("app01", []protocol.PortInfo{sshd, conmon}, redis("running", "192.0.2.10", nil)),
		guest("db01", []protocol.PortInfo{sshd}, redis("exited", "192.0.2.11", ip(137))),
		guest("gw01", []protocol.PortInfo{sshd, conmon}, redis("paused", "192.0.2.15", nil)),
		guest("qa-001", []protocol.PortInfo{sshd}, redis("created", "", nil)),
	}
	protocol.BuildVisibility(hv)
	return Doc{Single: hv, Reach: "nest+agent"}
}

// A published port exists only while the container is up: bind= is the
// exposure of a container that runs, and a stopped one with the same
// configuration is not exposed. The ctr side and the port side of the
// census name the same machines.
func TestBindIsWhatAContainerPublishesNow(t *testing.T) {
	doc := publishFleet()
	exposed := []string{"node01/app01", "node01/gw01"}
	res, text := askOne(t, doc, "guests",
		"ctr image=*redis* bind=any",
		"port tcp/6379 bind=any",
		"port tcp/6379 ctr=cache",
		"ctr bind=*",
		"ctr ip=192.0.2.11",
		"ctr net=podman",
	)
	t.Log("\n" + text)
	for i, q := range res.Asks {
		if q.Error != "" {
			t.Fatalf("%s: %s", q.Query, q.Error)
		}
		if i > 3 {
			break
		}
		if got := matchedOf(q); !reflect.DeepEqual(got, exposed) {
			t.Errorf("%s = %v, want %v", q.Query, got, exposed)
		}
	}
	// ip= is an address held now: the exited container's last one is not.
	if got := matchedOf(res.Asks[4]); len(got) != 0 {
		t.Errorf("ctr ip=192.0.2.11 (an exited container's last address) = %v, want none", got)
	}
	// net= is the configured attachment, which a stopped container keeps.
	if got := matchedOf(res.Asks[5]); len(got) != 4 {
		t.Errorf("ctr net=podman = %v, want all four", got)
	}
	// ports= still shows the configured mapping of the stopped ones.
	var flat strings.Builder
	WriteFlat(&flat, doc.FlatHdr(""), doc.Entries())
	for _, want := range []string{
		"node01/db01 ctr podman/system cache image=docker.io/library/redis:7 state=exited ports=0.0.0.0:6379->6379/tcp",
		"node01/qa-001 ctr podman/system cache image=docker.io/library/redis:7 state=created ports=0.0.0.0:6379->6379/tcp",
	} {
		if !strings.Contains(flat.String(), want) {
			t.Errorf("flat lacks %q:\n%s", want, flat.String())
		}
	}
	for _, line := range strings.Split(flat.String(), "\n") {
		if strings.Contains(line, "node01/db01 ctr ") && strings.Contains(line, " ip=") {
			t.Errorf("an exited container carries ip=: %s", line)
		}
	}
	// Grouped by bind, the stopped ones are the machines with none.
	by := answerOf(t, doc, "ctr image=*redis* by bind")
	for _, l := range by.Answers {
		if strings.Contains(l.Fact, "bind=any") && !reflect.DeepEqual(l.Machines, exposed) {
			t.Errorf("ctr by bind: %s on %v, want %v", l.Fact, l.Machines, exposed)
		}
	}
}
