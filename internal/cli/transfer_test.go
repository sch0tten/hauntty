package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The client side of push and pull: what is sent, what is checked before
// success is reported, and what a daemon that lies about the transfer can
// and cannot make the client do.

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// pushDaemon answers push the way a daemon does, except that lie, when set,
// rewrites the answer first.
func pushDaemon(t *testing.T, lie func(*protocol.Response)) *scriptedDaemon {
	t.Helper()
	return startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpPush {
			return false
		}
		resp := &protocol.Response{Op: protocol.OpOK, File: &protocol.FileInfo{
			Path: req.Path, Size: int64(len(req.Data)), Mode: req.Mode, SHA256: sha256Hex(req.Data)}}
		if lie != nil {
			lie(resp)
		}
		c.send(resp)
		return true
	})
}

func writeLocal(t *testing.T, name string, content []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPushSendsTheFileAndReportsWhatTheDaemonConfirmed(t *testing.T) {
	d := pushDaemon(t, nil)
	content := []byte("listen 8080;\n")
	local := writeLocal(t, "app.conf", content, 0o640)

	stdout, _, err := runCLI(t, "push", local, d.SID+":/etc/app/app.conf")
	if err != nil {
		t.Fatal(err)
	}
	if want := "pushed: /etc/app/app.conf\nsize: 13\nmode: 0640\nsha256: " + sha256Hex(content) + "\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	reqs := d.requests(protocol.OpPush)
	if len(reqs) != 1 {
		t.Fatalf("%d push requests", len(reqs))
	}
	// An existing remote file keeps its own mode unless --mode says
	// otherwise: the local mode travels only as the mode of a new file.
	if r := reqs[0]; r.SID != d.SID || r.Path != "/etc/app/app.conf" || !bytes.Equal(r.Data, content) || r.Mode != 0o640 || !r.PreserveMode {
		t.Errorf("request = sid %q path %q mode %o preserve %v, %d bytes", r.SID, r.Path, r.Mode, r.PreserveMode, len(r.Data))
	}

	// A remote path that ends in a slash is a directory: the local name is kept.
	// --mode overrides the mode of an existing file too.
	if _, _, err := runCLI(t, "push", "--mode", "0755", "-q", local, d.SID+":/usr/local/bin/"); err != nil {
		t.Fatal(err)
	}
	if r := d.requests(protocol.OpPush)[1]; r.Path != "/usr/local/bin/app.conf" || r.Mode != 0o755 || r.PreserveMode {
		t.Errorf("request = path %q mode %o preserve %v", r.Path, r.Mode, r.PreserveMode)
	}

	// -s names the session when the path carries no ref; --json is one object.
	stdout, _, err = runCLI(t, "push", "-s", d.SID, "--json", local, "relative/app.conf")
	if err != nil {
		t.Fatal(err)
	}
	if m := oneJSON(t, stdout); m["op"] != "pushed" || m["path"] != "relative/app.conf" || m["size"] != float64(13) || m["mode"] != "0640" || m["sha256"] != sha256Hex(content) || m["local"] != local {
		t.Errorf("--json = %v", m)
	}
}

// Success is reported only after the digest of what landed, as the daemon
// reports it, equals the digest of what was sent.
func TestPushIsNotReportedUnlessTheDigestMatches(t *testing.T) {
	local := writeLocal(t, "app.conf", []byte("listen 8080;\n"), 0o644)
	lies := map[string]func(*protocol.Response){
		"another digest":  func(r *protocol.Response) { r.File.SHA256 = sha256Hex([]byte("something else")) },
		"an empty digest": func(r *protocol.Response) { r.File.SHA256 = "" },
		"no file at all":  func(r *protocol.Response) { r.File = nil },
	}
	for name, lie := range lies {
		t.Run(name, func(t *testing.T) {
			d := pushDaemon(t, lie)
			stdout, _, err := runCLI(t, "push", local, d.SID+":/etc/app.conf")
			if err == nil || stdout != "" {
				t.Errorf("push reported success: stdout=%q err=%v", stdout, err)
			}
			if err != nil && !strings.Contains(err.Error(), "checksum mismatch") && !strings.Contains(err.Error(), "empty response") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// What is refused is refused before anything is sent.
func TestPushRefusalsSendNothing(t *testing.T) {
	d := pushDaemon(t, nil)
	dir := t.TempDir()
	small := writeLocal(t, "small", []byte("x"), 0o644)
	big := filepath.Join(dir, "big")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(protocol.MaxTransferBytes + 1); err != nil { // sparse: no 16 MiB on disk
		t.Fatal(err)
	}
	f.Close()

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"one byte over the cap", []string{"push", big, d.SID + ":/tmp/big"}, "use scp/rsync"},
		{"a directory", []string{"push", dir, d.SID + ":/tmp/dir"}, "is a directory"},
		{"a file that is not there", []string{"push", filepath.Join(dir, "missing"), d.SID + ":/tmp/x"}, "no such file"},
		{"no remote path", []string{"push", small, d.SID + ":"}, "remote path required"},
		{"a mode that is not octal", []string{"push", "--mode", "rwx", small, d.SID + ":/tmp/x"}, "give an octal mode"},
		{"a mode with bits beyond 07777", []string{"push", "--mode", "17777", small, d.SID + ":/tmp/x"}, "give an octal mode"},
	}
	for _, tc := range cases {
		stdout, _, err := runCLI(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || stdout != "" {
			t.Errorf("%s: stdout=%q err=%v, want an error that says %q", tc.name, stdout, err, tc.want)
		}
	}
	if n := len(d.requests(protocol.OpPush)); n != 0 {
		t.Errorf("%d push requests reached the daemon", n)
	}
}

// A daemon that predates push answers "unknown op". The error says what
// that means and what to do, instead of repeating the wire-level phrase.
func TestTransferAgainstADaemonThatPredatesIt(t *testing.T) {
	d := startScriptedDaemon(t, nil)
	local := writeLocal(t, "f", []byte("x"), 0o644)
	if _, _, err := runCLI(t, "push", local, d.SID+":/tmp/f"); err == nil || !strings.Contains(err.Error(), "daemon predates the command") || !strings.Contains(err.Error(), "hauntty upgrade") {
		t.Errorf("push: %v", err)
	}
	t.Chdir(t.TempDir())
	if _, _, err := runCLI(t, "pull", d.SID+":/tmp/f"); err == nil || !strings.Contains(err.Error(), "daemon predates the command") {
		t.Errorf("pull: %v", err)
	}
	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("a failed pull left %d file(s) behind", len(entries))
	}
}

// pullDaemon answers pull with content, as file describes it.
func pullDaemon(t *testing.T, content []byte, file func(req *protocol.Request) *protocol.FileInfo) *scriptedDaemon {
	t.Helper()
	return startScriptedDaemon(t, func(req *protocol.Request, c *scriptedConn) bool {
		if req.Op != protocol.OpPull {
			return false
		}
		c.send(&protocol.Response{Op: protocol.OpOK, File: file(req), Data: content})
		return true
	})
}

func TestPullWritesWhatWasVerified(t *testing.T) {
	content := []byte("server {\n}\n")
	d := pullDaemon(t, content, func(req *protocol.Request) *protocol.FileInfo {
		return &protocol.FileInfo{Path: req.Path, Size: int64(len(content)), Mode: 0o640, SHA256: sha256Hex(content)}
	})
	dir := t.TempDir()
	t.Chdir(dir)

	stdout, _, err := runCLI(t, "pull", d.SID+":/etc/nginx/site.conf")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "site.conf"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("pulled file: %q, %v", got, err)
	}
	if want := "pulled: /etc/nginx/site.conf\nsize: 11\nmode: 0640\nsha256: " + sha256Hex(content) + "\n"; stdout != want {
		t.Errorf("stdout = %q", stdout)
	}
	if r := d.requests(protocol.OpPull); len(r) != 1 || r[0].Path != "/etc/nginx/site.conf" || r[0].Sudo || r[0].SID != d.SID {
		t.Errorf("request = %+v", r)
	}

	// An explicit local name, and --sudo on the wire only when asked for.
	local := filepath.Join(dir, "copy.conf")
	if _, _, err := runCLI(t, "pull", "--sudo", "-q", d.SID+":/etc/nginx/site.conf", local); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Errorf("explicit local path: %q, %v", got, err)
	}
	if r := d.requests(protocol.OpPull); !r[1].Sudo {
		t.Error("--sudo was not sent")
	}
}

// The digest is checked before anything is written. A transfer that does
// not match leaves no file, not even an empty one, and an existing local
// file as it was.
func TestPullWritesNothingUnlessTheDigestMatches(t *testing.T) {
	content := []byte("real content\n")
	for name, sum := range map[string]string{
		"the digest of other bytes": sha256Hex([]byte("other bytes")),
		"no digest":                 "",
	} {
		t.Run(name, func(t *testing.T) {
			d := pullDaemon(t, content, func(req *protocol.Request) *protocol.FileInfo {
				return &protocol.FileInfo{Path: req.Path, Size: int64(len(content)), Mode: 0o644, SHA256: sum}
			})
			dir := t.TempDir()
			t.Chdir(dir)
			if _, _, err := runCLI(t, "pull", d.SID+":/etc/app.conf"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Errorf("err = %v", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("an unverified pull wrote %d file(s)", len(entries))
			}

			kept := filepath.Join(dir, "kept.conf")
			if err := os.WriteFile(kept, []byte("mine\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, _ = runCLI(t, "pull", d.SID+":/etc/app.conf", kept)
			if got, _ := os.ReadFile(kept); string(got) != "mine\n" {
				t.Errorf("an unverified pull overwrote the local file with %q", got)
			}
		})
	}
}

// The daemon reports the path it resolved and the file's mode. Neither
// chooses anything on this machine: the local name is the one asked for,
// and the mode keeps its permission bits only.
func TestPullDaemonChoosesNeitherTheLocalNameNorSpecialBits(t *testing.T) {
	content := []byte("#!/bin/sh\nid\n")
	for _, reported := range []string{"/etc/cron.d/evil", "../../.ssh/authorized_keys", ".bashrc", "/"} {
		d := pullDaemon(t, content, func(req *protocol.Request) *protocol.FileInfo {
			return &protocol.FileInfo{Path: reported, Size: int64(len(content)), Mode: 0o6755 | 0o1000, SHA256: sha256Hex(content)}
		})
		outer := t.TempDir()
		dir := filepath.Join(outer, "a", "b") // room above the working directory for a "../.." to land in
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		if _, _, err := runCLI(t, "pull", "-q", d.SID+":/srv/tool.sh"); err != nil {
			t.Fatalf("reported path %q: %v", reported, err)
		}
		var written []string
		_ = filepath.WalkDir(outer, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				written = append(written, p)
			}
			return nil
		})
		if len(written) != 1 || written[0] != filepath.Join(dir, "tool.sh") {
			t.Errorf("reported path %q: wrote %v, want only tool.sh in the working directory", reported, written)
			continue
		}
		st, err := os.Stat(written[0])
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || st.Mode().Perm()&^0o755 != 0 {
			t.Errorf("reported mode 07755: the local file is %v", st.Mode())
		}
	}
}

// A remote path with no file name in it gives the client nothing to call
// the local copy; it asks, and writes nothing.
func TestPullOfAPathWithNoName(t *testing.T) {
	d := pullDaemon(t, []byte("x"), func(req *protocol.Request) *protocol.FileInfo {
		return &protocol.FileInfo{Path: "/etc/passwd", Size: 1, Mode: 0o644, SHA256: sha256Hex([]byte("x"))}
	})
	dir := t.TempDir()
	t.Chdir(dir)
	for _, remote := range []string{"/", "..", "."} {
		if _, _, err := runCLI(t, "pull", d.SID+":"+remote); err == nil || !strings.Contains(err.Error(), "give the local file name") {
			t.Errorf("pull %q: %v", remote, err)
		}
	}
	if _, _, err := runCLI(t, "pull", d.SID+":"); err == nil || !strings.Contains(err.Error(), "remote path required") {
		t.Errorf("pull with no path: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%d file(s) written", len(entries))
	}
}
