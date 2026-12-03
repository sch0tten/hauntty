package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
)

// The agent writes references, the tool writes the names.

// fillCensus saves a synthetic census (60 guests on hv1/hv2, two of them
// not read) and makes it the last one.
func fillCensus(t *testing.T) (flat string, doc census.Doc) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	doc = synthDoc(30, false)
	flat, err := saveCensus("x-hv1+x-hv2", doc, censustest.MustTime(t, "2026-12-01T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	rememberLastCensus(flat, "x-hv1+x-hv2", []string{"x-hv1", "x-hv2"}, doc, true)
	return flat, doc
}

func mustCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, stderr, err := runCLI(t, args...)
	if err != nil {
		t.Fatalf("hauntty %s: %v\n%s", strings.Join(args, " "), err, stderr)
	}
	return out
}

// answerOf evaluates one query the way --ask does, with no handle involved.
func answerOf(t *testing.T, doc census.Doc, query string) census.AskAnswer {
	t.Helper()
	q, err := census.ParseAsk(query)
	if err != nil {
		t.Fatal(err)
	}
	res, err := census.RunAsks([]*census.AskQuery{q}, doc, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return res.Asks[0]
}

func TestAnswersAreNamedAndTheNamesLast(t *testing.T) {
	flat, _ := fillCensus(t)
	out := mustCLI(t, "inventory", "--from", flat, "--ask", "not port tcp/22", "--ask", "ctr by image")
	censustest.MustContain(t, out, "# [a1] not port tcp/22   level=guests read=58 unread=2   total=2 on 2\n 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n",
		"# [a2] ctr by image   level=guests read=58 unread=2   total=44 on 29\n[a2.1] 19/58 ctr image=registry.test/front:2.1 ", "\n[a2.4]  5/58 ctr image=registry.test/worker:1.0.3 ")
	// A single-line answer is its handle: no sub-handle is printed for it.
	censustest.MustNotContain(t, out, "[a1.1]")
	// Every answer printed is a new name: a handle names what ITS output
	// printed, so the same question asked again is another handle.
	out = mustCLI(t, "inventory", "--from", "last", "--max-age", "99999h", "--ask", "count ctr>=3", "--ask", "not port tcp/22")
	censustest.MustContain(t, out, "# [a3] count ctr>=3 ", "# [a4] not port tcp/22 ")
	// --json carries the handle.
	censustest.MustContain(t, mustCLI(t, "inventory", "--from", flat, "--ask", "count ctr>=3", "--json"), `"handle":"a5"`)
	// The digest's labels are a display device of one output: never a handle.
	censustest.MustContain(t, mustCLI(t, "inventory", "--from", flat), "[S1] ")
	listed := mustCLI(t, "inventory", "--handles")
	censustest.MustContain(t, listed, "a1 level=guests not port tcp/22   age=", "a2 level=guests ctr by image   age=", "a5 level=guests count ctr>=3   age=")
	censustest.MustNotContain(t, listed, "S1")
	// Another caller's handles are not yours: neither listed nor resolved.
	t.Setenv("HAUNTTY_CALLER", "somebody-else")
	if l := mustCLI(t, "inventory", "--handles"); strings.Contains(l, "a1 ") {
		t.Errorf("another caller lists a1:\n%s", l)
	}
	in := filepath.Join(t.TempDir(), "t.md")
	_ = os.WriteFile(in, []byte("{{a1}}\n"), 0o644)
	if _, _, err := runCLI(t, "fill", "--check", in); err == nil || !strings.Contains(err.Error(), "made by another caller") {
		t.Errorf("another caller's handle resolved: %v", err)
	}
}

// Two calls at once never print the same handle: numbers are allocated
// under a lock, and each record keeps its own answer.
func TestHandleNumbersAreNeverShared(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const n = 24
	got := make([]string, 2*n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			res := census.AskResult{Taken: "2026-12-01T09:00:00Z", Asks: []census.AskAnswer{{Query: fmt.Sprintf("port tcp/%d", i), Level: "all"}}}
			nameAnswers(&res, "", nil, nil)
			got[i] = res.Asks[0].Handle
		}(i)
		go func(i int) {
			defer wg.Done()
			got[n+i] = recordProof(changeRecord{Query: fmt.Sprintf("q%d", i)}, "2026-12-01T09:00:00Z", nil)
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, h := range got {
		if h == "" || seen[h] {
			t.Fatalf("handle %d is %q: empty or printed twice (%v)", i, h, got)
		}
		seen[h] = true
	}
	// And each resolves to its own answer, not to another call's.
	for i := 0; i < n; i++ {
		rec, ok := findHandle(got[i])
		if !ok || rec.Answer == nil || rec.Answer.Query != fmt.Sprintf("port tcp/%d", i) {
			t.Errorf("%s resolves to %+v", got[i], rec.Answer)
		}
	}
}

// Every handle kind, written by reference, is what the lists copied in by
// hand would be — byte for byte.
func TestFillWritesTheReportByReference(t *testing.T) {
	flat, doc := fillCensus(t)
	mustCLI(t, "inventory", "--from", flat, "--ask", "not port tcp/22", "--ask", "ctr by image", "--ask", "port user!=root ctr=")
	noSSH, byImage, pub := answerOf(t, doc, "not port tcp/22"), answerOf(t, doc, "ctr by image"), answerOf(t, doc, "port user!=root ctr=")
	tpl := `# Fleet report
No ssh ({{a1.count}} of {{a1.of}}): {{a1}}
Not read: {{a1.u}} ({{a1.u.count}})
As printed: {{ a1.line }}
front runs on {{a2.1.count}}: {{a2.1}}
queue: {{a2.2.line}}
Any image: {{a2.count}} machines
Unexplained listeners on {{a3.count}} machines; {{a3.2.count}} have statsd.
Kernel errors: {{ask.count: count kerr>0}} of {{ask.of: count kerr>0}} — {{ask: count kerr>0}}
Plain text with one { brace } and {{nothing-like-a-handle
`
	anyImage := map[string]bool{}
	for _, l := range byImage.Answers {
		for _, m := range l.Machines {
			anyImage[m] = true
		}
	}
	kerr := answerOf(t, doc, "count kerr>0")
	kerrSet := map[string]bool{}
	for _, l := range kerr.Answers {
		for _, m := range l.Machines {
			kerrSet[m] = true
		}
	}
	kerrMachines := sortedKeys(kerrSet)
	if len(kerr.Answers) == 1 {
		kerrMachines = kerr.Answers[0].Machines
	}
	n := strconv.Itoa
	want := "# Fleet report\n" +
		"No ssh (2 of 58): " + strings.Join(noSSH.Answers[0].Machines, ", ") + "\n" +
		"Not read: " + strings.Join(noSSH.Unread, ", ") + " (2)\n" +
		"As printed: 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n" +
		"front runs on " + n(byImage.Answers[0].Count) + ": " + strings.Join(byImage.Answers[0].Machines, ", ") + "\n" +
		"queue: " + n(byImage.Answers[1].Count) + "/58 " + byImage.Answers[1].Fact + census.AskListed(byImage.Answers[1], census.FactOpts{}) + "\n" +
		"Any image: " + n(len(anyImage)) + " machines\n" +
		"Unexplained listeners on " + n(pub.Total.Count) + " machines; " + n(pub.Answers[1].Count) + " have statsd.\n" +
		"Kernel errors: " + n(len(kerrMachines)) + " of 58 — " + strings.Join(kerrMachines, ", ") + "\n" +
		"Plain text with one { brace } and {{nothing-like-a-handle\n"
	dir := t.TempDir()
	in, out := filepath.Join(dir, "answer.md"), filepath.Join(dir, "report.md")
	if err := os.WriteFile(in, []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	said := mustCLI(t, "fill", "--names", "full", in, "-o", out)
	got, _ := os.ReadFile(out)
	if string(got) != want {
		t.Errorf("the report written by reference differs from the one with the lists copied in:\n--- by reference\n%s--- copied\n%s", got, want)
	}
	if said != "filled 15 references, "+n(len(want))+" bytes → "+out+"\n" {
		t.Errorf("fill said %q", said)
	}
	// The same call returns the same bytes.
	mustCLI(t, "fill", "--names", "full", "--from", flat, in, "-o", out+".2")
	if again, _ := os.ReadFile(out + ".2"); string(again) != want {
		t.Error("a second fill of the same template is not byte-identical")
	}
	// Names: short drops the host part only when every machine shares it;
	// folded is what the tool prints.
	for form, wantLine := range map[string]string{
		"short":  "No ssh (2 of 58): hv1/vm-008, hv2/vm-046\n",
		"full":   "No ssh (2 of 58): hv1/vm-008, hv2/vm-046\n",
		"folded": "No ssh (2 of 58): hv1/vm-008 hv2/vm-046\n",
	} {
		stdout := mustCLI(t, "fill", "--names", form, in)
		censustest.MustContain(t, stdout, wantLine)
		if form == "folded" {
			censustest.MustContain(t, stdout, "front runs on 19: hv1/vm-{003,006,")
		}
	}
	one := filepath.Join(dir, "one.md")
	_ = os.WriteFile(one, []byte("{{ask: port tcp/7070 level-is-not-a-token}}"), 0o644)
	if got := writeNames([]string{"hv1/vm-005", "hv1/vm-016"}, "short"); got != "vm-005, vm-016" {
		t.Errorf("short names of one host = %q", got)
	}
	if got := writeNames([]string{"hv1/vm-005", "hv2/vm-038"}, "short"); got != "hv1/vm-005, hv2/vm-038" {
		t.Errorf("short names across hosts = %q (the host part is what tells them apart)", got)
	}
	if got := writeNames([]string{"hv1", "hv2"}, "short"); got != "hv1, hv2" {
		t.Errorf("short names of hosts = %q", got)
	}
	if _, _, err := runCLI(t, "fill", "--names", "tiny", in); err == nil || !strings.Contains(err.Error(), "one of short, full, folded") {
		t.Errorf("--names tiny: %v", err)
	}
}

// {{ask: q}} is the --ask answer: the same line, the same machines.
func TestFillAskEqualsTheAskAnswer(t *testing.T) {
	flat, _ := fillCensus(t)
	dir := t.TempDir()
	for _, q := range []string{"not port tcp/22", "count ctr>=3", "port tcp/7070", "unit state=failed by name", "pkg zlib1g version<1:1.3.dfsg+really1.3.1-1", "port tcp/1"} {
		asked := mustCLI(t, "inventory", "--from", flat, "--ask", q)
		in := filepath.Join(dir, "t.md")
		_ = os.WriteFile(in, []byte("{{ask.line: "+q+"}}\nunread: {{ask.u.count: "+q+"}}   {{ask.u: "+q+"}}\n"), 0o644)
		filled := mustCLI(t, "fill", "--from", flat, "--names", "folded", in)
		lines := strings.Split(filled, "\n")
		if !strings.Contains(asked, "\n"+strings.TrimSpace(lines[0])+"\n") && !strings.Contains(asked, "\n "+strings.TrimSpace(lines[0])+"\n") {
			t.Errorf("{{ask.line: %s}} = %q, which is not a line of\n%s", q, lines[0], asked)
		}
		if !strings.Contains(asked, "] "+lines[1]+"   (not checked: say so)\n") {
			t.Errorf("{{ask.u: %s}} = %q, not the unread line of\n%s", q, lines[1], asked)
		}
	}
}

// One reference that cannot be resolved fails the whole fill: its line is
// named and nothing is written.
func TestFillFailsClosed(t *testing.T) {
	flat, _ := fillCensus(t)
	mustCLI(t, "inventory", "--from", flat, "--ask", "not port tcp/22")
	dir := t.TempDir()
	in, out := filepath.Join(dir, "answer.md"), filepath.Join(dir, "report.md")
	for name, tt := range map[string]struct{ tpl, want string }{
		"unknown handle":  {"ok {{a1}}\nbad {{a7}}\n", "line 2: {{a7}}: no such handle"},
		"a set label":     {"x\ny\n{{S3}}\n", "line 3: {{S3}}: not a reference"},
		"a table row":     {"{{r2.count}}\n", "line 1: {{r2.count}}: not a reference"},
		"a changed label": {"{{d1}}\n", "line 1: {{d1}}: not a reference"},
		"query error":     {"{{a1.count}}\n\n{{ask: count ctr>=many}}\n", "line 3: "},
		"unknown kind":    {"{{ask: socket tcp/22}}\n", "line 1: "},
		"not a form":      {"{{a1.machines}}\n", `line 1: {{a1.machines}}: "machines" is not a form`},
		"no such line":    {"{{a1.3}}\n", "line 1: {{a1.3}}: the answer has 1 line(s), there is no line 3"},
		"not collected":   {"{{ask: pkg openssl}}\n", "line 1: "},
		"two bad lines":   {"{{a8}}\n{{a1}}\n{{a9}}\n", "2 of 3 references cannot be filled, so nothing was written:\n  line 1: {{a8}}"},
	} {
		if err := os.WriteFile(in, []byte(tt.tpl), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"fill", "--from", flat, in, "-o", out}, {"fill", "--from", flat, "--check", in}, {"fill", "--from", flat, in}} {
			stdout, _, err := runCLI(t, args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Errorf("%s (%v): error = %v, want it to contain %q", name, args[1:], err, tt.want)
			}
			if stdout != "" {
				t.Errorf("%s: a failed fill printed %q", name, stdout)
			}
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("%s: a failed fill wrote %s", name, out)
		}
	}
	// --check validates and writes nothing.
	_ = os.WriteFile(in, []byte("{{a1}} {{a1.u}}\n"), 0o644)
	if got := mustCLI(t, "fill", "--check", in, "-o", out); got != "checked 2 references: all resolve (nothing written)\n" {
		t.Errorf("--check said %q", got)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("--check wrote the report")
	}
	// No census at all: said, with the call that takes one.
	t.Setenv("HOME", t.TempDir())
	_ = os.WriteFile(in, []byte("{{ask: port tcp/22}}\n"), 0o644)
	if _, _, err := runCLI(t, "fill", in); err == nil || !strings.Contains(err.Error(), "no census is saved to answer it from") {
		t.Errorf("fill with no census: %v", err)
	}
}

// The "not read" forms of a report name every machine the answer could not
// say anything about: not read at all, not read above, and not read for the
// part asked — with the count, and on the Markdown block.
func TestFillUnreadFormsNameEveryUnreadMachine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	a := census.AskAnswer{Query: "not pkg zlib1g", Level: "guests", Read: 5, Unread: []string{"hv1/vm-009"},
		UnreadWhy: []census.AskNotRead{{Area: "no qemu-guest-agent answering", Machines: []string{"hv1/vm-009"}}},
		NotRead:   []census.AskNotRead{{Area: "packages", Machines: []string{"hv2/vm-004"}}},
		Answers:   []census.AskLine{{Fact: "not pkg zlib1g", Count: 0, Of: 5}}}
	res := census.AskResult{Taken: time.Now().UTC().Format(time.RFC3339), Asks: []census.AskAnswer{a}}
	nameAnswers(&res, "", nil, nil)
	h := res.Asks[0].Handle
	in := filepath.Join(t.TempDir(), "t.md")
	_ = os.WriteFile(in, []byte("{{"+h+".u}}|{{"+h+".u.count}}|{{"+h+".md}}\n"), 0o644)
	got := mustCLI(t, "fill", "--names", "full", in)
	want := "hv1/vm-009, hv2/vm-004|2|**0 of 5**\n\nNot checked (not read, so not known to be clean): **2**: `hv1/vm-009, hv2/vm-004`\n"
	if got != want {
		t.Errorf("unread forms:\n%q\nwant\n%q", got, want)
	}
	// A variant: only the part asked was not read, nothing else.
	a.Unread, a.UnreadWhy = nil, nil
	res = census.AskResult{Taken: time.Now().UTC().Format(time.RFC3339), Asks: []census.AskAnswer{a}}
	nameAnswers(&res, "", nil, nil)
	h = res.Asks[0].Handle
	_ = os.WriteFile(in, []byte("{{"+h+".u.count}} {{"+h+".u}}\n"), 0o644)
	if got := mustCLI(t, "fill", "--names", "full", in); got != "1 hv2/vm-004\n" {
		t.Errorf("a machine whose packages were not read is missing from .u: %q", got)
	}
}

// A filled report replaces a symlink at its path instead of writing
// through it.
func TestReportReplacesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere")
	_ = os.WriteFile(target, []byte("keep"), 0o644)
	link := filepath.Join(dir, "report.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeReport(link, []byte("filled")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Errorf("the report was written through a symlink: %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink != 0 {
		t.Error("the symlink is still there")
	}
}
