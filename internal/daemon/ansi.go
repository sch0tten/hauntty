package daemon

import "regexp"

// ansiRe matches the control sequences a terminal program writes around its
// text (ECMA-48):
//
//   - CSI: ESC [, parameter bytes 0x30-0x3F, intermediate bytes 0x20-0x2F,
//     one final byte 0x40-0x7E (colours, cursor moves, modes, bracketed
//     paste's ESC [200~ and ESC [201~);
//   - OSC: ESC ], a string, then BEL or ST (ESC \): a window title, a
//     hyperlink;
//   - a character set designation: ESC ( or ESC ), one byte.
var ansiRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][0-9A-B]`)

// stripANSI removes those sequences from a line of terminal output. What it
// does not match (an OSC that is not ended yet, another escape) is left.
func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}
