package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// encodedLen is the ground truth LineWireLen is held to: what the codec's
// own marshaller writes for one line.
func encodedLen(t testing.TB, s string) int {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return len(b)
}

// The read cap is counted with LineWireLen. If it undercounted, a response
// built to the cap would be a frame the peer refuses, which is the failure
// the cap exists to remove; so it is checked against the encoder for every
// byte value and every kind of character the encoder treats specially.
func TestLineWireLenMatchesTheEncoder(t *testing.T) {
	cases := []string{
		"", "plain ascii", `quote " and backslash \`, "tab\tnl\ncr\rbs\bff\f",
		"<script>&amp;</script>", "\x00\x01\x1f\x7f", "café 日本語 \U0001F47B",
		"line\u2028sep\u2029para", "\xff\xfe invalid", "\xe2\x82", "trailing \xc3",
		"\ufffd already a replacement character",
	}
	for b := 0; b < 256; b++ {
		cases = append(cases, string([]byte{byte(b)}), "x"+string([]byte{byte(b)})+"y")
	}
	for _, s := range cases {
		checkWireLen(t, s)
	}
}

// checkWireLen is the rule: exact for valid UTF-8, never low for anything.
func checkWireLen(t testing.TB, s string) {
	t.Helper()
	got, want := LineWireLen(s), encodedLen(t, s)
	if got < want {
		t.Fatalf("LineWireLen(%q) = %d, but the encoder writes %d bytes: a response counted to the cap would be over it", s, got, want)
	}
	if utf8.ValidString(s) && got != want {
		t.Fatalf("LineWireLen(%q) = %d, the encoder writes %d bytes", s, got, want)
	}
}

// A response filled to MaxReadBytes with the worst content still fits in a
// frame: that is the whole point of where the constant sits.
func TestAReadResponseAtTheCapFitsInAFrame(t *testing.T) {
	if MaxReadBytes >= MaxFrameBytes || MaxFrameBytes-MaxReadBytes < 4096 {
		t.Fatalf("MaxReadBytes %d leaves no room for the envelope under MaxFrameBytes %d", MaxReadBytes, MaxFrameBytes)
	}
	// Lines of control characters: six frame bytes for each byte of output.
	line := strings.Repeat("\x01", 1000)
	cost := LineWireLen(line) + 1
	var lines []string
	for used := 0; used+cost <= MaxReadBytes; used += cost {
		lines = append(lines, line)
	}
	var frame bytes.Buffer
	resp := &Response{Op: OpData, Seq: 1 << 30, Stream: "stdout", DataLines: lines, NextOffset: 1 << 40}
	if err := NewEncoder(&frame).Encode(resp); err != nil {
		t.Fatal(err)
	}
	if frame.Len() > MaxFrameBytes {
		t.Fatalf("a response at the cap is a %d-byte frame, over the %d the decoder accepts", frame.Len(), MaxFrameBytes)
	}
	var back Response
	if err := NewDecoder(&frame).Decode(&back); err != nil {
		t.Fatalf("the decoder refuses a response at the cap: %v", err)
	}
	if len(back.DataLines) != len(lines) || back.NextOffset != 1<<40 {
		t.Fatalf("decoded %d lines, next_offset %d", len(back.DataLines), back.NextOffset)
	}
}

func TestLineWirePrefix(t *testing.T) {
	for _, tc := range []struct {
		s    string
		max  int
		want string
	}{
		{"hello", 100, "hello"},
		{"hello", 7, "hello"}, // 5 + the quotes
		{"hello", 6, "hell"},
		{"hello", 2, ""},
		{"hello", 0, ""},
		{"a<b", 8, "a"},  // "<" costs six: a + < would be 9
		{"a<b", 9, "a<"}, //
		{"日本", 6, "日"},   // never cut inside a character
		{"日本", 4, ""},
	} {
		n := LineWirePrefix(tc.s, tc.max)
		if got := tc.s[:n]; got != tc.want {
			t.Errorf("LineWirePrefix(%q, %d) keeps %q, want %q", tc.s, tc.max, got, tc.want)
		}
	}
}

// FuzzLineWireLen holds the cap's arithmetic to the encoder for any line a
// command can print: the count is exact for valid UTF-8 and never below the
// encoder's for anything else, and a prefix chosen to fit a budget fits it,
// ends between characters, and is the longest that does.
//
//	tools/ci/fuzz.sh FuzzLineWireLen 30s
func FuzzLineWireLen(f *testing.F) {
	for _, seed := range []string{"", "plain", "<&>", "\x00\x1f\"\\", "\xff\xfe", "\u2028\u2029", "café\U0001F47B", "\xe2\x82"} {
		f.Add(seed, 16)
	}
	f.Fuzz(func(t *testing.T, s string, max int) {
		checkWireLen(t, s)
		n := LineWirePrefix(s, max)
		if n < 0 || n > len(s) {
			t.Fatalf("LineWirePrefix(%q, %d) = %d, outside the string", s, max, n)
		}
		if n > 0 && encodedLen(t, s[:n]) > max {
			t.Fatalf("the prefix %q of %q is %d bytes on the wire, over %d", s[:n], s, encodedLen(t, s[:n]), max)
		}
		if n < len(s) {
			// Maximal: one more character would not fit. And the cut is not
			// inside a valid character.
			_, size := utf8.DecodeRuneInString(s[n:])
			if LineWireLen(s[:n+size]) <= max {
				t.Fatalf("LineWirePrefix(%q, %d) stopped at %d although %q still fits", s, max, n, s[:n+size])
			}
			if n > 0 && utf8.ValidString(s) && !utf8.RuneStart(s[n]) {
				t.Fatalf("LineWirePrefix(%q, %d) = %d cuts inside a character", s, max, n)
			}
		}
	})
}
