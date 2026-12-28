package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/redfish"
)

// The staged run's command line is recorded on the host (cmdline,
// session.log, corpus): it must never carry the account.
func TestBMCSelfArgsCarryNoCredentials(t *testing.T) {
	o := &bmcOptions{maxResources: 4000, pins: []string{"sha256:" + strings.Repeat("ab", 32)}, all: true}
	a := bmcSelfArgs(o, "192.0.2.16", 5*time.Minute, true)
	for _, want := range []string{"bmc --self --json", "'192.0.2.16'", "--stdin-file -", "--pin", "--all", "--max-resources 4000", "-t 300"} {
		if !strings.Contains(a, want) {
			t.Errorf("args %q lack %q", a, want)
		}
	}
	if strings.Contains(a, "ops") || strings.Contains(a, "password") {
		t.Errorf("args %q carry an account", a)
	}
	if b := bmcSelfArgs(o, "192.0.2.16", time.Minute, false); strings.Contains(b, "--stdin-file") {
		t.Errorf("no account, yet %q reads stdin", b)
	}
	// An address is one shell word, whatever it holds.
	if a := bmcSelfArgs(o, "192.0.2.16; rm -rf ~", time.Minute, false); !strings.Contains(a, `'192.0.2.16; rm -rf ~'`) {
		t.Errorf("address not quoted: %q", a)
	}
}

func TestParseBMCReport(t *testing.T) {
	ok := `{"schema":"bmc/v1","bmc":"192.0.2.16","via":"client","tls":{},"auth":"basic","service":{},"counts":[],"firmware":[],"sources":{"read":1,"blind_spots":[]},"complete":true}`
	if r, good := parseBMCReport("noise before\n" + ok); !good || r.BMC != "192.0.2.16" || r.Parts == nil {
		t.Errorf("a report after noise: %+v %v", r, good)
	}
	for _, bad := range []string{"", "{}", `{"schema":"bmc/v2"}`, "not json"} {
		if _, good := parseBMCReport(bad); good {
			t.Errorf("%q parsed as a report", bad)
		}
	}
}

// Text a BMC served reaches the terminal escaped, like text from a daemon.
func TestBMCTextEscapesWhatTheBMCServed(t *testing.T) {
	r := &redfish.Report{Schema: redfish.Schema, BMC: "192.0.2.16", Complete: true, TLS: redfish.TLS{Mode: redfish.TLSPinned},
		Service: redfish.Service{Product: "evil\x1b]0;title\x07"},
		Parts: []redfish.Part{{Kind: "memory", Name: "DIMM\x1b[31m0", Manufacturer: "x\x1b[2J", Facts: map[string]string{"k": "v\x1b[0m"}},
			{Kind: "fan", Name: "FAN\x1b[1m", Facts: map[string]string{"reading": "1\x1b[1m", "units": "RPM"}}},
		Firmware: []redfish.Firmware{{Component: "BMC\x1b[5m", Version: "1\x07", Source: "firmware_inventory"}},
		Notes:    []string{"note\x1b[1m"},
		Sources:  redfish.Sources{BlindSpots: []redfish.BlindSpot{{Path: "/redfish/v1/x\x1b[1m", Status: "denied", Error: "e\x1b[1m"}}}}
	// With -s every field comes from a report another host produced.
	r.TLS.Mode, r.TLS.Fingerprint, r.Auth = "pinned\x1b[1m", "sha256:\x1b[2J", "basic\x07"
	r.Counts = []redfish.Count{{Kind: "memory\x1b[1m", N: 1}}
	r.Parts[0].Blank = []string{"serial\x1b[1m"}
	r.Parts[0].Kind = "memory\x1b[1m"
	r.Sources.BlindSpots[0].Status = "denied\x1b[1m"
	r.BIOS = []redfish.BIOS{{Path: "/b", Pending: map[string]any{"K\x1b[1m": "v\x1b[1m"}}}
	var b bytes.Buffer
	printBMCText(&b, r)
	if strings.ContainsAny(b.String(), "\x1b\x07") {
		t.Errorf("raw control characters reached the text form:\n%q", b.String())
	}
	failed := &redfish.Report{BMC: "192.0.2.16", ErrorCode: "bmc_x\x1b[1m", Error: "e\x1b[1m", Hint: "h\x07"}
	b.Reset()
	printBMCText(&b, failed)
	if line := bmcSummaryLine(failed, "f\x1b[1m"); strings.ContainsAny(b.String()+line, "\x1b\x07") {
		t.Errorf("raw control characters in a failed report's text:\n%q %q", b.String(), line)
	}
	b.Reset()
	r.Sources.BlindSpots[0].Status = "denied"
	printBMCText(&b, r)
	if !strings.Contains(b.String(), "blind spot denied") {
		t.Errorf("no blind-spot line:\n%s", b.String())
	}
}

