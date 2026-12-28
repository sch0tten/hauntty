package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/spf13/pflag"
)

// The guide: one known good flow, as commands.

// The brief's known good flow is commands an agent will run as written:
// every command in it is a verb of this build whose flags parse, its
// targets read as targets and its queries as queries, and every query of
// the question → query table parses.
func TestBriefKnownGoodFlowParses(t *testing.T) {
	var spans []string
	for i, part := range strings.Split(guideBrief, "`") {
		if i%2 == 1 {
			spans = append(spans, part)
		}
	}
	queries := map[string]bool{}
	verbs := map[string]bool{}
	for _, sp := range spans {
		if !strings.HasPrefix(sp, "hauntty ") || strings.Contains(sp, "<") {
			continue
		}
		words := censustest.ShellWords(sp)
		c, rest, err := rootCmd.Find(words[1:])
		if err != nil || c == rootCmd {
			t.Errorf("the brief shows %q, which is no verb of this build", sp)
			continue
		}
		verbs[c.Name()] = true
		fs := c.Flags()
		restore := snapshotFlags(c)
		if err := fs.Parse(rest); err != nil {
			t.Errorf("the brief's %q does not parse: %v", sp, err)
			restore()
			continue
		}
		args := fs.Args()
		restore()
		if len(words) < 3 {
			continue // the verb named in a sentence, not a call
		}
		switch c.Name() {
		case "ask":
			if slices.Contains(rest, "--keys") {
				continue // the card: no target, no question
			}
			targets, qs := splitTargetsAndQueries(args)
			if len(targets) == 0 || len(qs) == 0 {
				t.Errorf("%q: targets %v, questions %v", sp, targets, qs)
			}
			if _, err := parseTargets(targets, nil); err != nil {
				t.Errorf("%q: %v", sp, err)
			}
			for _, q := range qs {
				queries[q] = true
			}
		case "run":
			if len(args) < 2 {
				t.Errorf("%q: run takes targets and one command", sp)
			}
		case "fill":
			if len(args) < 2 {
				t.Errorf("%q: fill with targets takes them and a template", sp)
			}
		}
	}
	for _, v := range []string{"ask", "run", "fill", "changed"} {
		if !verbs[v] {
			t.Errorf("the brief's flow does not run `hauntty %s`", v)
		}
	}
	_, table, ok := strings.Cut(guideBrief, "QUESTION → QUERY")
	table, _, ok2 := strings.Cut(table, "\nKinds")
	if !ok || !ok2 {
		t.Fatal("the brief has no question → query table")
	}
	rows := 0
	for _, line := range strings.Split(table, "\n")[1:] {
		rows++
		_, cell, _ := strings.Cut(line, ": ")
		for i, part := range strings.Split(cell, "`") {
			if i%2 == 1 && strings.Contains(part, " ") { // a query; `ctr=` alone is a gloss
				queries[part] = true
			}
		}
	}
	if rows < 7 {
		t.Errorf("the table has %d rows: one per operation (filter, join, count, absence, compare, group, a guest's state)", rows)
	}
	if len(queries) < 12 {
		t.Fatalf("only %d queries found in the brief: %v", len(queries), queries)
	}
	for q := range queries {
		if _, err := census.ParseAsk(q); err != nil {
			t.Errorf("the brief shows a query that does not parse: %v", err)
		}
	}
	// The references it shows are forms fill writes.
	for _, ref := range fillRefRE.FindAllStringSubmatch(guideBrief, -1) {
		name, form, _ := strings.Cut(strings.TrimSpace(ref[1]), ".")
		if !strings.HasPrefix(name, "ask:") && !regexp.MustCompile(`^[ac]\d+$`).MatchString(name) {
			t.Errorf("the brief shows the reference %s, which fill does not read", ref[0])
		}
		if !slices.Contains([]string{"", "md", "u", "proof", "count", "failed"}, form) && !regexp.MustCompile(`^\d+$`).MatchString(form) {
			t.Errorf("the brief shows the form .%s, which fill does not write", form)
		}
	}
	// The kinds and operators it lists are the registry's.
	_, kinds, _ := strings.Cut(guideBrief, "\nKinds: ")
	kinds, _, _ = strings.Cut(kinds, ".")
	for _, k := range strings.Fields(kinds) {
		if !slices.Contains(census.KindNames(), k) {
			t.Errorf("the brief lists a kind the contract does not have: %s", k)
		}
	}
	for _, op := range census.AskOperators() {
		if !strings.Contains(guideBrief, " "+op) {
			t.Errorf("the brief does not list the operator %s", op)
		}
	}
	_ = time.Now
}

