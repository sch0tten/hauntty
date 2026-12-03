package census

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// The diff of a fleet: identical changes are one line with
// their machines; a machine that stopped being readable is one line, never
// a list of removals; a fact that moves by itself is not a change.

func diffTexts(d FlatDiff) (flat, grouped string) {
	var a, b bytes.Buffer
	WriteDiffText(&a, d, DiffTextOpts{})
	WriteDiffGrouped(&b, d, DiffTextOpts{})
	return a.String(), b.String()
}

func TestGoldenFleetDiff(t *testing.T) {
	before, after := synthDoc(30, false), synthAfter()
	d := DiffFlat(before.Entries(), after.Entries())
	d.Baseline, d.BaselineTaken, d.Taken, d.Saved = "/c/before.json", "2026-12-01T09:00:00Z", "2026-12-01T10:00:00Z", "/c/after.flat"
	flat, grouped := diffTexts(d)
	dir := filepath.Join("testdata", "diff")
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.diff"), grouped)
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.diff-flat"), flat)
	js, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	censustest.GoldenFile(t, filepath.Join(dir, "fleet.diff.json"), string(js)+"\n")

	// The rollout is ONE line: 9 of the 12 guests it was meant for (vm-010
	// already had it, vm-055 was never read)…
	censustest.MustContain(t, grouped,
		"\n9 ~ unit system logship.service => enabled: enabled → disabled; state: active → inactive   on: hv1/vm-{005,015,025,030} hv2/vm-{035,040,045,050,060}\n",
		"\n2 + port tcp/2222 dropbear unit=dropbear.service user=root bind=any   on: hv2/vm-{040,044}\n",
		"\n1 - ctr podman/system front image=registry.test/front:2.1 state=running ports=0.0.0.0:8003->8080/tcp   on: hv1/vm-003\n",
		"\n1 - port tcp/8003 conmon unit=front.service user=root ctr=front bind=any   on: hv1/vm-003\n",
	)
	// …and the twelfth is not "unchanged": it is unreadable, on a line of its
	// own, first, with why.
	lines := strings.Split(grouped, "\n")
	if lines[2] != `1 - unreadable now (vm state: running → "shut off"): 8 facts not compared   on: hv1/vm-020` ||
		!strings.HasPrefix(lines[3], "1 - unreadable now (vm agent: ok → absent): ") || !strings.HasSuffix(lines[3], "   on: hv2/vm-033") ||
		!strings.HasPrefix(lines[4], "1 + readable now (vm agent: absent → ok): ") || !strings.HasSuffix(lines[4], "   on: hv1/vm-009") {
		t.Errorf("readability lines must come first:\n%s", strings.Join(lines[:6], "\n"))
	}
	if d.Summary.Unreadable != 2 || d.Summary.Readable != 1 || len(d.Readability) != 3 {
		t.Errorf("summary = %+v", d.Summary)
	}
	// THE HONESTY RULE in a diff: nothing of an unreadable machine is listed
	// as removed (a failed unit that "went away" would read as fixed), and
	// the vm line that only repeats the cause is not a second line.
	for _, text := range []string{flat, grouped} {
		for _, l := range strings.Split(text, "\n") {
			if strings.HasPrefix(l, "#") || strings.HasPrefix(l, "--") {
				continue
			}
			unread := strings.Contains(l, "readable now (")
			for _, m := range []string{"hv1/vm-020", "hv2/vm-033", "hv1/vm-009"} {
				if strings.Contains(l, m+" ") && !unread || !unread && strings.HasSuffix(l, m) {
					t.Errorf("a line about %s that is not its readability line:\n%s", m, l)
				}
			}
			if strings.Contains(l, " vm vm-020 ") || strings.Contains(l, " vm vm-033 ") || strings.Contains(l, " vm vm-009 ") {
				t.Errorf("the vm line repeats what the readability line says:\n%s", l)
			}
		}
	}
	for _, l := range append(append([]string{}, d.Removed...), d.Added...) {
		for _, m := range []string{"hv1/vm-020 ", "hv2/vm-033 ", "hv1/vm-009 "} {
			if strings.HasPrefix(l, m) {
				t.Errorf("JSON added/removed lists a line of a machine whose readability changed: %s", l)
			}
		}
	}
	censustest.MustContain(t, flat, `- hv1/vm-020 unreadable now (vm state: running → "shut off"): 8 facts not compared`+"\n",
		"- hv2/vm-033 unreadable now (vm agent: ok → absent): ", "+ hv1/vm-009 readable now (vm agent: absent → ok): ",
		"~ hv1/vm-005 unit system logship.service state=active enabled=enabled desc=\"Log shipper\" => enabled: enabled → disabled; state: active → inactive\n")
	// The last line says it too, in words nobody can read as "all clean".
	censustest.MustContain(t, grouped, "-- 2 added, 2 removed, 9 changed, 2 machine(s) unreadable now (their facts were not compared: never report them as fixed or clean), 1 machine(s) readable now\n")

	// What moves by itself is not a change: four balloons, a kernel counter
	// (the machine's count and the group's). Counted, named, and one flag away.
	if d.Summary.VolatileSkipped != 6 {
		t.Errorf("volatile skipped = %d, want 6", d.Summary.VolatileSkipped)
	}
	censustest.MustContain(t, grouped, "# 6 change(s) of fields that move by themselves are not shown (kerr count, machine kerr, vm cur_mib): the same call with --volatile shows them\n")
	censustest.MustNotContain(t, grouped, "cur_mib:", "count: ")
	dv := DiffFlatOpts(before.Entries(), after.Entries(), DiffOpts{Volatile: true})
	_, gv := diffTexts(dv)
	if dv.Summary.VolatileSkipped != 0 || dv.Summary.Changed != d.Summary.Changed+6 {
		t.Errorf("--volatile: %+v (default %+v)", dv.Summary, d.Summary)
	}
	censustest.MustContain(t, gv, " ~ vm vm-001 => cur_mib: - → 1025   on: hv1\n", ` ~ kerr "XFS (vdc): metadata I/O error in \"xfs_buf_ioend\" at daddr <n>" => count: 4 → 7   on: hv1/vm-007`, " ~ machine => kerr: 4 → 7   on: hv1/vm-007\n")
	censustest.MustNotContain(t, gv, "move by themselves")

	// The grouped lines and the JSON groups are the same changes as the flat
	// lines: every flat change is in exactly one group, on its machine.
	n := 0
	for _, g := range d.Groups {
		n += g.Count
		if g.Count != len(g.Machines) {
			t.Errorf("group %q: count %d, %d machines", g.Change, g.Count, len(g.Machines))
		}
	}
	if n != d.Summary.Added+d.Summary.Removed+d.Summary.Changed {
		t.Errorf("groups cover %d changes, the diff has %d", n, d.Summary.Added+d.Summary.Removed+d.Summary.Changed)
	}
	// An unchanged estate: nothing, grouped or not.
	same := DiffFlat(before.Entries(), synthDoc(30, false).Entries())
	if same.Summary != (FlatDiff{}).Summary || len(same.Groups) != 0 || len(same.Readability) != 0 {
		t.Errorf("an unchanged estate: %+v", same.Summary)
	}
}

