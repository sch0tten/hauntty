package daemon

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// notRegularError is the refusal of a path that names something other than
// a regular file. kind says what it is, in words that fit after "is".
type notRegularError struct {
	path string
	kind string
}

func (e *notRegularError) Error() string {
	return fmt.Sprintf("%s is %s, not a regular file", e.path, e.kind)
}

// openRegular opens path for reading and returns the descriptor only if it
// is a regular file. A request names the path, so it can name anything: a
// FIFO nobody writes to would hold a plain open(2), and the goroutine that
// made it, for ever, and a device can be read without end. A symlink is
// followed, as it is for any reader of the path.
//
// The stat decides nothing. It names what the path is without opening it,
// because opening a device can have effects and a socket cannot be opened at
// all. The decision is openChecked's.
//
// The files of a command record (cmd.N/stdout, stderr, cmdline, rc, cwd) are
// opened this way too: they are in a directory the session's own commands
// can write to, and a FIFO planted at cmd.N/stdout would otherwise hold the
// handler that reads it, or the monitor that counts its lines, for good.
func openRegular(path string) (*os.File, fs.FileInfo, error) {
	return openRegularFile(path, os.O_RDONLY)
}

// openRegularFile is openRegular with the access mode: os.O_RDONLY, or
// os.O_RDWR|os.O_APPEND for a record that is rewritten in place.
func openRegularFile(path string, flag int) (*os.File, fs.FileInfo, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, nil, &notRegularError{path: path, kind: fileKind(fi.Mode())}
	}
	return openCheckedFile(path, flag)
}

// openChecked opens path and decides on the opened descriptor whether it is
// a regular file, so that nothing can be put at the path between the check
// and the read. O_NONBLOCK makes the open return for a FIFO; O_NOCTTY keeps
// a terminal from becoming the daemon's.
func openChecked(path string) (*os.File, fs.FileInfo, error) {
	return openCheckedFile(path, os.O_RDONLY)
}

// openCheckedFile is openChecked with the access mode.
func openCheckedFile(path string, flag int) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(path, flag|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, &notRegularError{path: path, kind: fileKind(fi.Mode())}
	}
	return f, fi, nil
}

// fileKind names a file type for a message.
func fileKind(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "a regular file"
	case m.IsDir():
		return "a directory"
	case m&fs.ModeNamedPipe != 0:
		return "a FIFO"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	}
	return "a special file"
}
