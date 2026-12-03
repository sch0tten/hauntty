package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The daemon ships its own binary into guests, where it runs as root. What it
// ships must be a regular file of its own account that nobody else can write.
func TestReadOwnFileRefusesWhatIsNotThisAccountsFile(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "hauntty")
	if err := os.WriteFile(own, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if data, err := readOwnFile(own); err != nil || string(data) != "binary" {
		t.Fatalf("own file: %q %v", data, err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(own, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readOwnFile(link); err == nil {
		t.Error("a symlink was followed")
	}

	if err := os.Chmod(own, 0o722); err != nil {
		t.Fatal(err)
	}
	if _, err := readOwnFile(own); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Errorf("a file others can write: %v", err)
	}

	if _, err := readOwnFile(dir); err == nil {
		t.Error("a directory was accepted")
	}

	if os.Geteuid() != 0 {
		foreign, err := filepath.EvalSymlinks("/bin/sh")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readOwnFile(foreign); err == nil || !strings.Contains(err.Error(), "no longer belongs") {
			t.Errorf("a file owned by another account: %v", err)
		}
	}
}
