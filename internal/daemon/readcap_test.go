package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// capRecord writes content as the stdout of command 1 of a session that
// exists only as a directory, and returns the session and the file.
func capRecord(t testing.TB, content string) (*Session, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(filepath.Join(dir, "cmd.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cmd.1", "stdout")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Session{Dir: dir}, path
}

// capFollow reads path the way a client does: from offset, following next
// until the daemon says nothing was held back. It fails the test if a part
// is over budget, empty, or does not advance.
func capFollow(t testing.TB, path string, offset, limit, budget int) (lines []string, parts int) {
	t.Helper()
	for {
		part, next, err := readLinesCapped(path, offset, limit, budget)
		if err != nil {
			t.Fatalf("readLinesCapped(offset %d): %v", offset, err)
		}
		parts++
		weight := 0
		for _, l := range part {
			weight += protocol.LineWireLen(l) + 1
		}
		if weight > budget && len(part) > 1 {
			t.Fatalf("a part of %d lines weighs %d on the wire, over the budget of %d", len(part), weight, budget)
		}
		lines = append(lines, part...)
		if next == 0 {
			return lines, parts
		}
		if len(part) == 0 || next != offset+len(part) {
			t.Fatalf("next_offset %d after %d line(s) from offset %d: a client following it would repeat or skip output", next, len(part), offset)
		}
		offset = next
		if limit > 0 {
			if limit -= len(part); limit <= 0 {
				t.Fatalf("the daemon set next_offset although the limit was already met")
			}
		}
	}
}

// A stream longer than one response is answered in parts that each fit, and
// the parts are the stream: nothing repeated, nothing missing, in order.
func TestReadCapSplitsAStreamIntoPartsThatFit(t *testing.T) {
	var want []string
	var content strings.Builder
	for i := 0; i < 500; i++ {
		line := fmt.Sprintf("line %03d %s", i, strings.Repeat("x", i%37))
		want = append(want, line)
		content.WriteString(line + "\n")
	}
	_, path := capRecord(t, content.String())

	got, parts := capFollow(t, path, 0, 0, 1024)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the parts do not add up to the stream: %d lines, want %d", len(got), len(want))
	}
	if parts < 10 {
		t.Fatalf("a 500-line stream came back in %d part(s) under a 1 KiB budget: the cap is not applied", parts)
	}

	// From an offset: the lines of the stream from there.
	if got, _ := capFollow(t, path, 123, 0, 1024); !reflect.DeepEqual(got, want[123:]) {
		t.Fatalf("from offset 123: %d lines, want %d", len(got), len(want)-123)
	}

	// One response under the real budget: unchanged, and no continuation.
	part, next, err := readLinesCapped(path, 0, 0, protocol.MaxReadBytes)
	if err != nil || next != 0 || !reflect.DeepEqual(part, want) {
		t.Fatalf("a stream that fits in one response: %d lines, next %d, err %v", len(part), next, err)
	}
}

// next_offset means "the cap held lines back". A read that ended because the
// caller's limit was met, or because the stream ended, does not set it: a
// client would otherwise fetch lines nobody asked for.
func TestReadCapSetsNextOnlyWhenTheCapEndedTheAnswer(t *testing.T) {
	_, path := capRecord(t, "one\ntwo\nthree\nfour\n")
	for _, tc := range []struct {
		name                  string
		offset, limit, budget int
		want                  []string
		wantNext              int
	}{
		{"limit met", 0, 2, 1 << 20, []string{"one", "two"}, 0},
		{"stream ended", 2, 0, 1 << 20, []string{"three", "four"}, 0},
		{"offset past the end", 9, 0, 1 << 20, []string{}, 0},
		{"limit met exactly at the budget", 0, 2, 12, []string{"one", "two"}, 0}, // "one"+"two" weigh 6+6
		{"cap before the limit", 0, 3, 12, []string{"one", "two"}, 2},            // "three" does not fit
		{"cap before the end", 1, 0, 14, []string{"two", "three"}, 3},            // 6+8, "four" does not fit
		{"the last line fits exactly", 2, 0, 15, []string{"three", "four"}, 0},   // 8+7
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, next, err := readLinesCapped(path, tc.offset, tc.limit, tc.budget)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) || next != tc.wantNext {
				t.Fatalf("got %q next %d, want %q next %d", got, next, tc.want, tc.wantNext)
			}
		})
	}
}

// A response is never empty while lines remain, whatever the budget: a
// client that follows next_offset always advances by at least one line.
func TestReadCapAlwaysAdvances(t *testing.T) {
	_, path := capRecord(t, "one\ntwo\nthree\n")
	for budget := 0; budget < 16; budget++ {
		offset := 0
		for step := 0; ; step++ {
			part, next, err := readLinesCapped(path, offset, 0, budget)
			if err != nil {
				t.Fatal(err)
			}
			if next == 0 {
				if offset+len(part) != 3 {
					t.Fatalf("budget %d: the read ended at line %d of 3", budget, offset+len(part))
				}
				break
			}
			if len(part) == 0 || next != offset+len(part) || step > 3 {
				t.Fatalf("budget %d: %d line(s) from offset %d, next %d", budget, len(part), offset, next)
			}
			offset = next
		}
	}
}

