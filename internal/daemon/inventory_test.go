package daemon

import (
	"runtime"
	"strings"
	"testing"

	"reflect"

	"github.com/sch0tten/hauntty/internal/protocol"
)

func TestParseVirshList(t *testing.T) {
	out := ` Id   Name       State
--------------------------
 1    gw01     running
 7    app01   running
 -    svc01       shut off
 -    win11      paused

`
	vms := parseVirshList(out)
	if len(vms) != 4 {
		t.Fatalf("got %d vms, want 4: %+v", len(vms), vms)
	}
	if vms[0].Name != "gw01" || vms[0].State != "running" {
		t.Errorf("vm[0] = %+v", vms[0])
	}
	if vms[2].Name != "svc01" || vms[2].State != "shut off" {
		t.Errorf("multi-word state mangled: %+v", vms[2])
	}
	if got := parseVirshList(" Id Name State\n----\n"); len(got) != 0 {
		t.Errorf("empty table produced %d vms", len(got))
	}
}

func TestParseDomifaddr(t *testing.T) {
	out := ` vnet1      52:54:00:aa:bb:cc    ipv4         198.51.100.32/24
 vnet1      52:54:00:aa:bb:cc    ipv6         fe80::1/64
 lo         00:00:00:00:00:00    ipv4         127.0.0.1/8
`
	ips := parseDomifaddr(out)
	if len(ips) != 1 || ips[0] != "198.51.100.32" {
		t.Fatalf("got %v, want [198.51.100.32]", ips)
	}
}

func TestParseCLIContainers(t *testing.T) {
	out := "abcdef123456789\tinfra-caddy-gw01\tdocker.io/caddy:2\trunning\tUp 2 days\t0.0.0.0:443->443/tcp, 0.0.0.0:80->80/tcp\n" +
		"111222333444\tapp-pg\tpgvector/pgvector:pg18\trunning\tUp 3 hours\t\n"
	cs := parseCLIContainers(out, "podman", "system")
	if len(cs) != 2 {
		t.Fatalf("got %d containers, want 2", len(cs))
	}
	c := cs[0]
	if c.ID != "abcdef123456" { // short id
		t.Errorf("id not shortened: %q", c.ID)
	}
	if c.Name != "infra-caddy-gw01" || c.Runtime != "podman" || c.Scope != "system" {
		t.Errorf("identity wrong: %+v", c)
	}
	if len(c.Ports) != 2 || c.Ports[1] != "0.0.0.0:80->80/tcp" {
		t.Errorf("ports wrong: %v", c.Ports)
	}
	if len(cs[1].Ports) != 0 {
		t.Errorf("empty ports parsed as %v", cs[1].Ports)
	}
}

func TestParseAPIContainers(t *testing.T) {
	body := []byte(`[
	  {"Id":"deadbeefcafe0123","Names":["/dnsfilter"],"Image":"example/dnsfilter:latest",
	   "State":"running","Status":"Up 5 days",
	   "Ports":[{"IP":"0.0.0.0","PrivatePort":53,"PublicPort":53,"Type":"udp"},
	            {"PrivatePort":3000,"Type":"tcp"}],
	   "Labels":{"io.containers.autoupdate":"registry"}},
	  {"Id":"0011223344556677","Names":["/dead-one"],"Image":"x","State":"exited","Status":"Exited (0) 2 weeks ago","Ports":[],"Labels":{}}
	]`)
	cs, err := parseAPIContainers(body, "docker", "system")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("got %d, want 2", len(cs))
	}
	c := cs[0]
	if c.Name != "dnsfilter" { // leading slash stripped
		t.Errorf("name: %q", c.Name)
	}
	if c.ID != "deadbeefcafe" {
		t.Errorf("id: %q", c.ID)
	}
	if len(c.Ports) != 2 || c.Ports[0] != "0.0.0.0:53->53/udp" || c.Ports[1] != "3000/tcp" {
		t.Errorf("ports: %v", c.Ports)
	}
	if c.Labels["io.containers.autoupdate"] != "registry" {
		t.Errorf("labels: %v", c.Labels)
	}
	if cs[1].State != "exited" {
		t.Errorf("state: %q", cs[1].State)
	}
	if _, err := parseAPIContainers([]byte("not json"), "docker", "system"); err == nil {
		t.Error("garbage body did not error")
	}
}

func TestUnitFromCgroup(t *testing.T) {
	cases := []struct {
		cg   string
		want string
	}{
		{"0::/system.slice/caddy.service\n", "caddy.service"},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/podman-1234.scope\n", "podman-1234.scope"},
		{"0::/init.scope\n", "init.scope"},
		{"0::/\n", ""},
	}
	for _, c := range cases {
		if got := unitFromCgroup(c.cg); got != c.want {
			t.Errorf("unitFromCgroup(%q) = %q, want %q", c.cg, got, c.want)
		}
	}
}

