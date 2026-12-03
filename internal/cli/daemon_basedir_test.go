package cli

import (
	"os"
	"strings"
	"testing"
)

// `hauntty daemon` with no base directory (no home directory, no
// --base-dir) is refused before it opens its log, which would otherwise be
// created in the working directory, and before any daemon starts.
func TestDaemonWithNoBaseDirectoryIsRefused(t *testing.T) {
	for _, args := range [][]string{
		{"daemon", "--foreground", "--base-dir", ""},
		{"daemon", "--base-dir", ""},
	} {
		_, _, err := runCLI(t, args...)
		if err == nil || !strings.Contains(err.Error(), "no base directory") {
			t.Errorf("%q: err = %v, want the refusal", args, err)
		}
	}
	if _, err := os.Stat("hauntty.log"); !os.IsNotExist(err) {
		os.Remove("hauntty.log")
		t.Errorf("a log was opened in the working directory: %v", err)
	}
}
