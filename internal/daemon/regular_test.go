package daemon

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/testenv"
)

// within runs fn and fails the test if it has not returned after d: the way
// to test something whose failure is that it never returns.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s had not returned after %v", what, d)
	}
}

// mkfifo makes a FIFO that nobody will ever write to.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
}

// openRegular returns a descriptor for a regular file, reached directly or
// through a symlink, and for nothing else. A FIFO with no writer is the case
// that matters: a plain open of it never returns.
func TestOpenRegularOpensOnlyRegularFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(file, []byte("k = v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.conf")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link} {
		f, fi, err := openRegular(path)
		if err != nil {
			t.Fatalf("openRegular(%s): %v", path, err)
		}
		body, _ := io.ReadAll(f)
		f.Close()
		if string(body) != "k = v\n" || fi.Size() != 6 || fi.Mode().Perm() != 0o640 {
			t.Errorf("openRegular(%s) read %q, size %d, mode %v", path, body, fi.Size(), fi.Mode())
		}
	}

	fifo := filepath.Join(dir, "fifo")
	mkfifo(t, fifo)
	fifoLink := filepath.Join(dir, "fifo-link")
	if err := os.Symlink(fifo, fifoLink); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(testenv.ShortDir(t), "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for path, kind := range map[string]string{fifo: "a FIFO", fifoLink: "a FIFO", dir: "a directory", sock: "a socket", os.DevNull: "a device"} {
		within(t, 5*time.Second, "openRegular("+path+")", func() {
			f, _, err := openRegular(path)
			if f != nil {
				f.Close()
			}
			var special *notRegularError
			if !errors.As(err, &special) || special.kind != kind {
				t.Errorf("openRegular(%s) = %v, want a refusal naming %s", path, err, kind)
			}
		})
	}

	if _, _, err := openRegular(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
		t.Errorf("openRegular of a missing path = %v, want not-exist", err)
	}
}

// The refusal is decided on the opened descriptor, not on the stat before
// it. openChecked is what runs after that stat: given a FIFO or a directory,
// as it would be if one took a regular file's place in between, it refuses
// by what it opened, and its open of the FIFO returns.
func TestOpenCheckedDecidesOnTheDescriptor(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	mkfifo(t, fifo)
	for path, kind := range map[string]string{fifo: "a FIFO", dir: "a directory"} {
		within(t, 5*time.Second, "openChecked("+path+")", func() {
			f, _, err := openChecked(path)
			if f != nil {
				f.Close()
			}
			var special *notRegularError
			if !errors.As(err, &special) || special.kind != kind {
				t.Errorf("openChecked(%s) = %v, want a refusal naming %s", path, err, kind)
			}
		})
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, fi, err := openChecked(file)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("openChecked of a regular file: %v", err)
	}
	f.Close()
}
