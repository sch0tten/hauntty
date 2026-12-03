package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// An rc file caught between creation and write is not a result: reading it
// as 0 would report a failing command as a success.
func TestPollDoesNotReadAnEmptyRCAsSuccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cmd.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Session{Dir: dir, running: map[int]*commandState{}}
	rc := filepath.Join(dir, "cmd.1", "rc")

	if done, _, err := s.Poll(1); done || err != nil {
		t.Fatalf("no rc file: done=%v err=%v", done, err)
	}
	for _, partial := range []string{"", "\n", " ", "x"} {
		if err := os.WriteFile(rc, []byte(partial), 0o600); err != nil {
			t.Fatal(err)
		}
		if done, code, err := s.Poll(1); done || err != nil {
			t.Errorf("rc file %q: done=%v rc=%d err=%v, want not done", partial, done, code, err)
		}
	}
	for content, want := range map[string]int{"0\n": 0, "7\n": 7, "143": 143} {
		if err := os.WriteFile(rc, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if done, code, err := s.Poll(1); !done || code != want || err != nil {
			t.Errorf("rc file %q: done=%v rc=%d err=%v, want done rc=%d", content, done, code, err, want)
		}
	}
}
