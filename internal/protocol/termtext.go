package protocol

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text a daemon reports (a session's name, its working directory, the host
// and account it runs as, a command line, a version, an error) is the other
// side's: a hostile or broken daemon can put terminal escape sequences or
// line breaks in any of it. TermEscape is the form in which such text
// reaches the operator's terminal.
//
// Printable characters, ASCII and not, are kept as they are, so an ordinary
// name or path reads as itself. A backslash is written as two. Every byte
// of anything else (C0 and C1 controls, DEL, a line or paragraph separator,
// a bidirectional override, a byte that is not UTF-8) is written as \xHH.
// The result holds no byte below 0x20 and no DEL, and TermUnescape gives
// the original back exactly, which is what lets a program that parses the
// printed text (an upgrade reading the remote `list`) recover a working
// directory that contains such characters.

// TermEscape returns s in a form that is safe to print on a terminal, on
// one line.
func TermEscape(s string) string {
	return termEscape(s, false)
}

// TermEscapeLines is TermEscape for a message of several lines: newlines
// and tabs are kept, everything else is escaped as TermEscape does. It is
// for errors and notes that the client builds around a daemon's text.
func TermEscapeLines(s string) string {
	return termEscape(s, true)
}

func termEscape(s string, lines bool) string {
	clean := true
	for _, r := range s {
		if r == '\\' || !termSafe(r, lines) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == utf8.RuneError && size == 1, !termSafe(r, lines):
			for _, c := range []byte(s[i : i+size]) {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// termSafe reports whether r is printed as itself. unicode.IsPrint is false
// for every control, format (the bidirectional controls among them) and
// separator character other than the ASCII space.
func termSafe(r rune, lines bool) bool {
	if lines && (r == '\n' || r == '\t') {
		return true
	}
	return r != utf8.RuneError && unicode.IsPrint(r)
}

// TermUnescape reverses TermEscape. A backslash that does not start one of
// the two escapes is kept as it is, so that text printed by a build that did
// not escape (a remote binary older than this one) reads as it did before,
// unless it happens to contain such a sequence itself.
func TermUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\\' {
				b.WriteByte('\\')
				i++
				continue
			}
			if s[i+1] == 'x' && i+3 < len(s) {
				if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 3
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
