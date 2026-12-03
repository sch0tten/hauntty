package cli

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

func eachCandidates() []sessionCandidate {
	return []sessionCandidate{
		{Sock: "/tmp/a.sock", Info: protocol.SessionInfo{SID: "aaaa1111", Name: "spectral-willow", Host: "node02", User: "u", Primary: true}},
		{Sock: "/tmp/a.sock", Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02", User: "u"}},
		{Sock: "/tmp/b.sock", Info: protocol.SessionInfo{SID: "bbbb1111", Name: "x-node03", Host: "node03", User: "u", Primary: true}},
		{Sock: "/tmp/c.sock", Info: protocol.SessionInfo{SID: "cccc1111", Name: "dup", Host: "node04", User: "u", Primary: true}},
		{Sock: "/tmp/d.sock", Info: protocol.SessionInfo{SID: "dddd1111", Name: "dup", Host: "node05", User: "u", Primary: true}},
	}
}

func TestResolveEachRefs(t *testing.T) {
	all := eachCandidates()
	got, err := resolveEachRefs(splitRefs("x-node02, bbbb1111,,x-node02,nope,dup"), all, recordOf(all), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d targets, want 4 (x-node02, bbbb1111, nope, dup): %+v", len(got), got)
	}
	if got[0].Info.SID != "aaaa2222" || got[1].Info.SID != "bbbb1111" {
		t.Errorf("name/SID resolution or order wrong: %+v", got[:2])
	}
	if got[2].Err == nil || got[2].Err.ErrorCode != "session_not_found" {
		t.Errorf("unknown ref must be its own error row: %+v", got[2])
	}
	if got[3].Err == nil || got[3].Err.ErrorCode != "ambiguous_ref" {
		t.Errorf("a name on two daemons must be ambiguous: %+v", got[3])
	}

	// A host ref is refused for the whole call, before anything runs.
	_, err = resolveEachRefs([]string{"x-node02", "node02"}, all, recordOf(all), nil)
	var ce *codedError
	if err == nil || !asCoded(err, &ce) || ce.Code != "host_ref_rejected" {
		t.Fatalf("host ref must be rejected with host_ref_rejected, got %v", err)
	}
	if _, err := resolveEachRefs([]string{"u@node03"}, all, recordOf(all), nil); err == nil {
		t.Error("user@host must be rejected too")
	}
	// ...but a session NAMED like a host wins over the host match.
	named := append(eachCandidates(), sessionCandidate{Sock: "/tmp/e.sock", Info: protocol.SessionInfo{SID: "eeee1111", Name: "node02", Host: "node09"}})
	if got, err := resolveEachRefs([]string{"node02"}, named, recordOf(named), nil); err != nil || got[0].Info.SID != "eeee1111" {
		t.Errorf("exact name must win over host: %+v %v", got, err)
	}
	// The same session twice (SID and name) runs once.
	if got, _ := resolveEachRefs([]string{"aaaa2222", "x-node02"}, all, recordOf(all), nil); len(got) != 1 {
		t.Errorf("duplicate session must run once, got %d", len(got))
	}
}

func asCoded(err error, ce **codedError) bool {
	return errors.As(err, ce)
}

func TestEligibleGuestsAndOrder(t *testing.T) {
	guests := []protocol.GuestInfo{
		{Name: "zeta", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
		{Name: "alpha", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
		{Name: "rhel", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: false}},
		{Name: "noagent", State: "running", Agent: &protocol.GuestAgent{Present: false}},
		{Name: "off", State: "shutoff"},
	}
	run, skipped := eligibleGuests("node02", guests)
	if strings.Join(run, ",") != "alpha,zeta" {
		t.Errorf("run = %v", run)
	}
	if len(skipped) != 2 || skipped[0].Target != "node02/noagent" || skipped[1].Target != "node02/rhel" {
		t.Errorf("skipped = %+v", skipped)
	}
	if !census.GuestLess("node02/zeta", "node02-b/alpha") {
		t.Error("guests sort by hypervisor first")
	}
}

func TestBuildEachOutputSummaryAndLean(t *testing.T) {
	zero, one := 0, 1
	results := []eachResult{
		{Target: "node02", Via: "session", SID: "aaaa2222", SessionName: "x-node02", Seq: 3, RC: &zero, StdoutLines: 1, Stdout: []string{"hi"}},
		{Target: "node03", Via: "session", SID: "bbbb1111", SessionName: "x-node03", ErrorCode: "session_busy", Error: "busy"},
		{Target: "node02/gw01", Via: "guest-agent", RC: &one},
	}
	out := buildEachOutput(results, nil, true)
	if sm := out.Summary; sm.Targets != 3 || sm.OK != 1 || sm.Failed != 2 || sm.Skipped != 0 || sm.Coverage != nil || sm.AllRunningGuests != nil {
		t.Errorf("summary = %+v", out.Summary)
	}
	b, _ := marshalNoEscape(out)
	s := string(b)
	if strings.Contains(s, `"sid"`) || strings.Contains(s, `"stderr_lines":0`) {
		t.Errorf("lean rows kept sid/zero stderr_lines: %s", s)
	}
	if !strings.Contains(s, `"stdout_lines":0`) || !strings.Contains(s, `"error_code":"session_busy"`) {
		t.Errorf("lean rows dropped protected fields: %s", s)
	}
}

// fakeNoLibvirt as fakeDaemon's busySID makes it a plain host: guest-list
// answers "no libvirt socket found".
const fakeNoLibvirt = "nolibvirt"

// fakeDaemon serves the few ops the fan-out uses on a unix socket.
func fakeDaemon(t *testing.T, busySID string) string {
	t.Helper()
	dir := testenv.ShortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	out := make([]string, 250)
	for i := range out {
		out[i] = fmt.Sprintf("line %d", i+1)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				enc, dec := protocol.NewEncoder(c), protocol.NewDecoder(c)
				for {
					var req protocol.Request
					if dec.Decode(&req) != nil {
						return
					}
					switch req.Op {
					case protocol.OpExec:
						if req.SID == busySID && req.IfBusy == "fail" {
							enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "session_busy", Error: "busy", QueuedBehind: 7})
							continue
						}
						rc := 0
						enc.Encode(&protocol.Response{Op: protocol.OpAck, Seq: 5})
						enc.Encode(&protocol.Response{Op: protocol.OpStatus, State: "running"})
						enc.Encode(&protocol.Response{Op: protocol.OpDone, Seq: 5, RC: &rc, StdoutLines: len(out), StderrLines: 1})
					case protocol.OpRead:
						lines := []string{"warn"}
						if req.Stream == "stdout" {
							end := req.Offset + req.Limit
							if req.Limit == 0 || end > len(out) {
								end = len(out)
							}
							lines = out[req.Offset:end]
						}
						enc.Encode(&protocol.Response{Op: protocol.OpData, DataLines: lines})
					case protocol.OpGuestList:
						if busySID == fakeNoLibvirt {
							enc.Encode(&protocol.Response{Op: protocol.OpError, ErrorCode: "libvirt_absent",
								Error: "libvirt: no libvirt socket found (looked for libvirt-sock / virtqemud-sock under /run and /var/run)"})
							continue
						}
						enc.Encode(&protocol.Response{Op: protocol.OpGuestList, Guests: []protocol.GuestInfo{
							{Name: "web01", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
							{Name: "db01", State: "running", Agent: &protocol.GuestAgent{Present: true, Exec: true}},
							{Name: "rhel9", State: "running", Agent: &protocol.GuestAgent{Present: true}},
						}})
					case protocol.OpGuestExec:
						rc := 0
						if req.VM == "db01" {
							rc = 3
						}
						enc.Encode(&protocol.Response{Op: protocol.OpGuestExec, Guest: &protocol.GuestResult{
							VM: req.VM, Transport: "guest-agent", RC: rc, Stdout: []string{req.VM + ": " + req.Cmd}}})
					default:
						enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
					}
				}
			}(c)
		}
	}()
	return sock
}

