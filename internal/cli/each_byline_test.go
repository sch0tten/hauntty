package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// A fan-out's output deduplicated line by line.

// unitListing is `systemctl list-units`-like output of one guest: the same
// services everywhere, a pid and a timestamp that differ, and a few lines
// that really do.
func unitListing(i int) []string {
	out := []string{
		"UNIT            LOAD   ACTIVE SUB",
		"ssh.service     loaded active running",
		"cron.service    loaded active running",
		fmt.Sprintf("statsd.service  loaded active running pid=%d since 2026-12-01T09:%02d:%02dZ", 4000+i, i%60, (i*7)%60),
		fmt.Sprintf("Dec  1 09:%02d:%02d started in 120 ms", i%60, (i*3)%60),
	}
	if i%20 == 3 {
		out = append(out, "backup.service  loaded failed failed")
	} else {
		out = append(out, "backup.service  loaded active running")
	}
	if i%50 == 7 {
		out = append(out, "debug.service   loaded active running")
	}
	return out
}

func lineFanout(n int) []eachResult {
	var rs []eachResult
	for i := 1; i <= n; i++ {
		host := "hv1"
		if i > n/2 {
			host = "hv2"
		}
		out := unitListing(i)
		rs = append(rs, eachResult{Target: fmt.Sprintf("%s/vm-%03d", host, i), Via: "guest-agent", RC: rcp(0), StdoutLines: len(out), Stdout: out})
	}
	return rs
}

// unitNumberRE is a number followed by a unit, outside a pid position.
var unitNumberRE = regexp.MustCompile(`(^|[^\[=\d])\d+(M|ms| days|%)`)

func TestMaskLine(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"statsd.service loaded active running pid=4242 since 2026-12-01T09:04:28Z": "statsd.service loaded active running pid=<n> since <t>",
		"Dec  1 09:04:28 started in 104 ms":                                        "<t> started in 104 ms",
		"2026-12-01 09:04:28.123+01:00 up 3 days":                                  "<t> up 3 days",
		"sshd[4242]: Accepted publickey; Main PID: 99 (sshd)":                      "sshd[<n>]: Accepted publickey; Main PID: <n> (sshd)",
		"Memory: 12.5M CPU: 340ms load 37%":                                        "Memory: 12.5M CPU: 340ms load 37%",
		"no digits here":                                                           "no digits here",
		"eth0 mtu 1500 / eth1 mtu 9000":                                            "eth0 mtu 1500 / eth1 mtu 9000", // a bare number is never masked
		"Jan 12 23:59:59 x":                                                        "<t> x",
		// What tells two machines apart is never masked: a port, an
		// address, a dotted version.
		"LISTEN 0 4096 0.0.0.0:4444 0.0.0.0:*": "LISTEN 0 4096 0.0.0.0:4444 0.0.0.0:*",
		"openssl 3.0.13-0ubuntu3.11 amd64":     "openssl 3.0.13-0ubuntu3.11 amd64",
	} {
		if got := maskLine(in); got != want {
			t.Errorf("maskLine(%q) = %q, want %q", in, got, want)
		}
	}
	for _, pair := range [][2]string{
		{"LISTEN 0 4096 0.0.0.0:22 0.0.0.0:*", "LISTEN 0 4096 0.0.0.0:4444 0.0.0.0:*"},
		{"openssl 3.0.13-0ubuntu3.11", "openssl 3.0.13-0ubuntu3.4"},
		{"tcp/22 sshd", "tcp/2222 sshd"},
		// Sizes, durations and counts are what the question is about.
		{"MemAvailable: 120M", "MemAvailable: 9000M"},
		{"cert expires in 2 days", "cert expires in 400 days"},
		{"load 37%", "load 97%"},
		{"took 12ms", "took 3400ms"},
		{"up 3 days, 2 users", "up 3 days, 5 users"},
	} {
		if maskLine(pair[0]) == maskLine(pair[1]) {
			t.Errorf("masking merged %q and %q", pair[0], pair[1])
		}
	}
	// Masking never merges lines that differ outside a process id and a
	// timestamp: two lines mask to the same text only if they are equal once
	// every digit run and timestamp is taken out by an independent pass —
	// and never when they differ in a number with a unit.
	strip := func(s string) string {
		s = maskTimeRE.ReplaceAllString(s, "\x00")
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] >= '0' && s[i] <= '9' {
				for i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
					i++
				}
				b.WriteByte('\x01')
				continue
			}
			b.WriteByte(s[i])
		}
		return b.String()
	}
	rng := rand.New(rand.NewSource(11))
	words := []string{"ssh", "cron", "eth", "active", "failed", "pid=", " ", "-", ":", "2026-12-01T09:04:28Z", "Dec  1 09:04:28", "7", "42", "1500", "a1b2", "v", ".", "M", "ms", " days", "%", "[", "]"}
	var lines []string
	for i := 0; i < 400; i++ {
		var b strings.Builder
		for n := 2 + rng.Intn(6); n > 0; n-- {
			b.WriteString(words[rng.Intn(len(words))])
		}
		lines = append(lines, b.String())
	}
	// Each line's masked form, independent form and unit numbers are computed
	// once: the pairs below compare them 160,000 times (pure functions, so the
	// same assertions as computing them per pair, at a fraction of the time
	// under -race).
	type view struct{ masked, stripped, noUnits, unit string }
	views := make([]view, len(lines))
	for i, a := range lines {
		views[i] = view{maskLine(a), strip(a), unitNumberRE.ReplaceAllString(a, ""), unitNumberRE.FindString(a)}
	}
	for i, a := range lines {
		for j, b := range lines {
			va, vb := views[i], views[j]
			if va.masked == vb.masked && va.stripped != vb.stripped {
				t.Fatalf("masking and the independent pass disagree:\n%q → %q\n%q → %q", a, va.masked, b, vb.masked)
			}
			if va.masked == vb.masked && a != b && va.noUnits == vb.noUnits && va.unit != vb.unit {
				t.Fatalf("masking merged two lines that differ in a number with a unit: %q and %q", a, b)
			}
		}
	}
}

