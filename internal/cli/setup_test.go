package cli

import (
	"os"
	"strings"
	"testing"
)

// No command writes shell completions as a side effect: not a staged run, not
// --self, not an ordinary local command. Only `completion install` does.
func TestNoCommandWritesCompletionsUnasked(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	if rootCmd.PersistentPreRun != nil || rootCmd.PersistentPreRunE != nil {
		t.Fatal("the root command runs a hook before every command; completions used to be installed there")
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("home directory is not empty: %v", entries)
	}

	path, err := installCompletions(rootCmd, "bash")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, home) {
		t.Fatalf("completions written outside the home directory: %s", path)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "hauntty") {
		t.Fatalf("no completion script at %s: %v", path, err)
	}
	// Installed the way a package installs one: readable by others, writable
	// by its owner only.
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode of the installed script = %v (%v), want 0644", fi.Mode().Perm(), err)
	}
	if _, err := installCompletions(rootCmd, "tcsh"); err == nil {
		t.Error("an unsupported shell was accepted")
	}

	addCompletionInstall(rootCmd)
	addCompletionInstall(rootCmd) // idempotent
	if c, _, err := rootCmd.Find([]string{"completion", "install"}); err != nil || c != completionInstallCmd {
		t.Errorf("`hauntty completion install` is not registered: %v", err)
	}
}
