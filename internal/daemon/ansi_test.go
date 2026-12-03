package daemon

import "testing"

// What a terminal program writes around its text is removed from a line
// before it is kept: colour and cursor controls (CSI, with any parameter
// and final byte, bracketed paste among them), a window title (OSC, ended
// by BEL or by ST), a character set designation. The text stays.
func TestStripANSI(t *testing.T) {
	for in, want := range map[string]string{
		"\x1b[31mred\x1b[0m":                        "red",
		"\x1b[1;32mbold\x1b[m":                      "bold",
		"\x1b[?2004hprompt$ \x1b[?2004l":            "prompt$ ",
		"\x1b[200~pasted\x1b[201~":                  "pasted",
		"\x1b[2J\x1b[Hclear":                        "clear",
		"\x1b[>4;1mkeys":                            "keys",
		"\x1b]0;title\x07text":                      "text",
		"\x1b]0;title\x1b\\text":                    "text",
		"\x1b]8;;http://x/\x1b\\link\x1b]8;;\x1b\\": "link",
		"\x1b(Bascii":                               "ascii",
		"plain":                                     "plain",
		"tab\there":                                 "tab\there",
	} {
		if got := stripANSI(in); got != want {
			t.Errorf("stripANSI(%q) = %q, want %q", in, got, want)
		}
	}
}
