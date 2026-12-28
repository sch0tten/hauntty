package redfish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func inventoryOf(t *testing.T, f *fakeBMC, mut func(*Request)) *Report {
	t.Helper()
	req := Request{Address: f.addr(), Via: "client",
		Options: Options{Creds: Credentials{User: fakeUser, Password: fakePass}, Pins: []string{f.pin()}}}
	if mut != nil {
		mut(&req)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return Inventory(ctx, req)
}

func partsOf(r *Report, kind string) []Part {
	var out []Part
	for _, p := range r.Parts {
		if p.Kind == kind {
			out = append(out, p)
		}
	}
	return out
}

// The read-only guarantee: whatever the tree links to, every request that
// reaches the BMC is a GET, no action target is requested, and the bulk
// collections' members are not read without --all.
func TestOnlyGETIsEverSent(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	r := inventoryOf(t, f, nil)
	if r.ErrorCode != "" {
		t.Fatalf("inventory failed: %s: %s", r.ErrorCode, r.Error)
	}
	for _, q := range f.reqs() {
		if q.Method != http.MethodGet {
			t.Errorf("%s %s reached the BMC: only GET may", q.Method, q.Path)
		}
		if strings.Contains(q.Path, "/Actions/") {
			t.Errorf("action target requested: %s", q.Path)
		}
		for _, never := range []string{"/JsonSchemas/", "/Entries/", "/Signatures/", "$skip="} {
			if strings.Contains(q.Path, never) {
				t.Errorf("%s requested without --all", q.Path)
			}
		}
	}
	if !f.requested(Root + "/Systems/node01/LogServices/SEL/Entries") {
		t.Error("the log's entry collection (its count) was not read")
	}
}

// With --all, log entries and their next pages are read; actions still never.
func TestAllReadsEntriesButNeverActions(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	r := inventoryOf(t, f, func(q *Request) { q.Limits.AllLogs, q.All = true, true })
	if !f.requested(Root + "/Systems/node01/LogServices/SEL/Entries/1") {
		t.Error("--all did not read a log entry")
	}
	if !f.requested(Root + "/Systems/node01/LogServices/SEL/Entries?$skip=1") {
		t.Error("--all did not follow the entries' next page")
	}
	for _, q := range f.reqs() {
		if strings.Contains(q.Path, "/Actions/") || q.Method != http.MethodGet {
			t.Errorf("%s %s requested", q.Method, q.Path)
		}
	}
	if _, ok := r.Resources[Root+"/Systems/node01"]; !ok {
		t.Error("--all: the system's body is not in resources")
	}
}

// The transport refuses any other method before a byte is sent.
func TestTransportRefusesWriteMethods(t *testing.T) {
	hit := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	tr := getOnlyTransport{srv.Client().Transport}
	for _, m := range []string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodOptions, "CONNECT"} {
		req, _ := http.NewRequest(m, srv.URL+Root, nil)
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, ErrNotGet) {
			t.Errorf("%s: err = %v, want ErrNotGet", m, err)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+Root+"/Systems/x/Actions/ComputerSystem.Reset", nil)
	resp, err := tr.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Error("a GET on an action target was sent")
	}
	if hit {
		t.Error("a refused request reached the server")
	}
}

// The package's source names no write method: the guarantee is visible in
// review, not only enforced at run time.
func TestNoWriteMethodInSource(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	bad := regexp.MustCompile(`http\.Method(Post|Put|Patch|Delete|Head|Options|Connect|Trace)\b|"(POST|PUT|PATCH|DELETE)"|SessionService/Sessions`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := bad.Find(b); m != nil {
			t.Errorf("%s names %q: package redfish sends GET only", f, m)
		}
	}
}

