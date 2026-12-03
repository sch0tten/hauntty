package protocol

import "strings"

// ShellQuote returns s as one word for a POSIX shell (sh, dash, bash,
// busybox): s inside single quotes, with each single quote in it closed,
// escaped and reopened (the four characters quote, backslash, quote, quote).
// Inside single quotes a shell interprets nothing, so the word is s exactly,
// whatever bytes it holds.
//
// It is the one quoting rule of the module. The client builds remote
// command lines with it, the daemon builds the scripts it runs in guests
// and in sessions with it, and package census prints commands an operator
// can paste with it; all three import this package, and nothing else they
// share.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
