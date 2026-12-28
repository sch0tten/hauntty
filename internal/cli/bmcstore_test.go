package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/redfish"
)

func storeFixture(addr string) *redfish.Report {
	t := true
	return &redfish.Report{
		Schema: redfish.Schema, BMC: addr, ReadAt: "2026-12-01T17:55:00Z", Complete: true,
		Service: redfish.Service{RedfishVersion: "1.11.0"},
		Parts: []redfish.Part{
			{Kind: "system", Name: "System", Facts: map[string]string{"uuid": "11aa22bb-0000-4000-8000-000000000001"}},
			{Kind: "manager", Name: "BMC", Facts: map[string]string{"clock_skew_s": "-3"}},
			{Kind: "secure_boot", Name: "SecureBoot", Facts: map[string]string{"enabled": "false"}},
			{Kind: "host_interface", Name: "HI", Facts: map[string]string{"enabled": "true", "credential_bootstrapping": "true"}},
			{Kind: "host_nic", Name: "eth0", Facts: map[string]string{"mac": "02:00:00:00:00:0A", "permanent_mac": "02:00:00:00:00:0B"}},
			{Kind: "network_port", Name: "Port1", Facts: map[string]string{"mac": "02:00:00:00:00:0C,02:00:00:00:00:0D"}},
			{Kind: "bmc_nic", Name: "bmc0", Facts: map[string]string{"mac": "02:00:00:00:00:ee"}},
			{Kind: "temperature", Name: "CPU", Facts: map[string]string{"reading_c": "41"}},
			{Kind: "voltage", Name: "P12V"},
			{Kind: "fan", Name: "FAN2", State: "Absent", Facts: map[string]string{"units": "RPM"}},
			{Kind: "memory", Name: "DIMM1", State: "Absent"},
		},
		Firmware: []redfish.Firmware{{Component: "BMC", Version: "2.01.00", Source: "firmware_inventory", Updateable: &t}},
		Sources: redfish.Sources{BlindSpots: []redfish.BlindSpot{
			{Path: "/redfish/v1/Oem/X", Status: "denied", OEM: true},
			{Path: "/redfish/v1/Systems/1/Bios", Status: "denied"},
			{Path: "/redfish/v1/Chassis/1/Thermal", Status: "absent"},
		}},
		Resources: map[string]json.RawMessage{"/redfish/v1": json.RawMessage(`{}`)},
	}
}

// What hauntty bmc keeps for hauntty ask: private files, the newest 20 per
// BMC, no resource bodies; the newest of each is what ask reads.
func TestBMCReportStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no other test's saved reports
	now := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	var last string
	for i := range bmcKeep + 2 {
		r := storeFixture("192.0.2.16")
		r.ReadAt = now.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		p, err := saveBMCReport(r, now.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		last = p
	}
	if _, err := saveBMCReport(&redfish.Report{BMC: "192.0.2.17", ErrorCode: "bmc_unreachable"}, now); err != nil {
		t.Fatal(err)
	}
	root, _ := bmcStoreRoot()
	dir := filepath.Dir(last)
	if got := savedBMCReports(dir); len(got) != bmcKeep {
		t.Errorf("kept %d reports, want %d", len(got), bmcKeep)
	}
	if _, err := os.Stat(filepath.Join(root, "192.0.2.17")); !os.IsNotExist(err) {
		t.Errorf("a read that failed was saved: %v", err)
	}
	for _, p := range []string{root, dir, last} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o600)
		if st.IsDir() {
			want = 0o700
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v", p, st.Mode().Perm(), want)
		}
	}
	data, _ := os.ReadFile(last)
	if strings.Contains(string(data), `"resources"`) {
		t.Error("the saved report kept the resource bodies")
	}

	// A file that is not a report is skipped and named, never joined.
	if err := os.MkdirAll(filepath.Join(root, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "junk", now.Format(censusTSLayout)+".json"), []byte(`{"schema":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reps, notes := loadBMCReports()
	if len(reps) != 1 || len(notes) != 1 || !strings.Contains(notes[0], "skipped") {
		t.Fatalf("loaded %d reports, notes %q", len(reps), notes)
	}
	c := reps[0]
	if c.Saved != last || c.ReadAt != now.Add((bmcKeep+1)*time.Minute).Format(time.RFC3339) {
		t.Errorf("loaded %s read at %s, want the newest", c.Saved, c.ReadAt)
	}
	if c.SystemUUID != "11aa22bb-0000-4000-8000-000000000001" || c.ClockSkewS != "-3" || c.SecureBoot != "off" || c.CredBootstrap != "on" {
		t.Errorf("identity and settings: %+v", c)
	}
	if c.OEMUnreadable != 1 || c.Blind != 1 {
		t.Errorf("oem_unreadable=%d blind=%d, want 1 and 1 (absent is not counted)", c.OEMUnreadable, c.Blind)
	}
	// The host's MACs, never the BMC's own NIC.
	if got := strings.Join(c.HostMACs, " "); got != "02:00:00:00:00:0a 02:00:00:00:00:0b 02:00:00:00:00:0c 02:00:00:00:00:0d" {
		t.Errorf("host MACs = %s", got)
	}
	var temp, volt, fan bool
	for _, p := range c.Parts {
		switch p.Kind {
		case "temperature":
			temp = p.Reading == "41" && p.Units == "C"
		case "voltage":
			volt = p.Reading == "" && p.Units == ""
		case "fan":
			fan = p.Reading == "" && p.Units == ""
		}
	}
	if !temp || !volt || !fan {
		t.Errorf("readings: %+v", c.Parts)
	}
	if len(c.Firmware) != 1 || c.Firmware[0].Updateable != "yes" {
		t.Errorf("firmware = %+v", c.Firmware)
	}
}
