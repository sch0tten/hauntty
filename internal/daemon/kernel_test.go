package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// ------------------------------------------------------------------ kernel

func TestNormalizeKernelMessage(t *testing.T) {
	cases := map[string]string{
		"NVRM: GPU 0000:c1:00.0: RmInitAdapter failed! (0x22:0x38:852)":        "NVRM: GPU <pci>: RmInitAdapter failed! (<hex>:<hex>:<n>)",
		"NVRM: Xid (PCI:0000:01:00): 79, pid=1234, GPU has fallen off the bus": "NVRM: Xid (PCI:<n>:<n>:<n>): <n>, pid=<n>, GPU has fallen off the bus",
		"EXT4-fs error (device vdb1): ext4_validate_block_bitmap:421: comm x":  "EXT<n>-fs error (device vdb<n>): ext<n>_validate_block_bitmap:<n>: comm x",
	}
	for in, want := range cases {
		if got := NormalizeKernelMessage(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKernelAggregationFlagsInjected(t *testing.T) {
	journal := `{"__REALTIME_TIMESTAMP":"1764550000000000","PRIORITY":"3","SYSLOG_FACILITY":"0","MESSAGE":"vfio-pci 0000:c1:00.0: retry 1"}
{"__REALTIME_TIMESTAMP":"1764550005000000","PRIORITY":"3","SYSLOG_FACILITY":"0","MESSAGE":"vfio-pci 0000:c1:00.0: retry 2"}
{"__REALTIME_TIMESTAMP":"1764550001000000","PRIORITY":"2","SYSLOG_FACILITY":"0","MESSAGE":"vfio-pci 0000:c2:00.0: retry 9"}
{"__REALTIME_TIMESTAMP":"1764550009000000","PRIORITY":"3","SYSLOG_FACILITY":"1","MESSAGE":"NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus"}
{"__REALTIME_TIMESTAMP":"1764550010000000","PRIORITY":"3","SYSLOG_FACILITY":"0","MESSAGE":[104,105]}`
	lines := parseJournalJSON(journal)
	if len(lines) != 5 || lines[4].msg != "hi" {
		t.Fatalf("lines = %+v", lines)
	}
	agg := newKernelAgg()
	for _, l := range lines {
		agg.add(l)
	}
	r := &protocol.KernelReport{}
	agg.fill(r)
	if r.Total != 5 || r.Injected != 1 || len(r.Groups) != 3 {
		t.Fatalf("report = %+v", r)
	}
	g := r.Groups[0]
	if g.Count != 3 || g.Priority != "crit" || g.Facility != "kern" || g.UserspaceInjected ||
		g.First != "2025-12-01T00:46:40Z" || g.Last != "2025-12-01T00:46:45Z" {
		t.Errorf("flood group = %+v", g)
	}
	var inj *protocol.KernelGroup
	for i := range r.Groups {
		if r.Groups[i].UserspaceInjected {
			inj = &r.Groups[i]
		}
	}
	if inj == nil || inj.Facility != "user" || !strings.Contains(inj.Sample, "Xid") {
		t.Errorf("injected Xid not flagged: %+v", r.Groups)
	}
}

func TestParseDmesgRawAndRingWrap(t *testing.T) {
	out := "<6>[  412.000001] late line\n<3>[  413.5] mlx5 0000:01:00.0: error 5\n<11>[  414.0] fake from user\ncontinuation\n"
	lines, first, n := parseDmesgRaw(out, time.Unix(1000, 0))
	if n != 3 || first != 412.000001 || lines[1].prio != 3 || lines[1].fac != 0 || lines[2].fac != 1 || lines[2].prio != 3 {
		t.Fatalf("n=%d first=%v lines=%+v", n, first, lines)
	}
	if !lines[1].at.Equal(time.Unix(1413, 500000000)) {
		t.Errorf("dmesg time = %v", lines[1].at)
	}
	if !ringWrapped(&protocol.KernelRing{Readable: true, DmesgFirstS: first, DmesgLines: 3}) {
		t.Error("a ring whose oldest record is 412 s after boot has wrapped")
	}
	if !ringWrapped(&protocol.KernelRing{Readable: true, DmesgLines: 322, JournalLines: 4800}) {
		t.Error("322 dmesg lines vs 4,800 in the journal is a wrapped ring")
	}
	if ringWrapped(&protocol.KernelRing{Readable: true, DmesgLines: 900, JournalLines: 950}) ||
		ringWrapped(&protocol.KernelRing{Readable: false, DmesgFirstS: 500}) {
		t.Error("false positive")
	}
}

func TestParsePriorityAndSince(t *testing.T) {
	for in, want := range map[string]int{"": 3, "err": 3, "error": 3, "warning": 4, "warn": 4, "0": 0, "crit": 2} {
		if got, err := ParsePriority(in); err != nil || got != want {
			t.Errorf("ParsePriority(%q) = %d, %v", in, got, err)
		}
	}
	if _, err := ParsePriority("loud"); err == nil {
		t.Error("bad priority accepted")
	}
	now := time.Unix(100000, 0)
	if s, _ := ParseSince("boot", now); !s.IsZero() {
		t.Error("boot must be zero time")
	}
	if s, _ := ParseSince("2d", now); !s.Equal(now.Add(-48 * time.Hour)) {
		t.Errorf("2d = %v", s)
	}
	if s, _ := ParseSince("90m", now); !s.Equal(now.Add(-90 * time.Minute)) {
		t.Errorf("90m = %v", s)
	}
	if _, err := ParseSince("yesterday", now); err == nil {
		t.Error("bad since accepted")
	}
}

func TestParseKernelShell(t *testing.T) {
	out := "R 4800 322 3411.2 1\nS journal\nT 3812 2\n" +
		"G 3800\t3\t0\t1764550000000000\t1764553600000000\tNVRM: GPU <pci>: retry <n>\tNVRM: GPU 0000:c1:00.0: retry 7\n" +
		"G 2\t3\t1\t1764550000000000\t1764550000000000\tNVRM: Xid (PCI:<n>:<n>:<n>): <n>\tNVRM: Xid (PCI:0000:01:00): 79\n"
	r, err := ParseKernelShell(out, 3, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != "journal-shell" || r.Total != 3812 || r.Injected != 2 || !r.RingWrapped || len(r.Groups) != 2 {
		t.Fatalf("report = %+v", r)
	}
	if r.Groups[0].Count != 3800 || r.Groups[0].Priority != "err" || r.Groups[0].Last != "2025-12-01T01:46:40Z" {
		t.Errorf("group0 = %+v", r.Groups[0])
	}
	if !r.Groups[1].UserspaceInjected || r.Groups[1].Facility != "user" {
		t.Errorf("group1 = %+v", r.Groups[1])
	}
	if _, err := ParseKernelShell("bash: awk: not found", 3, time.Time{}); err == nil {
		t.Error("garbage accepted")
	}
	none, _ := ParseKernelShell("R 0 0 0 0\nS none\n", 3, time.Time{})
	if none.ErrorCode != "kernel_log_unreadable" {
		t.Errorf("none = %+v", none)
	}
}

// fakeKernelTools puts journalctl / dmesg (and optionally awk) stand-ins
// first on PATH and runs KernelShellScript under /bin/sh.
func runKernelShellWith(t *testing.T, export []byte, exportFails, awkFails bool) *protocol.KernelReport {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "export.bin"), export, 0o644); err != nil {
		t.Fatal(err)
	}
	exportCmd := `cat "` + filepath.Join(dir, "export.bin") + `"`
	if exportFails {
		exportCmd = "exit 1"
	}
	fakes := map[string]string{
		"journalctl": `#!/bin/sh
case "$*" in *"-o cat"*) printf 'a\nb\nc\n'; exit 0;; esac
` + exportCmd + "\n",
		"dmesg": "#!/bin/sh\nexit 1\n",
	}
	if awkFails {
		fakes["awk"] = "#!/bin/sh\nexit 2\n"
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", "-c", KernelShellScript(3, time.Time{}))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	out, _ := cmd.CombinedOutput()
	r, err := ParseKernelShell(string(out), 3, time.Time{})
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, out)
	}
	return r
}

// The sh fallback reported a failed read as clean — both
// export attempts failing gave "T 0 0", a failing awk gave no T line and the
// parser did not require one; a binary MESSAGE holding newlines split one
// entry into fragments counted as prio-6 errors.
func TestKernelShellFailsClosed(t *testing.T) {
	t.Parallel()
	if r := runKernelShellWith(t, nil, true, false); r.ErrorCode != "kernel_query_failed" || !strings.Contains(r.Error, "export failed") {
		t.Errorf("export failure read as %+v", r)
	}
	if r := runKernelShellWith(t, nil, false, true); r.ErrorCode != "kernel_query_failed" {
		t.Errorf("awk failure read as %+v", r)
	}
	// One text entry and one binary entry whose length bytes hold a newline
	// and whose payload holds a blank line: two entries, nothing else.
	var b []byte
	b = append(b, "__REALTIME_TIMESTAMP=1764550000000000\nPRIORITY=3\nSYSLOG_FACILITY=0\nMESSAGE=NVRM: Xid 79\n\n"...)
	b = append(b, "__REALTIME_TIMESTAMP=1764550000000001\nPRIORITY=3\nSYSLOG_FACILITY=0\nMESSAGE\n"...)
	b = append(b, 0x0a, 0, 0, 0, 0, 0, 0, 0)
	b = append(b, "abc\n\nSYSLOG_FACILITY=3\nfragment\n\n"...)
	r := runKernelShellWith(t, b, false, false)
	if r.ErrorCode != "" || r.Total != 2 || r.Injected != 0 {
		t.Fatalf("binary message split the entry: %+v", r)
	}
	for _, g := range r.Groups {
		if g.Priority != "err" || g.UserspaceInjected {
			t.Errorf("fragment counted as a line: %+v", g)
		}
	}
	// The parser alone: a journal/dmesg source with no T line is not clean.
	if r, _ := ParseKernelShell("R 3 0 0 0\nS journal\n", 3, time.Time{}); r == nil || r.ErrorCode != "kernel_query_failed" {
		t.Errorf("missing T accepted: %+v", r)
	}
	if r, _ := ParseKernelShell("R 3 0 0 0\nS journal\nF journalctl -o export failed\n", 3, time.Time{}); r == nil || r.ErrorCode != "kernel_query_failed" {
		t.Errorf("F line accepted: %+v", r)
	}
}

// In the dmesg branch AR captured awk's
// status, not dmesg's, so a second `dmesg -r` that failed still read "T 0 0"
// (clean). The read failing is an F line; a read that works is still clean.
func TestKernelShellDmesgReadFailure(t *testing.T) {
	t.Parallel()
	run := func(failFrom int) *protocol.KernelReport {
		dir := t.TempDir()
		cnt := filepath.Join(dir, "n")
		fakes := map[string]string{
			// No journal lines: the dmesg branch is taken.
			"journalctl": "#!/bin/sh\nexit 0\n",
			"dmesg": `#!/bin/sh
n=$(cat "` + cnt + `" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "` + cnt + `"
[ "$n" -ge ` + strconv.Itoa(failFrom) + ` ] && exit 1
printf '<3>[    1.000000] nvme0: timeout\n'
`,
		}
		for name, body := range fakes {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/sh", "-c", KernelShellScript(3, time.Time{}))
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, _ := cmd.CombinedOutput()
		r, err := ParseKernelShell(string(out), 3, time.Time{})
		if err != nil {
			t.Fatalf("parse: %v\n%s", err, out)
		}
		return r
	}
	// Calls: probe, count, first timestamp, then the read (4th) fails.
	if r := run(4); r.ErrorCode != "kernel_query_failed" || !strings.Contains(r.Error, "dmesg -r failed") {
		t.Errorf("a failed dmesg read was reported as %+v", r)
	}
	if r := run(100); r.ErrorCode != "" || r.Total != 1 || r.Source != "dmesg-shell" {
		t.Errorf("a working dmesg read: %+v", r)
	}
}
