package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// FuzzReadOutput gives the read op's arguments every value a peer can send,
// through the reader the read op calls (ReadOutputCapped). It must never
// panic, and never return a byte from outside the one file of the one
// record the request names: what it returns is exactly the lines of that
// file from the offset, or nothing at all. The session directory holds a
// canary in every other file a traversal could reach: the record's own rc
// and cwd, its pending file, the session log, files beside the session
// directory; and another record (cmd.12) holds lines of its own, which only
// a request for seq 12 may return.
//
//	tools/ci/fuzz.sh FuzzReadOutput 30s
func FuzzReadOutput(f *testing.F) {
	root := f.TempDir()
	dir := filepath.Join(root, "s")
	for _, d := range []string{"cmd.1", "cmd.12"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			f.Fatal(err)
		}
	}
	const canary = "OUTSIDE-THE-RECORD"
	record := map[string]string{
		"stdout":  "a\nb\nc\n",
		"stderr":  "e\nno newline at the end",
		"cmdline": "echo\n",
	}
	files := map[string]string{
		filepath.Join(dir, "cmd.1", "rc"):         canary + "\n",
		filepath.Join(dir, "cmd.1", "cwd"):        canary + "\n",
		filepath.Join(dir, "cmd.1.pending"):       canary + "\n",
		filepath.Join(dir, "cmd.12", "stdout"):    "twelve\n",
		filepath.Join(dir, "session.log"):         canary + "\n",
		filepath.Join(root, "outside"):            canary + "\n",
		filepath.Join(root, "stdout"):             canary + "\n",
		filepath.Join(dir, "cmd.1", "stdout.old"): canary + "\n",
	}
	for name, content := range record {
		files[filepath.Join(dir, "cmd.1", name)] = content
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			f.Fatal(err)
		}
	}
	s := &Session{Dir: dir}

	f.Add(1, "stdout", 0, 0)
	f.Add(1, "stderr", 1, 1)
	f.Add(1, "cmdline", 0, 1)
	f.Add(1, "stdout", -1, 0)
	f.Add(1, "stdout", 2, -3)
	f.Add(1, "stdout", 1<<62, 1)
	f.Add(1, "../../outside", 0, 0)
	f.Add(1, "../session.log", 0, -5)
	f.Add(1, "../../stdout", 0, 0)
	f.Add(1, "../cmd.1.pending", 0, 0)
	f.Add(1, "stdout/../rc", 0, 0)
	f.Add(1, "./stdout", 0, 0)
	f.Add(1, "stdout.old", 0, 0)
	f.Add(1, "stdout\x00", 0, 0)
	f.Add(1, "STDOUT", 0, 0)
	f.Add(1, filepath.Join(root, "outside"), 0, 0)
	f.Add(-1, "rc", 1<<62, 1)
	f.Add(0, "", 0, 0)
	f.Add(0, "stdout", 0, 0)
	f.Add(12, "stdout", 0, 0)
	f.Add(-11, "stdout", 0, 0)
	f.Fuzz(func(t *testing.T, seq int, stream string, offset, limit int) {
		lines, next, err := s.ReadOutputCapped(seq, stream, offset, limit)
		if err != nil {
			if lines != nil || next != 0 {
				t.Fatalf("ReadOutputCapped(%d, %q, %d, %d) refused and still returned %q, next %d", seq, stream, offset, limit, lines, next)
			}
			return
		}
		for _, l := range lines {
			if strings.Contains(l, canary) {
				t.Fatalf("ReadOutputCapped(%d, %q, %d, %d) returned a line from outside the record", seq, stream, offset, limit)
			}
		}
		// Only the three streams of a record are readable at all; a stream
		// of a record that has no such file holds nothing yet.
		want := []string{}
		switch {
		case !readableStreams[stream]:
			t.Fatalf("ReadOutputCapped(%d, %q, %d, %d) accepted a stream name outside the set", seq, stream, offset, limit)
		case seq == 1:
			want = refLines(record[stream], offset, limit)
		case seq == 12 && stream == "stdout":
			want = refLines("twelve\n", offset, limit)
		}
		if !reflect.DeepEqual(lines, want) || next != 0 {
			t.Fatalf("ReadOutputCapped(%d, %q, %d, %d) = %q, next %d; the file holds %q from there", seq, stream, offset, limit, lines, next, want)
		}
	})
}
