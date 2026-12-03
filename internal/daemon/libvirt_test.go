package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/digitalocean/go-libvirt"
)

// A host with no libvirt socket at all answers guest-list with a
// recognisable error (error_code libvirt_absent), so a --guests sweep can
// report it as "0 guests" instead of a failed hypervisor.
func TestOpenLibvirtAbsentIsRecognisable(t *testing.T) {
	for _, s := range libvirtSocketPaths {
		if _, err := os.Stat(s.path); err == nil {
			t.Skip("this machine runs libvirt")
		}
	}
	saved := qemuGuestsRunning
	qemuGuestsRunning = func() bool { return false }
	t.Cleanup(func() { qemuGuestsRunning = saved })
	_, err := openLibvirt()
	if !errors.Is(err, errLibvirtAbsent) || !strings.Contains(err.Error(), "no libvirt socket found") {
		t.Errorf("err = %v", err)
	}
}

// A host has "no libvirt" only when no socket exists and nothing qemu runs.
// A socket that cannot be examined (EACCES) and a hypervisor whose libvirtd
// is stopped are failures: read as absence, they would report a plain host
// with 0 of 0 guests covered.
func TestOpenLibvirtAbsentOnlyWhenTrulyAbsent(t *testing.T) {
	savedPaths, savedQemu := libvirtSocketPaths, qemuGuestsRunning
	t.Cleanup(func() { libvirtSocketPaths, qemuGuestsRunning = savedPaths, savedQemu })
	dir := t.TempDir()

	// Nothing there, nothing running: absent.
	libvirtSocketPaths = []libvirtSocket{{filepath.Join(dir, "gone", "libvirt-sock"), false}}
	qemuGuestsRunning = func() bool { return false }
	if _, err := openLibvirt(); !errors.Is(err, errLibvirtAbsent) {
		t.Errorf("truly absent: %v", err)
	}

	// No socket but qemu guests run: a failure, never "absent".
	qemuGuestsRunning = func() bool { return true }
	_, err := openLibvirt()
	if err == nil || errors.Is(err, errLibvirtAbsent) || strings.Contains(err.Error(), "no libvirt socket found") ||
		!strings.Contains(err.Error(), "qemu guests are running") {
		t.Errorf("qemu running without a socket: %v", err)
	}

	// A socket the daemon cannot even stat (EACCES): not absent.
	if os.Geteuid() != 0 {
		locked := filepath.Join(dir, "locked")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(locked, "libvirt-sock"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chmod(locked, 0)
		t.Cleanup(func() { os.Chmod(locked, 0o755) })
		libvirtSocketPaths = []libvirtSocket{{filepath.Join(locked, "libvirt-sock"), false}}
		qemuGuestsRunning = func() bool { return false }
		_, err := openLibvirt()
		if err == nil || errors.Is(err, errLibvirtAbsent) || !errors.Is(err, os.ErrPermission) {
			t.Errorf("EACCES read as %v", err)
		}
	}
	if !isQemuComm("qemu-system-x86") || !isQemuComm("qemu-kvm") || isQemuComm("kvm-pit/1234") || isQemuComm("bash") {
		t.Error("isQemuComm")
	}
}

// A reply of qemu-guest-agent 8.2 to guest-network-get-interfaces.
const agentInterfacesReply = `{"return":[
 {"name":"lo","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"127.0.0.1","prefix":8},{"ip-address-type":"ipv6","ip-address":"::1","prefix":128}],"hardware-address":"00:00:00:00:00:00"},
 {"name":"enp1s0","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"192.0.2.17","prefix":24},{"ip-address-type":"ipv6","ip-address":"fe80::5054:ff:fe12:3456","prefix":64}],"hardware-address":"52:54:00:12:34:56"},
 {"name":"docker0","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"198.51.100.7","prefix":16}],"hardware-address":"02:42:ac:11:00:01"},
 {"name":"down0","hardware-address":"52:54:00:00:00:01"}]}`

func TestAgentInterfaceIPs(t *testing.T) {
	if got, want := agentInterfaceIPs([]byte(agentInterfacesReply)), []string{"192.0.2.17", "198.51.100.7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("addresses %q, want %q", got, want)
	}
}

// The reply is written inside the guest, and the addresses are printed in
// `guest ls` and the census. Only what parses as an IPv4 address is kept, in
// canonical form, and no reply makes the list long.
func TestAgentInterfaceIPsKeepsOnlyAddresses(t *testing.T) {
	addr := func(typ, a string) string {
		b, err := json.Marshal(map[string]string{"ip-address-type": typ, "ip-address": a})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	hostile := `{"return":[{"name":"x","ip-addresses":[` + strings.Join([]string{
		addr("ipv4", "192.0.2.5\nnode99 running"), // a second line
		addr("ipv4", "192.0.2.6 state=shutoff"),   // a second field
		addr("ipv4", "\x1b[2J192.0.2.7"),          // terminal control
		addr("ipv4", "example.invalid"),           // a name
		addr("ipv4", "192.0.2.300"),               // not an address
		addr("ipv4", "2001:db8::1"),               // not IPv4, whatever the type says
		addr("ipv4", ""),                          //
		addr("ipv4", "127.9.9.9"),                 // loopback
		addr("ipv6", "192.0.2.8"),                 // the type says it is not IPv4
		addr("ipv4", "192.0.2.9"),                 // the one real address
	}, ",") + `]}]}`
	if got, want := agentInterfaceIPs([]byte(hostile)), []string{"192.0.2.9"}; !reflect.DeepEqual(got, want) {
		t.Errorf("addresses %q, want only %q", got, want)
	}

	var many []string
	for i := 0; i < 5000; i++ {
		many = append(many, addr("ipv4", fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255|1)))
	}
	if got := agentInterfaceIPs([]byte(`{"return":[{"ip-addresses":[` + strings.Join(many, ",") + `]}]}`)); len(got) != maxGuestIPs {
		t.Errorf("%d addresses from one reply, want the bound of %d", len(got), maxGuestIPs)
	}

	for _, junk := range []string{``, `null`, `[]`, `{"return":"x"}`, `{"return":[{"ip-addresses":"x"}]}`, `{"error":{"class":"CommandNotFound"}}`, `{`} {
		if got := agentInterfaceIPs([]byte(junk)); len(got) != 0 {
			t.Errorf("reply %q produced addresses %q", junk, got)
		}
	}
}

// virDomainInterfaceAddresses with the agent as its source takes no timeout:
// it waits on a wedged agent for as long as libvirt is configured to, by
// default for ever. This holds every call site in the package to the lease
// source (0), which never reaches into a guest; that agentIPs asks the agent
// itself, under the census deadline, is held by the tests that run it
// against an agent (TestAgentIPsAsksTheAgentUnderTheCensusDeadline).
func TestGuestAddressesNeverGoThroughLibvirtsAgentCall(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no sources: %v", err)
	}
	call := regexp.MustCompile(`\.DomainInterfaceAddresses\(([^)]*)\)`)
	calls := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			calls++
			args := strings.Split(m[1], ",")
			if len(args) != 3 || strings.TrimSpace(args[1]) != "0" {
				t.Errorf("%s calls DomainInterfaceAddresses(%s): only the lease source (0) may be asked of libvirt; the agent is asked through agentCallT, which carries a deadline", f, m[1])
			}
		}
	}
	if calls == 0 {
		t.Error("no DomainInterfaceAddresses call found: the lease read moved, and this test checks nothing")
	}
}

