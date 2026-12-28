package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// The harness gate as the harness sees it: one JSON event in, at most one JSON
// answer out, and an exit code that never blames the agent. Which answer a line
// deserves is decided in gaterules.go and remembered in gatestate.go; what these
// rows hold is the answer itself — the brief once per session, the brief's own
// words in a refusal, nothing at all where the gate cannot decide.

// hookRun answers one hook event as the harness asks for it: the JSON on stdin,
// now, and what came back on stdout ("" is an answer, and the commonest one).
func hookRun(t *testing.T, harness, stdin string) string {
	t.Helper()
	var out bytes.Buffer
	runHook(harness, strings.NewReader(stdin), &out, time.Now())
	return out.String()
}

// preTool is the event of a harness about to let its agent run one shell command
// in the session with that id.
func preTool(id, command string) string {
	var ev hookEvent
	ev.SessionID, ev.Event, ev.Tool = id, hookPreToolUse, hookBashTool
	ev.Input.Command = command
	raw, _ := json.Marshal(ev) // words and ids: this never fails
	return string(raw)
}

// sessionStart is the event of a session's context beginning again, from that
// source.
func sessionStart(id, source string) string {
	var ev hookEvent
	ev.SessionID, ev.Event, ev.Source = id, hookSessionStart, source
	raw, _ := json.Marshal(ev)
	return string(raw)
}

// hookAnswerOf is an answer's body. An empty answer has nothing in it, which is
// what failing open looks like from the harness's side.
func hookAnswerOf(t *testing.T, out string) hookOutput {
	t.Helper()
	if out == "" {
		return hookOutput{}
	}
	var ans hookAnswer
	if err := json.Unmarshal([]byte(out), &ans); err != nil {
		t.Fatalf("the answer is not one JSON object:\n%s\n%v", out, err)
	}
	return ans.Output
}

// expectedBrief is what `hauntty --profile agent guide` prints: the text a
// session is handed the first time it calls hauntty.
func expectedBrief(t *testing.T) string {
	t.Helper()
	savedP, savedW := activeProfile, activeProfileWhy
	t.Cleanup(func() { activeProfile, activeProfileWhy = savedP, savedW })
	activeProfile, activeProfileWhy = profileAgent, "--profile"
	return withLocalGuide(renderGuide(false), io.Discard)
}

// gateLogLines is the gate log as it was written, one line per answer.
func gateLogLines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDirOf(t), gateLogName))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// gateRows is the gate log read the way an operator reads it: one row per line.
func gateRows(t *testing.T) []map[string]any {
	t.Helper()
	lines := gateLogLines(t)
	rows := make([]map[string]any, 0, len(lines))
	for _, l := range lines {
		row := map[string]any{}
		if err := json.Unmarshal([]byte(l), &row); err != nil {
			t.Fatalf("a line of the gate log is not a JSON object:\n%s\n%v", l, err)
		}
		rows = append(rows, row)
	}
	return rows
}

