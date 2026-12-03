package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/census/censustest"
)

func TestAgreementsEndToEnd(t *testing.T) {
	flat, _ := fillCensus(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "fleet")
	if err := os.WriteFile(file, []byte(synthAgreement), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := mustCLI(t, "inventory", "--from", flat, "--agree", file)
	censustest.MustContain(t, digest, "\n# agreements: fleet (7 rules) at level=guests — 4 hold on all 58 read machines; 3 broken (below); 2 unread not judged\n", "\n# not covered by any rule:\n")
	plain := mustCLI(t, "inventory", "--from", flat)
	censustest.MustNotContain(t, plain, "# agreements:")
	// --all, --flat and the census JSON are what they were.
	for _, view := range []string{"--all", "--flat"} {
		if a, b := mustCLI(t, "inventory", "--from", flat, view, "--agree", file), mustCLI(t, "inventory", "--from", flat, view); a != b {
			t.Errorf("%s changed under an agreement", view)
		}
	}
	js := mustCLI(t, "inventory", "--from", flat, "--by-fact", "--json", "--agree", file)
	censustest.MustContain(t, js, `"agreements"`, `"verb":"no"`, `"query":"unit state=failed"`, `"holds":false`, `"uncovered"`)
	if s := mustCLI(t, "inventory", "--schema", "agreements"); !strings.Contains(s, "agreements-v1.schema.json") {
		t.Errorf("--schema agreements: %.200s", s)
	}
	// An answer leaves the allowed lines out and says so; an absence query does not.
	ans := mustCLI(t, "inventory", "--from", flat, "--agree", file, "--ask", "port tcp/*", "--ask", "not port tcp/22")
	censustest.MustContain(t, ans, "# note: 56 matching line(s) left out: allowed by fleet line 2 (allow port tcp/22) — --no-agree lists them\n",
		" 2/58 not port tcp/22   on: hv1/vm-008 hv2/vm-046\n", " port tcp/7070 beacon ")
	if i := strings.Index(ans, "# [a2] "); i < 0 || strings.Contains(ans[:i], " port tcp/22 sshd") {
		t.Errorf("an allowed line is in the answer:\n%s", ans[:i])
	}
	censustest.MustContain(t, mustCLI(t, "inventory", "--from", flat, "--agree", file, "--no-agree", "--ask", "port tcp/*"), " port tcp/22 sshd")
	// A rule that does not parse fails the call, with its line.
	bad := filepath.Join(dir, "bad")
	_ = os.WriteFile(bad, []byte("allow port tcp/22\nno unit state=failed by name\n"), 0o644)
	if _, _, err := runCLI(t, "inventory", "--from", flat, "--agree", bad); err == nil || !strings.Contains(err.Error(), "bad line 2: ") {
		t.Errorf("a broken agreement: %v", err)
	}
	if _, _, err := runCLI(t, "inventory", "--from", flat, "--agree", filepath.Join(dir, "none")); err == nil || !strings.Contains(err.Error(), "--agree") {
		t.Errorf("a missing agreement: %v", err)
	}
	// --agree-init writes the default file once, from what every machine has…
	said := mustCLI(t, "inventory", "--from", flat, "--agree-init")
	def := defaultAgreement()
	raw, err := os.ReadFile(def)
	if err != nil || !strings.HasPrefix(said, "wrote "+def+": ") {
		t.Fatalf("--agree-init: %v\n%s", err, said)
	}
	// Every proposal is commented out: nothing is in force until the
	// operator says so.
	if rules := mustRules(t, string(raw)); len(rules) != 0 {
		t.Errorf("--agree-init wrote %d active rules: %v", len(rules), rules)
	}
	censustest.MustContain(t, string(raw), "\n# allow port tcp/53 systemd-resolve   # on all 58\n", "\n# allow port tcp/9200 statsd   # on all 58\n", "The tool never edits this file again.")
	censustest.MustNotContain(t, string(raw), "allow port tcp/22 ", "tcp/7070", "\nno ", "\nevery ", "\nallow ") // not on every machine; and only allow, commented
	if strings.Contains(mustCLI(t, "inventory", "--from", flat), "# agreements:") {
		t.Error("a file of commented proposals put an agreement in force")
	}
	// The operator uncomments what is meant: that is in force.
	_ = os.WriteFile(def, []byte(strings.ReplaceAll(string(raw), "\n# allow ", "\nallow ")), 0o600)
	for _, r := range mustRules(t, strings.ReplaceAll(string(raw), "\n# allow ", "\nallow ")) {
		if r.Verb != "allow" {
			t.Errorf("--agree-init proposed a judging rule: %s", r)
		}
	}
	// …never over a file that exists, and the default is then in force.
	if _, _, err := runCLI(t, "inventory", "--from", flat, "--agree-init"); err == nil || !strings.Contains(err.Error(), "never rewritten by the tool") {
		t.Errorf("a second --agree-init: %v", err)
	}
	censustest.MustContain(t, mustCLI(t, "inventory", "--from", flat), "# agreements: default (", " hold on all 58 read machines")
	censustest.MustNotContain(t, mustCLI(t, "inventory", "--from", flat, "--no-agree"), "# agreements:")
}

// A rule about a facet the saved census did not collect is not judged —
// never broken, never holding — and the call exits non-zero.
func TestAnAgreementOnAnUncollectedFacetIsNotJudged(t *testing.T) {
	flat, _ := fillCensus(t)
	file := filepath.Join(t.TempDir(), "rules")
	_ = os.WriteFile(file, []byte("every unit systemd-journald.service state=active\nno unit sshd.service state=failed\nevery port tcp/22\n"), 0o644)
	out, _, err := runCLI(t, "inventory", "--from", flat, "--agree", file)
	censustest.MustContain(t, out, "not judged: every unit systemd-journald.service state=active — this census did not collect unit systemd-journald.service (it is collected with --unit systemd-journald.service)\n",
		"not judged: no unit sshd.service state=failed — this census did not collect unit sshd.service")
	censustest.MustNotContain(t, out, "broken: every unit", "broken: no unit")
	if err == nil {
		t.Error("an agreement that could not be judged exited 0")
	}
}
