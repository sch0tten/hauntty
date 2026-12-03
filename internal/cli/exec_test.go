package cli

import (
	"testing"
)

func TestInlinePolicyWindow(t *testing.T) {
	p := inlinePolicy{Limit: 100}
	if o, n := p.stdoutWindow(40); o != 0 || n != 40 {
		t.Errorf("small output: %d,%d", o, n)
	}
	if _, n := p.stdoutWindow(500); n != 0 {
		t.Errorf("over the cap without --tail inlines nothing, got %d", n)
	}
	p.Tail = 10
	if o, n := p.stdoutWindow(500); o != 490 || n != 10 {
		t.Errorf("--tail 10 of 500: %d,%d", o, n)
	}
	p.MetaOnly = true
	if _, n := p.stdoutWindow(5); n != 0 {
		t.Error("--meta-only inlines nothing")
	}
}

func TestWithScriptArgs(t *testing.T) {
	if got := withScriptArgs("echo $1", nil); got != "echo $1" {
		t.Errorf("no args changed the script: %q", got)
	}
	got := withScriptArgs("echo \"$1-$2\"", []string{"31", "it's $(rm -rf /)"})
	want := "set -- '31' 'it'\\''s $(rm -rf /)'\necho \"$1-$2\""
	if got != want {
		t.Errorf("withScriptArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestWithCwdQuotes(t *testing.T) {
	got := withCwd("/srv/it's here", "ls")
	want := "cd -- '/srv/it'\\''s here' || exit 1\nls"
	if got != want {
		t.Fatalf("withCwd = %q, want %q", got, want)
	}
}

// The cut remedy of an exec reads on from where the output stopped:
// linesWithin counts the lines that fit the budget.
func TestLinesWithinBudget(t *testing.T) {
	if n := linesWithin([]string{"aaaa", "bbbb", "cccc"}, 10); n != 2 {
		t.Errorf("linesWithin = %d, want 2", n)
	}
}