// `hauntty guide --contract` carries the grammar of answers, the diff and a
// fan-out's result as THIS build generates them — the same text as §8–§15 of
// `inventory --contract`, so the two cannot disagree — and the hand-written
// rules that go with them.
func TestGuideContractCarriesTheGeneratedSections(t *testing.T) {
	guide, contract := renderGuide(true), census.ContractDoc(thisContract())
	var generated strings.Builder
	census.WriteAnswerContract(&generated, thisContract())
	if generated.Len() < 2000 || !strings.Contains(guide, generated.String()) || !strings.Contains(contract, generated.String()) {
		t.Errorf("the generated sections are not in both documents:\n%.200s", generated.String())
	}
	for _, must := range []string{
		"## Answers and changes: `ask`, `run`, `fill`, `changed`", "NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS", "ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`",
		"saved=` names the", "--verify[='<query>']", "{{a1.md}}", "`hauntty changed <targets>`", "@name", "not verified", "unread reason=", "no_match", "collected=containers,ports,vms", "not read (<part>)",
		"--on-ask", "--guests-only", "--dry-run", "stdout_text", "ARRAY of lines", "`count` line", "ctr=<name>", "## 8. Asking: `--ask`", "## 9. `--diff`",
		"## 10. The result of a fan-out", "## 11. The caller profile", "NEVER REDIRECT hauntty OUTPUT TO A FILE", "never says `except:`", "always means none", "unread:", "--volatile",
	} {
		if !strings.Contains(guide, must) {
			t.Errorf("guide --contract lacks %q", must)
		}
	}
	// The census contract names every new thing of the release.
	for _, must := range []string{"### `count`", "| `ctr` | comma list | derived | any-port |", "| derived |", "# <level> totals", "docs/schema/ask-v1.schema.json", "moves by itself"} {
		if !strings.Contains(contract, must) {
			t.Errorf("the census contract lacks %q", must)
		}
	}
}

