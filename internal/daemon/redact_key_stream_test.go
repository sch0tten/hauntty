package daemon

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// Random text made of the shapes the credential mask knows (key markers,
// whole and broken; key bodies; one-line credentials; plain words), masked
// as a stream at small windows and whole: the two must agree byte for byte
// and in their count, and the masker must say "changed" exactly for the
// blocks it changed (streamMask checks that). The seed is fixed: a failure
// is reproducible.
//
// Every piece ends in a blank or a newline, and no piece is longer than the
// smallest lookahead used (64 bytes at window 128): the stated limits of the
// masker (a match longer than the lookahead, a line with no blank in it for
// a whole window) are not what this test is about.
func TestMaskerEqualsWholeBufferOnRandomKeyText(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1205))
	num := func() string { return strconv.Itoa(rng.Intn(1_000_000)) }
	end := func() string {
		if rng.Intn(3) == 0 {
			return " "
		}
		return "\n"
	}
	pieces := []func() string{
		func() string { return keyMarker("BEGIN", "RSA ") + end() },
		func() string { return keyMarker("END", "RSA ") + end() },
		func() string { return keyMarker("BEGIN", "") + end() },
		func() string { return keyMarker("END", "") + end() },
		func() string { return keyMarker("BEGIN", "OPENSSH ") + `\n` }, // the JSON form: backslash, n
		func() string { return keyMarker("END", "OPENSSH ") + `\n", ` },
		func() string { return keyBody(1 + rng.Intn(4)) },
		func() string { return strings.Repeat("QUJD", 1+rng.Intn(8)) + end() },
		func() string { return "word" + num() + end() },
		func() string { return "token=tk" + num() + end() },
		func() string { return "Authorization: Bearer abc" + num() + "\n" },
		func() string { return `"password": "pw` + num() + `"` + end() },
		func() string { return "--password pw" + num() + end() },
		func() string { return "-----BEGIN CERTIFICATE-----" + end() },
		func() string { return "-----BEGIN " + end() },
		func() string { return "PRIVATE KEY-----" + end() },
		func() string { return "-----" + end() },
		func() string { return "\n" },
	}
	const payload = "a-payload-line-that-must-not-survive"
	// The corpus is drawn first, in the order the seed gives, and checked
	// after in parallel chunks: the checks draw nothing from rng, so the
	// documents are the ones a single loop would check.
	const rounds, chunk = 400, 50
	docs := make([][]byte, rounds)
	for round := range docs {
		var doc strings.Builder
		for k := rng.Intn(300); k >= 0; k-- {
			doc.WriteString(pieces[rng.Intn(len(pieces))]())
			if rng.Intn(40) == 0 {
				doc.WriteString(payload + end())
			}
		}
		docs[round] = []byte(doc.String())
	}
	var carried atomic.Int64 // blocks that began inside a key: what the state is for
	t.Run("rounds", func(t *testing.T) {
		for first := 0; first < rounds; first += chunk {
			t.Run(fmt.Sprintf("%d-%d", first, first+chunk-1), func(t *testing.T) {
				t.Parallel()
				for round := first; round < first+chunk; round++ {
					data := docs[round]
					for _, secrets := range [][]string{nil, {payload}} {
						want, wantN := redactBytes(append([]byte(nil), data...), secrets, true)
						for _, window := range []int{128, 131, 200, 257, 1024, 4096} {
							got, n := streamMask(t, data, secrets, true, window)
							carried.Add(int64(blocksBegunInAKey(t, data, secrets, window)))
							if !bytes.Equal(got, want) || n != wantN {
								at := firstDiff(got, want)
								t.Fatalf("round %d, window %d, secrets %v: stream masked %d, whole %d; first difference at byte %d of %d\nstream: %q\nwhole:  %q",
									round, window, secrets != nil, n, wantN, at, len(want), around(got, at), around(want, at))
							}
						}
					}
				}
			})
		}
	})
	if n := carried.Load(); n < 1000 {
		t.Errorf("only %d blocks began inside a key: the corpus does not exercise the carried state", n)
	}
}