func TestTLSPinVerifiesAndRefuses(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	t.Run("pinned", func(t *testing.T) {
		r := inventoryOf(t, f, nil)
		if r.TLS.Mode != TLSPinned || r.TLS.Fingerprint != f.pin() {
			t.Fatalf("tls = %+v, want pinned %s", r.TLS, f.pin())
		}
	})
	t.Run("no pin: refused, the fingerprint offered", func(t *testing.T) {
		before := len(f.reqs())
		r := inventoryOf(t, f, func(q *Request) { q.Options.Pins = nil })
		if r.ErrorCode != CodeTLS {
			t.Fatalf("error_code = %q, want %s", r.ErrorCode, CodeTLS)
		}
		if r.TLS.Fingerprint != f.pin() || !strings.Contains(r.Hint, "--pin "+f.pin()) {
			t.Errorf("fingerprint %q hint %q: want the presented %s", r.TLS.Fingerprint, r.Hint, f.pin())
		}
		if len(f.reqs()) != before {
			t.Error("a request (with the credentials) was sent to an unverified BMC")
		}
	})
	t.Run("wrong pin", func(t *testing.T) {
		r := inventoryOf(t, f, func(q *Request) { q.Options.Pins = []string{"sha256:" + strings.Repeat("ab", 32)} })
		if r.ErrorCode != CodeTLS {
			t.Fatalf("error_code = %q, want %s", r.ErrorCode, CodeTLS)
		}
	})
	t.Run("insecure says so", func(t *testing.T) {
		r := inventoryOf(t, f, func(q *Request) { q.Options.Pins, q.Options.Insecure = nil, true })
		if r.TLS.Mode != TLSUnverified || len(r.Warnings) == 0 {
			t.Errorf("tls %+v warnings %v: want unverified and a warning", r.TLS, r.Warnings)
		}
	})
}

// A redirect to another host or port is not followed: the credentials go
// only to the address typed.
func TestRedirectElsewhereRefused(t *testing.T) {
	other := newFakeBMC(t, fixtureTree())
	f := newFakeBMC(t, fixtureTree())
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Root+"/Systems" {
			http.Redirect(w, r, other.srv.URL+Root+"/Systems", http.StatusFound)
			return true
		}
		return false
	}
	r := inventoryOf(t, f, nil)
	if len(other.reqs()) != 0 {
		t.Fatalf("the redirect was followed to another BMC: %v", other.reqs())
	}
	found := false
	for _, b := range r.Sources.BlindSpots {
		if b.Path == Root+"/Systems" && b.Status == "error" {
			found = true
		}
	}
	if !found || r.Complete {
		t.Errorf("the refused redirect is not a blind spot: %+v", r.Sources.BlindSpots)
	}
}

// The password reaches no field of the report, whatever happened.
func TestCredentialsNeverInReport(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	f.status[Root+"/Chassis"] = 403
	for name, mut := range map[string]func(*Request){
		"ok":        nil,
		"wrong pin": func(q *Request) { q.Options.Pins = []string{"sha256:" + strings.Repeat("cd", 32)} },
		"bad pass":  func(q *Request) { q.Options.Creds.Password = fakePass + "x" },
		"all":       func(q *Request) { q.All, q.Limits.AllLogs = true, true },
	} {
		r := inventoryOf(t, f, mut)
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), fakePass) || strings.Contains(string(b), "s3cret") {
			t.Errorf("%s: the password is in the report", name)
		}
	}
}

func TestAuthFailures(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	r := inventoryOf(t, f, func(q *Request) { q.Options.Creds = Credentials{} })
	if r.ErrorCode != CodeAuth || !strings.Contains(r.Hint, "--stdin-file") {
		t.Errorf("no account: %s %q, want %s with a hint", r.ErrorCode, r.Hint, CodeAuth)
	}
	r = inventoryOf(t, f, func(q *Request) { q.Options.Creds.Password = "wrong" })
	if r.ErrorCode != CodeAuth {
		t.Errorf("wrong password: %s, want %s", r.ErrorCode, CodeAuth)
	}
}

