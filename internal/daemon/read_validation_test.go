package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The read op's arguments come from the wire. Before validation a negative
// offset indexed a slice out of range, which took the daemon and every session
// on the host down with it, and a stream name was joined into a path as given.
func TestReadOutputValidatesCallerInput(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "session")
	if err := os.MkdirAll(filepath.Join(dir, "cmd.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "cmd.1", "stdout"), "one\ntwo\nthree\n")
	write(filepath.Join(dir, "cmd.1", "cmdline"), "echo hi\n")
	write(filepath.Join(root, "outside"), "not part of any record\n")
	s := &Session{Dir: dir}

	rejected := []struct {
		name   string
		seq    int
		stream string
		offset int
	}{
		{"negative offset", 1, "stdout", -1},
		{"parent traversal", 1, "../../outside", 0},
		{"absolute path", 1, filepath.Join(root, "outside"), 0},
		{"another record file", 1, "rc", 0},
		{"empty stream", 1, "", 0},
		{"zero seq", 0, "stdout", 0},
		{"negative seq", -1, "stdout", 0},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := readOutput(s, tc.seq, tc.stream, tc.offset, 0)
			if err == nil {
				t.Fatalf("accepted, returned %q", lines)
			}
		})
	}

	accepted := []struct {
		name          string
		stream        string
		offset, limit int
		want          []string
	}{
		{"whole stream", "stdout", 0, 0, []string{"one", "two", "three"}},
		{"offset and limit", "stdout", 1, 1, []string{"two"}},
		{"offset past the end", "stdout", 9, 0, []string{}},
		{"cmdline", "cmdline", 0, 0, []string{"echo hi"}},
		{"stream not written yet", "stderr", 0, 0, []string{}},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readOutput(s, 1, tc.stream, tc.offset, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
