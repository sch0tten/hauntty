package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// Only the newline pwd adds is stripped from the recorded cwd. A directory
// name may end in a space, and `upgrade` restores a session into exactly
// this path: trimmed, it would be the wrong directory or a missing one.
func TestLoadCWDKeepsTrailingSpace(t *testing.T) {
	for in, want := range map[string]string{
		"/tmp/build \n": "/tmp/build ",
		"/tmp/a\nb\n":   "/tmp/a\nb",
		" /lead\n":      " /lead",
		"/srv":          "/srv",
		"\n":            "",
	} {
		if got := pwdOutput([]byte(in)); got != want {
			t.Errorf("pwdOutput(%q) = %q, want %q", in, got, want)
		}
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "cmd.3"), 0o700)
	os.WriteFile(filepath.Join(dir, "cmd.3", "cwd"), []byte("/tmp/build \n"), 0o600)
	s := &Session{Dir: dir}
	if got := s.LoadCWD(3); got != "/tmp/build " {
		t.Errorf("LoadCWD = %q", got)
	}
}

// rc, cwd and the wrapper's ready file are small by construction, and they
// sit where the session's commands can write. A file there that is larger
// than what the wrapper writes is not read into memory and is not taken for
// a result.
func TestRecordFilesAreReadWithABound(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(dir, "cmd.1")
	if err := os.MkdirAll(rec, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Session{Dir: dir, running: map[int]*commandState{}, cwd: "/home/ops"}

	// A number followed by megabytes of blank lines trims to that number.
	if err := os.WriteFile(filepath.Join(rec, "rc"), []byte("7"+strings.Repeat("\n", 4<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	if done, rc, err := s.Poll(1); done || err != nil {
		t.Errorf("an oversized rc file was taken for a result: done=%v rc=%d err=%v", done, rc, err)
	}
	if err := os.WriteFile(filepath.Join(rec, "cwd"), []byte("/"+strings.Repeat("a", 4<<20)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.LoadCWD(1); got != "/home/ops" {
		t.Errorf("an oversized cwd file became the session's directory (%d bytes)", len(got))
	}

	path := filepath.Join(dir, "small")
	for size, wantErr := range map[int]error{0: nil, 31: nil, 32: nil, 33: errTooLarge, 1 << 20: errTooLarge} {
		if err := os.WriteFile(path, bytes.Repeat([]byte("9"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		data, err := readSmall(path, 32)
		if !errors.Is(err, wantErr) || (err == nil && len(data) != size) {
			t.Errorf("readSmall of %d bytes with a bound of 32: %d bytes, %v; want error %v", size, len(data), err, wantErr)
		}
	}
}

// readOutput reads a command's stream through the read op's reader and
// fails when the response cap held lines back: the records the tests read
// whole are far below it.
func readOutput(s *Session, seq int, stream string, offset, limit int) ([]string, error) {
	lines, next, err := s.ReadOutputCapped(seq, stream, offset, limit)
	if err == nil && next != 0 {
		err = fmt.Errorf("the response cap held lines back from line %d", next)
	}
	return lines, err
}

// The definitions the streaming readers must agree with: split the whole
// file on newlines and drop the empty element a final newline leaves.
func refLines(data string, offset, limit int) []string {
	lines := strings.Split(data, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if offset >= len(lines) {
		return []string{}
	}
	lines = lines[offset:]
	if limit > 0 && limit < len(lines) {
		lines = lines[:limit]
	}
	return lines
}

func TestStreamingReadersMatchTheWholeFileDefinition(t *testing.T) {
	long := strings.Repeat("x", 200*1024) // longer than the read buffer
	inputs := []string{
		"", "\n", "a", "a\n", "a\nb", "a\nb\n", "\n\n", "a\n\nb\n", "\r\n",
		long, long + "\n", "a\n" + long + "\nb", long + "\n" + long,
	}
	rng := rand.New(rand.NewSource(1))
	for range 200 {
		var b strings.Builder
		for range rng.Intn(40) {
			b.WriteString(strings.Repeat("y", rng.Intn(5)))
			if rng.Intn(4) != 0 {
				b.WriteByte('\n')
			}
		}
		inputs = append(inputs, b.String())
	}

	path := filepath.Join(t.TempDir(), "stdout")
	for _, in := range inputs {
		if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		all := refLines(in, 0, 0)
		if got := CountLines(path); got != len(all) {
			t.Fatalf("CountLines = %d, want %d (input %d bytes, starts %.20q)", got, len(all), len(in), in)
		}
		for _, c := range [][2]int{{0, 0}, {0, 1}, {1, 0}, {1, 2}, {2, 1}, {len(all), 0}, {len(all) + 3, 5}, {0, len(all) + 9}} {
			got, next, err := readLinesCapped(path, c[0], c[1], protocol.MaxReadBytes)
			if err != nil || next != 0 {
				t.Fatalf("readLinesCapped(offset %d, limit %d): next %d, err %v", c[0], c[1], next, err)
			}
			if want := refLines(in, c[0], c[1]); !reflect.DeepEqual(got, want) {
				t.Fatalf("readLinesCapped(offset %d, limit %d): %d lines, want %d (input %d bytes, starts %.20q)", c[0], c[1], len(got), len(want), len(in), in)
			}
			if got == nil {
				t.Fatal("readLinesCapped returned nil; the wire needs an empty list")
			}
		}
	}

	if got, _, err := readLinesCapped(filepath.Join(t.TempDir(), "absent"), 0, 0, protocol.MaxReadBytes); err != nil || got == nil || len(got) != 0 {
		t.Errorf("a missing file: %v, %v", got, err)
	}
	if got := CountLines(filepath.Join(t.TempDir(), "absent")); got != 0 {
		t.Errorf("CountLines of a missing file = %d", got)
	}
}