func TestNormalisedInventory(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	r := inventoryOf(t, f, nil)
	if r.ErrorCode != "" {
		t.Fatal(r.Error)
	}
	if r.Service.Vendor != "Example" || r.Service.RedfishVersion != "1.11.0" {
		t.Errorf("service = %+v", r.Service)
	}
	sys := partsOf(r, "system")
	if len(sys) != 1 {
		t.Fatalf("systems = %d, want 1 (the settings object SD is not a system)", len(sys))
	}
	if sys[0].Facts["uuid"] != "22bb33cc-0000-4000-8000-000000000002" {
		t.Errorf("uuid = %q: want it lowercased (the host's product_uuid form)", sys[0].Facts["uuid"])
	}
	if sys[0].Manufacturer != "" || !strings.Contains(strings.Join(sys[0].Blank, ","), "manufacturer") {
		t.Errorf("a blank FRU: manufacturer %q blank %v", sys[0].Manufacturer, sys[0].Blank)
	}
	mem := partsOf(r, "memory")
	if len(mem) != 2 {
		t.Fatalf("memory slots = %d, want 2", len(mem))
	}
	if mem[0].Name != "P0_CHA_DIM0" || mem[0].PartNumber != "EX-16G" || mem[0].Facts["capacity_mib"] != "16384" {
		t.Errorf("DIMM0 = %+v", mem[0])
	}
	if mem[1].State != "Absent" || mem[1].Manufacturer != "" || mem[1].Facts != nil {
		t.Errorf("an empty slot carries a placeholder identity: %+v", mem[1])
	}
	d := partsOf(r, "drive")
	if len(d) != 1 || d[0].Firmware != "" || d[0].Facts["revision"] != "NVMe Spec v2.0" || d[0].Serial != "SN-0002" {
		t.Errorf("drive = %+v: a spec version is not firmware", d)
	}
	dev := partsOf(r, "pcie_device")
	if len(dev) != 1 || dev[0].Facts["ids"] != "10de:2bb4,10de:22e8" || dev[0].Facts["link"] != "Gen5 x16" || dev[0].Facts["functions"] != "2" {
		t.Errorf("pcie device = %+v", dev)
	}
	fans := partsOf(r, "fan")
	if len(fans) != 2 || fans[0].Facts["reading"] != "1680" || fans[1].State != "Absent" {
		t.Errorf("fans = %+v", fans)
	}
	sb := partsOf(r, "secure_boot")
	if len(sb) != 1 || sb[0].Facts["dbx_signatures"] != "430" || sb[0].Facts["enabled"] != "false" {
		t.Errorf("secure boot = %+v", sb)
	}
	cpu := partsOf(r, "cpu")
	if len(cpu) != 1 || cpu[0].Facts["microcode"] != "0x0a0b0c0d" {
		t.Errorf("cpu = %+v", cpu)
	}
	fw := map[string]string{}
	for _, x := range r.Firmware {
		fw[x.Component] = x.Version
	}
	for c, v := range map[string]string{"BMC": "2.0.1", "CPLD": "0.06", "BIOS (System)": "1.2.3", "microcode (CPU0)": "0x0a0b0c0d"} {
		if fw[c] != v {
			t.Errorf("firmware %s = %q, want %q (all: %v)", c, fw[c], v, fw)
		}
	}
	if len(r.BIOS) != 1 || len(r.BIOS[0].Attributes) != 2 || r.BIOS[0].Pending["FanFloor"] != float64(30) || len(r.BIOS[0].Pending) != 1 {
		t.Errorf("bios = %+v: one pending setting expected", r.BIOS)
	}
	if len(r.Logs) != 1 || r.Logs[0].Entries == nil || *r.Logs[0].Entries != 202 {
		t.Errorf("logs = %+v", r.Logs)
	}
	if !r.Complete || len(r.Sources.BlindSpots) != 0 {
		t.Errorf("complete=%v blind spots %+v", r.Complete, r.Sources.BlindSpots)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "served blank") {
		t.Errorf("no note about the blank FRU: %v", r.Notes)
	}
}