// snip is the start of a long text, so that a failure about the brief stays
// readable: the whole brief in a message says nothing more than that it differs.
func snip(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

// mustSayNothing fails when the gate answered where it should have stayed quiet.
func mustSayNothing(t *testing.T, out string) {
	t.Helper()
	if out != "" {
		t.Errorf("the gate answered where it should have said nothing: %s", snip(out))
	}
}

// A session is handed the brief once, on the call that first uses hauntty: as
// context to read, without a decision about the command, which was allowed. Its
// record says it had it, and another session claims one of its own.
func TestTheFirstHaunttyCallOfASessionBringsTheBrief(t *testing.T) {
	useStateDir(t)
	brief := expectedBrief(t)
	out := hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list"))
	ans := hookAnswerOf(t, out)
	if ans.AdditionalContext != brief {
		t.Errorf("the first call was handed %q, want the guide's own text (%d bytes)", snip(ans.AdditionalContext), len(brief))
	}
	if ans.PermissionDecision != "" {
		t.Errorf("the first call was answered with a decision %q too: %s", ans.PermissionDecision, snip(out))
	}
	rec := mustRecordPath(t, "s1")
	fi, err := os.Lstat(rec)
	if err != nil {
		t.Fatalf("the delivery left no record: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("the record is %04o, want 0600", perm)
	}
	mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list")))
	if got := hookAnswerOf(t, hookRun(t, hookHarnessClaude, preTool("s2", "hauntty list"))).AdditionalContext; got != brief {
		t.Errorf("a second session was handed %q, want the brief again", snip(got))
	}
	if off := guideOffer(time.Now()); off != "" {
		t.Errorf("after the brief was delivered the guide is still offered: %q", off)
	}
}

// A session whose first call prints the brief itself is not handed it again: the
// record is claimed all the same, because the agent has the rules in front of it.
func TestTheGuideAsTheFirstCallIsNotAnsweredWithTheBrief(t *testing.T) {
	useStateDir(t)
	mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty guide")))
	if _, err := os.Lstat(mustRecordPath(t, "s1")); err != nil {
		t.Errorf("the call that prints the brief itself claimed no record, so the next call brings it: %v", err)
	}
	mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list")))
}

// A refusal quotes the brief and, on the call that first uses hauntty, brings
// the brief with it: the agent that broke a rule on its first command reads the
// rules then and there. Later refusals are the three lines alone.
func TestARefusedFirstCallCarriesTheRuleAndTheBrief(t *testing.T) {
	useStateDir(t)
	brief := expectedBrief(t)
	rule := briefRuleLine(t, gateRulePrefix["filter"])
	out := hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list | head"))
	ans := hookAnswerOf(t, out)
	if ans.PermissionDecision != hookDeny {
		t.Fatalf("a call that cut the output was answered %s, want it denied", snip(out))
	}
	got, withBrief, ok := strings.Cut(ans.PermissionDecisionReason, "\n\n")
	if !ok {
		t.Fatalf("the reason carries no brief after the rule:\n%s", snip(ans.PermissionDecisionReason))
	}
	want := rule + "\nrefused: hauntty list | head\nrun: hauntty list"
	if got != want {
		t.Errorf("the refusal is\n%s\nwant\n%s", got, want)
	}
	if withBrief != brief {
		t.Errorf("after the rule the reason carries %q, want the brief", snip(withBrief))
	}
	if first := strings.Split(ans.PermissionDecisionReason, "\n")[0]; first != rule {
		t.Errorf("the reason opens with %q, want the brief's rule %q", first, rule)
	}
	mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list")))
	out = hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list | head"))
	if ans = hookAnswerOf(t, out); ans.PermissionDecision != hookDeny {
		t.Fatalf("the same line was answered %s twice, want it denied both times", snip(out))
	}
	if n := len(strings.Split(ans.PermissionDecisionReason, "\n")); n != 3 {
		t.Errorf("a refusal of a session that had the brief is %d lines, want three:\n%s", n, ans.PermissionDecisionReason)
	}
}

// After the first call the gate answers rules and notes only: the rule quoted
// with the pipeline that broke it, an output read as JSON that was asked for as
// JSON, an output sent to a file, and a loop the gate cannot settle from text.
func TestRefusalsAndNotesAfterTheFirstCall(t *testing.T) {
	useStateDir(t)
	hookRun(t, hookHarnessClaude, preTool("s1", "hauntty version")) // the session has had its brief

	out := hookRun(t, hookHarnessClaude, preTool("s1", "hauntty ask 'hv1/*' 'port tcp/22' | head -5"))
	ans := hookAnswerOf(t, out)
	if ans.PermissionDecision != hookDeny {
		t.Fatalf("a question cut with head was answered %s, want it denied", snip(out))
	}
	lines := strings.Split(ans.PermissionDecisionReason, "\n")
	if len(lines) != 3 {
		t.Fatalf("the reason is %d lines, want three:\n%s", len(lines), ans.PermissionDecisionReason)
	}
	if want := "refused: hauntty ask 'hv1/*' 'port tcp/22' | head -5"; lines[1] != want {
		t.Errorf("the reason names %q, want %q", lines[1], want)
	}
	if want := "run: hauntty ask 'hv1/*' 'port tcp/22'"; lines[2] != want {
		t.Errorf("the reason says to run %q, want %q", lines[2], want)
	}
	mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty ask --json 'hv1/*' 'ctr by image' | jq .")))

	out = hookRun(t, hookHarnessClaude, preTool("s1", "hauntty run hv1 --read-only 'ss -ltnp' > out.txt"))
	ans = hookAnswerOf(t, out)
	if ans.PermissionDecision != hookDeny {
		t.Fatalf("an output sent to a file was answered %s, want it denied", snip(out))
	}
	if want := briefRuleLine(t, gateRulePrefix["redirect"]); strings.Split(ans.PermissionDecisionReason, "\n")[0] != want {
		t.Errorf("the reason opens with %q, want %q", strings.Split(ans.PermissionDecisionReason, "\n")[0], want)
	}

	out = hookRun(t, hookHarnessClaude, preTool("s1", "for h in hv1 hv2; do hauntty run $h --read-only uptime; done"))
	ans = hookAnswerOf(t, out)
	if ans.AdditionalContext != gateLoopLocalNote {
		t.Errorf("a local loop was noted with %q, want %q", ans.AdditionalContext, gateLoopLocalNote)
	}
	if strings.Contains(out, `"permissionDecision"`) {
		t.Errorf("a note is allowed and decided too, so it is no note at all: %s", snip(out))
	}
}

// The harness compacted a session's context or cleared it: what of the brief was
// in it is gone, so its record goes and the next call brings the brief again. A
// session that only started had nothing to forget.
func TestACompactionOrAClearForgetsTheBrief(t *testing.T) {
	useStateDir(t)
	brief := expectedBrief(t)
	deliver := func(id string) {
		t.Helper()
		if got := hookAnswerOf(t, hookRun(t, hookHarnessClaude, preTool(id, "hauntty list"))).AdditionalContext; got != brief {
			t.Fatalf("%s was handed %q, want the brief", id, snip(got))
		}
	}
	rec := func(id string) {
		t.Helper()
		if _, err := os.Lstat(mustRecordPath(t, id)); err != nil {
			t.Errorf("%s has no record: %v", id, err)
		}
	}
	for _, source := range []string{"compact", "clear"} {
		deliver("s1") // the second round's delivery is the call after the first forget
		mustSayNothing(t, hookRun(t, hookHarnessClaude, sessionStart("s1", source)))
		if _, err := os.Lstat(mustRecordPath(t, "s1")); !os.IsNotExist(err) {
			t.Errorf("after a %s the record of s1 is still there: %v", source, err)
		}
	}
	deliver("s1") // and the call after the clear brings it too
	deliver("s2")
	for _, source := range []string{"startup", "resume"} {
		mustSayNothing(t, hookRun(t, hookHarnessClaude, sessionStart("s2", source)))
		rec("s2")
		mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s2", "hauntty list")))
	}
}

// The brief the gate hands out is what `hauntty guide` prints, the site's own
// rules at the end of it and all: an agent reads one text, not two.
func TestTheBriefCarriesTheSiteAddendum(t *testing.T) {
	useStateDir(t)
	const site = "- Site rule: ask ops first.\n"
	writeLocalGuide(t, site, 0o600)
	brief := expectedBrief(t)
	if !strings.HasSuffix(brief, site) {
		t.Error("the guide's own text does not end with the site's rule")
	}
	got := hookAnswerOf(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list"))).AdditionalContext
	if got != brief {
		t.Errorf("the gate delivered %q, want the guide's own text", snip(got))
	}
	if !strings.HasSuffix(got, site) {
		t.Errorf("what the gate delivered does not end with the site's rule: %q", snip(got))
	}
}

// Where the gate cannot decide, it says nothing: an answer of its own that is
// wrong costs the agent a command it meant to run, and a hook that misbehaves
// costs it its shell. What needs no session to decide still gets said.
func TestTheHookFailsOpen(t *testing.T) {
	useStateDir(t)
	for _, tc := range []struct{ what, stdin string }{
		{"no event at all", ""},
		{"an event that is not JSON", "not json"},
		{"a line the splitter will not read", preTool("s1", "hauntty list | head 'unterminated")},
		{"an event of another kind", `{"session_id":"s1","hook_event_name":"Stop"}`},
		{"a tool that is not a shell command", strings.Replace(preTool("s1", "hauntty list"), `"tool_name":"Bash"`, `"tool_name":"Read"`, 1)},
		{"an event larger than the gate reads", strings.Repeat(" ", hookStdinMax+1)},
	} {
		t.Run(tc.what, func(t *testing.T) {
			mustSayNothing(t, hookRun(t, hookHarnessClaude, tc.stdin))
		})
	}
	if out := hookRun(t, "codex", preTool("s1", "hauntty list")); out != "" {
		t.Errorf("a harness the gate does not know was answered: %s", snip(out))
	}
	// A refusal needs no session: what it quotes is the line, not who sent it.
	// What it cannot know is whether the brief went already, so it sends none.
	out := hookRun(t, hookHarnessClaude, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"hauntty list | head"}}`)
	ans := hookAnswerOf(t, out)
	if ans.PermissionDecision != hookDeny {
		t.Errorf("a call with no session id was answered %s, want it denied anyway", snip(out))
	}
	if n := len(strings.Split(ans.PermissionDecisionReason, "\n")); n != 3 {
		t.Errorf("its reason is %d lines, want the three of the rule:\n%s", n, ans.PermissionDecisionReason)
	}
	// And with nowhere to remember anything, nothing is answered.
	t.Run("with no state directory to write to", func(t *testing.T) {
		dir := stateDirOf(t)
		if os.Geteuid() == 0 {
			t.Skip("running as root: no directory is closed to root")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		mustSayNothing(t, hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list")))
	})
}

// The log is what an operator has of a gate they never see: one row per answer,
// and never the command, its arguments or its targets, which are the agent's
// business and often a token of someone else's session.
func TestTheGateLogHoldsNoCommandText(t *testing.T) {
	useStateDir(t)
	hookRun(t, hookHarnessClaude, preTool("s1", "hauntty ask 'hv1/*' 'port tcp/22' | head -5")) // refused, with the brief
	hookRun(t, hookHarnessClaude, preTool("s1", "for h in hv1 hv2; do hauntty run $h --read-only uptime; done"))
	hookRun(t, hookHarnessClaude, sessionStart("s1", "compact"))
	hookRun(t, hookHarnessClaude, "not json")

	rows := gateRows(t)
	if len(rows) != 5 {
		t.Fatalf("the log has %d row(s):\n%s", len(rows), strings.Join(gateLogLines(t), "\n"))
	}
	want := []struct{ action, rule, detail string }{
		{"refused", "filter", ""},
		{"brief", "", ""},
		{"noted", "loop-local", ""},
		{"forgot", "", ""},
		{"error", "", "stdin"},
	}
	for i, w := range want {
		row := rows[i]
		if row["action"] != w.action {
			t.Errorf("row %d is %v, want action %q", i+1, row["action"], w.action)
		}
		for key, value := range map[string]string{"rule": w.rule, "detail": w.detail} {
			if value == "" {
				if _, ok := row[key]; ok {
					t.Errorf("row %d says %s, want it left out", i+1, key)
				}
				continue
			}
			if row[key] != value {
				t.Errorf("row %d says %s %v, want %q", i+1, key, row[key], value)
			}
		}
		if i == len(want)-1 {
			continue // the row of an event that never parsed can name no session
		}
		if row["caller"] != "s1" || row["harness"] != hookHarnessClaude {
			t.Errorf("row %d is %v, want the session and the harness named", i+1, row)
		}
	}
	fi, err := os.Lstat(filepath.Join(stateDirOf(t), gateLogName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("the gate log is %04o, want 0600", perm)
	}
	for _, line := range gateLogLines(t) {
		for _, word := range []string{"hv1", "head", "port", "hauntty ask"} {
			if strings.Contains(line, word) {
				t.Errorf("the log repeats %q, which is the agent's: %s", word, line)
			}
		}
		keys := []string{`"ts":`, `"caller":`, `"harness":`, `"event":`, `"action":`}
		for _, key := range []string{`"rule":`, `"detail":`} {
			if strings.Contains(line, key) {
				keys = append(keys, key)
			}
		}
		at := 0
		for _, key := range keys {
			i := strings.Index(line, key)
			if i < at {
				t.Errorf("the keys of %s are not %s in this order", line, strings.Join(keys, " "))
			}
			at = i + 1
		}
	}
}

// The harness reads a handful of keys and nothing else: an answer with another
// one is a command the harness runs that nobody judged, or a context a model
// never asked for.
func TestNoAnswerHasAKeyOtherThanTheThreeShapes(t *testing.T) {
	useStateDir(t)
	allowed := map[string]bool{"hookEventName": true, "permissionDecision": true, "permissionDecisionReason": true, "additionalContext": true}
	answers := []string{
		hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list")),
		hookRun(t, hookHarnessClaude, preTool("s1", "hauntty list | head")),
		hookRun(t, hookHarnessClaude, preTool("s2", "for h in hv1 hv2; do hauntty run $h --read-only uptime; done")),
		hookRun(t, hookHarnessClaude, preTool("s2", "hauntty run hv1 --read-only 'ss -ltnp' > out.txt")),
	}
	for _, out := range answers {
		if out == "" {
			continue
		}
		var top map[string]any
		if err := json.Unmarshal([]byte(out), &top); err != nil {
			t.Fatalf("the answer is not one JSON object:\n%s\n%v", out, err)
		}
		if len(top) != 1 {
			t.Errorf("the answer has more than the one key of its own: %s", snip(out))
		}
		inner, ok := top["hookSpecificOutput"].(map[string]any)
		if !ok {
			t.Fatalf("the answer has no hookSpecificOutput: %s", snip(out))
		}
		for key := range inner {
			if !allowed[key] {
				t.Errorf("the answer carries %s, which no harness reads: %s", key, snip(out))
			}
		}
		if strings.Contains(out, "updatedInput") {
			t.Errorf("the answer rewrites the agent's command: %s", snip(out))
		}
	}
}

// The stanza is what the operator puts in the harness's own configuration; it is
// printed and never written there, and asking for it reads nothing, so it cannot
// block on a stdin nobody is writing to.
func TestPrintSettingsIsTheStanzaToRegister(t *testing.T) {
	useStateDir(t)
	stdout, stderr, err := runCLI(t, "hook", hookHarnessClaude, "--print-settings")
	if err != nil {
		t.Fatalf("printing the stanza failed: %v", err)
	}
	if stdout != hookClaudeSettings {
		t.Errorf("printed\n%s\nwant\n%s", stdout, hookClaudeSettings)
	}
	if !json.Valid([]byte(stdout)) {
		t.Errorf("the stanza is not JSON: %s", stdout)
	}
	if stderr != "" {
		t.Errorf("printing the stanza wrote on stderr: %s", stderr)
	}
	stdout, stderr, err = runCLI(t, "hook", "codex")
	if err != nil {
		t.Fatalf("a hook of another harness returned %v, want none", err)
	}
	if stdout != "" || stderr != "" {
		t.Errorf("a hook of another harness said %q on stdout and %q on stderr", stdout, stderr)
	}
	if keys := hookKeysOf(t, stdout); len(keys) != 0 {
		t.Errorf("it answered %v too", keys)
	}
}

// hookKeysOf is the top-level keys of an answer, sorted: an empty answer has
// none, and that is what a harness that gets nothing reads.
func hookKeysOf(t *testing.T, out string) []string {
	t.Helper()
	if out == "" {
		return nil
	}
	var top map[string]any
	if err := json.Unmarshal([]byte(out), &top); err != nil {
		t.Fatalf("the answer is not one JSON object:\n%s\n%v", out, err)
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
