package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// The records hold command lines and output. Nothing hauntty creates grants
// anything to group or other, and a base directory left group-readable by an
// earlier version is restricted on the next start.
func TestStateIsOwnerOnly(t *testing.T) {
	base := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureStateDir(base); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, base); m != 0o700 {
		t.Errorf("existing base dir is %o after ensureStateDir, want 700", m)
	}

	sess, err := NewSession(base)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Kill()
	if m := modeOf(t, sess.Dir); m != 0o700 {
		t.Errorf("session dir is %o, want 700", m)
	}
	for _, name := range []string{"session.log", "hauntty.pid", ".hauntty_wrapper.sh"} {
		if m := modeOf(t, filepath.Join(sess.Dir, name)); m&0o077 != 0 {
			t.Errorf("%s is %o, want nothing for group or other", name, m)
		}
	}

	if err := appendCorpusEntry(base, sess, 1, "true", 0, "/", 0, 0, time.Millisecond, endedExit); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, filepath.Join(base, "corpus.jsonl")); m&0o077 != 0 {
		t.Errorf("corpus.jsonl is %o, want nothing for group or other", m)
	}

	// A masked record keeps its restricted mode when it is rewritten.
	rec := filepath.Join(sess.Dir, "masked")
	if err := os.WriteFile(rec, []byte("token=hunter2secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := redactFile(rec, []string{"hunter2secret"}, false); n == 0 || err != nil {
		t.Fatal("nothing was masked")
	}
	if m := modeOf(t, rec); m&0o077 != 0 {
		t.Errorf("masked record is %o, want nothing for group or other", m)
	}
}
