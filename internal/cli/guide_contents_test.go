package cli

import (
	"reflect"
	"strings"
	"testing"
)

// contractHeadings walks text the way contractContents does — a line between
// two lines that start with "```" is inside a fenced code block and is never a
// heading — and returns every "## " and "### " heading line in the order the
// text has them.
func contractHeadings(text string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "### ") || strings.HasPrefix(line, "## ") {
			out = append(out, line)
		}
	}
	return out
}

func TestContractContentsOfABody(t *testing.T) {
	body := "intro\n\n## A\ntext\n### A.1\n```\n## not a heading\n# nor this\n```\n## B `x`\n"
	want := "## Contents\n\n- A\n  - A.1\n- B `x`\n\n"
	if got := contractContents(body); got != want {
		t.Errorf("contractContents of the example body:\ngot  %q\nwant %q", got, want)
	}
	if got := contractContents("prose, and no heading anywhere\n"); got != "## Contents\n\n\n" {
		t.Errorf("a body with no heading gives %q, want %q", got, "## Contents\n\n\n")
	}
}

// The contract is ~120 KiB and an agent opens it to find one rule: it has to
// say what is in it before the agent reads it. The block is generated, so the
// sections this build generates (§8–§15) are in it too, and it cannot go stale.
func TestContractOpensWithItsContents(t *testing.T) {
	rendered := renderGuide(true)
	if n := strings.Count(rendered, "## Contents"); n != 1 {
		t.Errorf("the contract states its contents %d times, want once", n)
	}
	at := strings.Index(rendered, "## Contents")
	if at < 0 {
		t.Fatal("the contract has no contents block")
	}
	if intro := strings.Index(rendered, "every rule, stated once"); intro < 0 || intro > at {
		t.Error("the contents block does not come after the two intro paragraphs")
	}
	first := strings.Index(rendered, "\n## Getting it")
	if first < 0 {
		t.Fatal("the contract has no first section")
	}
	if first < at {
		t.Error("the contents block does not come before the first section")
	}

	// Every heading of the rendered text is in the block, in the same order,
	// and nothing else is.
	block := rendered[at:first]
	var listed []string
	for _, line := range strings.Split(block, "\n") {
		switch {
		case line == "## Contents", line == "":
			// the block's own heading and its empty lines
		case strings.HasPrefix(line, "  - "):
			listed = append(listed, "### "+strings.TrimRight(line[len("  - "):], " "))
		case strings.HasPrefix(line, "- "):
			listed = append(listed, "## "+strings.TrimRight(line[len("- "):], " "))
		default:
			t.Errorf("the contents block has a line that is no heading: %q", line)
		}
	}
	var want []string
	for _, line := range contractHeadings(rendered) {
		if line != "## Contents" {
			want = append(want, line)
		}
	}
	if !reflect.DeepEqual(listed, want) {
		t.Errorf("the contents block and the contract's headings differ:\nin the block %q\nin the text %q", listed, want)
	}
}

// The contract is read on demand, so its budget is a ceiling against silent
// growth (briefLimit in guide_test.go holds the brief, which every turn
// re-reads, to a hard one). The lower bound is part of the same hold: a
// contract that lost its generated half is not smaller in a good way.
func TestContractBudget(t *testing.T) {
	contract := renderGuide(true)
	if n := len(contract); n > contractLimit {
		t.Errorf("contract guide is %d bytes; hard max %d", n, contractLimit)
	}
	if n := len(contract); n <= 100*1024 {
		t.Errorf("contract guide is %d bytes; it is under %d, so a generated section is missing", n, 100*1024)
	}
}

// The brief is the text carried in context and held to briefLimit; an index of
// 22 sections is the contract's to carry.
func TestBriefHasNoContents(t *testing.T) {
	if strings.Contains(renderGuide(false), "## Contents") {
		t.Error("the brief has a contents block: it is read on every turn of every agent")
	}
}
