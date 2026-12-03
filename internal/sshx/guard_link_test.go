package sshx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A binary with a second name is refused, under either name: a hard link is
// made by whoever can write the directory the new name is in, so another
// account could put one of this account's own files (an old staged build)
// at /tmp/hauntty and choose which of them runs. Owner, mode and directory
// all check out for such a link; only the link count tells.
func TestGuardRefusesAHardLinkedBinary(t *testing.T) {
	dir := privateDir(t)
	marker := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "hauntty")
	writeScript(t, bin, "touch "+marker)
	if _, _, rc := runAsLoginShell(t, dir, guardedSh(bin, "__ht")); rc != 0 {
		t.Fatalf("the file with one name was refused (rc %d): the test would prove nothing", rc)
	}
	os.Remove(marker)

	other := filepath.Join(dir, "hauntty-staged-old")
	if err := os.Link(bin, other); err != nil {
		t.Skipf("no hard link here: %v", err)
	}
	for _, name := range []string{bin, other} {
		_, errOut, rc := runAsLoginShell(t, dir, guardedSh(name, "__ht"))
		if rc != 126 || !strings.Contains(errOut, "has 2 links") || !strings.Contains(errOut, "was not run") {
			t.Errorf("%s with a second name: stderr=%q rc=%d, want the guard's 126", name, errOut, rc)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s with a second name was executed", name)
			os.Remove(marker)
		}
	}

	// The second name gone, the file runs again.
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if _, errOut, rc := runAsLoginShell(t, dir, guardedSh(bin, "__ht")); rc != 0 {
		t.Errorf("one name again: rc=%d stderr=%q", rc, errOut)
	}
}

// A directory that appears at the destination between the install's owner
// check and its rename makes mv move the binary into it. The install checks
// what is at the name afterwards and fails, instead of reporting a binary
// in place that is not. (The race is played by making the directory first:
// it is this account's, so the owner check passes, as it would for a name
// created a moment after the check.)
func TestGuardedInstallChecksWhatTheRenameDid(t *testing.T) {
	dir := t.TempDir()
	staged := filepath.Join(dir, "stage", "hauntty")
	if err := os.Mkdir(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	writeScript(t, staged, "echo new")
	dest := filepath.Join(dir, "hauntty")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	_, errOut, rc := runAsLoginShell(t, dir, "/bin/sh -c '"+guardedInstall(staged, dest)+"'")
	if rc != 126 || !strings.Contains(errOut, "was replaced by something else during the install") {
		t.Errorf("install onto a directory: rc=%d stderr=%q, want a failure that says so", rc, errOut)
	}
	if fi, err := os.Stat(dest); err != nil || !fi.IsDir() {
		t.Errorf("the destination: %v %v", fi, err)
	}
}
