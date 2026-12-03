package cli

import (
	"encoding/json"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// followDaemon answers read requests on one end of a pipe with the frames
// reply returns, written as raw JSON so a test can send exactly what a
// daemon of some other version would. It records every request it saw.
func followDaemon(t *testing.T, reply func(n int, req protocol.Request) string) (*protocol.Encoder, *protocol.Decoder, func() []protocol.Request) {
	t.Helper()
	client, server := net.Pipe()
	deadline := time.Now().Add(10 * time.Second)
	client.SetDeadline(deadline)
	server.SetDeadline(deadline)
	var seen []protocol.Request
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		dec := protocol.NewDecoder(server)
		for n := 0; ; n++ {
			var req protocol.Request
			if err := dec.Decode(&req); err != nil {
				return
			}
			seen = append(seen, req)
			if _, err := server.Write([]byte(reply(n, req) + "\n")); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { client.Close(); <-done })
	return protocol.NewEncoder(client), protocol.NewDecoder(client), func() []protocol.Request {
		client.Close()
		<-done
		return seen
	}
}

func jsonLines(lines ...string) string {
	b, _ := json.Marshal(lines)
	return string(b)
}

// A daemon that predates the cap answers a read in one response and has no
// next_offset: the new client must take that as the whole answer and ask
// nothing more.
func TestReadFollowingAgainstADaemonWithoutTheCap(t *testing.T) {
	enc, dec, requests := followDaemon(t, func(int, protocol.Request) string {
		return `{"op":"data","seq":4,"stream":"stdout","lines":["one","two","three"]}`
	})
	got, err := fetchStream(enc, dec, "0a1b2c3d", 4, "stdout", 0, 0)
	if err != nil || !reflect.DeepEqual(got, []string{"one", "two", "three"}) {
		t.Fatalf("lines %q, err %v", got, err)
	}
	if n := len(requests()); n != 1 {
		t.Fatalf("%d requests to a daemon that set no next_offset, want 1", n)
	}
}

// A capped answer is followed to its end: each request starts where the
// daemon said, the limit shrinks by what has arrived, and the caller gets
// the lines in order as one stream.
func TestReadFollowingFollowsNextOffset(t *testing.T) {
	parts := [][]string{{"a", "b"}, {"c"}, {"d", "e", "f"}}
	enc, dec, requests := followDaemon(t, func(n int, req protocol.Request) string {
		next := ""
		if n < len(parts)-1 {
			next = `,"next_offset":` + strings.TrimSpace(string(mustJSON(req.Offset+len(parts[n]))))
		}
		return `{"op":"data","seq":4,"stream":"stdout","lines":` + jsonLines(parts[n]...) + next + `}`
	})
	got, err := fetchStream(enc, dec, "0a1b2c3d", 4, "stdout", 10, 50)
	if err != nil || !reflect.DeepEqual(got, []string{"a", "b", "c", "d", "e", "f"}) {
		t.Fatalf("lines %q, err %v", got, err)
	}
	var offsets, limits []int
	for _, r := range requests() {
		if r.Op != protocol.OpRead || r.Seq != 4 || r.SID != "0a1b2c3d" || r.Stream != "stdout" {
			t.Fatalf("a continuation changed what is read: %+v", r)
		}
		offsets, limits = append(offsets, r.Offset), append(limits, r.Limit)
	}
	if !reflect.DeepEqual(offsets, []int{10, 12, 13}) || !reflect.DeepEqual(limits, []int{50, 48, 47}) {
		t.Fatalf("offsets %v limits %v, want [10 12 13] and [50 48 47]", offsets, limits)
	}
}

// The caller's limit ends the read even if the daemon offers more.
func TestReadFollowingStopsAtTheLimit(t *testing.T) {
	enc, dec, requests := followDaemon(t, func(n int, req protocol.Request) string {
		return `{"op":"data","lines":["x","y"],"next_offset":` + string(mustJSON(req.Offset+2)) + `}`
	})
	got, err := fetchStream(enc, dec, "", 1, "stdout", 0, 4)
	if err != nil || len(got) != 4 {
		t.Fatalf("%d lines, err %v; want the 4 that were asked for", len(got), err)
	}
	if n := len(requests()); n != 2 {
		t.Fatalf("%d requests for a limit of 4 served two lines at a time, want 2", n)
	}
}

// next_offset comes from the daemon. One that does not continue exactly
// after the lines just sent would make the client loop forever, repeat
// output or silently skip some: it is refused, and nothing more is asked.
func TestReadFollowingRefusesAContinuationThatDoesNotFollow(t *testing.T) {
	for name, frame := range map[string]string{
		"backwards":        `{"op":"data","lines":["a","b"],"next_offset":3}`,
		"the same offset":  `{"op":"data","lines":["a","b"],"next_offset":5}`,
		"a gap":            `{"op":"data","lines":["a","b"],"next_offset":9}`,
		"no lines at all":  `{"op":"data","lines":[],"next_offset":6}`,
		"negative":         `{"op":"data","lines":["a","b"],"next_offset":-1}`,
		"lines left out":   `{"op":"data","next_offset":7}`,
		"far past the end": `{"op":"data","lines":["a"],"next_offset":9223372036854775807}`,
	} {
		t.Run(name, func(t *testing.T) {
			enc, dec, requests := followDaemon(t, func(int, protocol.Request) string { return frame })
			var emitted int
			err := readFollowing(enc, dec, protocol.Request{Op: protocol.OpRead, Seq: 1, Stream: "stdout", Offset: 5},
				func(l []string) { emitted += len(l) })
			if err == nil || !strings.Contains(err.Error(), "continuation offset") {
				t.Fatalf("err = %v, want the continuation refused", err)
			}
			if n := len(requests()); n != 1 {
				t.Fatalf("%d requests: the client kept following a continuation it should refuse", n)
			}
		})
	}
}

// A refusal from the daemon in the middle of a followed read is the read's
// error, with the lines that had arrived already handed over.
func TestReadFollowingReportsADaemonError(t *testing.T) {
	enc, dec, _ := followDaemon(t, func(n int, req protocol.Request) string {
		if n == 0 {
			return `{"op":"data","lines":["a"],"next_offset":1}`
		}
		return `{"op":"error","error":"read: the output of seq 1 is masked when the command completes"}`
	})
	var got []string
	err := readFollowing(enc, dec, protocol.Request{Op: protocol.OpRead, Seq: 1, Stream: "stdout"}, func(l []string) { got = append(got, l...) })
	if err == nil || !strings.Contains(err.Error(), "masked") || !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("err %v, lines %q", err, got)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
