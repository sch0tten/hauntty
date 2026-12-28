package census

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// BMCArea is the part of the answer a BMC report gives: a machine with no
// report joined to it is unread for every bmc, hw and fw question.
const BMCArea = "bmc"

// BMCReport is what an answer needs of one saved BMC report (ADR-0016,
// decision 9). Package cli builds it from a redfish report; this package
// knows nothing of Redfish, files or the network.
type BMCReport struct {
	Address string // the BMC's address, as read
	ReadAt  string // RFC3339, when it was read
	Saved   string // the report's file, for a note

	Complete      bool
	Redfish       string // the service's Redfish version
	SecureBoot    string // on | off | "" (not served)
	CredBootstrap string // on | off | "": the host interface's credential bootstrapping
	ClockSkewS    string // the BMC's clock minus the reader's, in seconds
	OEMUnreadable int    // vendor resources the account could not read
	Blind         int    // other blind spots (absent excluded)

	// What joins it to a machine: the system's SMBIOS UUID and the MACs the
	// BMC reports for the host's own NICs. Lowercase.
	SystemUUID string
	HostMACs   []string

	Parts    []BMCPart
	Firmware []BMCFirmware
}

// BMCPart is one part of the server, as its BMC reports it.
type BMCPart struct {
	Kind, Name                                        string
	State, Health                                     string
	Manufacturer, Model, Serial, PartNumber, Firmware string
	Reading, Units                                    string
	Blank                                             []string
}

// BMCFirmware is one firmware version the BMC reports.
type BMCFirmware struct {
	Component, Version, Source, Updateable string
}

// bmcJoined is a report joined to a root machine, and how.
type bmcJoined struct {
	Report *BMCReport
	By     string // mac | uuid
}

// JoinBMC joins saved BMC reports to the root machines of a census: a
// report goes to the machine whose hw_uuid is its system UUID, or whose
// physical NICs' MACs meet the MACs the BMC reports for the host. Never by
// name. A report that would go to two machines, or a machine two reports
// would go to, is joined to none; the notes say so, and name every root
// machine whose census carries no hardware identity to join by. Pass the
// newest report of each address.
func (d *Doc) JoinBMC(reports []*BMCReport) (notes []string) {
	d.BMC = map[string]*bmcJoined{}
	type cand struct {
		path string
		by   string
	}
	var roots []flatRoot
	for _, r := range d.roots() {
		if r.Inv != nil {
			roots = append(roots, r)
		}
	}
	byReport := map[*BMCReport][]cand{}
	byPath := map[string][]*BMCReport{}
	var unidentified []string
	for _, r := range roots {
		if len(r.Inv.NICMACs) == 0 && r.Inv.HWUUID == "" {
			unidentified = append(unidentified, r.Path)
			continue
		}
		macs := map[string]bool{}
		for _, m := range r.Inv.NICMACs {
			macs[strings.ToLower(m)] = true
		}
		for _, rep := range reports {
			by := ""
			switch {
			case rep.SystemUUID != "" && strings.EqualFold(rep.SystemUUID, r.Inv.HWUUID):
				by = "uuid"
			default:
				for _, m := range rep.HostMACs {
					if macs[strings.ToLower(m)] {
						by = "mac"
						break
					}
				}
			}
			if by != "" {
				byReport[rep] = append(byReport[rep], cand{r.Path, by})
				byPath[r.Path] = append(byPath[r.Path], rep)
			}
		}
	}
	for _, rep := range reports {
		cs := byReport[rep]
		switch {
		case len(cs) == 0:
			continue
		case len(cs) > 1:
			var ps []string
			for _, c := range cs {
				ps = append(ps, c.path)
			}
			notes = append(notes, fmt.Sprintf("BMC %s matches %d machines (%s): joined to none", rep.Address, len(cs), strings.Join(ps, ", ")))
			continue
		}
		c := cs[0]
		if n := len(byPath[c.path]); n > 1 {
			var as []string
			for _, o := range byPath[c.path] {
				as = append(as, o.Address)
			}
			sort.Strings(as)
			notes = append(notes, fmt.Sprintf("%s matches %d BMCs (%s): joined to none", c.path, n, strings.Join(as, ", ")))
			continue
		}
		d.BMC[c.path] = &bmcJoined{Report: rep, By: c.by}
	}
	sort.Strings(notes)
	notes = slices.Compact(notes) // a machine two BMCs name is noted once
	if len(unidentified) > 0 {
		notes = append(notes, fmt.Sprintf("no hardware identity in the census of %s (taken by an older build, or the machine shows no physical NIC or readable SMBIOS UUID): no BMC report can be joined", strings.Join(unidentified, ", ")))
	}
	return notes
}

// bmcEntries are the bmc, hw and fw lines of a joined report, on the
// machine's path.
func bmcEntries(path string, j *bmcJoined) []FlatEntry {
	if j == nil || j.Report == nil {
		return nil
	}
	r := j.Report
	b := FlatEntry{Path: path, Kind: "bmc", ID: []string{r.Address}, sort: r.Address}
	b.Set("read_at", r.ReadAt)
	b.Set("complete", yesNo(r.Complete))
	b.Set("join", j.By)
	b.Set("redfish", r.Redfish)
	b.Set("secure_boot", r.SecureBoot)
	b.Set("cred_bootstrap", r.CredBootstrap)
	if r.OEMUnreadable > 0 {
		b.Set("oem_unreadable", strconv.Itoa(r.OEMUnreadable))
	}
	if r.Blind > 0 {
		b.Set("blind", strconv.Itoa(r.Blind))
	}
	b.Set("clock_skew_s", r.ClockSkewS)
	out := []FlatEntry{b}
	for _, p := range r.Parts {
		e := FlatEntry{Path: path, Kind: "hw", ID: []string{p.Kind, p.Name}, sort: p.Kind + "\x00" + p.Name}
		e.Set("state", p.State)
		e.Set("health", p.Health)
		e.Set("mfr", p.Manufacturer)
		e.Set("model", p.Model)
		e.Set("serial", p.Serial)
		e.Set("pn", p.PartNumber)
		e.Set("fw", p.Firmware)
		e.Set("reading", p.Reading)
		e.Set("units", p.Units)
		e.Set("blank", strings.Join(p.Blank, ","))
		out = append(out, e)
	}
	for _, f := range r.Firmware {
		e := FlatEntry{Path: path, Kind: "fw", ID: []string{f.Component}, sort: f.Component}
		e.Set("version", f.Version)
		e.Set("source", f.Source)
		e.Set("updateable", f.Updateable)
		out = append(out, e)
	}
	return out
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// HasHWIdentity says whether every root machine the census read carries
// the hardware identity a BMC report is joined by (a census taken by an
// older build does not).
func (d Doc) HasHWIdentity() bool {
	for _, r := range d.roots() {
		if r.Inv != nil && len(r.Inv.NICMACs) == 0 && r.Inv.HWUUID == "" {
			return false
		}
	}
	return true
}

// AsksBMC says whether a question reads a BMC report (bmc, hw, fw).
func AsksBMC(qs []*AskQuery) bool {
	for _, q := range qs {
		if q != nil && bmcKinds[q.Kind] {
			return true
		}
	}
	return false
}

var bmcKinds = map[string]bool{"bmc": true, "hw": true, "fw": true}