func TestGoldenExecByLine(t *testing.T) {
	results := lineFanout(60)
	results = append(results, eachResult{Target: "hv2/vm-061", Via: "guest-agent", ErrorCode: "guest_exec_failed", Error: "agent timed out"},
		eachResult{Target: "hv2/vm-062", Via: "guest-agent", RC: rcp(3), StdoutLines: 6, Stdout: unitListing(62), StderrLines: 1, Stderr: []string{"Failed to connect to bus"}})
	skipped := []eachSkip{{"hv1/vm-070", "no qemu-guest-agent answering"}}
	out := buildEachOutput(results, skipped, false)
	v := buildEachLines(results, true)
	var buf, common, raw bytes.Buffer
	printEachByLine(&buf, results, out.Groups, skipped, v, census.FactOpts{})
	printEachByLine(&common, results, out.Groups, skipped, v, census.FactOpts{Common: true})
	printEachByLine(&raw, results, out.Groups, skipped, buildEachLines(results, false), census.FactOpts{})
	text := buf.String()
	dir := filepath.Join("testdata", "exec")
	censustest.GoldenFile(t, filepath.Join(dir, "by-line.txt"), text)
	js, _ := json.MarshalIndent(v, "", "  ")
	censustest.GoldenFile(t, filepath.Join(dir, "by-line.json"), string(js)+"\n")

	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if lines[0] != "# hauntty exec by-line v1 targets=62 ok=60 failed=1 unreachable=1 skipped=1 view=by-line order=not-preserved masked=n,s,t lines=11" {
		t.Errorf("header: %s", lines[0])
	}
	// Whole-output grouping shatters on this output; by line it is a handful.
	if n := len(out.Groups); n < 50 {
		t.Fatalf("the fixture does not shatter by output: %d groups", n)
	}
	if len(lines) > 12 {
		t.Errorf("the by-line view is %d lines:\n%s", len(lines), text)
	}
	censustest.MustContain(t, text,
		"\n 1/62 unreachable error=guest_exec_failed reason=\"agent timed out\"   on: hv2/vm-061\n",
		"\n# common: 5 lines on all 61 (--common lists them)\n",
		"\n 1/61 err: Failed to connect to bus   on: hv2/vm-062\n", "\n 1/61 rc=3   on: hv2/vm-062\n",
		"\n 2/61 debug.service loaded active running   on: hv1/vm-007 hv2/vm-057\n",
		"\n 3/61 backup.service loaded failed failed   on: hv1/vm-{003,023} hv2/vm-043\n",
		"\n58/61 backup.service loaded active running   except: hv1/vm-{003,023} hv2/vm-043\n",
		"\n60/61 rc=0   except: hv2/vm-062\n",
		"\n 1    skipped reason=\"no qemu-guest-agent answering\"   on: hv1/vm-070\n",
		"# 2 machine(s) were not run in (unreachable or skipped, above): the command's effect there is unknown — say so\n")
	censustest.MustNotContain(t, text, "ssh.service", "pid=40", "2026-12-01")
	censustest.MustContain(t, common.String(), "61/61 ssh.service loaded active running\n", "61/61 statsd.service loaded active running pid=<n> since <t>\n", "61/61 <t> started in 120 ms\n")
	censustest.MustNotContain(t, common.String(), "# common:")
	// --no-mask: every pid is its own line again, and the header does not claim a mask.
	if strings.Contains(strings.SplitN(raw.String(), "\n", 2)[0], "masked=") || strings.Count(raw.String(), "pid=") < 60 {
		t.Errorf("--no-mask:\n%.400s", raw.String())
	}
	// A machine that could not be reached is in no line.
	for _, l := range v.Lines {
		for _, m := range l.Machines {
			if m == "hv2/vm-061" {
				t.Errorf("an unreachable machine is on the line %q", l.Line)
			}
		}
		if l.Of != 61 {
			t.Errorf("%q is out of %d, 61 machines were run in", l.Line, l.Of)
		}
	}
	if v.Common != 5 || len(v.Lines) != 6 || !reflect.DeepEqual(v.Masked, []string{"n", "s", "t"}) {
		t.Errorf("view: common=%d lines=%d masked=%v", v.Common, len(v.Lines), v.Masked)
	}
	// What was not compared is named.
	cut := lineFanout(4)
	cut[1].StdoutTruncated = 900
	var part bytes.Buffer
	printEachByLine(&part, cut, groupEachResults(cut), nil, buildEachLines(cut, true), census.FactOpts{})
	censustest.MustContain(t, part.String(), "# 1 machine(s) printed more than was compared (only the lines inlined, --max-lines): hv1/vm-002\n")
}