func TestBMCUsageRefusals(t *testing.T) {
	pin := "sha256:" + strings.Repeat("ab", 32)
	for name, o := range map[string]*bmcOptions{
		"self and -s":      {self: true, session: "node02", maxResources: 1},
		"ca-file with -s":  {session: "node02", caFile: "ca.pem", maxResources: 1},
		"insecure and pin": {insecure: true, pins: []string{pin}, maxResources: 1},
		"bad pin":          {pins: []string{"sha256:12"}, maxResources: 1},
		"max-resources 0":  {maxResources: 0},
	} {
		err := runBMC(o, []string{"192.0.2.16"})
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "usage" {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
	// An address with an account in it is refused before anything runs, and
	// the refusal does not repeat the password.
	for _, a := range []string{"https://ops:pw@192.0.2.16", "http://192.0.2.16", "ops:pw%zz@192.0.2.16"} {
		err := runBMC(&bmcOptions{session: "node02", maxResources: 1}, []string{a})
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "usage" || strings.Contains(ce.Msg, "pw") {
			t.Errorf("%s: err = %v, want a usage error without the password", a, err)
		}
	}
}

// -o writes mode 0600 even over a file that was readable by others.
func TestBMCOutputFileIsPrivate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bmc.json")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &redfish.Report{Schema: redfish.Schema, BMC: "192.0.2.16", Complete: true}
	if err := writeBMCFile(&bmcOptions{output: p, json: true}, []*redfish.Report{r}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %o, want 600", st.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), `"bmcs"`) || strings.Contains(string(b), "old") {
		t.Errorf("content: %s", b)
	}
}

func TestBMCCredentialsFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cred")
	if err := os.WriteFile(p, []byte("ops:pa:ss\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := bmcCredentials(p)
	if err != nil || c.User != "ops" || c.Password != "pa:ss" {
		t.Errorf("got %+v %v", c, err)
	}
	if c, err := bmcCredentials(""); err != nil || !c.IsZero() {
		t.Errorf("no file: %+v %v", c, err)
	}
	if _, err := bmcCredentials(filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file was accepted")
	}
}

// The verdict names unreadable vendor resources without calling the read
// incomplete.
func TestBMCVerdictWithOEMBlindSpots(t *testing.T) {
	r := &redfish.Report{Schema: redfish.Schema, BMC: "192.0.2.16", Complete: true,
		Sources: redfish.Sources{BlindSpots: []redfish.BlindSpot{{Path: "/redfish/v1/Oem/Vendor/InventoryData", Status: "denied", OEM: true, HTTP: 403}}}}
	if l := bmcSummaryLine(r, "f.json"); !strings.Contains(l, "complete, 1 vendor resources unreadable") {
		t.Errorf("summary: %s", l)
	}
	var b bytes.Buffer
	printBMCText(&b, r)
	if s := b.String(); !strings.Contains(s, "complete (1 vendor resources unreadable") || !strings.Contains(s, "denied (oem, warned") {
		t.Errorf("text:\n%s", s)
	}
}
