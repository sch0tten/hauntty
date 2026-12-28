package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The budget is of the brief this build embeds, which is what renderGuide
// returns. A site's addendum (guide_local.go) is appended after it by the
// command and is the site's to keep short: it is not measured here, and
// TestBriefBudgetIsOfTheEmbeddedBrief holds renderGuide to ignoring it.
// briefLimit is the brief's budget in bytes, as rendered with a release's
// version string: it is read on every turn of every agent that carries it,
// so it is a hard limit, and everything else is in --contract. It was 3,072
// until the rules of 0.11.4 (cut or filter, one call per kind,
// the keys card, a change with a handle and --verify, the report with fill,
// secrets) took the brief past it; the bytes went to rules, not prose.
const briefLimit = 3584

// renderBriefAsReleased is the brief with the longest version string and
// profile line a release prints it with.
func renderBriefAsReleased(t *testing.T) string {
	savedV, savedC, savedD, savedW := Version, Commit, BuildDate, activeProfileWhy
	t.Cleanup(func() { Version, Commit, BuildDate, activeProfileWhy = savedV, savedC, savedD, savedW })
	Version, Commit, BuildDate, activeProfileWhy = "v0.11.4-123-g0123abc", "0123abc", "2026-12-01T00:00:00Z", "stdout is not a terminal"
	return renderGuide(false)
}

func TestBriefGuideBudget(t *testing.T) {
	brief := renderBriefAsReleased(t)
	if n := len(brief); n > briefLimit {
		t.Fatalf("brief guide is %d bytes; hard max %d", n, briefLimit)
	}
	for _, must := range []string{
		// the flow: ask and run with targets, one question, a report by
		// reference, a change with its proof, what changed
		"THE FLOW", "hauntty ask '", "hauntty run '", "--read-only", "--once", "--change", "--verify",
		"hauntty fill '", "{{a1}}", "{{a1.md}}", "{{a1.u}}", "{{c1.proof}}", "{{ask: ", "hauntty changed",
		"hv1/*", "hv1/web-*", "hv1/vm-{001-050}", "{003-005}", "[S3]", "--dry-run",
		// what an answer says, and what it does not
		"QUESTION → QUERY", "not port tcp/22", "count ctr>=3", "by image", "version<", "`ctr=`", "[u1] unread", "machines read",
		// the rules in capitals (TestBriefRulesAreConsistentWithTheBuild holds them one by one)
		"NEVER CUT OR FILTER", "NEVER REDIRECT", "NEVER WRITE A PARSER", "ALWAYS PUT EVERY QUESTION IN ONE", "NEVER LOOP ONE COMMAND PER ITEM",
		"NEVER COUNT AN UNREAD", "ALWAYS SEND A CHANGE WITH A HANDLE", "ALWAYS WRITE THE REPORT WITH", "NEVER PUT A SECRET",
		"DO NOT PARSE JSON UNLESS YOU ASKED FOR IT", "24 KiB", "`rc=`", "`next:`", "guide --contract", "ask --keys", "20 s", "{{c1}}",
		// what the question line counts (ask v2: matched of read), and the handles of a line and of the unread block
		"11 of 29 read", "{{a3.2}}", "[u1]", "not reused"} {
		if !strings.Contains(brief, must) {
			t.Errorf("brief guide does not mention %q", must)
		}
	}
	// "Count before you read (wc -l, grep -c)" is gone: with a bounded output
	// it is wrong, and it was the advice that caused the redirect.
	for _, gone := range []string{"wc -l", "grep -c", "Count before", "count first"} {
		if strings.Contains(brief, gone) {
			t.Errorf("the brief still says %q", gone)
		}
	}
	// The embedded contract is printed whole, in two parts: its intro, then
	// (after the generated contents block) everything from its first section.
	contract := renderGuide(true)
	intro, sections, ok := strings.Cut(guideContract, "\n## ")
	if !ok || !strings.Contains(contract, intro) || !strings.Contains(contract, "## "+sections) || !strings.Contains(contract, "hauntty guide --full") {
		t.Error("--contract must print the full contract")
	}
}

func TestGuidesTeachTheOneLiner(t *testing.T) {
	// The brief does not teach the collection flags (a question collects
	// what it needs), so this is the contract's to say.
	for name, text := range map[string]string{"contract": guideContract} {
		for _, must := range []string{"--guests", "--vm-match", "--deploy", "--kernel", "--pkg", "--unit", "--guest-parallel"} {
			if !strings.Contains(text, must) {
				t.Errorf("the %s guide does not mention %s", name, must)
			}
		}
	}
	if !strings.Contains(guideContract, "inventory --each A,B --guests --vm-match 'qa-*' --deploy") {
		t.Error("the contract must show the one-liner")
	}
}

// The sizes the help of `hauntty guide` states are the sizes of what it
// prints, within 3%: an agent decides from them what to read. A change that
// moves a guide further than that changes the stated number with it.
func TestGuideHelpStatesTheRealSizes(t *testing.T) {
	full, err := os.ReadFile(filepath.Join("..", "..", "docs", "agent-guide.md"))
	if err != nil {
		t.Fatal(err)
	}
	for flag, size := range map[string]int{"--contract": len(renderGuide(true)), "--full": len(full)} {
		m := regexp.MustCompile(`hauntty guide ` + flag + `\s.*\(~(\d+) KiB`).FindStringSubmatch(guideCmd.Long)
		if m == nil {
			t.Errorf("the help states no size for %s", flag)
			continue
		}
		stated, _ := strconv.Atoi(m[1])
		if real := float64(size) / 1024; float64(stated) < real*0.97 || float64(stated) > real*1.03 {
			t.Errorf("the help says %s is ~%d KiB; it is %.0f KiB", flag, stated, real)
		}
	}
	if !strings.Contains(guideCmd.Long, "(~3.5 KiB)") || len(renderBriefAsReleased(t)) > briefLimit {
		t.Error("the help's size of the brief")
	}
	// The agent guide's own table of the three texts states the same sizes.
	m := regexp.MustCompile("\\| `hauntty guide --contract` \\| about (\\d+) KiB \\|").FindSubmatch(full)
	if m == nil {
		t.Fatal("docs/agent-guide.md states no size for --contract")
	}
	stated, _ := strconv.Atoi(string(m[1]))
	if real := float64(len(renderGuide(true))) / 1024; float64(stated) < real*0.97 || float64(stated) > real*1.03 {
		t.Errorf("docs/agent-guide.md says --contract is about %d KiB; it is %.0f KiB", stated, real)
	}
	if !strings.Contains(string(full), "| `hauntty guide` | 3.5 KiB |") {
		t.Error("docs/agent-guide.md's size of the brief")
	}
}