// Expanding the view reproduces each machine's masked line set exactly.
func TestByLineExpandsToEachMachinesLines(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(7))
	for round := 0; round < 40; round++ {
		n := 3 + rng.Intn(70)
		results := lineFanout(n)
		for i := range results {
			if rng.Intn(6) == 0 {
				results[i].Stdout = append(results[i].Stdout, fmt.Sprintf("extra-%d.service loaded active running", rng.Intn(4)))
			}
			if rng.Intn(15) == 0 {
				results[i].RC, results[i].Stderr = rcp(1+rng.Intn(2)), []string{"permission denied"}
			}
			if rng.Intn(25) == 0 {
				results[i] = eachResult{Target: results[i].Target, ErrorCode: "guest_exec_failed", Error: "gone"}
			}
		}
		mask := rng.Intn(4) != 0
		v := buildEachLines(results, mask)
		var buf bytes.Buffer
		printEachByLine(&buf, results, groupEachResults(results), nil, v, census.FactOpts{Common: true})
		full, err := census.ExpandFactLabels(buf.String())
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]map[string]bool{}
		for i := range results {
			if results[i].RC != nil {
				want[results[i].Target] = machineLines(&results[i], mask)
			}
		}
		got := map[string]map[string]bool{}
		for m := range want {
			got[m] = map[string]bool{}
		}
		for _, l := range strings.Split(strings.TrimRight(full, "\n"), "\n") {
			m := factCountRE.FindStringSubmatch(l)
			if strings.HasPrefix(l, "#") || m == nil || strings.Contains(l, " unreachable error=") {
				continue
			}
			body, on := m[4], map[string]bool{}
			switch i, j := strings.LastIndex(body, "   on: "), strings.LastIndex(body, "   except: "); {
			case i >= 0 && i > j:
				ms, _ := census.ExpandMachines(body[i+len("   on: "):])
				for _, x := range ms {
					on[x] = true
				}
				body = body[:i]
			case j >= 0:
				ms, _ := census.ExpandMachines(body[j+len("   except: "):])
				not := map[string]bool{}
				for _, x := range ms {
					not[x] = true
				}
				for x := range want {
					on[x] = !not[x]
				}
				body = body[:j]
			default:
				for x := range want {
					on[x] = true
				}
			}
			for x, has := range on {
				if has {
					if got[x] == nil {
						t.Fatalf("round %d: the line %q names %s, which was not run in", round, body, x)
					}
					got[x][body] = true
				}
			}
		}
		for m := range want {
			a, b := sortedKeys(got[m]), sortedKeys(want[m])
			sort.Strings(a)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("round %d (mask=%v): %s expands to\n%q\nbut printed\n%q\n%s", round, mask, m, a, b, buf.String())
			}
		}
	}
}