// A hypervisor that was lost takes its guests with it: each is named once,
// under one cause, and none of their facts is a removal.
func TestDiffOfALostHypervisor(t *testing.T) {
	before := synthDoc(6, false)
	after := synthDoc(6, false)
	after.Fleet.Machines = after.Fleet.Machines[:1]
	after.Fleet.Errors = []FleetError{{Target: "hv2", ErrorCode: "session_unreachable", Error: "session x-hv2: daemon went away"}}
	d := DiffFlat(before.Entries(), after.Entries())
	// (hv2 and its five read guests; vm-009 was unread before and after.)
	if d.Summary.Removed+d.Summary.Added+d.Summary.Changed != 0 || d.Summary.Unreadable != 6 {
		flat, _ := diffTexts(d)
		t.Fatalf("a lost hypervisor: %+v\n%s", d.Summary, flat)
	}
	flat, grouped := diffTexts(d)
	censustest.MustContain(t, flat, "- hv2 unreadable now (session_unreachable: session x-hv2: daemon went away): ", "- hv2/vm-007 unreadable now (under hv2, which is unreadable now): ")
	censustest.MustContain(t, grouped, "1 - unreadable now (session_unreachable: session x-hv2: daemon went away): ", "5 - unreadable now (under hv2, which is unreadable now): ", "   on: hv2/vm-{007,008,010,011,012}\n")
	// And back: readable again, one line each, nothing "added".
	back := DiffFlat(after.Entries(), before.Entries())
	if back.Summary.Removed+back.Summary.Added+back.Summary.Changed != 0 || back.Summary.Readable != 6 {
		t.Errorf("a hypervisor that came back: %+v", back.Summary)
	}
	flat, _ = diffTexts(back)
	censustest.MustContain(t, flat, "+ hv2 readable now (was: session_unreachable: session x-hv2: daemon went away): ", "+ hv2/vm-007 readable now (under hv2, which is readable now): ")
	// A guest whose vm line changed in something that is NOT a consequence of
	// its readability keeps that line.
	resized := synthAfter()
	resized.Fleet.Machines[0].VMs[19].VCPU = 8
	d = DiffFlat(synthDoc(30, false).Entries(), resized.Entries())
	flat, _ = diffTexts(d)
	censustest.MustContain(t, flat, "~ hv1 vm vm-020 ", "vcpu: 2 → 8")
}

