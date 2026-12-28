package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/osguard"
	"github.com/sch0tten/hauntty/internal/redfish"
)

// bmcKeep is how many saved reports of one BMC are kept.
const bmcKeep = 20

// bmcStoreRoot is ~/.hauntty/bmc: one directory per BMC address, one
// <UTC>.json per read (ADR-0016, decision 9). Directories 0700, files 0600.
func bmcStoreRoot() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bmc"), nil
}

// saveBMCReport keeps one read for `hauntty ask` to join: the report
// without its resource bodies (--all), never the account, which a report
// never holds. A read that failed as a whole is not saved. It returns the
// file written.
func saveBMCReport(r *redfish.Report, now time.Time) (string, error) {
	if r == nil || r.ErrorCode != "" {
		return "", nil
	}
	root, err := bmcStoreRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, censusLabel([]string{r.BMC}))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for _, d := range []string{root, dir} {
		_ = os.Chmod(d, 0o700)
	}
	kept := *r
	kept.Resources = nil
	js, err := json.Marshal(&kept)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, now.UTC().Format(censusTSLayout)+".json")
	if err := writePrivate(path, append(js, '\n')); err != nil {
		return "", err
	}
	saved := savedBMCReports(dir)
	for i := 0; i < len(saved)-bmcKeep; i++ {
		osguard.Remove(saved[i])
	}
	return path, nil
}

// savedBMCReports lists one BMC's saved reports, oldest first.
func savedBMCReports(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if b, ok := strings.CutSuffix(e.Name(), ".json"); ok && isCensusName(b) && e.Type().IsRegular() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// loadBMCReports reads the newest saved report of every BMC. A file that
// does not parse as a bmc/v1 report is skipped and named in the notes.
func loadBMCReports() (reports []*census.BMCReport, notes []string) {
	root, err := bmcStoreRoot()
	if err != nil {
		return nil, nil
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, nil
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		saved := savedBMCReports(filepath.Join(root, d.Name()))
		if len(saved) == 0 {
			continue
		}
		newest := saved[len(saved)-1]
		data, err := os.ReadFile(newest)
		if err != nil {
			notes = append(notes, "BMC report "+newest+" not read: "+err.Error())
			continue
		}
		var r redfish.Report
		if json.Unmarshal(data, &r) != nil || r.Schema != redfish.Schema {
			notes = append(notes, "BMC report "+newest+" is not a "+redfish.Schema+" report: skipped")
			continue
		}
		c := censusBMC(&r)
		c.Saved = newest
		reports = append(reports, c)
	}
	return reports, notes
}

// censusBMC is what an answer needs of a report. Every string in it is
// what a BMC served: it is untrusted text, which the flat writer quotes and
// the answers escape like any census value.
func censusBMC(r *redfish.Report) *census.BMCReport {
	c := &census.BMCReport{Address: r.BMC, ReadAt: r.ReadAt, Complete: r.Complete, Redfish: r.Service.RedfishVersion}
	for _, b := range r.Sources.BlindSpots {
		switch {
		case b.Status == "absent":
		case b.OEM && b.Status == "denied":
			c.OEMUnreadable++
		default:
			c.Blind++
		}
	}
	onOff := func(v string) string {
		switch v {
		case "true":
			return "on"
		case "false":
			return "off"
		}
		return ""
	}
	macs := map[string]bool{}
	addMACs := func(v string) {
		for _, m := range strings.Split(v, ",") {
			if m = strings.ToLower(strings.TrimSpace(m)); len(m) == 17 {
				macs[m] = true
			}
		}
	}
	for _, p := range r.Parts {
		f := p.Facts
		switch p.Kind {
		case "system":
			if c.SystemUUID == "" {
				c.SystemUUID = strings.ToLower(f["uuid"])
			}
		case "manager":
			if c.ClockSkewS == "" {
				c.ClockSkewS = f["clock_skew_s"]
			}
		case "secure_boot":
			c.SecureBoot = onOff(f["enabled"])
		case "host_interface":
			if v := onOff(f["credential_bootstrapping"]); v != "" && c.CredBootstrap != "on" {
				c.CredBootstrap = v
			}
		case "host_nic":
			addMACs(f["mac"])
			addMACs(f["permanent_mac"])
		case "network_function", "network_port":
			addMACs(f["mac"])
		}
		hp := census.BMCPart{Kind: p.Kind, Name: p.Name, State: p.State, Health: p.Health,
			Manufacturer: p.Manufacturer, Model: p.Model, Serial: p.Serial, PartNumber: p.PartNumber, Firmware: p.Firmware, Blank: p.Blank}
		switch p.Kind {
		case "fan", "sensor":
			hp.Reading, hp.Units = f["reading"], f["units"]
		case "temperature":
			hp.Reading, hp.Units = f["reading_c"], "C"
		case "voltage":
			hp.Reading, hp.Units = f["reading_v"], "V"
		}
		if hp.Reading == "" {
			hp.Units = "" // units of nothing: an empty fan header says only state=Absent
		}
		c.Parts = append(c.Parts, hp)
	}
	for m := range macs {
		c.HostMACs = append(c.HostMACs, m)
	}
	sort.Strings(c.HostMACs)
	for _, fw := range r.Firmware {
		u := ""
		if fw.Updateable != nil {
			u = map[bool]string{true: "yes", false: "no"}[*fw.Updateable]
		}
		c.Firmware = append(c.Firmware, census.BMCFirmware{Component: fw.Component, Version: fw.Version, Source: fw.Source, Updateable: u})
	}
	return c
}