func TestBlindSpotsAndBudget(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	f.status[Root+"/Chassis/node01/Thermal"] = 403
	delete(f.tree, Root+"/Managers/bmc")
	r := inventoryOf(t, f, nil)
	st := map[string]string{}
	for _, b := range r.Sources.BlindSpots {
		st[b.Path] = b.Status
	}
	if st[Root+"/Chassis/node01/Thermal"] != "denied" || st[Root+"/Managers/bmc"] != "absent" {
		t.Errorf("blind spots = %v", st)
	}
	if r.Complete {
		t.Error("complete with a denied resource")
	}
	if len(partsOf(r, "fan")) != 0 {
		t.Error("fans reported from an unread resource")
	}

	r = inventoryOf(t, newFakeBMC(t, fixtureTree()), func(q *Request) { q.Limits.MaxResources = 3 })
	if r.Complete || r.Sources.Budget != "resources" || r.Sources.Unvisited == 0 {
		t.Errorf("budget: complete=%v budget=%q unvisited=%d", r.Complete, r.Sources.Budget, r.Sources.Unvisited)
	}
}

// 404 alone (a link to something the BMC does not serve) leaves the read complete.
func TestAbsentLinkIsNotIncomplete(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	delete(f.tree, Root+"/Managers/bmc")
	if r := inventoryOf(t, f, nil); !r.Complete {
		t.Errorf("a 404 made the read incomplete: %+v", r.Sources.BlindSpots)
	}
}

func TestRetryAfterIsHonouredOnce(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	n := 0
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Root+"/Chassis" && n == 0 {
			n++
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	r := inventoryOf(t, f, nil)
	if !r.Complete || len(partsOf(r, "chassis")) != 1 {
		t.Errorf("after one 503 with Retry-After the chassis was not read: %+v", r.Sources.BlindSpots)
	}
}

func TestParseCredentials(t *testing.T) {
	c, err := ParseCredentials(strings.NewReader("\n  \nops:pa:ss:word\nignored:line\n"))
	if err != nil || c.User != "ops" || c.Password != "pa:ss:word" {
		t.Errorf("got %+v %v", c, err)
	}
	for _, bad := range []string{"", "\n\n", "nocolonSECRET\n", ":SECRET\n"} {
		if _, err := ParseCredentials(strings.NewReader(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("the error quotes the input: %v", err)
		}
	}
}

func TestParseEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.16": "192.0.2.16", "192.0.2.16:8443": "192.0.2.16:8443", "https://bmc.infra.example/": "bmc.infra.example",
		"[2001:db8::1]:443": "[2001:db8::1]:443",
	} {
		ep, err := ParseEndpoint(in)
		if err != nil || ep.Host != want {
			t.Errorf("%s: %+v %v, want %s", in, ep, err, want)
		}
	}
	for _, bad := range []string{"", "http://192.0.2.16", "ftp://x", "https://ops:pw@192.0.2.16", "https://192.0.2.16/redfish/v1", "https://192.0.2.16?a=b",
		"https://ops:pw%zz@192.0.2.16", "ops:pw@192.0.2.16:bad", "http://ops:pw@192.0.2.16"} {
		_, err := ParseEndpoint(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "pw") {
			t.Errorf("%q: the error quotes the password: %v", bad, err)
		}
	}
}