// A guest's addresses are asked of its agent as any other agent command is:
// one guest-network-get-interfaces under the census deadline. An agent that
// does not answer costs that one deadline and yields no address.
func TestAgentIPsAsksTheAgentUnderTheCensusDeadline(t *testing.T) {
	h := newFakeHypervisor(t)
	g := h.addGuest("web01")
	c := h.conn()
	if ips := c.agentIPs(g.dom); !reflect.DeepEqual(ips, []string{"192.0.2.77"}) {
		t.Errorf("addresses %v, want the guest's one address that is not a loopback", ips)
	}
	if calls := g.agent.calls; len(calls) != 1 || calls[0].name != "guest-network-get-interfaces" || calls[0].timeout != censusAgentTimeoutS {
		t.Errorf("calls %+v, want one guest-network-get-interfaces with timeout %d", calls, censusAgentTimeoutS)
	}
	g.agent.stopAnswering()
	if ips := c.agentIPs(g.dom); ips != nil {
		t.Errorf("addresses %v from an agent that does not answer", ips)
	}
	if g.agent.waitedS != censusAgentTimeoutS {
		t.Errorf("waited %ds on a silent agent, want one census deadline (%ds)", g.agent.waitedS, censusAgentTimeoutS)
	}
	// The lease is read from libvirt alone, loopback left out.
	g.leases = []string{"127.0.0.1", "192.0.2.10"}
	before := len(g.agent.calls)
	if ips := c.leaseIPs(g.dom); !reflect.DeepEqual(ips, []string{"192.0.2.10"}) || len(g.agent.calls) != before {
		t.Errorf("lease addresses %v, agent calls since: %d", ips, len(g.agent.calls)-before)
	}
}

