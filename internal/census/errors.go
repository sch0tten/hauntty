package census

import (
	"strings"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Error is a census failure with a class worth naming: Code is what
// a --json caller reads as error_code, Hint what to do instead.
type Error struct {
	Code string
	Msg  string
	Hint string
}

func (e *Error) Error() string { return e.Msg }

// firstNonEmpty is the first of ss that is not blank, trimmed and cut to
// 300 bytes ("" when every one is blank).
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			if len(s) > 300 {
				s = s[:297] + "..."
			}
			return s
		}
	}
	return ""
}

// shellQuote is protocol.ShellQuote, the module's one quoting rule.
var shellQuote = protocol.ShellQuote
