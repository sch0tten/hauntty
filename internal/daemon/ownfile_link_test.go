package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The binary the daemon ships into guests, as root, must have one name: a
// hard link at its path is another account's choice of which of this
// account's files is shipped, and the guest-binary rule refuses the same
// thing (guest_trust.go, -links 1).
func TestReadOwnFileRefusesAHardLink(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "hauntty")
	if err := os.WriteFile(own, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readOwnFile(own); err != nil {
		t.Fatalf("one name: %v", err)
	}
	other := filepath.Join(dir, "hauntty-staged-old")
	if err := os.Link(own, other); err != nil {
		t.Skipf("no hard link here: %v", err)
	}
	for _, p := range []string{own, other} {
		if _, err := readOwnFile(p); err == nil || !strings.Contains(err.Error(), "has 2 links") {
			t.Errorf("%s with a second name: %v", p, err)
		}
	}
}
