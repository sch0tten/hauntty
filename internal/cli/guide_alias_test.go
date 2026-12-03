package cli

import (
	"strings"
	"testing"
)

// Each name of the guide verb prints what it says: `contract` is the whole
// contract, as `guide --contract` is, and never the brief.
func TestGuideAliasesPrintWhatTheyName(t *testing.T) {
	brief, contract := renderGuide(false), renderGuide(true)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"guide"}, brief},
		{[]string{"agent-guide"}, brief},
		{[]string{"guide", "--contract"}, contract},
		{[]string{"contract"}, contract},
		{[]string{"agent-guide", "--contract"}, contract},
	} {
		stdout, _, err := runCLI(t, c.args...)
		if err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if stdout != c.want {
			what := "the brief"
			if c.want == contract {
				what = "the contract"
			}
			t.Errorf("hauntty %s printed %d bytes starting %q, want %s", strings.Join(c.args, " "), len(stdout), firstLine(stdout), what)
		}
	}
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}
