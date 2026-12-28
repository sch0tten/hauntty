package daemon

import (
	"bytes"
	"strings"
	"testing"
)

// keyMarker builds a PEM marker at run time: a scanner refuses a source file
// that holds one whole.
func keyMarker(word, label string) string {
	return "-----" + word + " " + label + "PRIVATE " + "KEY-----"
}

// keyBody is n lines of 64 base64 characters that are no real key.
func keyBody(n int) string { return strings.Repeat(strings.Repeat("QUJD", 16)+"\n", n) }

// A private key printed over many lines collapses to one mark between its
// markers: no per-line pattern can reach a body line, they carry no label.
func TestRedactKeyBlockOverLines(t *testing.T) {
	for _, label := range []string{"", "RSA ", "EC ", "OPENSSH ", "ENCRYPTED "} {
		b, e := keyMarker("BEGIN", label), keyMarker("END", label)
		in := "before\n" + b + "\n" + keyBody(12) + e + "\nafter\n"
		want := "before\n" + b + redactedMark + e + "\nafter\n"
		got, n := redactBytes([]byte(in), nil, true)
		if string(got) != want || n != 1 {
			t.Errorf("label %q:\n got %q (%d masked)\nwant %q (1 masked)", label, got, n, want)
		}
	}
}

// A key carried in a JSON value sits inside one line: the markers are what
// bounds it, not the newlines, and everything outside them stays.
func TestRedactKeyBlockInOneLine(t *testing.T) {
	b, e := keyMarker("BEGIN", ""), keyMarker("END", "")
	in := `{"private_key": "` + b + `\n` + "QUJDQUJD" + `\n` + e + `\n", "id": 7}` + "\n"
	want := `{"private_key": "` + b + redactedMark + e + `\n", "id": 7}` + "\n"
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 1 {
		t.Errorf("redact(%q)\n got %q (%d masked)\nwant %q (1 masked)", in, got, n, want)
	}
}

// A key with no END marker is masked to the end of the output: what follows
// could still be key text.
func TestRedactKeyBlockWithoutEndMasksToTheEnd(t *testing.T) {
	b := keyMarker("BEGIN", "EC ")
	in := "a\n" + b + "\n" + keyBody(3) + "more output\n"
	want := "a\n" + b + redactedMark
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 1 {
		t.Errorf("redact(%q)\n got %q (%d masked)\nwant %q (1 masked)", in, got, n, want)
	}
}

// Two keys in one record are two marks; the text between them is ordinary
// output and stays.
func TestRedactTwoKeyBlocks(t *testing.T) {
	rb, rEnd := keyMarker("BEGIN", "RSA "), keyMarker("END", "RSA ")
	eb, eEnd := keyMarker("BEGIN", "EC "), keyMarker("END", "EC ")
	in := "a\n" + rb + "\n" + keyBody(3) + rEnd + "\nbetween\n" + eb + "\n" + keyBody(2) + eEnd + "\nz\n"
	want := "a\n" + rb + redactedMark + rEnd + "\nbetween\n" + eb + redactedMark + eEnd + "\nz\n"
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 2 {
		t.Errorf("redact:\n got %q (%d masked)\nwant %q (2 masked)", got, n, want)
	}
	if strings.Contains(string(got), "QUJDQUJD") {
		t.Errorf("a body line survived: %q", got)
	}
}

// Armour that is not a private key, and an END marker with no BEGIN before it,
// are ordinary text; without --redact nothing is masked at all.
func TestRedactLeavesOtherArmourAlone(t *testing.T) {
	cert := func(word string) string { return "-----" + word + " CERTIFICATE-----" }
	for _, in := range []string{
		cert("BEGIN") + "\n" + keyBody(2) + cert("END") + "\n",
		keyMarker("END", "RSA ") + "\nnothing opens here\n",
	} {
		got, n := redactBytes([]byte(in), nil, true)
		if string(got) != in || n != 0 {
			t.Errorf("redact(%q)\n got %q (%d masked)\nwant it unchanged (0 masked)", in, got, n)
		}
	}
	in := "before\n" + keyMarker("BEGIN", "RSA ") + "\n" + keyBody(12) + keyMarker("END", "RSA ") + "\nafter\n"
	got, n := redactBytes([]byte(in), nil, false)
	if string(got) != in || n != 0 {
		t.Errorf("without credentials: got %q (%d masked), want it unchanged (0 masked)", got, n)
	}
}

// The masker hands one block at a time, so redactBlock has to say where it
// left the key state. A credential on the line that opens a key is masked
// like any other.
func TestRedactBlockCarriesTheKeyState(t *testing.T) {
	b, e := keyMarker("BEGIN", ""), keyMarker("END", "")

	if out, n, inKey := redactBlock([]byte(keyBody(2)), nil, true, true); len(out) != 0 || n != 0 || !inKey {
		t.Errorf("a whole block inside a key: got %q, %d, %v; want empty, 0, true", out, n, inKey)
	}
	if out, n, inKey := redactBlock([]byte(keyBody(2)+e+"\nafter\n"), nil, true, true); string(out) != e+"\nafter\n" || n != 0 || inKey {
		t.Errorf("the block that closes a key: got %q, %d, %v; want %q, 0, false", out, n, inKey, e+"\nafter\n")
	}
	if out, n, inKey := redactBlock([]byte("x\n"+b+"\n"+keyBody(1)), nil, true, false); string(out) != "x\n"+b+redactedMark || n != 1 || !inKey {
		t.Errorf("the block that opens a key: got %q, %d, %v; want %q, 1, true", out, n, inKey, "x\n"+b+redactedMark)
	}

	in := "token=abc123 " + b + "\n" + keyBody(1) + e + "\n"
	want := "token=" + redactedMark + " " + b + redactedMark + e + "\n"
	got, n := redactBytes([]byte(in), nil, true)
	if string(got) != want || n != 2 {
		t.Errorf("redact(%q)\n got %q (%d masked)\nwant %q (2 masked)", in, got, n, want)
	}
}

// A key far longer than a window is one mark: the blocks it spans are dropped,
// the state carries across them, and neither marker is ever cut in half.
func TestMaskerCarriesAKeyBlockAcrossBlocks(t *testing.T) {
	const ordinary = "ordinary output line, nothing in it\n"
	head := strings.Repeat(ordinary, 40)
	b, e := keyMarker("BEGIN", "RSA "), keyMarker("END", "RSA ")
	whole := head + b + "\n" + keyBody(6000) + e + "\n" + head // a body of some 390 KB
	never := head + b + "\n" + keyBody(6000)                   // and one that never ends

	for _, data := range [][]byte{[]byte(whole), []byte(never)} {
		want, wantN := redactBytes(append([]byte(nil), data...), nil, true)
		if wantN != 1 {
			t.Fatalf("whole-buffer masking counted %d, want 1", wantN)
		}
		for _, window := range []int{128, 257, 4096, 0} {
			got, n := streamMask(t, data, nil, true, window)
			if !bytes.Equal(got, want) || n != wantN {
				t.Errorf("window %d: stream masked %d and differs from whole-buffer masking (%d); first difference at byte %d",
					window, n, wantN, firstDiff(got, want))
			}
			if bytes.Contains(got, []byte("QUJDQUJD")) {
				t.Errorf("window %d: a key body line survived", window)
			}
		}
	}
}