// A diff never reports as removed what could not be read: a machine whose
// containers went blind is one readability line, not "- ctr …".
func TestDiffDoesNotCallUnreadRemoved(t *testing.T) {
	old := synthDoc(3, false)
	cur := synthDoc(3, false)
	g := cur.Fleet.Machines[0].VMs[2].Nested // vm-003 runs a container in the synthetic fleet
	if len(g.Containers) == 0 {
		t.Fatal("the fixture guest has no container")
	}
	g.Containers = nil
	g.Sources = append(g.Sources, protocol.SourceInfo{Area: "containers/podman-system", Source: "api", Status: "denied", Note: "permission denied"})
	protocol.BuildVisibility(g)
	d := DiffFlat(old.Entries(), cur.Entries())
	for _, l := range d.Removed {
		if strings.HasPrefix(l, "hv1/vm-003 ctr ") {
			t.Errorf("a container that could not be read is reported removed: %s", l)
		}
	}
	found := false
	for _, r := range d.Readability {
		found = found || r.Machine == "hv1/vm-003" && r.Now == "unreadable" && strings.Contains(r.Why, "containers")
	}
	if !found {
		t.Errorf("no readability line for the containers of hv1/vm-003: %+v", d.Readability)
	}
}

// The diff itself (text, flat text, JSON): a guest unread at both looks has
// no line — not its blind lines, not the reason fields of its vm line — while
// a blind line of a machine read at both looks still diffs.
func TestDiffOfAGuestUnreadAtBothLooks(t *testing.T) {
	unread := func(doc Doc, why string) {
		vm := &doc.Fleet.Machines[0].VMs[16] // hv1/vm-017
		vm.Agent = &protocol.GuestAgent{Present: true, Detail: why}
		vm.Nested, vm.NestedVia, vm.NestedTier, vm.NestNote = nil, "", "", why
	}
	before, after := synthDoc(30, false), synthDoc(30, false)
	unread(before, "agent answers but guest-exec and guest-file-* are both disabled in this image")
	unread(after, "agent answers but guest-info failed: guest agent command timed out")
	after.Fleet.Machines[0].VMs[0].Nested.Warnings = []string{"gpus: nvidia-smi failed"} // hv1/vm-001, read at both
	for _, hv := range append(before.Fleet.Machines, after.Fleet.Machines...) {
		protocol.BuildVisibility(hv)
	}
	d := DiffFlat(before.Entries(), after.Entries())
	flat, grouped := diffTexts(d)
	js, _ := json.Marshal(d)
	for _, text := range []string{flat, grouped, string(js)} {
		if strings.Contains(text, "vm-017") {
			t.Errorf("a guest unread at both looks is in the diff:\n%s", text)
		}
	}
	censustest.MustContain(t, flat, "+ hv1/vm-001 blind gpus nvidia-smi failed\n", "~ hv1/vm-001 machine ", "=> complete: true → false\n")
	if d.Summary.Added != 1 || d.Summary.Changed != 1 || d.Summary.Removed+d.Summary.Unreadable+d.Summary.Readable != 0 {
		t.Errorf("summary %+v\n%s", d.Summary, flat)
	}
}
