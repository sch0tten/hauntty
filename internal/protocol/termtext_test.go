package protocol

import (
	"math/rand"
	"strings"
	"testing"
	"testing/quick"
	"unicode/utf8"
)

// hostileText returns strings built from what a daemon could put in a name
// or a path to act on a terminal, mixed with ordinary text.
func hostileText(r *rand.Rand) string {
	parts := []string{
		"\x1b[31m", "\x1b]0;title\x07", "\x1b[2J", "\r", "\n", "\t", "\x00", "\x7f", "\b",
		"\u009b31m", "\u0085", "\u2028", "\u202e", "\xff", "\xc3", "\\", `\x41`, `\\`,
		"node01", "/srv/app", " ", "é", "日本", "ops@node01 (192.0.2.11)", "cwd=", "  created=",
	}
	var b strings.Builder
	for n := r.Intn(12); n > 0; n-- {
		if r.Intn(4) == 0 {
			b.WriteByte(byte(r.Intn(256)))
			continue
		}
		b.WriteString(parts[r.Intn(len(parts))])
	}
	return b.String()
}

// hasControl reports a byte that acts on a terminal: C0 (keeping \n and \t
// when allowed), DEL, a C1 control, a line separator or a bidi control, or
// a byte that is not UTF-8.
func hasControl(s string, allowLines bool) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			return true
		case allowLines && (r == '\n' || r == '\t'):
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f, r == 0x2028, r == 0x2029, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return true
		}
		i += size
	}
	return false
}

func TestTermEscapeLeavesNoControlAndIsReversible(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	prop := func(s string) bool {
		e, l := TermEscape(s), TermEscapeLines(s)
		return !hasControl(e, false) && !hasControl(l, true) && TermUnescape(e) == s && TermUnescape(l) == s
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 5000, Rand: r}); err != nil {
		t.Error(err)
	}
	for i := 0; i < 5000; i++ {
		if s := hostileText(r); !prop(s) {
			t.Fatalf("%q: escaped %q / %q, back %q", s, TermEscape(s), TermEscapeLines(s), TermUnescape(TermEscape(s)))
		}
	}
}

func TestTermEscapeKeepsOrdinaryText(t *testing.T) {
	for _, s := range []string{"", "node01", "/srv/app with space", "ops@node01 (192.0.2.11)", "é/日本/проект", "100%"} {
		if got := TermEscape(s); got != s {
			t.Errorf("TermEscape(%q) = %q", s, got)
		}
	}
	for in, want := range map[string]string{
		"a\x1b[31mb":    `a\x1b[31mb`,
		"two\nlines":    `two\x0alines`,
		`back\slash`:    `back\\slash`,
		"bidi\u202eabc": `bidi\xe2\x80\xaeabc`,
		"csi\u009b1m":   `csi\xc2\x9b1m`,
		"bad\xffbyte":   `bad\xffbyte`,
	} {
		if got := TermEscape(in); got != want {
			t.Errorf("TermEscape(%q) = %q, want %q", in, got, want)
		}
	}
	if got := TermEscapeLines("line one\n\tline two\x1b[0m"); got != "line one\n\tline two\\x1b[0m" {
		t.Errorf("TermEscapeLines = %q", got)
	}
	// Text from a build that did not escape: a backslash that starts no
	// escape is kept.
	for _, s := range []string{`C:\temp`, `trailing\`, `\x4`, `\xzz`} {
		if got := TermUnescape(s); got != s {
			t.Errorf("TermUnescape(%q) = %q", s, got)
		}
	}
}