func TestVMFromUnit(t *testing.T) {
	cases := []struct {
		unit string
		want string
	}{
		{`machine-qemu\x2d9\x2dgw01.scope`, "gw01"},
		{`machine-qemu\x2d5\x2dphotos\x2d01.scope`, "photos-01"}, // embedded hyphen in the domain name
		{`machine-qemu\x2d4\x2dsvc\x2dvm.scope`, "svc-vm"},
		{"caddy.service", ""},
		{"init.scope", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := vmFromUnit(c.unit); got != c.want {
			t.Errorf("vmFromUnit(%q) = %q, want %q", c.unit, got, c.want)
		}
	}
}

func TestParseSSListeners(t *testing.T) {
	out := `LISTEN 0      4096         0.0.0.0:22        0.0.0.0:*    users:(("sshd",pid=1234,fd=3))
LISTEN 0      4096            [::]:443             [::]:*    users:(("caddy",pid=987,fd=7))
UNCONN 0      0      127.0.0.53%lo:53        0.0.0.0:*    users:(("systemd-resolve",pid=800,fd=13))
LISTEN 0      128          0.0.0.0:9999      0.0.0.0:*
`
	m := parseSSListeners(out)
	if m[ssKey("tcp", "0.0.0.0", 22)] != 1234 {
		t.Errorf("sshd not found: %v", m)
	}
	if m[ssKey("tcp", "", 443)] != 987 { // [::] collapses to wildcard
		t.Errorf("caddy wildcard not found: %v", m)
	}
	if m[ssKey("udp", "127.0.0.53", 53)] != 800 { // %lo stripped
		t.Errorf("resolved not found: %v", m)
	}
	if _, ok := m[ssKey("tcp", "", 9999)]; ok {
		t.Error("line without users:() should not map")
	}
}

// TestGatherPortsLive runs the real port collector against this machine's
// /proc — every Linux box running this test suite has at least one listening
// socket (if truly none, the test degrades to checking the source entry).
func TestGatherPortsLive(t *testing.T) {
	inv := &protocol.InventoryInfo{}
	gatherPorts(inv, false)
	found := false
	for _, s := range inv.Sources {
		if s.Area == "ports" && s.Status == "ok" {
			found = true
		}
		// macOS may withhold the system socket list from this process tree;
		// the census then says so honestly (denied + "withheld") rather
		// than pretending. That honest answer is the pass condition there.
		if runtime.GOOS == "darwin" && s.Area == "ports" && s.Status == "denied" && strings.Contains(s.Note, "withheld") {
			found = true
		}
	}
	if !found {
		t.Fatalf("ports source not ok: %+v", inv.Sources)
	}
	for _, p := range inv.Ports {
		if p.Port <= 0 || p.Port > 65535 {
			t.Errorf("nonsense port: %+v", p)
		}
	}
}

// A request's lists are validated by the daemon too: it is asked by clients
// it did not build.
func TestCensusOptsFromRequest(t *testing.T) {
	o, err := censusOptsFromRequest(&protocol.Request{NestAgent: true, VMMatch: []string{"qa-*", "a*"}, GuestParallel: 12,
		NestDeploy: true, FacetKernel: true, FacetPkgs: []string{"openssl"}, FacetUnits: []string{"metrics-agent"}})
	if err != nil {
		t.Fatal(err)
	}
	if o.NestDepth != 1 || !o.Deploy || !o.Kernel || o.GuestParallel != 12 ||
		!reflect.DeepEqual(o.VMMatch, []string{"a*", "qa-*"}) || !reflect.DeepEqual(o.Units, []string{"metrics-agent.service"}) {
		t.Errorf("opts = %+v", o)
	}
	for name, req := range map[string]*protocol.Request{
		"bad glob":            {VMMatch: []string{"qa-["}},
		"parallel too high":   {GuestParallel: 129},
		"parallel negative":   {GuestParallel: -1},
		"package pattern":     {FacetPkgs: []string{"open*"}},
		"unit option":         {FacetUnits: []string{"--now"}},
		"deploy without nest": {NestDeploy: true},
	} {
		if _, err := censusOptsFromRequest(req); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
}

// A guest censused by an older binary is censused — and the facets it could
// not answer are a blind spot on that guest, not silence.
func TestPartialGuestCensusIsABlindSpot(t *testing.T) {
	inv := &protocol.InventoryInfo{
		Hostname: "node03",
		Sources:  []protocol.SourceInfo{{Area: "units", Status: "ok"}},
		VMs: []protocol.VMInfo{{Name: "qa-001", State: "running", NestedVia: "guest-agent",
			NestNote: "its hauntty (v0.11.1 at /tmp/hauntty-agent) predates --kernel, --pkg, so that was not asked of it — add --deploy to place this build",
			Nested:   &protocol.InventoryInfo{Hostname: "qa-001", Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}}},
	}
	protocol.BuildVisibility(inv)
	if inv.Visibility.Complete || len(inv.Visibility.BlindSpots) != 1 ||
		!strings.Contains(inv.Visibility.BlindSpots[0], "vm qa-001: census incomplete") || !strings.Contains(inv.Visibility.BlindSpots[0], "--deploy") {
		t.Errorf("visibility = %+v", inv.Visibility)
	}
}

// The census of THIS machine carries the machine facts, port users and the
// filter echo — and with a filter set it lists no domain outside it.
func TestCensusHereCarriesFactsAndEcho(t *testing.T) {
	savedP := localPressure
	t.Cleanup(func() { localPressure = savedP })
	localPressure = func() (Pressure, error) { return Pressure{Present: true}, nil }

	inv := Census(CensusOpts{NoSudo: true, VMMatch: []string{"zz-never-*"}})
	if inv.OS == nil || inv.OS.Init == "" {
		t.Errorf("os = %+v", inv.OS)
	}
	if !reflect.DeepEqual(inv.VMMatch, []string{"zz-never-*"}) {
		t.Errorf("the filter echo is what proves it was applied: %v", inv.VMMatch)
	}
	if len(inv.VMs) != 0 {
		t.Errorf("a domain outside the filter was listed: %+v", inv.VMs)
	}
	for _, p := range inv.Ports {
		if p.PID != 0 && p.User == "" {
			t.Errorf("an attributed listener has no user: %+v", p)
		}
	}
	// No filter: no echo.
	if plain := Inventory(true); len(plain.VMMatch) != 0 || plain.VMsFiltered != 0 {
		t.Errorf("an unfiltered census must not claim a filter: %v", plain.VMMatch)
	}
}