// One line longer than a whole response cannot be continued by a line
// offset. It is cut to fit, starts a response of its own, and says how many
// bytes are missing; the lines around it are untouched.
func TestReadCapCutsALineLongerThanAResponse(t *testing.T) {
	const budget = 4096
	long := strings.Repeat("A", 3*budget) + "TAIL"
	_, path := capRecord(t, "before\n"+long+"\nafter\n")

	got, parts := capFollow(t, path, 0, 0, budget)
	if len(got) != 3 || got[0] != "before" || got[2] != "after" {
		t.Fatalf("lines around the long one changed: %d lines, first %q, last %q", len(got), got[0], got[len(got)-1])
	}
	if parts != 2 {
		t.Fatalf("%d parts, want 2: the long line starts a response of its own", parts)
	}
	cut := got[1]
	if w := protocol.LineWireLen(cut) + 1; w > budget {
		t.Fatalf("the cut line weighs %d on the wire, over the budget of %d", w, budget)
	}
	kept := strings.TrimRight(strings.SplitN(cut, " …", 2)[0], "")
	if !strings.HasPrefix(long, kept) || len(kept) < budget/2 {
		t.Fatalf("the cut line keeps %d bytes that are not a prefix of the line (or far fewer than fit)", len(kept))
	}
	wantNote := fmt.Sprintf("[%d more bytes of this line not shown", len(long)-len(kept))
	if !strings.Contains(cut, wantNote) {
		t.Fatalf("the cut line does not say how much is missing: want %q in …%q", wantNote, cut[len(cut)-100:])
	}

	// Content that inflates on the wire is cut by what it weighs, not by its
	// own length: 2000 control characters are 12000 frame bytes.
	_, path = capRecord(t, strings.Repeat("\x01", 2000)+"\n")
	part, next, err := readLinesCapped(path, 0, 0, budget)
	if err != nil || next != 0 || len(part) != 1 {
		t.Fatalf("%d lines, next %d, err %v", len(part), next, err)
	}
	if w := protocol.LineWireLen(part[0]) + 1; w > budget {
		t.Fatalf("a line of control characters weighs %d on the wire after the cut, over %d", w, budget)
	}
	if !strings.Contains(part[0], "more bytes of this line not shown") {
		t.Fatalf("a line cut for its wire weight carries no note")
	}
}

// The reader never holds more of the file than one response's worth, however
// long a line is: that is what keeps a daemon alive when a command printed
// gigabytes without a newline.
func TestReadBoundedLineHoldsNoMoreThanItsLimit(t *testing.T) {
	const max = 1000
	_, path := capRecord(t, strings.Repeat("z", 300_000)+"\nnext\n")
	part, next, err := readLinesCapped(path, 0, 0, max)
	if err != nil {
		t.Fatal(err)
	}
	if len(part) != 2 || len(part[0]) > max || part[1] != "next" || next != 0 {
		t.Fatalf("%d line(s), first is %d bytes (limit %d), next %d", len(part), len(part[0]), max, next)
	}
	if !strings.Contains(part[0], fmt.Sprintf("[%d more bytes of this line not shown", 300_000-strings.Count(part[0], "z"))) {
		t.Fatalf("the cut line miscounts what it left out: …%q", part[0][len(part[0])-90:])
	}
}

// What the read op writes for a stream that fits in one response is, byte
// for byte, what it wrote before the cap: an older client sees no change.
func TestReadResponseBelowTheCapIsUnchangedOnTheWire(t *testing.T) {
	s, _ := capRecord(t, "one\ntwo\nthree\n")
	var frame bytes.Buffer
	(&Daemon{}).handleRead(protocol.NewEncoder(&frame), s, &protocol.Request{Op: protocol.OpRead, Seq: 1, Stream: "stdout"})
	const want = `{"op":"data","seq":1,"stream":"stdout","lines":["one","two","three"]}` + "\n"
	if frame.String() != want {
		t.Fatalf("frame:\n got %s want %s", frame.String(), want)
	}
}

