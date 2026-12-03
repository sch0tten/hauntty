package daemon

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// Poll checks if a command has completed by looking for the rc file.
func (s *Session) Poll(seq int) (done bool, rc int, err error) {
	rcPath := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq), "rc")
	data, err := readSmall(rcPath, maxRCBytes)
	if err != nil {
		var special *notRegularError
		if os.IsNotExist(err) || errors.Is(err, errTooLarge) || errors.As(err, &special) {
			return false, 0, nil
		}
		return false, 0, err
	}

	// A file that does not hold a number is not a result. Reading it as 0
	// would report a command that is about to fail as a success. The wrapper
	// renames a complete file into place, but the file is in a directory
	// the session's own commands can write to.
	code, perr := strconv.Atoi(strings.TrimSpace(string(data)))
	if perr != nil {
		return false, 0, nil
	}

	s.mu.Lock()
	s.settleLocked(seq, code)
	s.mu.Unlock()

	return true, code, nil
}

// closeRecord completes the record of a command whose exit code the wrapper
// did not write, so that the record on disk says the command has ended: a
// reader that finds rc finds a cmdline and a cwd beside it, as for any other
// command. rc is linked into place, never renamed over an existing file: if
// the wrapper wrote the command's real exit code in the same instant, that
// one stays.
//
// The command's pending text and stdin payload are removed (the payload may
// be a secret, and a command that never started would otherwise leave it on
// disk), unless wrapperWillFinish: a withdrawn command is still in the
// shell's queue, and the wrapper reads its pending file when it gets there.
func (s *Session) closeRecord(seq, rc int, cmd string, wrapperWillFinish bool) error {
	dir := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq))
	if err := os.Mkdir(dir, stateDirMode); err != nil && !os.IsExist(err) {
		return err
	}
	if !wrapperWillFinish {
		osguard.Remove(filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.pending", seq)))
		osguard.Remove(filepath.Join(s.Dir, fmt.Sprintf("cmd.%d.stdin", seq)))
	}
	// What the wrapper writes first, if it did not get that far.
	for name, content := range map[string]string{"cmdline": cmd, "cwd": s.GetCWD() + "\n"} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			continue
		}
		if err := os.WriteFile(path, []byte(content), stateFileMode); err != nil {
			return err
		}
	}
	tmp := filepath.Join(dir, "rc.closing")
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(rc)+"\n"), stateFileMode); err != nil {
		return err
	}
	defer osguard.Remove(tmp)
	if err := os.Link(tmp, filepath.Join(dir, "rc")); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

// The small files of a record are written by the wrapper, in a directory the
// session's own commands can write to as well. They are read with a bound,
// like the streams: a command that wrote gigabytes to cmd.N/rc must not be
// able to make the daemon load them.
const (
	maxRCBytes  = 32       // an exit code and a newline
	maxCWDBytes = 16 << 10 // a path: several times PATH_MAX on the platforms supported
)

var errTooLarge = errors.New("file is larger than what it can hold")

// readSmall reads a file that holds at most max bytes. A larger file is
// errTooLarge: its content is not what the wrapper writes there, and neither
// is anything but a regular file (*notRegularError, see openRegular).
func readSmall(path string, max int64) ([]byte, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errTooLarge
	}
	return data, nil
}

// readableStreams are the files of a command record a client may read.
// The name arrives from the wire and is joined into a path, so it is matched
// against this set and never interpreted: "../../x" is a name that is not in it.
var readableStreams = map[string]bool{"stdout": true, "stderr": true, "cmdline": true}

// streamPath is the path of one file of a command record (stdout, stderr or
// cmdline). Every argument comes from the wire, and this is the one place
// that checks them and turns them into a path; the offset is checked here
// too, because the readers use it to skip lines.
func (s *Session) streamPath(seq int, stream string, offset int) (string, error) {
	if !readableStreams[stream] {
		return "", fmt.Errorf("unknown stream %q (stdout, stderr or cmdline)", stream)
	}
	if seq < 1 {
		return "", fmt.Errorf("invalid seq %d", seq)
	}
	if offset < 0 {
		return "", fmt.Errorf("invalid offset %d", offset)
	}
	return filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq), stream), nil
}

// discardLine consumes one line without keeping it. It reports false when
// the file ended before any byte of a line was read.
func discardLine(r *bufio.Reader) (bool, error) {
	read := false
	for {
		chunk, err := r.ReadSlice('\n')
		if len(chunk) > 0 {
			read = true
		}
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue // a line longer than the buffer: keep discarding
		case errors.Is(err, io.EOF):
			return read, nil
		default:
			return false, err
		}
	}
}

// LoadCWD reads the cwd the wrapper captured for a completed command and
// updates the session's cached CWD. Deterministic: the wrapper writes cwd
// before rc, so once a command is done the file exists.
func (s *Session) LoadCWD(seq int) string {
	cwdPath := filepath.Join(s.Dir, fmt.Sprintf("cmd.%d", seq), "cwd")
	if data, err := readSmall(cwdPath, maxCWDBytes); err == nil {
		cwd := pwdOutput(data)
		if cwd != "" {
			s.SetCWD(cwd)
		}
	}
	return s.GetCWD()
}

// pwdOutput is the directory `pwd` printed: its output minus the ONE newline
// pwd adds. Not TrimSpace — a directory may end in a space (or a newline),
// and `upgrade` restores sessions into exactly this path.
func pwdOutput(b []byte) string {
	return strings.TrimSuffix(string(b), "\n")
}

// CountLines returns the number of lines in a file, counting a last line
// that does not end in a newline. It reads in fixed-size chunks: a command
// can print gigabytes, and a daemon that loaded a record whole would be
// killed for memory, taking every session on the host with it. Anything but
// a regular file counts 0 (openRegular).
func CountLines(path string) int {
	f, _, err := openRegular(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	buf := make([]byte, 64*1024)
	n, last := 0, byte('\n')
	for {
		c, err := f.Read(buf)
		if c > 0 {
			n += bytes.Count(buf[:c], []byte{'\n'})
			last = buf[c-1]
		}
		if err != nil {
			break
		}
	}
	if last != '\n' {
		n++
	}
	return n
}