// The rules are in capitals, and each one is consistent with the build:
// a rule that names a flag, a field or a line the build does not have fails
// here, so the brief cannot drift from the contract.
func TestBriefRulesAreConsistentWithTheBuild(t *testing.T) {
	_, rules, ok := strings.Cut(guideBrief, "\nRULES\n")
	rules, _, ok2 := strings.Cut(rules, "\n\n`next:`")
	if !ok || !ok2 {
		t.Fatal("the brief has no RULES block")
	}
	lines := strings.Split(strings.TrimSpace(rules), "\n")
	// The rule set, in order.
	want := []string{"NEVER CUT OR FILTER hauntty OUTPUT", "NEVER REDIRECT hauntty OUTPUT TO A FILE", "NEVER WRITE A PARSER (python, awk, jq) OVER A CENSUS",
		"DO NOT PARSE JSON UNLESS YOU ASKED FOR IT", "ALWAYS PUT EVERY QUESTION IN ONE `hauntty ask`", "ALWAYS ASSUME A FACT THAT IS NOT IN `hauntty ask --keys` IS NOT IN THE CENSUS",
		"NEVER LOOP ONE COMMAND PER ITEM INSIDE A GUEST", "NEVER COUNT AN UNREAD OR SHUT-OFF MACHINE AS CLEAN", "ALWAYS SEND A CHANGE WITH A HANDLE AND `--verify`",
		"ALWAYS WRITE THE REPORT WITH `hauntty fill`", "NEVER PUT A SECRET IN A COMMAND"}
	if len(lines) != len(want) {
		t.Fatalf("%d rules, want %d:\n%s", len(lines), len(want), rules)
	}
	// Every flag of every verb, every field of the contract, every line the
	// agent profile prints.
	flags := map[string]bool{}
	for _, c := range rootCmd.Commands() {
		c.Flags().VisitAll(func(f *pflag.Flag) { flags["--"+f.Name] = true })
	}
	fields := map[string]bool{"rc=": true} // agentExecHeader
	for _, k := range census.KindNames() {
		for _, f := range census.FieldNames(k) {
			fields[f+"="] = true
		}
	}
	if !strings.HasPrefix(agentExecHeader(0, 0, 0, false, nil, "", ""), "rc=") {
		t.Error("an exec no longer opens with rc=")
	}
	res, _ := census.RunAsks([]*census.AskQuery{mustAsk(t, "port tcp/22")}, synthDoc(30, false), "", "")
	var answers, v2 strings.Builder
	census.WriteAsks(&answers, res, census.FactOpts{})
	census.WriteAsks(&v2, res, census.FactOpts{Compact: true}) // the agent profile's text, ask v2
	prefixes := map[string]bool{"unread:": strings.Contains(answers.String(), "\nunread: ")}
	labels := map[string]bool{"[u1]": strings.Contains(v2.String(), "\n[u1] unread ")}
	inGuest := []string{"podman inspect", "systemctl"}
	upper := regexp.MustCompile(`^- ([A-Z][^:]*?): (.+)$`)
	for i, l := range lines {
		m := upper.FindStringSubmatch(l)
		if m == nil || !strings.HasPrefix(l, "- "+want[i]) {
			t.Errorf("rule %d is not `- %s: <reason>`:\n%s", i+1, want[i], l)
			continue
		}
		// The operative words are in capitals (hauntty, what is in
		// parentheses and what is quoted as code are names).
		head := regexp.MustCompile("\\([^)]*\\)|`[^`]*`|hauntty").ReplaceAllString(m[1], "")
		if head != strings.ToUpper(head) {
			t.Errorf("rule %d: the operative words are not in capitals: %q", i+1, m[1])
		}
		if len(strings.Fields(m[2])) < 3 {
			t.Errorf("rule %d gives no reason: %q", i+1, m[2])
		}
		for j, span := range strings.Split(l, "`") {
			if j%2 == 0 {
				continue
			}
			switch {
			case strings.HasPrefix(span, "{{"):
				// A reference: the form `hauntty fill` resolves.
				if m := fillRefRE.FindStringSubmatch(span); m == nil || !regexp.MustCompile(`^a\d+$`).MatchString(m[1]) {
					t.Errorf("rule %d shows the reference %s, which fill does not read as a handle", i+1, span)
				}
			case strings.HasPrefix(span, "hauntty "):
				if c, _, err := rootCmd.Find(strings.Fields(span)[1:]); err != nil || c == rootCmd {
					t.Errorf("rule %d names the command %q, which does not exist", i+1, span)
				}
			case strings.HasPrefix(span, "--"):
				if f := strings.Fields(span)[0]; !flags[f] {
					t.Errorf("rule %d names the flag %s, which no verb has", i+1, f)
				}
			case strings.HasPrefix(span, "| "):
				// What a caller pipes hauntty into: the rule forbids it.
			case slices.Contains(inGuest, span):
				// A command inside a guest, as the rule shows it.
			case strings.HasSuffix(span, "="):
				if !fields[span] {
					t.Errorf("rule %d names the field %s, which the contract does not have", i+1, span)
				}
			case strings.HasSuffix(span, ":"):
				if !prefixes[span] {
					t.Errorf("rule %d names the line %q, which no output prints", i+1, span)
				}
			case strings.HasPrefix(span, "[u"):
				if !labels[span] {
					t.Errorf("rule %d names the line %q, which no answer prints", i+1, span)
				}
			default:
				t.Errorf("rule %d names %q: not a flag, a field or a line this test can check", i+1, span)
			}
		}
	}
	// The number in the brief is the build's.
	if budget := fmt.Sprintf("bounded (%d KiB)", outputBudgetDefault>>10); !strings.Contains(guideBrief, budget) {
		t.Errorf("the brief does not state the output budget as %q", budget)
	}
	// And what the rules promise is so: a census is saved; --ask with no
	// target reads the saved one; the default exec output is not JSON.
	if inventoryCmd.Flags().Lookup("no-save") == nil || invMaxAgeDefault <= 0 {
		t.Error("the rules rest on a census being saved and asked from")
	}
}

