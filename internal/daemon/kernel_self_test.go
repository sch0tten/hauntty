package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// kernHost stands in for a machine's dmesg, journalctl and sudo. The three
// names exist on PATH (KernelSelf looks them up by artifact) and are never
// run: kernelRun is replaced, every call is recorded, and each is answered
// from the table by its command line.
type kernHost struct {
	calls   []string
	answers map[string]kernAnswer
}

type kernAnswer struct {
	out, stderr string
	err         error
}

// The command lines KernelSelf issues for prio 3 since boot.
const (
	kernDmesg   = "dmesg -r"
	kernCount   = "journalctl -k -b --no-pager -o cat"
	kernJSON    = "journalctl -k -b -q --no-pager -p 3 -o json --output-fields=PRIORITY,SYSLOG_FACILITY,MESSAGE"
	kernJSONOld = "journalctl -k -b -q --no-pager -p 3 -o json"
)

var errKernExit = errors.New("exit status 1")

// kernInstall puts the named tools on PATH and routes kernelRun to h.
func kernInstall(t *testing.T, h *kernHost, tools ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range tools {
		// Never executed; exits 99 if something does run it.
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	saved := kernelRun
	t.Cleanup(func() { kernelRun = saved })
	kernelRun = func(name string, args ...string) (string, string, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		h.calls = append(h.calls, line)
		a, ok := h.answers[line]
		if !ok {
			return "", "kernHost: no answer for: " + line, errKernExit
		}
		return a.out, a.stderr, a.err
	}
}

func (h *kernHost) ran(prefix string) int {
	n := 0
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

const kernJournalRecords = `{"PRIORITY":"3","SYSLOG_FACILITY":"0","MESSAGE":"EXT4-fs error (device vda1): ext4_lookup:1855: inode #2"}
{"PRIORITY":"3","SYSLOG_FACILITY":"0","MESSAGE":"EXT4-fs error (device vda1): ext4_lookup:1900: inode #9"}
{"PRIORITY":"3","SYSLOG_FACILITY":"1","MESSAGE":"NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus"}
`

// The journal is the source when it can be read: it still has what the ring
// buffer overwrote. dmesg is read as well, for the evidence that the ring
// wrapped; the counts are then said to be complete, because they are the
// journal's. A line a process wrote to /dev/kmsg is counted and flagged.
func TestKernelSelfReadsTheJournalAndReportsAWrappedRing(t *testing.T) {
	h := &kernHost{answers: map[string]kernAnswer{
		kernDmesg: {out: "<6>[ 5021.118000] usb 1-1: new device\n<3>[ 5030.000001] EXT4-fs error (device vda1): ext4_lookup:1855: inode #2\n continuation line\n"},
		kernCount: {out: "-- Boot 3f2a --\nline one\nline two\nline three\n\nline four\n"},
		kernJSON:  {out: kernJournalRecords},
	}}
	kernInstall(t, h, "dmesg", "journalctl", "sudo")

	r := KernelSelf(3, time.Time{}, false)
	if r.ErrorCode != "" || r.Source != "journal" || r.Via != "self" || r.Priority != "err" || r.Since != "boot" {
		t.Fatalf("report = %+v", r)
	}
	if r.Total != 3 || r.Injected != 1 || len(r.Groups) != 2 {
		t.Fatalf("total %d injected %d groups %+v, want 3, 1 and two groups", r.Total, r.Injected, r.Groups)
	}
	if g := r.Groups[0]; g.Count != 2 || g.Facility != "kern" || g.UserspaceInjected || g.Priority != "err" {
		t.Errorf("the kernel's own group = %+v", g)
	}
	if g := r.Groups[1]; g.Count != 1 || !g.UserspaceInjected || g.Facility != "user" {
		t.Errorf("the injected group = %+v", g)
	}
	if r.Ring == nil || !r.Ring.Readable || r.Ring.JournalLines != 4 || r.Ring.DmesgLines != 2 || r.Ring.DmesgFirstS < 5021 {
		t.Errorf("ring evidence = %+v, want 4 journal lines (the boot marker is not one) and 2 ring records from 5021 s", r.Ring)
	}
	if !r.RingWrapped {
		t.Error("a ring buffer whose oldest record is 5021 s after boot is not reported as wrapped")
	}
	notes := strings.Join(r.Notes, "\n")
	if !strings.Contains(notes, "come from the journal and are complete") {
		t.Errorf("with a journal the wrapped ring must not make the counts a lower bound: %q", notes)
	}
	if !strings.Contains(notes, "written to /dev/kmsg by a process") {
		t.Errorf("the injected line is not explained: %q", notes)
	}
	// The journal answered without complaint: nothing was run under sudo.
	if n := h.ran("sudo"); n != 0 {
		t.Errorf("sudo was run %d times with a readable journal: %q", n, h.calls)
	}
}

// --since and the priority reach the journal query as its own options.
func TestKernelSelfAsksTheJournalForThePriorityAndTheWindow(t *testing.T) {
	since := time.Unix(1764580000, 0)
	query := "journalctl -k -b -q --no-pager -p 4 -o json --output-fields=PRIORITY,SYSLOG_FACILITY,MESSAGE --since=@1764580000"
	h := &kernHost{answers: map[string]kernAnswer{
		kernDmesg: {out: "<4>[    0.000000] Linux version 6.8.0\n"},
		kernCount: {out: "Linux version 6.8.0\n"},
		query:     {out: `{"PRIORITY":"4","SYSLOG_FACILITY":"0","MESSAGE":"thermal: throttled"}` + "\n"},
	}}
	kernInstall(t, h, "dmesg", "journalctl")

	r := KernelSelf(4, since, true)
	if r.ErrorCode != "" || r.Total != 1 || r.Priority != "warning" || r.Since != "2025-12-01T09:06:40Z" {
		t.Fatalf("report = %+v (calls %q)", r, h.calls)
	}
	if r.RingWrapped {
		t.Error("a ring buffer that starts at boot and holds as much as the journal is reported as wrapped")
	}
}

// journalctl older than systemd 236 does not know --output-fields: the query
// is repeated without it, and the full records parse the same.
func TestKernelSelfRetriesWithoutOutputFieldsOnAnOldSystemd(t *testing.T) {
	h := &kernHost{answers: map[string]kernAnswer{
		kernDmesg:   {out: "<6>[    0.000000] Linux version 4.4\n"},
		kernCount:   {out: "Linux version 4.4\n"},
		kernJSON:    {stderr: "journalctl: unrecognized option '--output-fields=PRIORITY,SYSLOG_FACILITY,MESSAGE'", err: errKernExit},
		kernJSONOld: {out: kernJournalRecords},
	}}
	kernInstall(t, h, "dmesg", "journalctl")

	r := KernelSelf(3, time.Time{}, true)
	if r.ErrorCode != "" || r.Source != "journal" || r.Total != 3 {
		t.Fatalf("report = %+v (calls %q)", r, h.calls)
	}
}

// A user outside the journal's group is shown only its own journal, and
// journalctl says so on stderr. That answer is not a kernel log. With sudo
// allowed the same query runs again under `sudo -n` (never a prompt); with
// --no-sudo nothing is run under sudo and the report falls back to the ring
// buffer, saying that the journal was unreadable.
func TestKernelSelfEscalatesOnlyWhenTheJournalIsNotTheSystems(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads the system journal: there is nothing to escalate from")
	}
	const hint = "Hint: You are currently not seeing messages from other users and the system.\n"
	answers := func() map[string]kernAnswer {
		return map[string]kernAnswer{
			kernDmesg:              {out: "<3>[    0.400000] ring: one error\n<6>[    0.500000] ring: info\n"},
			kernCount:              {out: "", stderr: hint},
			"sudo -n " + kernCount: {out: "one\ntwo\nthree\n"},
			"sudo -n " + kernJSON:  {out: kernJournalRecords},
		}
	}

	h := &kernHost{answers: answers()}
	kernInstall(t, h, "dmesg", "journalctl", "sudo")
	r := KernelSelf(3, time.Time{}, false)
	if r.ErrorCode != "" || r.Source != "sudo-journal" || r.Total != 3 {
		t.Fatalf("with sudo allowed: %+v (calls %q)", r, h.calls)
	}
	for _, c := range h.calls {
		if strings.HasPrefix(c, "sudo ") && !strings.HasPrefix(c, "sudo -n ") {
			t.Errorf("sudo was run without -n: %q", c)
		}
	}
	// The unprivileged journal's content was never used as the answer.
	if h.ran(kernJSON) != 0 {
		t.Errorf("the user's own journal was queried for kernel errors: %q", h.calls)
	}

	h = &kernHost{answers: answers()}
	kernInstall(t, h, "dmesg", "journalctl", "sudo")
	r = KernelSelf(3, time.Time{}, true)
	if n := h.ran("sudo"); n != 0 {
		t.Fatalf("--no-sudo ran sudo %d times: %q", n, h.calls)
	}
	if r.ErrorCode != "" || r.Source != "dmesg" || r.Total != 1 {
		t.Fatalf("with --no-sudo: %+v, want the ring buffer's one error", r)
	}
	if notes := strings.Join(r.Notes, "\n"); !strings.Contains(notes, "journal unreadable") {
		t.Errorf("the report does not say the journal was unreadable: %q", notes)
	}

	// sudo -n refused (no passwordless sudo): the same honest fallback.
	h = &kernHost{answers: answers()}
	h.answers["sudo -n "+kernCount] = kernAnswer{stderr: "sudo: a password is required", err: errKernExit}
	kernInstall(t, h, "dmesg", "journalctl", "sudo")
	r = KernelSelf(3, time.Time{}, false)
	if r.Source != "dmesg" || r.Total != 1 || !strings.Contains(strings.Join(r.Notes, "\n"), "journal unreadable") {
		t.Fatalf("with sudo refused: %+v", r)
	}
}

// With no journal the ring buffer is the source, filtered here: only the
// asked priority and more severe. When it has wrapped, the counts are a
// lower bound and the report says so.
func TestKernelSelfFromTheRingBufferAlone(t *testing.T) {
	h := &kernHost{answers: map[string]kernAnswer{
		// <11> = facility 1 (user), level 3: a process wrote it.
		kernDmesg: {out: "<3>[  900.000000] nvme0: I/O error\n<4>[  901.000000] a warning\n<11>[  902.000000] injected by a process\n<6>[  903.000000] info\n<2>[  904.000000] critical thing\n"},
	}}
	kernInstall(t, h, "dmesg")

	r := KernelSelf(3, time.Time{}, true)
	if r.ErrorCode != "" || r.Source != "dmesg" {
		t.Fatalf("report = %+v", r)
	}
	if r.Total != 3 || r.Injected != 1 {
		t.Errorf("total %d injected %d, want the err, the crit and the injected err: 3 and 1 (%+v)", r.Total, r.Injected, r.Groups)
	}
	for _, g := range r.Groups {
		if strings.Contains(g.Sample, "warning") || strings.Contains(g.Sample, "info") {
			t.Errorf("a line below the asked priority was counted: %+v", g)
		}
	}
	if !r.RingWrapped || !strings.Contains(strings.Join(r.Notes, "\n"), "lower bound") {
		t.Errorf("a wrapped ring with no journal must be reported as a lower bound: wrapped=%v notes=%q", r.RingWrapped, r.Notes)
	}
}

// What could not be read is an error with a code, never a report of zero
// errors: a caller that only looks at the total must not take an unreadable
// kernel log for a clean machine.
func TestKernelSelfFailsClosedWhenNothingIsReadable(t *testing.T) {
	cases := map[string]struct {
		tools   []string
		answers map[string]kernAnswer
		reason  string
	}{
		"dmesg denied and the journal is the user's own": {
			tools: []string{"dmesg", "journalctl"},
			answers: map[string]kernAnswer{
				kernDmesg: {stderr: "dmesg: read kernel buffer failed: Operation not permitted", err: errKernExit},
				kernCount: {stderr: "No journal files were opened due to insufficient permissions."},
			},
			reason: "Operation not permitted",
		},
		"dmesg prints nothing and there is no journal": {
			tools:   []string{"dmesg"},
			answers: map[string]kernAnswer{kernDmesg: {out: "\n", err: errKernExit}},
			reason:  "dmesg not readable",
		},
		"journal query fails after its count worked and dmesg is denied": {
			tools: []string{"dmesg", "journalctl"},
			answers: map[string]kernAnswer{
				kernDmesg: {stderr: "dmesg: read kernel buffer failed: Operation not permitted", err: errKernExit},
				kernCount: {out: "one\ntwo\n"},
				kernJSON:  {stderr: "Failed to iterate through journal: Bad message", err: errKernExit},
			},
			reason: "Operation not permitted",
		},
		"neither tool exists": {tools: nil, answers: map[string]kernAnswer{}},
	}
	for name, tc := range cases {
		h := &kernHost{answers: tc.answers}
		kernInstall(t, h, tc.tools...)
		r := KernelSelf(3, time.Time{}, true)
		if r.ErrorCode != "kernel_log_unreadable" || r.Error == "" || r.Source != "none" {
			t.Errorf("%s: %+v, want error kernel_log_unreadable from source none", name, r)
		}
		if r.Total != 0 || len(r.Groups) != 0 || r.Groups == nil {
			t.Errorf("%s: an unreadable log reported groups: %+v", name, r.Groups)
		}
		if tc.reason != "" && !strings.Contains(r.Error+strings.Join(r.Notes, " ")+r.Ring.Note, tc.reason) {
			t.Errorf("%s: the report does not carry the reason %q: %+v ring %+v", name, tc.reason, r, r.Ring)
		}
		if n := h.ran("sudo"); n != 0 {
			t.Errorf("%s: --no-sudo ran sudo: %q", name, h.calls)
		}
	}
}