// olderClientResponse is the part of the response envelope a client that
// predates next_offset knows for a read.
type olderClientResponse struct {
	Op        string   `json:"op"`
	Seq       int      `json:"seq,omitempty"`
	Stream    string   `json:"stream,omitempty"`
	DataLines []string `json:"lines,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// The real cap over the real handler, with the content that inflates most:
// every frame the daemon writes is one the decoder accepts, the parts add up
// to the record, and a client that predates next_offset still decodes the
// first part as a well-formed answer.
func TestReadOpAnswersAHugeStreamInFramesThatFit(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("writes and reads a 12 MiB record")
	}
	// 12 MiB of control characters is 72 MiB of JSON: three frames' worth.
	line := strings.Repeat("\x01", 4095) + "\n"
	const n = 3 * 1024
	s, path := capRecord(t, strings.Repeat(line, n))
	wantSum := sha256.Sum256([]byte(strings.Repeat(line, n)))

	d := &Daemon{}
	sum := sha256.New()
	offset, frames, lines := 0, 0, 0
	for {
		var frame bytes.Buffer
		d.handleRead(protocol.NewEncoder(&frame), s, &protocol.Request{Op: protocol.OpRead, Seq: 1, Stream: "stdout", Offset: offset})
		frames++
		if frame.Len() > protocol.MaxFrameBytes {
			t.Fatalf("frame %d is %d bytes, over the %d a decoder accepts", frames, frame.Len(), protocol.MaxFrameBytes)
		}
		raw := append([]byte(nil), frame.Bytes()...)
		var resp protocol.Response
		if err := protocol.NewDecoder(&frame).Decode(&resp); err != nil {
			t.Fatalf("frame %d (%d bytes) is refused by the decoder: %v", frames, len(raw), err)
		}
		if resp.Op != protocol.OpData {
			t.Fatalf("frame %d: %+v", frames, resp.Error)
		}
		if frames == 1 {
			var old olderClientResponse
			if err := json.Unmarshal(raw, &old); err != nil || old.Op != "data" || len(old.DataLines) != len(resp.DataLines) || old.Error != "" {
				t.Fatalf("a client without next_offset decodes the first part as op %q, %d lines, err %v", old.Op, len(old.DataLines), err)
			}
			if resp.NextOffset == 0 {
				t.Fatalf("72 MiB of JSON came back as one %d-byte frame with no next_offset", len(raw))
			}
		}
		for _, l := range resp.DataLines {
			sum.Write([]byte(l + "\n"))
		}
		lines += len(resp.DataLines)
		if resp.NextOffset == 0 {
			break
		}
		if resp.NextOffset != offset+len(resp.DataLines) || len(resp.DataLines) == 0 {
			t.Fatalf("frame %d: next_offset %d after %d lines from %d", frames, resp.NextOffset, len(resp.DataLines), offset)
		}
		offset = resp.NextOffset
	}
	if lines != n || !bytes.Equal(sum.Sum(nil), wantSum[:]) {
		t.Fatalf("%d lines in %d frames (want %d lines); content differs from the record: %v", lines, frames, n, !bytes.Equal(sum.Sum(nil), wantSum[:]))
	}
	if frames < 3 {
		t.Fatalf("%d frame(s) for 72 MiB of JSON", frames)
	}
	_ = path
}

// FuzzReadCap gives the capped reader any record, offset, limit and budget.
// Following next_offset must always terminate, never repeat or skip a line,
// keep every multi-line part within the budget, and add up to exactly the
// lines of the content for the same request (refLines) whenever no single
// line is over the budget (a longer line is cut, and must then say so).
//
//	tools/ci/fuzz.sh FuzzReadCap 30s
func FuzzReadCap(f *testing.F) {
	f.Add([]byte("one\ntwo\nthree\n"), 0, 0, 12)
	f.Add([]byte("no newline at the end"), 0, 0, 8)
	f.Add([]byte("\n\n\n"), 1, 0, 1)
	f.Add([]byte("a<b>&c\n\x01\x02\xff\n"), 0, 1, 20)
	f.Add([]byte(strings.Repeat("long ", 200)+"\nshort\n"), 0, 0, 300)
	f.Add([]byte(""), 0, 0, 0)
	dir := f.TempDir()
	path := filepath.Join(dir, "stdout")
	f.Fuzz(func(t *testing.T, content []byte, offset, limit, budget int) {
		if offset < 0 || offset > 1<<16 || len(content) > 1<<16 {
			return
		}
		budget = budget%2048 + 1
		if budget < 1 {
			budget += 2048
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		want := refLines(string(content), offset, limit)
		got, _ := capFollow(t, path, offset, limit, budget)
		if len(got) != len(want) {
			t.Fatalf("%d lines following next_offset, the content has %d", len(got), len(want))
		}
		for i := range want {
			if got[i] == want[i] {
				continue
			}
			if protocol.LineWireLen(want[i])+1 <= budget {
				t.Fatalf("line %d fits the budget and came back changed: %q, want %q", i, got[i], want[i])
			}
			if !strings.Contains(got[i], "more bytes of this line not shown") {
				t.Fatalf("line %d was cut without saying so: %q", i, got[i])
			}
		}
	})
}