// briefRules is the RULES block of the brief, one rule per line.
func briefRules(t *testing.T) []string {
	t.Helper()
	_, rules, ok := strings.Cut(guideBrief, "\nRULES\n")
	rules, _, ok2 := strings.Cut(rules, "\n\n")
	if !ok || !ok2 {
		t.Fatal("the brief has no RULES block")
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(rules), "\n") {
		out = append(out, strings.TrimPrefix(l, "- "))
	}
	return out
}

// changeRules are the rules of a stated change (hauntty ensure). They are
// not in the brief, whose budget the measured rules spend: the contract
// states each once with its reason, and the agent guide and AGENTS.md carry
// them in the same words, as they carry the brief's.
var changeRules = []string{
	"NEVER SHIP TO A COHORT WHAT WAS NOT REHEARSED ON ITS CANARY: plan with `hauntty ensure`, `--rehearse` on the plan, then `--yes`.",
	"ALWAYS VALIDATE BEFORE RELOAD: the daemon's own syntax check (`rsyslogd -N1`, `nginx -t`, `sshd -t`) before anything reloads it.",
	"ALWAYS STATE WHAT THE PROOF DOES NOT SHOW: `not-shown` in a spec, `--not-shown` with the flags.",
}

// The gate quotes the brief instead of restating it, so every rule it names has
// exactly one line to quote and briefRule reads back that line.
func TestEveryRuleTheGateQuotesIsALineOfTheBrief(t *testing.T) {
	rules := briefRules(t)
	for name, prefix := range gateRulePrefix {
		var found []string
		for _, r := range rules {
			if strings.HasPrefix(r, prefix) {
				found = append(found, r)
			}
		}
		if len(found) != 1 {
			t.Errorf("rule %q (%q) starts %d lines of the brief's RULES block, want 1", name, prefix, len(found))
			continue
		}
		if got := briefRule(prefix); got != found[0] {
			t.Errorf("briefRule(%q) is %q, want the brief's line %q", prefix, got, found[0])
		}
	}
}

// The brief's rules are measured, so their words are the rule: the
// contract states each once, in the same words, with its reason; the agent
// guide and AGENTS.md carry each where it applies, in the same words. And
// the capitals stay scarce: every NEVER, ALWAYS and DO NOT in those texts
// is one of these rules.
func TestTheBriefRulesAreTheSameWordsEverywhere(t *testing.T) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	read := func(rel string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	docs := map[string]string{
		"internal/cli/guide_contract.md": guideContract,
		"docs/agent-guide.md":            read("docs/agent-guide.md"),
		"AGENTS.md":                      read("AGENTS.md"),
	}
	rules := append(briefRules(t), changeRules...)
	caps := regexp.MustCompile(`\b(NEVER|ALWAYS|DO NOT)\b`)
	for name, text := range docs {
		flat := norm(text)
		for _, r := range rules {
			n := strings.Count(flat, norm(r))
			switch {
			case n == 0:
				t.Errorf("%s does not state the brief's rule in its words: %q", name, r)
			case n > 1 && name == "internal/cli/guide_contract.md":
				t.Errorf("the contract states %q %d times: once, with its reason", r, n)
			}
		}
		// Every capitalised rule word is inside one of the rules.
		rest := flat
		for _, r := range rules {
			rest = strings.ReplaceAll(rest, norm(r), "")
		}
		if m := caps.FindAllString(rest, -1); len(m) > 0 {
			i := caps.FindStringIndex(rest)
			t.Errorf("%s has %d capitalised rule word(s) outside the brief's rules, first: %q", name, len(m), rest[max(0, i[0]-40):min(len(rest), i[1]+60)])
		}
	}
}

