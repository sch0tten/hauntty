package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// What peek shows. The terminal of a session receives a command's output
// only when the command ends: the wrapper sends stdout and stderr to the
// command's record (cmd.N/stdout, cmd.N/stderr) and copies the record to
// the terminal afterwards (wrapper.go). So while a command runs, its
// output is in its record and not on the terminal, and peek adds the tail
// of that record to the terminal's lines, attributed line by line:
//
//	<the terminal's last lines, and the line it has not ended yet>
//	--- seq 7 is running: its output so far, from its record (the terminal shows it when the command ends) ---
//	[stdout] fetching
//	[stdout] Continue? [y/N]
//	[stderr] warning: cache is cold
//
// The record is read, never changed and never sat between the command and
// its files: what the command writes, the exit code, the process groups
// and the masks are exactly as without peek. The rules:
//
//   - The running command is the session's earliest command that has not
//     ended. One whose exit code is written (cmd.N/rc) has ended, whatever
//     the monitor has noticed yet: from then on the terminal holds its
//     output, and peek shows the terminal only, as for any ended command.
//     In the moment between the command's end and that file, the wrapper
//     is copying the record to the terminal, so a line can be in both
//     parts; the labelled part is the record.
//   - A command whose output is to be masked (--stdin-file, --redact)
//     shows none of it: the record holds the unmasked text until it ends,
//     and nothing serves it before the masks are written
//     (commandState.Unmasked). Peek says that its output is withheld.
//   - stdout first, then stderr: the two files carry no order between
//     them. Each shows its last n lines at most, read from at most
//     peekTailBytes at the file's end through openRegular, so a record of
//     gigabytes or a FIFO planted at its name costs nothing. A line longer
//     than peekLineMax keeps its end, the part that changes last (a
//     progress line, a prompt), and says how much of it is not shown. A
//     line redrawn with carriage returns shows what a terminal would: the
//     text after the last one.
//   - The terminal's line that has not ended yet is shown while a command
//     runs: a program that asks on the terminal itself (sudo, ssh, passwd)
//     ends no line before it is answered.
//   - One reply fits in one frame. The terminal keeps up to 1000 lines of
//     up to maxPTYLine bytes each, and a byte can weigh six in the frame,
//     so the lines asked for can weigh more than a frame carries. The
//     reply holds at most peekReplyBytes of lines, counted as the read cap
//     counts them (protocol.LineWireLen); the record's part is kept whole,
//     since it is bounded by peekTailBytes, and the terminal's oldest lines
//     are left out first, behind a first line that says how many.

const (
	// peekTailBytes is the most peek reads of each stream of a running
	// command's record, from its end.
	peekTailBytes = 64 << 10
	// peekLineMax is the most peek shows of one line of a record.
	peekLineMax = 4 << 10
	// peekReplyBytes is the most the lines of one peek reply weigh in the
	// frame: the budget of a read response, which leaves room for the
	// envelope under protocol.MaxFrameBytes.
	peekReplyBytes = protocol.MaxReadBytes
)

// peekView is what peek answers: the lines, and the command whose record
// they include (0 when none was running).
type peekView struct {
	lines []string
	seq   int
}

// Peek returns the last n lines of the terminal and, while a command runs,
// the tail of its record (see the rules at the top of this file).
func (s *Session) Peek(n int) []string {
	return s.peek(n).lines
}

func (s *Session) peek(n int) peekView {
	seq, quiet := s.runningForPeek()
	if seq > 0 {
		if _, err := os.Lstat(filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq), "rc")); err == nil {
			seq = 0 // it has ended; the terminal holds its output
		}
	}
	lines := s.terminalLines(n, seq > 0)
	if seq == 0 {
		return peekView{lines: capTerminalLines(lines, peekReplyBytes)}
	}
	tail := s.recordTail(seq, quiet, n)
	lines = capTerminalLines(lines, peekReplyBytes-linesWireLen(tail))
	return peekView{lines: append(lines, tail...), seq: seq}
}

// linesWireLen is what lines weigh in a response: each one's JSON string
// and its separator.
func linesWireLen(lines []string) int {
	n := 0
	for _, l := range lines {
		n += protocol.LineWireLen(l) + 1
	}
	return n
}

