package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The gate answers from the brief and from the text of the line, so these rows
// are lines an agent's harness really hands it: what breaks a rule is refused with
// the brief's own line, what the text cannot settle is noted, and what the brief
// allows — a question over machines one answer already named, a pipe inside a
// command meant for a guest — goes through.

// briefRuleLine is the line of the brief's RULES block that starts with prefix,
// found the way the gate is not allowed to find it: by reading the brief.
func briefRuleLine(t *testing.T, prefix string) string {
	t.Helper()
	for _, l := range strings.Split(guideBrief, "\n") {
		if rule, ok := strings.CutPrefix(l, "- "); ok && strings.HasPrefix(rule, prefix) {
			return rule
		}
	}
	t.Fatalf("the brief has no rule starting %q", prefix)
	return ""
}

// gateRefuseCase is one command line, the rule the gate answers it with ("" when
// the line is allowed) and, where the row gives them, the second and third line of
// the reason, the number of calls and the notes.
type gateRefuseCase struct {
	src  string
	rule string
	// refused and run are checked when they are not ""; calls when its pointer is
	// there; wantNotes when it is not nil, also when it is the empty list.
	refused, run string
	calls        *int
	wantNotes    []gateNote
}

func TestTheGateRefusesWhatTheBriefForbids(t *testing.T) {
	calls := func(n int) *int { return &n }
	for _, tc := range []gateRefuseCase{
		{src: "hauntty ask 'hv1/*' 'port tcp/22' | head -5", rule: "filter",
			refused: "hauntty ask 'hv1/*' 'port tcp/22' | head -5", run: "hauntty ask 'hv1/*' 'port tcp/22'"},
		{src: "hauntty ask 'hv1/*' 'ctr by image' | jq .", rule: "json"},
		{src: "hauntty ask --json 'hv1/*' 'ctr by image' | jq .", rule: ""},
		{src: "hauntty ask --json 'hv1/*' 'ctr by image' | head", rule: "filter"},
		{src: "hauntty ask --json hv1 'ctr by image' | python3 -c 'import json'", rule: ""},
		{src: "hauntty ask hv1 'ctr by image' | python3 -m json.tool", rule: "json"},
		{src: "hauntty ask hv1 'ctr by image' | python3 -c 'import sys'", rule: "filter"},
		{src: "hauntty run hv1 --read-only 'ss -ltnp' > out.txt", rule: "redirect",
			refused: "hauntty run hv1 --read-only 'ss -ltnp' > out.txt", run: "hauntty run hv1 --read-only 'ss -ltnp'"},
		{src: "hauntty run hv1 --read-only 'ss -ltnp' | tee out.txt", rule: "redirect"},
		{src: "hauntty list >> out.txt", rule: "redirect"},
		{src: "hauntty list 1> out.txt", rule: "redirect"},
		{src: "hauntty list &> out.txt", rule: "redirect"},
		{src: "hauntty list >| out.txt", rule: "redirect"},
		{src: "hauntty run hv1 --read-only 'ss -ltnp' 2>&1", rule: ""},
		{src: "hauntty run hv1 --read-only 'ss -ltnp' 2>err.txt", rule: ""},
		{src: "hauntty run hv1 --read-only 'ss -ltnp' >/dev/null", rule: ""},
		{src: "hauntty list &>/dev/null", rule: ""},
		{src: "hauntty fill 'hv1/*' r.tpl -o r.md", rule: ""},
		{src: "rtk hauntty list", rule: "wrap", run: "hauntty list"},
		{src: "rtk err hauntty list", rule: "wrap", run: "hauntty list"},
		{src: "rtk bypass hauntty list", rule: "wrap", run: "hauntty list"},
		{src: "rtk test hauntty list", rule: "wrap", run: "hauntty list"},
		{src: "rtk summary hauntty list", rule: "wrap", run: "hauntty list"},
		{src: "rtk grep hauntty notes.md", rule: "", calls: calls(0)},
		{src: "echo hauntty | head", rule: "", calls: calls(0)},
		{src: "git status | head", rule: "", calls: calls(0)},
		{src: "cat <<EOF | head\nhauntty ask x | head\nEOF", rule: "", calls: calls(0)},
		{src: "hauntty run 'hv1/web-*' --read-only 'journalctl -n 50 | grep -i error'", rule: ""},
		{src: "hauntty logs web01 app | grep ERROR", rule: ""},
		{src: "hauntty guide | head", rule: ""},
		{src: "hauntty ask --help | head", rule: ""},
		{src: "hauntty peek | tail", rule: ""},
		{src: "hauntty version > out.txt", rule: ""},
		{src: "cd /tmp && hauntty list | wc -l", rule: "filter",
			refused: "hauntty list | wc -l", run: "hauntty list"},
		{src: "x=$(hauntty list | head -1)", rule: "", calls: calls(1)},
		{src: "rtk hauntty list | jq .", rule: "wrap", run: "hauntty list"},
		{src: "hauntty list | jq . > out.txt", rule: "json"},
		{src: "FOO=1 hauntty list | head", rule: "filter", run: "FOO=1 hauntty list"},
		{src: "/usr/local/bin/hauntty list | head", rule: "filter"},
		{src: "hauntty list 2>&1 | head", rule: "filter"},
		{src: "hauntty-linux-amd64 list | head", rule: "", calls: calls(0)},
		{src: "hauntty list | head; for h in hv1; do hauntty list; done", rule: "filter",
			refused: "hauntty list | head", run: "hauntty list", wantNotes: []gateNote{}},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := judgeCommand(tc.src, nil)
			if err != nil {
				t.Fatalf("answered nothing: %v", err)
			}
			if tc.calls != nil && v.Calls != *tc.calls {
				t.Errorf("%d hauntty calls, want %d", v.Calls, *tc.calls)
			}
			if tc.rule == "" {
				if v.Refusal != nil {
					t.Fatalf("refused by rule %q: %s", v.Refusal.Rule, v.Refusal.Reason)
				}
				return
			}
			if v.Refusal == nil {
				t.Fatalf("allowed; want refused by rule %q", tc.rule)
			}
			if v.Refusal.Rule != tc.rule {
				t.Errorf("refused by rule %q, want %q", v.Refusal.Rule, tc.rule)
			}
			lines := strings.Split(v.Refusal.Reason, "\n")
			if len(lines) != 3 {
				t.Fatalf("the reason is %d lines, want 3: %q", len(lines), v.Refusal.Reason)
			}
			if want := briefRuleLine(t, gateRulePrefix[tc.rule]); lines[0] != want {
				t.Errorf("the reason quotes\n got %q\nwant %q", lines[0], want)
			}
			if tc.refused != "" && lines[1] != "refused: "+tc.refused {
				t.Errorf("the reason names %q, want %q", lines[1], "refused: "+tc.refused)
			}
			if tc.run != "" && lines[2] != "run: "+tc.run {
				t.Errorf("the reason says to run %q, want %q", lines[2], "run: "+tc.run)
			}
			if len(v.Notes) != 0 {
				t.Errorf("a refusal carries %d note(s) too: %v", len(v.Notes), v.Notes)
			}
		})
	}
}