// The claim the brief makes: an agent that reads only it can do a fleet
// audit and one verified change. Walked here with only the forms the brief
// shows, in the agent profile, against the fake fleet the front-door tests
// use and against a saved census: every question of its table answers (none
// is refused), the flow's five steps run, the report is filled, and no step
// was told to open anything but what the brief names.
func TestTheBriefAloneCarriesAnAuditAndAVerifiedChange(t *testing.T) {
	// The table's questions, on a saved census of 60 guests: answered, not refused.
	withAgentOut(t)
	flat, _ := fillCensus(t)
	_, table, _ := strings.Cut(guideBrief, "QUESTION → QUERY")
	table, _, _ = strings.Cut(table, "\nKinds")
	args := []string{"inventory", "--from", flat}
	for _, line := range strings.Split(table, "\n")[1:] {
		_, cell, _ := strings.Cut(line, ": ")
		for i, part := range strings.Split(cell, "`") {
			// A package is collected by name when a live census is taken for
			// the question; a saved one has only the packages it was taken with.
			if i%2 == 1 && strings.Contains(part, " ") && !strings.HasPrefix(part, "pkg ") {
				args = append(args, "--ask", part)
			}
		}
	}
	out, stderr, err := runCLI(t, args...)
	if err != nil || strings.Contains(out, "error:") {
		t.Fatalf("the brief's table on a saved census: %v\n%s\n%s", err, out, stderr)
	}

	// The flow, on the fake fleet.
	withAgentOut(t)
	f := fleetOne(t)
	// walk runs one step; code is the exit status the contract gives it
	// on this fleet (3: a machine of the list could not be run in).
	walk := func(code int, args ...string) string {
		t.Helper()
		out, stderr, err := runCLI(t, args...)
		if strings.Contains(stderr, "note:") {
			t.Errorf("hauntty %s: the brief's form drew a note:\n%s", strings.Join(args, " "), stderr)
		}
		for _, l := range strings.Split(out+stderr, "\n") {
			if strings.Contains(l, "guide --contract") || strings.Contains(l, "guide --full") {
				t.Errorf("hauntty %s sends the agent to the long guide: %q", strings.Join(args, " "), l)
			}
		}
		if got := exitCodeOf(err); got != code {
			t.Fatalf("hauntty %s: exit %d, want %d (%v)\n%s\n%s", strings.Join(args, " "), got, code, err, out, stderr)
		}
		return out
	}
	// 1. Every question in one ask; the unread machines are named once.
	out = walk(0, "ask", "@x-hv1/*", "port tcp/80", "not port tcp/22", "count ctr>=3", "port origin!=unit by origin", "vm state!=running")
	censustest.MustContain(t, out, "[u1] unread 2, not checked (say so)", "# [a1] port tcp/80   2 of 3 read [u1]", "# [a5] vm state!=running")
	if card := walk(0, "ask", "--keys"); !strings.Contains(card, "port <port> <process>:") {
		t.Errorf("the card: %s", card)
	}
	// 2. What no query says.
	out = walk(3, "run", "@x-hv1/*", "--read-only", "ss -ltnp")
	censustest.MustContain(t, out, "done in ")
	// 3. The change, by handle, with its proof (it stops web where it runs).
	f.after = func(f *fakeFleet) { dropPort(f, "hv1/web-1", 80) }
	out = walk(3, "run", "{{a1}}", "--change", "systemctl disable --now web", "--verify")
	censustest.MustContain(t, out, "# proof: port tcp/80   before → after on 2 machine(s)", "# [c1]")
	// 4. The report, by reference, with the targets.
	dir := t.TempDir()
	tpl, report := filepath.Join(dir, "report.tpl"), filepath.Join(dir, "report.md")
	_ = os.WriteFile(tpl, []byte("web: {{a1}}\n{{a1.md}}\nnot read: {{a1.u}}\n{{c1.proof}}\nno ssh: {{ask: not port tcp/22}}\n"), 0o644)
	walk(0, "fill", "@x-hv1/*", tpl, "-o", report)
	got, _ := os.ReadFile(report)
	censustest.MustContain(t, string(got), "web: web-1, web-2", "not read: web-3, web-4", "port tcp/80", "no ssh: db-1")
	// 5. What changed since the first look.
	censustest.MustContain(t, walk(0, "changed", "@x-hv1/*"), "- port tcp/80 svc80 user=root bind=any   on: hv1/web-1")
}

// exitCodeOf is what main would exit with: 0 for no error.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	code, _ := ExitCode(err)
	return code
}