// blocksBegunInAKey runs the masker and counts the blocks it masked with the
// key state set on entry.
func blocksBegunInAKey(t *testing.T, data []byte, secrets []string, window int) int {
	t.Helper()
	m := newMasker(secrets, true)
	m.window = window
	n, in := 0, false
	if err := m.run(bytes.NewReader(data), func(_, _ []byte, _ bool) error {
		if in {
			n++
		}
		in = m.inKey
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// The cut the masker would choose in a long line is its last blank, and a
// key marker holds blanks: a cut there would leave half a marker at the end
// of one block and half at the start of the next, neither of them a marker,
// and the key between them unmasked. The buffer here is one line whose only
// blanks are the marker's, placed at every offset around the point where the
// cut falls.
func TestMaskerNeverCutsAKeyMarker(t *testing.T) {
	for _, marker := range []string{keyMarker("BEGIN", "RSA "), keyMarker("END", "RSA "), keyMarker("BEGIN", ""), keyMarker("END", "OPENSSH ")} {
		m := newMasker(nil, true)
		m.window = 128
		size := 2 * m.window
		limit := size - m.lookahead()
		for start := limit - len(marker) - 2; start <= limit+2; start++ {
			buf := []byte(strings.Repeat("x", start) + marker + strings.Repeat("y", size-start-len(marker)))
			if cut := m.cut(buf); cut > start && cut < start+len(marker) {
				t.Errorf("%q at byte %d of a %d-byte line: cut at %d, inside the marker", marker, start, size, cut)
			}
		}
	}
}

func around(b []byte, at int) []byte {
	const span = 80
	lo, hi := at-span, at+span
	if lo < 0 {
		lo = 0
	}
	if hi > len(b) {
		hi = len(b)
	}
	if lo > hi {
		lo = hi
	}
	return b[lo:hi]
}

// A recorded key longer than the two windows the masker holds: the record
// is rewritten from the block that opens the key, the blocks inside it are
// written as nothing, and what follows the END marker is kept.
func TestRedactFileMasksAKeyLongerThanTheWindow(t *testing.T) {
	b, e := keyMarker("BEGIN", "OPENSSH "), keyMarker("END", "OPENSSH ")
	head := strings.Repeat("a line before the key\n", 100)
	in := head + b + "\n" + keyBody(3*maskWindow/65) + e + "\nrc=0 and the rest\n"
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := redactFile(path, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := head + b + redactedMark + e + "\nrc=0 and the rest\n"
	if n != 1 || string(got) != want {
		t.Errorf("masked %d; the record is %d bytes, want %d; first difference at byte %d", n, len(got), len(want), firstDiff(got, []byte(want)))
	}
}

// The payload is a key and the command prints another one (a conversion, a
// re-encryption). The payload's marker lines are not secrets: were they
// masked like its other lines, the printed key would have no markers left
// and its body would stay in the record. The payload itself, echoed whole
// or line by line, is masked as before.
func TestAKeyPayloadDoesNotHideAnotherKeysMarkers(t *testing.T) {
	b, e := keyMarker("BEGIN", ""), keyMarker("END", "")
	const mine = "QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB" // the payload's body line
	payload := b + "\n" + mine + "\n" + e + "\n"
	secrets := stdinSecrets([]byte(payload))
	for _, s := range secrets {
		if s == b || s == e {
			t.Errorf("the marker %q is among the stdin secrets", s)
		}
	}

	printed := "new key:\n" + b + "\n" + keyBody(2) + e + "\ndone\n"
	got, n := redactBytes([]byte(printed), secrets, true)
	if want := "new key:\n" + b + redactedMark + e + "\ndone\n"; string(got) != want || n != 1 {
		t.Errorf("another key, with --redact:\n got %q (%d masked)\nwant %q (1 masked)", got, n, want)
	}

	// The payload echoed whole is one occurrence of the whole payload; a
	// single body line of it is masked on its own; neither needs --redact.
	if got, n := redactBytes([]byte("echo: "+payload), secrets, false); bytes.Contains(got, []byte(mine)) || n != 1 {
		t.Errorf("the payload echoed whole: got %q (%d masked)", got, n)
	}
	if got, n := redactBytes([]byte("line: "+mine+"\n"), secrets, false); bytes.Contains(got, []byte(mine)) || n != 1 {
		t.Errorf("one line of the payload: got %q (%d masked)", got, n)
	}
}