func TestParseUUID(t *testing.T) {
	const canonical = "4f4a3b2c-1d0e-4f5a-9b8c-7d6e5f4a3b2c"

	u, ok := parseUUID(canonical)
	if !ok {
		t.Fatalf("parseUUID(%q) rejected the canonical form", canonical)
	}
	// The round trip is what lets a UUID be the fleet-unique key a census is
	// diffed on: names collide and get reused, UUIDs do not.
	if got := uuidString(u); got != canonical {
		t.Errorf("uuidString(parseUUID(%q)) = %q", canonical, got)
	}

	// Both forms address the same domain — a caller should not have to know
	// which one the tool they copied from happened to print.
	bare, ok := parseUUID(strings.ReplaceAll(canonical, "-", ""))
	if !ok || bare != u {
		t.Errorf("bare 32-hex form parsed to %v (ok=%v), want the same UUID as the dashed form", bare, ok)
	}
	upper, ok := parseUUID(strings.ToUpper(canonical))
	if !ok || upper != u {
		t.Errorf("uppercase form parsed to %v (ok=%v), want the same UUID", upper, ok)
	}

	bad := []string{
		"",
		"4f4a3b2c",
		canonical[:len(canonical)-1],           // 31 hex digits
		canonical + "0",                        // 33 hex digits
		strings.Repeat("z", 32),                // right length, not hex
		"4f4a3b2c-1d0e-4f5a-9b8c-7d6e5f4a3b2g", // one non-hex digit
		"----",
	}
	for _, s := range bad {
		if got, ok := parseUUID(s); ok {
			t.Errorf("parseUUID(%q) accepted a non-UUID as %v", s, got)
		}
	}
}

func TestDomainStateString(t *testing.T) {
	cases := []struct {
		state libvirt.DomainState
		want  string
	}{
		{libvirt.DomainNostate, "unknown"},
		{libvirt.DomainRunning, "running"},
		{libvirt.DomainBlocked, "blocked"},
		{libvirt.DomainPaused, "paused"},
		{libvirt.DomainShutdown, "shutdown"},
		{libvirt.DomainShutoff, "shut off"},
		{libvirt.DomainCrashed, "crashed"},
		{libvirt.DomainPmsuspended, "pmsuspended"},
		{libvirt.DomainState(99), "unknown"},
	}
	for _, c := range cases {
		if got := domainStateString(uint8(c.state)); got != c.want {
			t.Errorf("domainStateString(%d) = %q, want %q", c.state, got, c.want)
		}
	}

	// The native and virsh tiers fill the same field, so their spelling of a
	// stopped domain has to agree or a census reads differently depending on
	// which socket happened to answer.
	virsh := parseVirshList(" Id   Name    State\n-----------------------\n -    db01    shut off\n")
	if len(virsh) != 1 || virsh[0].State != domainStateString(uint8(libvirt.DomainShutoff)) {
		t.Errorf("virsh tier says %+v, native tier says %q", virsh, domainStateString(uint8(libvirt.DomainShutoff)))
	}
}

// What libvirt says of its domains reaches a census in name order: the facts
// that key a guest across a fleet, and the host devices each domain's
// configuration holds. A domain with none is left out of the device list.
func TestDomainsAndTheirDevices(t *testing.T) {
	h := newFakeHypervisor(t)
	web := h.addGuest("web01")
	gpu := h.addGuest("gpu01")
	gpu.xml = `<domain type='kvm'><name>gpu01</name><devices>
  <hostdev mode='subsystem' type='pci' managed='yes'>
    <source><address domain='0x0000' bus='0x07' slot='0x00' function='0x0'/></source>
  </hostdev>
</devices></domain>`
	off := h.addGuest("old01")
	off.state = libvirt.DomainShutoff
	off.xml = gpu.xml
	c := h.conn()

	vms, err := c.domains()
	if err != nil || len(vms) != 3 || vms[0].Name != "gpu01" || vms[1].Name != "old01" || vms[2].Name != "web01" {
		t.Fatalf("domains %+v (%v)", vms, err)
	}
	if vms[2].UUID != uuidString(web.dom.UUID) || vms[2].State != "running" || vms[2].VCPU != 2 || vms[2].MemMiB != 2048 || vms[2].CurMiB != 2048 || vms[1].State != "shut off" {
		t.Errorf("facts: %+v", vms)
	}

	devs, err := c.domainDevices()
	if err != nil || len(devs) != 2 {
		t.Fatalf("devices %+v (%v)", devs, err)
	}
	if devs[0].name != "gpu01" || !devs[0].running || len(devs[0].pci) != 1 || devs[0].pci[0] != "0000:07:00.0" {
		t.Errorf("gpu01: %+v", devs[0])
	}
	if devs[1].name != "old01" || devs[1].running {
		t.Errorf("old01: %+v", devs[1])
	}

	if d, err := c.lookup("web01"); err != nil || d.UUID != web.dom.UUID {
		t.Errorf("by name: %+v %v", d, err)
	}
	if d, err := c.lookup(uuidString(web.dom.UUID)); err != nil || d.Name != "web01" {
		t.Errorf("by UUID: %+v %v", d, err)
	}
	if _, err := c.lookup("nosuch"); err == nil || !strings.Contains(err.Error(), "hauntty guest ls") {
		t.Errorf("unknown: %v", err)
	}

	h.listErr = errTest("list refused")
	if _, err := c.domains(); err == nil {
		t.Error("a refused listing was an empty hypervisor")
	}
	if _, err := c.domainDevices(); err == nil {
		t.Error("a refused listing was a hypervisor with no devices")
	}
}
