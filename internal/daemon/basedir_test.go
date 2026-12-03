package daemon

import (
	"errors"
	"testing"
)

// With no home directory there is no default base directory, and a daemon
// without one refuses to start. The old fallback, /tmp/hauntty, is the path
// of the binary itself on every host connect deploys to; a daemon there
// could not be reached by a forward or a lease holder anyway, since both
// look in ~/.hauntty.
func TestNoHomeDirectoryMeansNoBaseDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	if got := DefaultBaseDir(); got != "" {
		t.Fatalf("DefaultBaseDir() with no home directory = %q, want none", got)
	}
	d := New("")
	if d.BaseDir != "" {
		t.Fatalf("New(\"\") chose %q", d.BaseDir)
	}
	if err := d.Start(); !errors.Is(err, errNoBaseDir) {
		t.Errorf("Start with no base directory: %v, want the refusal", err)
	}
	if n := d.controller.SessionCount(); n != 0 {
		t.Errorf("a refused start left %d session(s)", n)
	}
}