func TestNormalizePin(t *testing.T) {
	h := strings.Repeat("AB", 32)
	for _, in := range []string{"sha256:" + h, h, strings.ToLower(h), "SHA256:" + regexp.MustCompile("(..)").ReplaceAllString(h, "$1:")[:95]} {
		got, err := NormalizePin(in)
		if err != nil || got != "sha256:"+strings.ToLower(h) {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	if _, err := NormalizePin("sha256:abcd"); err == nil {
		t.Error("a short digest was accepted")
	}
}

func TestParseTimeUnpadded(t *testing.T) {
	for _, s := range []string{"2026-06-24T20:51:29+00:00", "2026-6-24T20:51:29+00:00", "2031-4-14T5:4:3-04:00"} {
		if _, ok := parseTime(s); !ok {
			t.Errorf("%s not parsed", s)
		}
	}
}

func TestNaturalLess(t *testing.T) {
	if !naturalLess("DIMM2", "DIMM10") || naturalLess("DIMM10", "DIMM2") || !naturalLess("a", "b") {
		t.Error("natural order is wrong")
	}
}

// A nextLink is the BMC's own string: it is held to the rules of a link,
// and its query may only page.
func TestNextLinkHeldToTheRules(t *testing.T) {
	tree := fixtureTree()
	tree[Root+"/Chassis"] = map[string]any{"@odata.id": Root + "/Chassis", "@odata.type": "#ChassisCollection.ChassisCollection",
		"Members": members(Root + "/Chassis/node01"), "Members@odata.count": 3,
		"Members@odata.nextLink": Root + "/JsonSchemas?$expand=*"}
	tree[Root+"/Managers"] = map[string]any{"@odata.id": Root + "/Managers", "@odata.type": "#ManagerCollection.ManagerCollection",
		"Members": members(Root + "/Managers/bmc"), "Members@odata.count": 2,
		"Members@odata.nextLink": Root + "/Managers?$expand=.($levels=9)"}
	tree[Root+"/Systems"] = map[string]any{"@odata.id": Root + "/Systems", "@odata.type": "#ComputerSystemCollection.ComputerSystemCollection",
		"Members": members(Root + "/Systems/node01"), "Members@odata.count": 2,
		"Members@odata.nextLink": Root + "/Systems/node01/ACTIONS/ComputerSystem.Reset"}
	f := newFakeBMC(t, tree)
	inventoryOf(t, f, nil)
	for _, q := range f.reqs() {
		if strings.Contains(q.Path, "expand") || strings.Contains(q.Path, "JsonSchemas") || strings.Contains(strings.ToLower(q.Path), "/actions") {
			t.Errorf("%s was requested from a nextLink", q.Path)
		}
	}
	if !pagingOnly(Root+"/X?$skip=50") || !pagingOnly(Root+"/X?$skip=50&$top=50") || pagingOnly(Root+"/X?$filter=a") {
		t.Error("pagingOnly is wrong")
	}
}

// Parts and firmware are [] in --json, never null, whatever was read.
func TestEmptyListsAreNotNull(t *testing.T) {
	f := newFakeBMC(t, fixtureTree())
	r := inventoryOf(t, f, func(q *Request) { q.Options.Creds = Credentials{} })
	b, _ := json.Marshal(r)
	for _, k := range []string{`"parts":null`, `"firmware":null`, `"counts":null`, `"blind_spots":null`} {
		if strings.Contains(string(b), k) {
			t.Errorf("%s in %s", k, b)
		}
	}
}

// An array entry that is not an object is not a part.
func TestNoPhantomParts(t *testing.T) {
	tree := fixtureTree()
	tree[Root+"/Chassis/node01"].(map[string]any)["Power"] = link(Root + "/Chassis/node01/Power")
	tree[Root+"/Chassis/node01/Power"] = map[string]any{"@odata.id": Root + "/Chassis/node01/Power", "@odata.type": "#Power.v1_6_0.Power",
		"PowerSupplies": []any{1, "a", nil, []any{}}, "Voltages": []any{"x"}, "PowerControl": []any{nil}}
	tree[Root+"/Chassis/node01/Thermal"].(map[string]any)["Fans"] = []any{"x", nil, map[string]any{"Name": "FAN9", "Reading": "900", "ReadingUnits": "RPM"}}
	r := inventoryOf(t, newFakeBMC(t, tree), nil)
	for _, k := range []string{"power_supply", "voltage", "power"} {
		if n := len(partsOf(r, k)); n != 0 {
			t.Errorf("%d phantom %s parts", n, k)
		}
	}
	fans := partsOf(r, "fan")
	if len(fans) != 1 || fans[0].Facts["reading"] != "900" {
		t.Errorf("fans = %+v: one, its reading served as a string", fans)
	}
}
