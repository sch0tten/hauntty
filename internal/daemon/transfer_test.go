package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"context"
	"github.com/sch0tten/hauntty/internal/protocol"
	"time"
)

func TestPushPullRoundTrip(t *testing.T) {
	_, sess := newTestController(t)
	dir := t.TempDir()
	sess.SetCWD(dir)

	content := []byte("ui = false\nplugin_directory = \"/opt/bao/plugins\"\n")

	// Relative path resolves against the SESSION's cwd.
	info, err := handlePushFile(sess, &protocol.Request{Path: "app.conf", Data: content, Mode: 0640})
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	want := filepath.Join(dir, "app.conf")
	if info.Path != want {
		t.Errorf("path = %q, want %q", info.Path, want)
	}
	if info.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", info.Size, len(content))
	}
	if info.Mode != 0640 {
		t.Errorf("mode = %04o, want 0640", info.Mode)
	}
	if info.SHA256 != hashBytes(content) {
		t.Errorf("sha mismatch")
	}
	onDisk, err := os.ReadFile(want)
	if err != nil || !bytes.Equal(onDisk, content) {
		t.Fatalf("file content wrong: %v / %q", err, onDisk)
	}
	if st, _ := os.Stat(want); st.Mode().Perm() != 0640 {
		t.Errorf("on-disk mode = %04o, want 0640", st.Mode().Perm())
	}

	// Pull it back: identical bytes and hash.
	pinfo, data, err := handlePullFile(sess, &protocol.Request{Path: "app.conf"})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !bytes.Equal(data, content) {
		t.Errorf("pulled content differs")
	}
	if pinfo.SHA256 != info.SHA256 {
		t.Errorf("pull sha %s != push sha %s", pinfo.SHA256, info.SHA256)
	}

	// No temp files left behind by the atomic write.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hauntty-push-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestTransferRejectsOversizeAndDirs(t *testing.T) {
	_, sess := newTestController(t)
	dir := t.TempDir()
	sess.SetCWD(dir)

	big := make([]byte, protocol.MaxTransferBytes+1)
	if _, err := handlePushFile(sess, &protocol.Request{Path: "big.bin", Data: big}); err == nil {
		t.Error("oversize push was accepted")
	} else if !strings.Contains(err.Error(), "scp") {
		t.Errorf("refusal should point at scp/rsync, got: %v", err)
	}

	if _, _, err := handlePullFile(sess, &protocol.Request{Path: "."}); err == nil {
		t.Error("pulling a directory was accepted")
	}
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: "nope.conf"}); err == nil {
		t.Error("pulling a missing file was accepted")
	}
}

func TestPushOverwriteKeepsDestinationMode(t *testing.T) {
	_, sess := newTestController(t)
	dir := t.TempDir()
	sess.SetCWD(dir)
	dst := filepath.Join(dir, "run.sh")
	os.WriteFile(dst, []byte("#!/bin/sh\necho old\n"), 0755)

	info, err := handlePushFile(sess, &protocol.Request{Path: "run.sh", Data: []byte("#!/bin/sh\necho new\n"), Mode: 0644, PreserveMode: true})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(dst)
	if st.Mode().Perm() != 0755 || info.Mode != 0755 {
		t.Fatalf("overwrite dropped the destination mode: %o (reported %o)", st.Mode().Perm(), info.Mode)
	}
	// An explicit mode (PreserveMode false) still wins.
	if _, err := handlePushFile(sess, &protocol.Request{Path: "run.sh", Data: []byte("x"), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	st, _ = os.Stat(dst)
	if st.Mode().Perm() != 0600 {
		t.Fatalf("explicit mode ignored: %o", st.Mode().Perm())
	}
}

// pull reads regular files. Whatever else a path names is refused with what
// it is, and at once: a FIFO that nobody writes to would hold a plain open,
// and the request's goroutine, for as long as the daemon lives, and a device
// can be read without end.
func TestPullRefusesWhatIsNotARegularFile(t *testing.T) {
	sess, dir := xferSession(t)
	mkfifo(t, filepath.Join(dir, "pipe"))
	if err := os.Symlink(filepath.Join(dir, "pipe"), filepath.Join(dir, "pipe-link")); err != nil {
		t.Fatal(err)
	}
	for path, kind := range map[string]string{"pipe": "a FIFO", "pipe-link": "a FIFO", os.DevNull: "a device", "/dev/zero": "a device", ".": "a directory"} {
		for _, sudo := range []bool{false, true} {
			within(t, 5*time.Second, "pull of "+path, func() {
				info, data, err := handlePullFile(sess, &protocol.Request{Path: path, Sudo: sudo})
				if err == nil || info != nil || data != nil {
					t.Errorf("pull of %s (sudo=%v) was served: %+v, %d bytes", path, sudo, info, len(data))
					return
				}
				if !strings.Contains(err.Error(), kind) {
					t.Errorf("pull of %s (sudo=%v): %v, want a refusal naming %s", path, sudo, err, kind)
				}
			})
		}
	}
}

// pull --sudo answers within its deadline and grace even when sudo never
// returns. That happens: sudo runs as root, the deadline's kill is refused
// to an account that is not root, and a `cat` blocked in an open stays.
func TestPullSudoAnswersWhenSudoCannotBeStopped(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every file: there is no permission error to fall back from")
	}
	sess, dir := xferSession(t)
	if err := os.WriteFile(filepath.Join(dir, "shadow"), nil, 0o000); err != nil {
		t.Fatal(err)
	}
	xferFakeSudo(t, os.DevNull) // only so that a sudo is on PATH

	savedRead, savedTimeout, savedGrace := sudoReadFile, sudoPullTimeout, sudoPullGrace
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		sudoReadFile, sudoPullTimeout, sudoPullGrace = savedRead, savedTimeout, savedGrace
	})
	sudoPullTimeout, sudoPullGrace = 200*time.Millisecond, 200*time.Millisecond
	sudoReadFile = func(context.Context, string) sudoRead {
		<-release // a sudo that outlives its deadline and its kill
		return sudoRead{}
	}

	within(t, 5*time.Second, "pull --sudo with a sudo that never returns", func() {
		info, data, err := handlePullFile(sess, &protocol.Request{Path: "shadow", Sudo: true})
		if err == nil || info != nil || data != nil {
			t.Errorf("pull --sudo was served although sudo never returned: %+v, %d bytes", info, len(data))
			return
		}
		if !strings.Contains(err.Error(), "did not end") || !strings.Contains(err.Error(), "nothing was read") {
			t.Errorf("the error does not say that sudo was given up on: %v", err)
		}
	})
}

// The deadline of pull --sudo covers the read itself: a `cat` that blocks
// (a FIFO that took the file's place after the check) ends with it.
func TestPullSudoReadEndsAtItsDeadline(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every file: there is no permission error to fall back from")
	}
	sess, dir := xferSession(t)
	if err := os.WriteFile(filepath.Join(dir, "shadow"), nil, 0o000); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "pipe")
	mkfifo(t, blocked)
	xferFakeSudo(t, blocked) // its cat opens the FIFO and stays there

	savedTimeout := sudoPullTimeout
	t.Cleanup(func() { sudoPullTimeout = savedTimeout })
	sudoPullTimeout = 500 * time.Millisecond

	within(t, 10*time.Second, "pull --sudo of a path whose read blocks", func() {
		if info, data, err := handlePullFile(sess, &protocol.Request{Path: "shadow", Sudo: true}); err == nil {
			t.Errorf("pull --sudo was served although its read never finished: %+v, %d bytes", info, len(data))
		}
	})
}