func TestRunOnSessionAgainstFakeDaemon(t *testing.T) {
	sock := fakeDaemon(t, "busy0001")

	tgt := eachTarget{Ref: "x-node02", Sock: sock, Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02"}}
	r := runOnSession(tgt, eachJob{Cmd: "seq 250", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 100, Tail: 5, Stderr: true})
	if !r.ok() || r.Seq != 5 || r.StdoutLines != 250 {
		t.Fatalf("result = %+v", r)
	}
	if len(r.Stdout) != 5 || r.Stdout[0] != "line 246" || r.StdoutOffset != 245 || r.StdoutTruncated != 245 {
		t.Errorf("--tail 5 inlining wrong: offset=%d truncated=%d stdout=%v", r.StdoutOffset, r.StdoutTruncated, r.Stdout)
	}
	if r.StdoutRef != "hauntty read -s x-node02 --seq 5 --stream stdout" {
		t.Errorf("stdout_ref = %q", r.StdoutRef)
	}
	if len(r.Stderr) != 1 || r.StderrRef != "" {
		t.Errorf("small stderr must be inlined: %+v", r)
	}

	busy := runOnSession(eachTarget{Ref: "b", Sock: sock, Info: protocol.SessionInfo{SID: "busy0001", Name: "b", Host: "node03"}},
		eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{})
	if busy.ErrorCode != "session_busy" || busy.RC != nil || !strings.Contains(busy.Hint, "--seq 7") {
		t.Errorf("busy session must fail alone with session_busy: %+v", busy)
	}
}

func TestGuestSweepAgainstFakeDaemon(t *testing.T) {
	sock := fakeDaemon(t, "")

	// Two sessions on the same daemon: its guests are swept once.
	targets := []eachTarget{
		{Ref: "x-node02", Sock: sock, Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02"}},
		{Ref: "y-node02", Sock: sock, Info: protocol.SessionInfo{SID: "aaaa3333", Name: "y-node02", Host: "node02"}},
	}
	res, skipped, cov, _ := guestSweep(targets, eachJob{Cmd: "uptime", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 100}, unscoped())
	if len(res) != 2 || res[0].Target != "node02/db01" || res[1].Target != "node02/web01" {
		t.Fatalf("guest results = %+v", res)
	}
	if res[0].Via != "guest-agent" || *res[0].RC != 3 || res[1].Stdout[0] != "web01: uptime" {
		t.Errorf("guest rows wrong: %+v", res)
	}
	if len(skipped) != 1 || skipped[0].Target != "node02/rhel9" {
		t.Errorf("skipped = %+v", skipped)
	}
	// One hypervisor swept once; it states its own reach: 2 ran, 1 skipped.
	if len(cov) != 1 || cov[0].Hypervisor != "node02" || cov[0].Ran != 2 || cov[0].Skipped != 1 || cov[0].Running < 3 {
		t.Errorf("coverage = %+v", cov)
	}
}

// Two daemons on one host (two users) made every guest run
// the command twice. The sweep is per machine, not per local socket.
//
// Deduplicating on hostname alone, or on machine-id
// alone, silently dropped a cloned hypervisor's guests (same hostname, or an
// un-regenerated /etc/machine-id) while all_running_guests read true. Two
// daemons are one machine only with the same machine-id AND hostname, and a
// deduplicated target always leaves a covered_by coverage row.
func TestGuestSweepDedupsByMachine(t *testing.T) {
	a, b := fakeDaemon(t, ""), fakeDaemon(t, "")

	// Same machine-id and hostname through two daemons: swept once, and the
	// second target is a covered_by row, not a silent drop.
	sameHost := []eachTarget{
		{Ref: "x-node02", Sock: a, MachineID: "m1", Info: protocol.SessionInfo{SID: "aaaa2222", Name: "x-node02", Host: "node02"}},
		{Ref: "y-node02", Sock: b, MachineID: "m1", Info: protocol.SessionInfo{SID: "bbbb3333", Name: "y-node02", Host: "NODE02."}},
	}
	res, _, cov, _ := guestSweep(sameHost, eachJob{Cmd: "systemctl restart app", ExecTimeout: testExecTimeout}, inlinePolicy{Limit: 10}, unscoped())
	if len(res) != 2 || len(cov) != 2 {
		t.Fatalf("same machine via two daemons must be swept once: %d rows, coverage %+v", len(res), cov)
	}
	var swept, covered *census.Coverage
	for i := range cov {
		if cov[i].CoveredBy == "" {
			swept = &cov[i]
		} else {
			covered = &cov[i]
		}
	}
	if swept == nil || covered == nil || swept.Ran != 2 || covered.CoveredBy != "x-node02" || covered.Session != "y-node02" || covered.Hypervisor != "NODE02." {
		t.Errorf("coverage = %+v", cov)
	}
	if covered != nil && !allRunningCovered([]census.Coverage{*covered}) {
		t.Error("a covered_by row is not a coverage failure")
	}

	// Two sessions of ONE daemon: one sweep, no extra row.
	oneDaemon := []eachTarget{
		{Ref: "x", Sock: a, Info: protocol.SessionInfo{SID: "1", Name: "x", Host: "node02"}},
		{Ref: "y", Sock: a, Info: protocol.SessionInfo{SID: "2", Name: "y", Host: "node02"}},
	}
	if _, _, cov, _ := guestSweep(oneDaemon, eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{}, unscoped()); len(cov) != 1 || cov[0].CoveredBy != "" {
		t.Errorf("one daemon: coverage %+v", cov)
	}

	for name, pair := range map[string][2]eachTarget{
		// A clone that kept /etc/machine-id but was renamed.
		"same machine-id, different hostnames": {
			{Sock: a, MachineID: "m1", Info: protocol.SessionInfo{SID: "1", Host: "node02"}},
			{Sock: b, MachineID: "m1", Info: protocol.SessionInfo{SID: "2", Host: "node02-clone"}}},
		// A clone that kept its hostname.
		"same hostname, different machine-ids": {
			{Sock: a, MachineID: "m1", Info: protocol.SessionInfo{SID: "1", Host: "node"}},
			{Sock: b, MachineID: "m2", Info: protocol.SessionInfo{SID: "2", Host: "node"}}},
		// Older daemons report no machine-id: hostname alone never merges.
		"same hostname, no machine-ids": {
			{Sock: a, Info: protocol.SessionInfo{SID: "1", Host: "node"}},
			{Sock: b, Info: protocol.SessionInfo{SID: "2", Host: "node"}}},
	} {
		if sameMachine(pair[0], pair[1]) {
			t.Errorf("%s: merged into one machine", name)
		}
		if _, _, cov, _ := guestSweep(pair[:], eachJob{Cmd: "true", ExecTimeout: testExecTimeout}, inlinePolicy{}, unscoped()); len(cov) != 2 || cov[0].CoveredBy != "" || cov[1].CoveredBy != "" {
			t.Errorf("%s: both machines must be swept: %+v", name, cov)
		}
	}
}

// A plain host (no libvirt) became a phantom failed
// hypervisor — a host/* guest_list_failed row and exit 1.
func TestGuestSweepPlainHostIsNotAFailure(t *testing.T) {
	plain := fakeDaemon(t, fakeNoLibvirt)
	targets := []eachTarget{{Ref: "x-web", Sock: plain, Info: protocol.SessionInfo{SID: "cccc4444", Name: "x-web", Host: "web"}}}
	res, skipped, cov, _ := guestSweep(targets, eachJob{Cmd: "true", ExecTimeout: defaultExecTimeout}, inlinePolicy{}, unscoped())
	if len(res) != 0 || len(skipped) != 0 {
		t.Errorf("plain host produced rows: %+v %+v", res, skipped)
	}
	if len(cov) != 1 || cov[0].ListFailed || cov[0].Domains != 0 || cov[0].Note == "" {
		t.Errorf("coverage = %+v", cov)
	}
	if !allRunningCovered(cov) {
		t.Error("a host with no guests has all of its (zero) running guests covered")
	}
	if !libvirtAbsent(errors.New("guest-list: libvirt: no libvirt socket found (looked …)")) || libvirtAbsent(errors.New("libvirt: permission denied")) {
		t.Error("libvirtAbsent must match the absent case only")
	}
}

// --guests gates exited 0 although running guests were
// skipped (all_running_guests:false).
func TestGuestGatesFailWhenGuestsSkipped(t *testing.T) {
	f, tr := false, true
	if !eachFailed(eachSummary{OK: 3, AllRunningGuests: &f}, true) || eachFailed(eachSummary{OK: 3, AllRunningGuests: &tr}, true) {
		t.Error("exec --each --guests exit verdict")
	}
	if eachFailed(eachSummary{OK: 3}, false) || !eachFailed(eachSummary{Failed: 1}, false) {
		t.Error("exec --each without --guests exit verdict")
	}
	if !kernelIncomplete(kernelSummary{Machines: 2, Clean: 2, AllRunningGuests: &f}) || kernelIncomplete(kernelSummary{Machines: 2, Clean: 2, AllRunningGuests: &tr}) {
		t.Error("kernel --guests exit verdict")
	}
	s := summarizeUntil([]untilResult{{Target: "node02", Met: true}, {Target: "node02/web", Met: true}},
		[]eachSkip{{Target: "node02/rhel9", Reason: "guest-exec is disabled"}}, untilSummary{AllRunningGuests: &f})
	if s.Targets != 3 || s.Met != 2 || s.NotMet != 1 || s.Skipped != 1 || untilMet(s) {
		t.Errorf("a skipped guest must count as not met: %+v", s)
	}
	if !untilMet(summarizeUntil([]untilResult{{Met: true}}, nil, untilSummary{})) {
		t.Error("all met, no --guests")
	}
}

// A fan-out's exit status tells "failed where it ran" (1) from "succeeded
// where it ran, but did not run everywhere" (3); --guests-only prints one
// header line, with the number of guests it runs on.
func TestFanoutExitAndGuestsOnlyHeader(t *testing.T) {
	var ff fanTargetFlags
	var sf guestScopeFlags
	ok, bad := rcp(0), rcp(2)
	all := []eachResult{{Target: "hv1/vm-001", RC: ok}, {Target: "hv1/vm-002", RC: ok}}
	unreachable := append(append([]eachResult{}, all...), eachResult{Target: "hv1/vm-003", ErrorCode: "agent_unreachable"})
	failed := append(append([]eachResult{}, unreachable...), eachResult{Target: "hv1/vm-004", RC: bad})
	yes := true
	for name, c := range map[string]struct {
		rs   []eachResult
		want int
	}{"everywhere": {all, 0}, "not everywhere": {unreachable, exitNotEverywhere}, "failed": {failed, exitRanFailed}} {
		out := buildEachOutput(c.rs, nil, false)
		out.Summary.AllRunningGuests = &yes
		if got := eachExit(c.rs, out.Summary, true); got != c.want {
			t.Errorf("%s: exit %d, want %d", name, got, c.want)
		}
	}
	_, targets := fanDaemon(t)
	sf = withScope(t, "", "")
	ff = withFan(t, "", "", "", true, false)
	fp, err := ff.planFan([]string{"x-hv1"}, targets, true, sf)
	if err != nil {
		t.Fatal(err)
	}
	header := censustest.CaptureStdout(t, func() { fp.announce(targets) })
	if strings.Count(header, "targets=") != 1 || strings.HasPrefix(header, "targets=0 ") {
		t.Errorf("--guests-only header: %q", header)
	}
}

// Outputs that were only partly compared are never folded together.
func TestTruncatedOutputsAreNotFolded(t *testing.T) {
	long := func(last string) eachResult {
		out := make([]string, 100)
		for i := range out {
			out[i] = "same line"
		}
		return eachResult{Target: "hv1/" + last, RC: rcp(0), StdoutLines: 150, Stdout: out, StdoutTruncated: 50}
	}
	if gs := groupEachResults([]eachResult{long("vm-001"), long("vm-002")}); len(gs) != 2 {
		t.Errorf("two outputs cut at 100 of 150 lines were folded into %d group(s)", len(gs))
	}
}