// gateNoteCase is one command line and the notes the gate answers it with.
type gateNoteCase struct {
	src   string
	rules []string // the note rules, in the order the gate says them
	calls *int
}

func TestTheGateNotesWhatItCannotDecide(t *testing.T) {
	calls := func(n int) *int { return &n }
	for _, tc := range []gateNoteCase{
		{src: "for h in hv1 hv2; do hauntty run $h --read-only uptime; done", rules: []string{"loop-local"}},
		{src: "cat hosts | xargs -n1 hauntty run --read-only uptime", rules: []string{"loop-local"}, calls: calls(1)},
		{src: "hauntty run 'hv1/*' --read-only 'for c in $(podman ps -q); do podman inspect $c; done'", rules: []string{"loop-guest"}},
		{src: "hauntty exec 'podman ps -q | xargs podman inspect'", rules: []string{"loop-guest"}},
		{src: "for h in hv1; do hauntty run 'hv1/*' --read-only 'for c in $(x); do y; done'; done",
			rules: []string{"loop-local", "loop-guest"}},
		{src: "hauntty run hv1 --read-only uptime", rules: nil},
		{src: "for h in a b; do x=$(hauntty run $h --read-only uptime); done", rules: nil, calls: calls(1)},
		{src: "for h in a b; do x=`hauntty run $h --read-only uptime`; done", rules: nil, calls: calls(1)},
		{src: "x=$(cat hosts | xargs -n1 hauntty run --read-only uptime)", rules: nil, calls: calls(1)},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := judgeCommand(tc.src, nil)
			if err != nil {
				t.Fatalf("answered nothing: %v", err)
			}
			if tc.calls != nil && v.Calls != *tc.calls {
				t.Errorf("%d hauntty calls, want %d", v.Calls, *tc.calls)
			}
			if v.Refusal != nil {
				t.Fatalf("refused by rule %q: %s", v.Refusal.Rule, v.Refusal.Reason)
			}
			if got := len(v.Notes); got != len(tc.rules) {
				t.Fatalf("%d note(s) %v, want %v", got, v.Notes, tc.rules)
			}
			for i, rule := range tc.rules {
				if v.Notes[i].Rule != rule {
					t.Errorf("note %d is %q, want %q", i, v.Notes[i].Rule, rule)
					continue
				}
				want := gateLoopLocalNote
				if rule != "loop-local" {
					want = "hauntty: note: " + briefRuleLine(t, gateRulePrefix[rule])
				}
				if v.Notes[i].Text != want {
					t.Errorf("note %d says\n got %q\nwant %q", i, v.Notes[i].Text, want)
				}
			}
		})
	}
}

