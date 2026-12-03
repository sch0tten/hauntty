package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A command can print gigabytes. A read that answered with the whole stream
// in one response would hold all of it in memory, and the frame it then
// wrote would be over what the peer's decoder accepts: the client would see
// a dropped connection where it had asked for output.
//
// ReadOutputCapped is the read op's reader. It answers with as many of the
// requested lines as fit in one response (protocol.MaxReadBytes) and says
// where the rest starts. The first line is always returned, so a client
// that follows next always advances; a single line that is over the cap by
// itself is cut to fit and says how much of it is missing.

// ReadOutputCapped returns lines of one file of a command record (stdout,
// stderr or cmdline) from line offset, at most limit of them (0 = all that
// remain), up to the response cap. next is the line offset to continue from
// when the cap, not the limit or the end of the stream, ended the answer;
// otherwise 0. A file the command has not written yet is no lines.
func (s *Session) ReadOutputCapped(seq int, stream string, offset, limit int) (lines []string, next int, err error) {
	path, err := s.streamPath(seq, stream, offset)
	if err != nil {
		return nil, 0, err
	}
	return readLinesCapped(path, offset, limit, protocol.MaxReadBytes)
}

// clipNoteRoom is kept free at the end of a cut line for the note that says
// how many bytes are missing.
const clipNoteRoom = 160

// readLinesCapped returns up to limit lines of a file from line offset
// (limit 0 means all that remain), within a budget: the lines returned weigh
// at most budget bytes in a response (protocol.LineWireLen of each, plus one
// for its separator). It reads the file as a stream and never holds more
// than budget bytes of it; lines before the offset are skipped without
// being held.
func readLinesCapped(path string, offset, limit, budget int) (out []string, next int, err error) {
	out = []string{} // never nil: the wire carries [] for "no lines"
	f, _, err := openRegular(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	for skipped := 0; skipped < offset; skipped++ {
		if more, err := discardLine(r); err != nil {
			return nil, 0, err
		} else if !more {
			return out, 0, nil
		}
	}
	used := 0
	for limit <= 0 || len(out) < limit {
		line, dropped, ok, err := readBoundedLine(r, budget)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			return out, 0, nil // the stream ended
		}
		cost := protocol.LineWireLen(line) + 1
		if dropped > 0 || cost > budget {
			if len(out) > 0 {
				// A line this long starts a response of its own.
				return out, offset + len(out), nil
			}
			keep := protocol.LineWirePrefix(line, budget-1-clipNoteRoom)
			dropped += len(line) - keep
			line = line[:keep] + fmt.Sprintf(" … [%d more bytes of this line not shown: it is longer than one read response carries]", dropped)
			cost = protocol.LineWireLen(line) + 1
		}
		if len(out) > 0 && used+cost > budget {
			return out, offset + len(out), nil
		}
		out = append(out, line)
		used += cost
	}
	return out, 0, nil
}

// readBoundedLine reads one line without its newline, holding at most max
// bytes of it; dropped is how many bytes of the line were read past that
// and not kept. ok is false when the stream ended before any byte of a line.
func readBoundedLine(r *bufio.Reader, max int) (line string, dropped int, ok bool, err error) {
	var buf []byte
	for {
		chunk, rerr := r.ReadSlice('\n')
		if len(chunk) > 0 {
			ok = true
		}
		ended := rerr == nil // the chunk ends with the newline
		if ended {
			chunk = chunk[:len(chunk)-1]
		}
		if room := max - len(buf); len(chunk) > room {
			if room < 0 {
				room = 0
			}
			dropped += len(chunk) - room
			chunk = chunk[:room]
		}
		buf = append(buf, chunk...)
		switch {
		case rerr == nil:
			return string(buf), dropped, true, nil
		case errors.Is(rerr, bufio.ErrBufferFull):
			continue // a line longer than the reader's buffer
		case errors.Is(rerr, io.EOF):
			return string(buf), dropped, ok, nil // a last line with no newline, or nothing
		default:
			return "", 0, false, rerr
		}
	}
}
