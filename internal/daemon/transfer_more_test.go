package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// xferSession is a session record with a working directory and no shell:
// the transfer handlers use nothing else of it.
func xferSession(t *testing.T) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	sess := &Session{SID: "0a0a0a0a"}
	sess.SetCWD(dir)
	return sess, dir
}

// xferNoTemps fails if a push left one of its temporary files in dir.
func xferNoTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hauntty-push-") {
			t.Errorf("a push left its temporary file behind: %s", e.Name())
		}
	}
}

// A push is a rename into place. A reader of the destination sees the old
// content or the new, whole; it never sees a file being written.
func TestPushIsAtomicForAReader(t *testing.T) {
	sess, dir := xferSession(t)
	dst := filepath.Join(dir, "app.conf")
	a := bytes.Repeat([]byte("a"), 1<<20)
	b := bytes.Repeat([]byte("b"), 1<<20)
	if _, err := handlePushFile(sess, &protocol.Request{Path: dst, Data: a}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var torn []string
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, err := os.ReadFile(dst)
				if err != nil {
					mu.Lock()
					torn = append(torn, "the destination was missing: "+err.Error())
					mu.Unlock()
					return
				}
				if !bytes.Equal(got, a) && !bytes.Equal(got, b) {
					mu.Lock()
					torn = append(torn, "a reader saw neither version whole")
					mu.Unlock()
					return
				}
			}
		}()
	}
	for i := 0; i < 60; i++ {
		body := a
		if i%2 == 0 {
			body = b
		}
		if _, err := handlePushFile(sess, &protocol.Request{Path: dst, Data: body}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	for _, e := range torn {
		t.Error(e)
	}
	xferNoTemps(t, dir)
}

// A push that cannot be put in place says which step failed, changes nothing
// at the destination and leaves no temporary file.
func TestPushFailuresLeaveNothingBehind(t *testing.T) {
	sess, dir := xferSession(t)

	if _, err := handlePushFile(sess, &protocol.Request{Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "path required") {
		t.Errorf("push with no path: %v", err)
	}

	// The destination is a directory that holds something.
	sub := filepath.Join(dir, "etc")
	if err := os.MkdirAll(filepath.Join(sub, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := handlePushFile(sess, &protocol.Request{Path: "etc", Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "rename into place") {
		t.Errorf("push onto a directory: %v, want the rename to be refused", err)
	}
	if st, err := os.Stat(filepath.Join(sub, "keep")); err != nil || !st.IsDir() {
		t.Errorf("a push onto a directory damaged it: %v", err)
	}

	// The destination's directory does not exist: nothing is created for it.
	if _, err := handlePushFile(sess, &protocol.Request{Path: "missing/dir/app.conf", Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "create temp") {
		t.Errorf("push into a missing directory: %v", err)
	}
	if routeExists(filepath.Join(dir, "missing")) {
		t.Error("a refused push created the destination's directory")
	}

	// The destination's directory is not writable.
	if os.Geteuid() != 0 {
		ro := filepath.Join(dir, "ro")
		if err := os.Mkdir(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(ro, 0o700)
		if _, err := handlePushFile(sess, &protocol.Request{Path: "ro/app.conf", Data: []byte("x")}); err == nil {
			t.Error("push into a read-only directory succeeded")
		}
	}
	xferNoTemps(t, dir)
	xferNoTemps(t, sub)
}

// Pushing to a name that is a symlink replaces the link. It does not write
// through it: the file the link pointed at keeps its content.
func TestPushReplacesASymlinkAndNeverWritesThroughIt(t *testing.T) {
	sess, dir := xferSession(t)
	outside := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(outside, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "notes.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	info, err := handlePushFile(sess, &protocol.Request{Path: "notes.txt", Data: []byte("pushed\n")})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "original\n" {
		t.Fatalf("the push wrote through the symlink: its target now holds %q", got)
	}
	st, err := os.Lstat(link)
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("the destination is not a regular file after the push: %v %v", st, err)
	}
	if got, _ := os.ReadFile(link); string(got) != "pushed\n" || info.Path != link {
		t.Errorf("destination holds %q, reported path %q", got, info.Path)
	}

	// A dangling link is replaced the same way; nothing is created at the
	// place it named.
	ghost := filepath.Join(t.TempDir(), "ghost")
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(ghost, dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := handlePushFile(sess, &protocol.Request{Path: "dangling", Data: []byte("x"), PreserveMode: true}); err != nil {
		t.Fatal(err)
	}
	if routeExists(ghost) {
		t.Error("a push to a dangling symlink created the link's target")
	}
}

// The mode of a pushed file: 0644 when none is asked for, the one asked for
// otherwise; preserve_mode keeps an existing regular file's mode and falls
// back to the request's for a new file.
func TestPushModes(t *testing.T) {
	sess, dir := xferSession(t)
	mode := func(name string) os.FileMode {
		t.Helper()
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}

	info, err := handlePushFile(sess, &protocol.Request{Path: "default", Data: []byte("x")})
	if err != nil || info.Mode != 0o644 || mode("default") != 0o644 {
		t.Errorf("no mode asked: reported %04o, on disk %04o (%v), want 0644", info.Mode, mode("default"), err)
	}
	info, err = handlePushFile(sess, &protocol.Request{Path: "secret", Data: []byte("x"), Mode: 0o600})
	if err != nil || info.Mode != 0o600 || mode("secret") != 0o600 {
		t.Errorf("mode 0600 asked: reported %04o, on disk %04o (%v)", info.Mode, mode("secret"), err)
	}
	// preserve_mode on a file that does not exist yet: the request's mode.
	info, err = handlePushFile(sess, &protocol.Request{Path: "new.sh", Data: []byte("x"), Mode: 0o750, PreserveMode: true})
	if err != nil || info.Mode != 0o750 || mode("new.sh") != 0o750 {
		t.Errorf("preserve_mode on a new file: reported %04o, on disk %04o (%v), want 0750", info.Mode, mode("new.sh"), err)
	}
	// ...and on one that does: its own, whatever the request says.
	info, err = handlePushFile(sess, &protocol.Request{Path: "secret", Data: []byte("y"), Mode: 0o644, PreserveMode: true})
	if err != nil || info.Mode != 0o600 || mode("secret") != 0o600 {
		t.Errorf("preserve_mode over a 0600 file: reported %04o, on disk %04o (%v), want 0600", info.Mode, mode("secret"), err)
	}
	// An empty file is a file.
	info, err = handlePushFile(sess, &protocol.Request{Path: "empty", Mode: 0o644})
	if err != nil || info.Size != 0 || info.SHA256 != hashBytes(nil) {
		t.Errorf("empty push = %+v, %v", info, err)
	}
	if st, err := os.Stat(filepath.Join(dir, "empty")); err != nil || st.Size() != 0 {
		t.Errorf("empty push on disk: %v", err)
	}
}

// The transfer limit on pull is decided on the file's size before a byte is
// read: a file of exactly the limit is served whole and its digest is the
// content's, one byte more is refused with the tools to use instead.
func TestPullSizeLimitIsExact(t *testing.T) {
	sess, dir := xferSession(t)
	atLimit := filepath.Join(dir, "at-limit")
	over := filepath.Join(dir, "over")
	for path, size := range map[string]int64{atLimit: protocol.MaxTransferBytes, over: protocol.MaxTransferBytes + 1} {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		// Sparse: the size is what matters, not the bytes.
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}

	info, data, err := handlePullFile(sess, &protocol.Request{Path: "at-limit"})
	if err != nil {
		t.Fatalf("pull of a file at the limit: %v", err)
	}
	if int64(len(data)) != protocol.MaxTransferBytes || info.Size != protocol.MaxTransferBytes || info.SHA256 != hashBytes(data) {
		t.Errorf("pull at the limit returned %d bytes, info %+v", len(data), info)
	}

	info, data, err = handlePullFile(sess, &protocol.Request{Path: "over"})
	if err == nil || info != nil || data != nil {
		t.Fatalf("pull of a file one byte over the limit was served (%d bytes)", len(data))
	}
	if !strings.Contains(err.Error(), "scp") || !strings.Contains(err.Error(), "rsync") {
		t.Errorf("the refusal does not name what to use instead: %v", err)
	}
}

// pull reports the file's own mode and reads through a symlink the way any
// reader of that path would.
func TestPullReportsModeAndFollowsLinks(t *testing.T) {
	sess, dir := xferSession(t)
	real := filepath.Join(dir, "real.conf")
	if err := os.WriteFile(real, []byte("k = v\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "link.conf")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"real.conf", "link.conf", "./sub/../real.conf"} {
		if name == "./sub/../real.conf" {
			os.Mkdir(filepath.Join(dir, "sub"), 0o755)
		}
		info, data, err := handlePullFile(sess, &protocol.Request{Path: name})
		if err != nil || string(data) != "k = v\n" || info.Mode != 0o640 || info.Size != 6 || info.SHA256 != hashBytes([]byte("k = v\n")) {
			t.Errorf("pull %s = %+v %q %v", name, info, data, err)
		}
	}
	if _, _, err := handlePullFile(sess, &protocol.Request{}); err == nil {
		t.Error("pull with no path was served")
	}
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: filepath.Join(dir, "sub")}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("pull of a directory: %v", err)
	}
}

// xferFakeSudo puts a stand-in named sudo first on PATH for the length of a
// test. It appends its arguments to a log, one invocation per line, and
// then acts for root: `test -f` runs as given, `cat` prints the file named
// by the environment instead of the one it was asked for.
func xferFakeSudo(t *testing.T, served string) (log string) {
	t.Helper()
	bin := t.TempDir()
	log = filepath.Join(bin, "sudo.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + log + `"
[ "$1" = "-n" ] || exit 64
shift
case "$1" in
test) shift; exec test "$@" ;;
cat) exec cat "` + served + `" ;;
esac
exit 65
`
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func xferLogLines(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// pull --sudo reads a file this account may not open through sudo, and only
// then: never without the flag, never for a file it could read itself, and
// always with -n, so that no password prompt can appear in a session that
// has nobody to answer it.
func TestPullSudoIsOptInAndNeverPrompts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every file: there is no permission error to fall back from")
	}
	sess, dir := xferSession(t)
	rootOnly := filepath.Join(dir, "shadow")
	if err := os.WriteFile(rootOnly, []byte("as this user sees it\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	asRoot := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(asRoot, []byte("root:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := xferFakeSudo(t, asRoot)

	// Without the flag: the permission error, and sudo is not run.
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: "shadow"}); err == nil || !os.IsPermission(err) {
		t.Fatalf("pull of an unreadable file without --sudo: %v, want permission denied", err)
	}
	if ran := xferLogLines(t, log); len(ran) != 0 {
		t.Fatalf("sudo was run without --sudo: %q", ran)
	}

	// With it, for a readable file: no sudo either.
	readable := filepath.Join(dir, "motd")
	if err := os.WriteFile(readable, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, data, err := handlePullFile(sess, &protocol.Request{Path: "motd", Sudo: true}); err != nil || string(data) != "hello\n" {
		t.Fatalf("pull --sudo of a readable file: %q %v", data, err)
	}
	if ran := xferLogLines(t, log); len(ran) != 0 {
		t.Fatalf("sudo was run for a file this account can read: %q", ran)
	}
	// A file that is not there is not a permission problem.
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: "absent", Sudo: true}); err == nil {
		t.Fatal("pull --sudo of a missing file was served")
	}
	if ran := xferLogLines(t, log); len(ran) != 0 {
		t.Fatalf("sudo was run for a missing file: %q", ran)
	}

	// With it, for the unreadable one: sudo -n, and the bytes sudo returned.
	info, data, err := handlePullFile(sess, &protocol.Request{Path: "shadow", Sudo: true})
	if err != nil {
		t.Fatalf("pull --sudo: %v", err)
	}
	if string(data) != "root:secret\n" || info.Size != int64(len(data)) || info.SHA256 != hashBytes(data) || info.Path != rootOnly {
		t.Errorf("pull --sudo returned %q, info %+v", data, info)
	}
	// The local copy of a file this account could not read is owner-only.
	if info.Mode != 0o600 {
		t.Errorf("pull --sudo reported mode %04o, want 0600", info.Mode)
	}
	ran := xferLogLines(t, log)
	if len(ran) != 2 {
		t.Fatalf("sudo ran %d times, want the check and the read: %q", len(ran), ran)
	}
	for _, line := range ran {
		if !strings.HasPrefix(line, "-n ") {
			t.Errorf("sudo was run without -n: %q", line)
		}
		if !strings.HasSuffix(line, " "+rootOnly) {
			t.Errorf("sudo was run on something other than the requested path: %q", line)
		}
	}
	if ran[0] != "-n test -f "+rootOnly || ran[1] != "-n cat -- "+rootOnly {
		t.Errorf("sudo invocations = %q", ran)
	}

	// A directory the account cannot enter: stat itself is refused, and the
	// same fallback applies.
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(locked, "key")
	if err := os.WriteFile(inner, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: inner}); err == nil || !os.IsPermission(err) {
		t.Errorf("pull below an unreadable directory without --sudo: %v", err)
	}
	// The stand-in is not root: its `test -f` fails there, and the pull says
	// what --sudo needs instead of returning nothing.
	if _, data, err := handlePullFile(sess, &protocol.Request{Path: inner, Sudo: true}); err == nil || data != nil || !strings.Contains(err.Error(), "passwordless sudo") {
		t.Errorf("pull --sudo where sudo cannot confirm a regular file: %q %v", data, err)
	}
}

// Through sudo the limit is enforced on the bytes read: a file over it is
// refused, not cut to the limit and served as if whole.
func TestPullSudoRefusesOversizeInsteadOfTruncating(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every file: there is no permission error to fall back from")
	}
	sess, dir := xferSession(t)
	rootOnly := filepath.Join(dir, "dump")
	if err := os.WriteFile(rootOnly, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(t.TempDir(), "big")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(protocol.MaxTransferBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	xferFakeSudo(t, big)

	info, data, err := handlePullFile(sess, &protocol.Request{Path: "dump", Sudo: true})
	if err == nil || info != nil || data != nil {
		t.Fatalf("an oversize file read through sudo was served: %d bytes", len(data))
	}
	if !strings.Contains(err.Error(), "larger than") {
		t.Errorf("the refusal does not say the file is too large: %v", err)
	}
}

// Without a sudo binary the fallback says so.
func TestPullSudoWithoutSudoInstalled(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every file: there is no permission error to fall back from")
	}
	sess, dir := xferSession(t)
	if err := os.WriteFile(filepath.Join(dir, "shadow"), nil, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, _, err := handlePullFile(sess, &protocol.Request{Path: "shadow", Sudo: true}); err == nil || !strings.Contains(err.Error(), "sudo is not installed") {
		t.Errorf("pull --sudo with no sudo on PATH: %v", err)
	}
}