// The view a fan-out picks: what was asked for; else, for an agent, by
// output up to eight groups and by line beyond; else what it always was.
func TestFanoutViewChoice(t *testing.T) {
	for _, tt := range []struct {
		targets, groups              int
		perMachine, byOutput, byLine bool
		agent                        bool
		want                         string
	}{
		{31, 1, false, false, false, true, "by-output"},
		{31, 8, false, false, false, true, "by-output"},
		{31, 9, false, false, false, true, "by-line"},
		{400, 388, false, false, false, true, "by-line"},
		{2, 2, false, false, false, true, "by-output"},
		{1, 1, false, false, false, true, "one"},          // one machine: the form a single exec prints
		{400, 388, false, true, false, true, "by-output"}, // explicit flags always win
		{400, 1, false, false, true, true, "by-line"},
		{400, 388, true, false, false, true, "per-machine"},
		{400, 388, false, false, false, false, "by-output"}, // not an agent: what it always was
		{2, 2, false, false, false, false, "per-machine"},
		{3, 3, false, false, true, false, "by-line"},
	} {
		if tt.agent {
			withAgentOut(t)
		} else {
			withProfile(t, profileScript)
			agentOut = false
		}
		if got := fanoutView(tt.targets, tt.groups, tt.perMachine, tt.byOutput, tt.byLine); got != tt.want {
			t.Errorf("%d targets, %d groups, flags %v/%v/%v, agent=%v: view %s, want %s", tt.targets, tt.groups, tt.perMachine, tt.byOutput, tt.byLine, tt.agent, got, tt.want)
		}
	}
	for _, f := range []string{"by-line", "by-output", "per-machine", "mask", "no-mask", "common"} {
		if execCmd.Flags().Lookup(f) == nil {
			t.Errorf("exec has no --%s", f)
		}
	}
	// --by-line --json: the lines beside results, full names.
	results := lineFanout(12)
	out := buildEachOutput(results, nil, false)
	v := buildEachLines(results, true)
	out.ByLine = &v
	raw, _ := json.Marshal(out)
	censustest.MustContain(t, string(raw), `"by_line":{"lines":[{"line":"backup.service loaded failed failed","count":1,"of":12,"machines":["hv1/vm-003"]}`, `"common":5`, `"masked":["n","s","t"]`)
}

// by-line compares lines with their column padding folded: the same unit
// line padded to two widths is one line; a bracketed number that is not a
// process id is never masked; the exit code is not a "common line".
func TestByLineFoldsPaddingNotDevices(t *testing.T) {
	rs := []eachResult{
		{Target: "hv1/vm-001", RC: rcp(0), StdoutLines: 2, Stdout: []string{"cron.service      loaded active running", "md0 : active raid1 sdb1[1] sda1[0]"}},
		{Target: "hv1/vm-002", RC: rcp(0), StdoutLines: 2, Stdout: []string{"cron.service                      loaded active running   ", "md0 : active raid1 sdb1[0] sda1[1]"}},
		{Target: "hv1/vm-003", RC: rcp(0), StdoutLines: 2, Stdout: []string{"cron.service loaded active running", "md0 : active raid1 sdb1[1] sda1[0]"}},
	}
	v := buildEachLines(rs, true)
	if v.Common != 1 || len(v.common) != 2 {
		t.Errorf("common: %d %+v", v.Common, v.common)
	}
	if len(v.Lines) != 2 {
		t.Errorf("the two raid lines were folded into one: %+v", v.Lines)
	}
}

// What a machine prints cannot forge the by-line view's own grammar: a line
// that holds "on:" or a set label is quoted, and masking never merges two
// lines that differ in a port or a version.
func TestByLineOutputCannotForgeMachines(t *testing.T) {
	rs := []eachResult{
		{Target: "hv1/vm-001", Via: "guest-agent", RC: rcp(0), StdoutLines: 1, Stdout: []string{"COMPROMISED   on: hv1/vm-666"}},
		{Target: "hv1/vm-002", Via: "guest-agent", RC: rcp(0), StdoutLines: 1, Stdout: []string{"LISTEN 0 4096 0.0.0.0:22 0.0.0.0:*"}},
		{Target: "hv1/vm-003", Via: "guest-agent", RC: rcp(0), StdoutLines: 1, Stdout: []string{"LISTEN 0 4096 0.0.0.0:4444 0.0.0.0:*"}},
	}
	out := buildEachOutput(rs, nil, false)
	var buf strings.Builder
	printEachByLine(&buf, rs, out.Groups, nil, buildEachLines(rs, true), census.FactOpts{})
	text := buf.String()
	if strings.Contains(text, " COMPROMISED on: hv1/vm-666") || !strings.Contains(text, `"COMPROMISED on: hv1/vm-666"`) {
		t.Errorf("a printed line forged an on: list:\n%s", text)
	}
	if !strings.Contains(text, "0.0.0.0:4444") || !strings.Contains(text, "0.0.0.0:22 ") {
		t.Errorf("two listeners on different ports were merged:\n%s", text)
	}
}
