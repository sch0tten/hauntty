package protocol

import "unicode/utf8"

// MaxReadBytes is the most one `read` response carries, measured as what its
// lines weigh in the frame: the JSON encoding of each line, plus its
// separator. It is the frame limit less room for the envelope, so a stream
// that fitted in one response before the cap existed still does, and a
// longer one is answered in parts (Response.NextOffset) instead of as a
// frame the peer's decoder refuses.
const MaxReadBytes = MaxFrameBytes - 64<<10

// LineWireLen is the number of bytes s occupies as one element of a
// response's `lines`: its JSON string encoding as Encoder writes it, quotes
// included. The read cap is counted in these, not in the line's own bytes,
// because the two differ by up to six times: a control character and each
// of < > & are written as a six-byte escape.
//
// It is exact for valid UTF-8 and never low for anything else: a byte that
// is not UTF-8 is counted at six, the most an encoder writes for it (an
// escaped U+FFFD; the current one writes the three-byte character instead).
func LineWireLen(s string) int {
	n := 2 // the quotes
	for i := 0; i < len(s); {
		w, size := runeWireLen(s[i:])
		n += w
		i += size
	}
	return n
}

// LineWirePrefix returns the length of the longest prefix of s, cut between
// characters, that LineWireLen measures at no more than max.
func LineWirePrefix(s string, max int) int {
	n := 2
	for i := 0; i < len(s); {
		w, size := runeWireLen(s[i:])
		if n+w > max {
			return i
		}
		n += w
		i += size
	}
	return len(s)
}

// runeWireLen is how many bytes the first character of s is encoded in, and
// how many bytes of s it takes. It follows encoding/json's string encoder
// with HTML escaping on (Encoder uses json.Marshal).
// TestLineWireLenMatchesTheEncoder and FuzzLineWireLen hold it to that, so a
// toolchain whose encoder writes more than this counts fails the tests
// instead of producing a frame over the limit.
func runeWireLen(s string) (wire, size int) {
	b := s[0]
	if b < utf8.RuneSelf {
		switch {
		case b == '"', b == '\\', b == '\b', b == '\f', b == '\n', b == '\r', b == '\t':
			return 2, 1
		case b < 0x20, b == '<', b == '>', b == '&':
			return 6, 1
		}
		return 1, 1
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 1 {
		return 6, 1 // not UTF-8: at most an escaped U+FFFD
	}
	if r == '\u2028' || r == '\u2029' {
		return 6, size
	}
	return size, size
}