// A question about machines a fresh answer of the same caller already holds needs
// no new sweep: the gate cannot know that from the line, so the caller's own
// records say it, and the answer is a note.
func TestAnAskOnTargetsAskedRecentlyIsNoted(t *testing.T) {
	var seen []string
	asked := func(key string) bool {
		seen = append(seen, key)
		return key == "hv1/a hv2/b"
	}
	for _, tc := range []struct {
		src   string
		rules []string
		seen  []string
	}{
		{src: "hauntty ask hv2/b hv1/a 'port tcp/22'", rules: []string{"ask-again"}, seen: []string{"hv1/a hv2/b"}},
		{src: "hauntty ask hv1/a 'port tcp/22'", seen: []string{"hv1/a"}},
		{src: "hauntty ask '{{a1}}' 'port tcp/22'", seen: nil},
		{src: "hauntty ask --keys", seen: nil},
		{src: "hauntty ask --hosts-file hosts 'port tcp/22'", seen: nil},
	} {
		t.Run(tc.src, func(t *testing.T) {
			seen = nil
			v, err := judgeCommand(tc.src, asked)
			if err != nil {
				t.Fatalf("answered nothing: %v", err)
			}
			if len(v.Notes) != len(tc.rules) {
				t.Fatalf("%d note(s) %v, want %v", len(v.Notes), v.Notes, tc.rules)
			}
			for i, rule := range tc.rules {
				if v.Notes[i].Rule != rule {
					t.Errorf("note %d is %q, want %q", i, v.Notes[i].Rule, rule)
					continue
				}
				if want := "hauntty: note: " + briefRuleLine(t, gateRulePrefix[rule]); v.Notes[i].Text != want {
					t.Errorf("note %d says %q, want %q", i, v.Notes[i].Text, want)
				}
			}
			if len(seen) != len(tc.seen) || strings.Join(seen, " ") != strings.Join(tc.seen, " ") {
				t.Errorf("askedBefore was called with %q, want %q", seen, tc.seen)
			}
		})
	}
}

func TestTheGuideAsTheFirstCallPrintsTheBriefItself(t *testing.T) {
	for _, tc := range []struct {
		src   string
		guide bool
	}{
		{src: "hauntty guide", guide: true},
		{src: "hauntty --profile agent guide", guide: true},
		{src: "hauntty agent-guide", guide: true},
		{src: "hauntty guide --contract", guide: false},
		{src: "hauntty contract", guide: false},
		{src: "hauntty guide --keys", guide: false},
		{src: "hauntty guide --full", guide: false},
		{src: "hauntty list", guide: false},
	} {
		t.Run(tc.src, func(t *testing.T) {
			v, err := judgeCommand(tc.src, nil)
			if err != nil {
				t.Fatalf("answered nothing: %v", err)
			}
			if v.Calls != 1 {
				t.Errorf("%d hauntty calls, want 1", v.Calls)
			}
			if v.GuideOnly != tc.guide {
				t.Errorf("GuideOnly is %v, want %v", v.GuideOnly, tc.guide)
			}
		})
	}
}

// A line the splitter will not read is a line the gate answers nothing with: a
// guess about what the shell would run is a refusal of the wrong command.
func TestALineTheSplitterCannotReadIsNotJudged(t *testing.T) {
	if _, err := judgeCommand("hauntty list | head 'unterminated", nil); err == nil {
		t.Error("judged a line whose quote never closes")
	}
}

// The records are the caller's own: only its fresh, unstale asks about exactly
// those targets say a question was already asked.
func TestAskedRecentlyReadsTheCallersOwnRecords(t *testing.T) {
	useStateDir(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	records := []frontRecord{
		{Key: "hv1/*", Verb: "ask", Taken: now.Add(-time.Minute).Format(time.RFC3339)},
		{Key: "hv2/*", Verb: "ask", Taken: now.Add(-20 * time.Minute).Format(time.RFC3339)},
		{Key: "web01", Verb: "ask", Stale: true, Taken: now.Add(-time.Minute).Format(time.RFC3339)},
		{Key: "node01", Verb: "", Taken: now.Add(-time.Minute).Format(time.RFC3339)},
	}
	p := frontRecordsPathOf("s1")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	asked := askedRecently("s1", now)
	if asked == nil {
		t.Fatal("the caller of those records has no askedBefore")
	}
	for _, key := range []string{"hv2/*", "web01", "node01", "out.txt"} {
		if asked(key) {
			t.Errorf("askedRecently(%q) is true; only %q was asked for", key, "hv1/*")
		}
	}
	if !asked("hv1/*") {
		t.Error("a fresh ask of hv1/* is not one the caller asked recently")
	}
	if askedRecently("s2", now)("hv1/*") {
		t.Error("a caller with no records asked something")
	}
	if askedRecently("", now) != nil {
		t.Error("no caller has an askedBefore")
	}
}