// capTerminalLines keeps the newest of the terminal's lines that weigh at
// most budget bytes in a response, and when it leaves any out, puts first
// a line that says how many. The newest line is the one a caller is
// looking for (a prompt, the end of a progress line), so the oldest go.
func capTerminalLines(lines []string, budget int) []string {
	if linesWireLen(lines) <= budget {
		return lines
	}
	room := budget - clipNoteRoom
	keep := len(lines)
	for used := 0; keep > 0; keep-- {
		cost := protocol.LineWireLen(lines[keep-1]) + 1
		if used+cost > room {
			break
		}
		used += cost
	}
	note := fmt.Sprintf("… [%d earlier lines of the terminal not shown: they are more than one peek reply carries]", keep)
	return append([]string{note}, lines[keep:]...)
}

// runningForPeek is the session's earliest command that has not ended, and
// whether its output waits for masks.
func (s *Session) runningForPeek() (seq int, quiet bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq, _ = s.runningBeforeLocked()
	if cs, ok := s.running[seq]; ok {
		quiet = cs.Unmasked
	}
	return seq, quiet
}

// recordTail is the labelled part of peek for running command seq.
func (s *Session) recordTail(seq int, quiet bool, n int) []string {
	if quiet {
		return []string{fmt.Sprintf("--- seq %d is running: its output is masked when it ends and is withheld until then ---", seq)}
	}
	var body []string
	for _, stream := range []string{"stdout", "stderr"} {
		path, err := s.streamPath(seq, stream, 0)
		if err != nil {
			continue
		}
		tail, err := tailLines(path, n, peekTailBytes, peekLineMax)
		if err != nil {
			body = append(body, fmt.Sprintf("[%s] (not readable: %v)", stream, err))
			continue
		}
		for _, l := range tail {
			body = append(body, "["+stream+"] "+l)
		}
	}
	if len(body) == 0 {
		return []string{fmt.Sprintf("--- seq %d is running: no output yet (the terminal shows its output when the command ends) ---", seq)}
	}
	head := fmt.Sprintf("--- seq %d is running: its output so far, from its record (the terminal shows it when the command ends) ---", seq)
	return append([]string{head}, body...)
}

// tailLines returns the last n lines of the file at path, reading at most
// window bytes from its end; a file that does not exist has none. When the
// window begins inside a line, that line says its start is not shown. Each
// line is cut to its last lineMax bytes, between characters.
func tailLines(path string, n, window, lineMax int) ([]string, error) {
	out := []string{}
	if n <= 0 {
		return out, nil
	}
	f, fi, err := openRegular(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	defer f.Close()

	size := fi.Size()
	start := size - int64(window)
	if start < 0 {
		start = 0
	}
	// One byte before the window says whether it starts a line.
	from := start
	if from > 0 {
		from--
	}
	buf := make([]byte, size-from)
	got, err := f.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	buf = buf[:got]
	cutHead := false
	if start > 0 && len(buf) > 0 {
		cutHead = buf[0] != '\n'
		buf = buf[1:]
	}
	if len(buf) == 0 {
		return out, nil
	}
	buf = bytes.TrimSuffix(buf, []byte{'\n'})
	lines := bytes.Split(buf, []byte{'\n'})
	if cutHead && len(lines) > 1 && len(lines[0]) == 0 {
		// The window opens on the newline that ends a line begun before
		// it: nothing of that line is in the window.
		lines, cutHead = lines[1:], false
	}
	if len(lines) > n {
		lines, cutHead = lines[len(lines)-n:], false
	}
	for i, l := range lines {
		out = append(out, peekLine(l, lineMax, cutHead && i == 0))
	}
	return out, nil
}

// peekLine is one line of a record as peek shows it: ANSI sequences
// stripped, what a terminal would show of a line redrawn with carriage
// returns, and at most its last max bytes, with a note when something is
// left out. headCut says that the line began before the bytes read.
func peekLine(b []byte, max int, headCut bool) string {
	b = bytes.TrimRight(b, "\r")
	if i := bytes.LastIndexByte(b, '\r'); i >= 0 {
		b = b[i+1:]
	}
	dropped := 0
	if len(b) > max {
		i := len(b) - max
		for i < len(b) && !utf8.RuneStart(b[i]) {
			i++
		}
		dropped, b = i, b[i:]
	}
	line := stripANSI(string(b))
	switch {
	case headCut && dropped > 0:
		return fmt.Sprintf("… [the start of this line and %d more bytes of it not shown] %s", dropped, line)
	case headCut:
		return "… [the start of this line is not shown] " + line
	case dropped > 0:
		return fmt.Sprintf("… [%d earlier bytes of this line not shown] %s", dropped, line)
	}
	return line
}
