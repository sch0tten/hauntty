package protocol

import (
	"os/exec"
	"testing"
)

// Every value comes back from a real shell as itself: quotes, the shell's
// own metacharacters, newlines, a leading dash, non-UTF-8 bytes, nothing.
func TestShellQuoteIsOneWordForTheShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh:", err)
	}
	for _, s := range []string{
		"", "plain", "a b", "it's", "''", `\'`, "$(id)", "`id`", "$HOME", "a;b|c&d",
		"line1\nline2", "-n", "*", "~ops", "\xff\xfe", "x'\"'y", "!event",
	} {
		out, err := exec.Command(sh, "-c", "printf %s "+ShellQuote(s)).Output()
		if err != nil {
			t.Errorf("%q: %v", s, err)
			continue
		}
		if string(out) != s {
			t.Errorf("%q came back as %q (quoted %s)", s, out, ShellQuote(s))
		}
	}
}
