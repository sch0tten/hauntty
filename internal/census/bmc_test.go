package census

import (
	"slices"
	"strings"
	"testing"
)

// A BMC report goes to the machine its hardware names, never by name; an
// ambiguous match joins nothing and says so.
func TestJoinBMC(t *testing.T) {
	fleet := func() Doc {
		f := contractFleet()
		for _, m := range f.Machines {
			switch m.Hostname {
			case "node03":
				m.NICMACs = []string{"02:00:00:00:00:0a"}
				m.HWUUID = ""
			case "node02":
				m.NICMACs = []string{"02:00:00:00:00:0c"}
				m.HWUUID = "11aa22bb-0000-4000-8000-000000000001"
			}
		}
		return Doc{Fleet: f, Reach: contractReach}
	}
	byMAC := &BMCReport{Address: "192.0.2.16", HostMACs: []string{"02:00:00:00:00:0A"}}
	byUUID := &BMCReport{Address: "192.0.2.17", SystemUUID: "11aa22bb-0000-4000-8000-000000000001"}
	nobody := &BMCReport{Address: "192.0.2.18", HostMACs: []string{"02:00:00:00:00:ff"}}

	d := fleet()
	if notes := d.JoinBMC([]*BMCReport{byMAC, byUUID, nobody}); len(notes) != 0 {
		t.Errorf("notes = %q", notes)
	}
	if j := d.BMC["node03"]; j == nil || j.Report != byMAC || j.By != "mac" {
		t.Errorf("node03 joined %+v", j)
	}
	if j := d.BMC["node02"]; j == nil || j.Report != byUUID || j.By != "uuid" {
		t.Errorf("node02 joined %+v", j)
	}

	// Two BMCs name one machine: neither is joined.
	d = fleet()
	twin := &BMCReport{Address: "192.0.2.19", HostMACs: []string{"02:00:00:00:00:0a"}}
	notes := d.JoinBMC([]*BMCReport{byMAC, twin})
	if d.BMC["node03"] != nil || len(notes) != 1 || !strings.Contains(notes[0], "matches 2 BMCs") {
		t.Errorf("two BMCs on one machine: joined %+v, notes %q", d.BMC["node03"], notes)
	}

	// One BMC names two machines: joined to neither.
	d = fleet()
	both := &BMCReport{Address: "192.0.2.20", HostMACs: []string{"02:00:00:00:00:0a", "02:00:00:00:00:0c"}}
	notes = d.JoinBMC([]*BMCReport{both})
	if len(d.BMC) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "matches 2 machines") {
		t.Errorf("one BMC on two machines: joined %v, notes %q", d.BMC, notes)
	}

	// A census with no hardware identity is named, never matched.
	d = Doc{Fleet: contractFleet(), Reach: contractReach}
	notes = d.JoinBMC([]*BMCReport{byMAC})
	if len(d.BMC) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "no hardware identity") {
		t.Errorf("no identity: joined %v, notes %q", d.BMC, notes)
	}
	if d.HasHWIdentity() {
		t.Error("a census without NIC MACs or a UUID claims a hardware identity")
	}
}

// The answers: a joined machine answers hw and fw questions; one with no
// report joined is not read in the bmc area, never "none".
func TestAskBMCKinds(t *testing.T) {
	doc := contractDocFixture() // node03 joined by MAC; node02 has no identity
	ask := func(raw string) AskAnswer {
		t.Helper()
		q, err := ParseAsk(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		res, err := RunAsks([]*AskQuery{q}, doc, "", "hosts")
		if err != nil {
			t.Fatal(err)
		}
		if a := res.Asks[0]; a.Error != "" {
			t.Fatalf("%s: %s", raw, a.Error)
		}
		return res.Asks[0]
	}
	notRead := func(a AskAnswer) []string {
		for _, n := range a.NotRead {
			if n.Area == BMCArea {
				return n.Machines
			}
		}
		return nil
	}
	for _, c := range []struct {
		q    string
		hits int
	}{
		{"hw memory state=Absent", 1},
		{"hw fan reading=", 1},
		{"fw BIOS version<2.05", 1},
		{"fw BIOS version>=2.04", 1},
		{"fw BIOS version<2.04", 0},
		{"fw BMC updateable=yes", 1},
		{"bmc cred_bootstrap=on join=mac", 1},
		{"bmc oem_unreadable>=2", 1},
	} {
		a := ask(c.q)
		if a.Facts != c.hits {
			t.Errorf("%s: facts=%d, want %d", c.q, a.Facts, c.hits)
		}
		if nr := notRead(a); !slices.Contains(nr, "node02") || slices.Contains(nr, "node03") {
			t.Errorf("%s: not read (bmc) = %v, want node02 and not node03", c.q, nr)
		}
		if strings.Contains(c.q, "version<") && (len(a.Notes) == 0 || !strings.HasPrefix(a.Notes[0], "firmware versions")) {
			t.Errorf("%s: notes %q, want the firmware ordering note", c.q, a.Notes)
		}
	}
}

func TestBMCEntriesLeaveOutWhatIsNotServed(t *testing.T) {
	es := bmcEntries("node01", &bmcJoined{Report: &BMCReport{Address: "192.0.2.16", ReadAt: "2026-12-01T00:00:00Z"}, By: "uuid"})
	if len(es) != 1 {
		t.Fatalf("entries = %v", es)
	}
	got := es[0].String()
	for _, absent := range []string{"secure_boot=", "cred_bootstrap=", "oem_unreadable=", "blind=", "clock_skew_s="} {
		if strings.Contains(got, absent) {
			t.Errorf("%q carries %s for a value not served", got, absent)
		}
	}
	if !strings.Contains(got, "complete=no") || !strings.Contains(got, "join=uuid") {
		t.Errorf("line = %q", got)
	}
}
