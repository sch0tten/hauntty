package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A command record is in a directory the session's own commands can write
// to, so any file of it can be replaced by a FIFO that nobody writes to. A
// plain open(2) of that FIFO blocks for good: one read request would hold a
// handler goroutine, and the monitor counting the lines of a finished
// command would never report it. Every reader of a record answers at once
// instead (within, regular_test.go, fails a reader that blocks), and none
// of them takes the FIFO for a record.

// plantFIFOs makes cmd.1 of a session's directory and puts a FIFO at each of
// the named record files.
func plantFIFOs(t *testing.T, names ...string) *Session {
	t.Helper()
	dir := t.TempDir()
	cmd := filepath.Join(dir, "cmd.1")
	if err := os.Mkdir(cmd, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := syscall.Mkfifo(filepath.Join(cmd, n), 0o600); err != nil {
			t.Skipf("no FIFO here: %v", err)
		}
	}
	return &Session{Dir: dir}
}

func isNotRegular(err error) bool {
	var special *notRegularError
	return errors.As(err, &special)
}

func TestReadOfARecordThatIsAFIFOAnswersAtOnce(t *testing.T) {
	s := plantFIFOs(t, "stdout", "stderr", "cmdline")
	for _, stream := range []string{"stdout", "stderr", "cmdline"} {
		within(t, 5*time.Second, "read "+stream, func() {
			if _, _, err := s.ReadOutputCapped(1, stream, 0, 10); !isNotRegular(err) {
				t.Errorf("ReadOutputCapped %s: err = %v, want the FIFO refused", stream, err)
			}
		})
	}
}

func TestLineCountOfARecordThatIsAFIFOIsZero(t *testing.T) {
	s := plantFIFOs(t, "stdout")
	within(t, 5*time.Second, "CountLines", func() {
		if n := CountLines(filepath.Join(s.Dir, "cmd.1", "stdout")); n != 0 {
			t.Errorf("CountLines = %d, want 0", n)
		}
	})
}

// An exit code that is a FIFO is not an exit code: the command is not done,
// as with a file that does not hold a number. The cwd beside it is not read.
func TestExitCodeOrCWDThatIsAFIFOIsNotAResult(t *testing.T) {
	s := plantFIFOs(t, "rc", "cwd")
	s.cwd = "/srv/app"
	within(t, 5*time.Second, "Poll", func() {
		if done, rc, err := s.Poll(1); done || rc != 0 || err != nil {
			t.Errorf("Poll = %v, %d, %v; want not done, no error", done, rc, err)
		}
	})
	within(t, 5*time.Second, "LoadCWD", func() {
		if cwd := s.LoadCWD(1); cwd != "/srv/app" {
			t.Errorf("LoadCWD = %q, want the cached /srv/app", cwd)
		}
	})
}

// Masking opens the record for writing: a FIFO there is an error, which the
// caller treats as "may still hold the secret" and does not serve.
func TestMaskingARecordThatIsAFIFOFails(t *testing.T) {
	s := plantFIFOs(t, "stdout")
	within(t, 5*time.Second, "redactFile", func() {
		if _, err := redactFile(filepath.Join(s.Dir, "cmd.1", "stdout"), []string{"hunter22"}, true); !isNotRegular(err) {
			t.Errorf("redactFile: err = %v, want the FIFO refused", err)
		}
	})
}
