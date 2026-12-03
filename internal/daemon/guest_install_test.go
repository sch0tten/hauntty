package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installGuest stands in for a guest: scripts run under a real /bin/sh on
// this machine, and a write opens its path the way the agent's
// guest-file-open does (fopen "wb": it follows a symlink and truncates what
// it finds). Paths are those of a temp directory.
type installGuest struct {
	t         *testing.T
	scripts   []string
	wrote     []string
	modeSeen  os.FileMode // mode of the temporary file when the write opened it
	mktemp    func() (string, string, int, error)
	failWrite error
}

func (g *installGuest) sh(script string, deadline time.Duration) (string, string, int, error) {
	g.scripts = append(g.scripts, script)
	if g.mktemp != nil && strings.Contains(script, "mktemp ") {
		return g.mktemp()
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errOut.String(), ee.ExitCode(), nil
	}
	return out.String(), errOut.String(), 0, err
}

func (g *installGuest) write(path string, data []byte) error {
	g.wrote = append(g.wrote, path)
	if g.failWrite != nil {
		return g.failWrite
	}
	if st, err := os.Lstat(path); err == nil {
		g.modeSeen = st.Mode()
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

// leftovers lists what is in dir besides the names given.
func leftovers(t *testing.T, dir string, expected ...string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var extra []string
next:
	for _, e := range entries {
		for _, x := range expected {
			if e.Name() == x {
				continue next
			}
		}
		extra = append(extra, e.Name())
	}
	return extra
}

// The whole install against a real shell: the bytes arrive, with the mode
// asked for, through a file that mktemp created (random name, 0600 while it
// is being written), and nothing but the destination is left behind.
func TestGuestInstallWritesThroughAMktempFile(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "hauntty-agent")
	if err := os.WriteFile(dest, []byte("the previous build"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &installGuest{t: t}
	if err := guestInstall(g.sh, g.write, dest, []byte("the new build"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "the new build" {
		t.Fatalf("destination holds %q (%v)", got, err)
	}
	if st, _ := os.Stat(dest); st.Mode().Perm() != 0o755 {
		t.Errorf("destination mode %v, want 0755", st.Mode().Perm())
	}
	if len(g.wrote) != 1 {
		t.Fatalf("wrote %v, want one temporary file", g.wrote)
	}
	tmp := g.wrote[0]
	if filepath.Dir(tmp) != dir || !strings.HasPrefix(filepath.Base(tmp), ".hauntty-new.") || tmp == dest+".hauntty-new" {
		t.Errorf("temporary file %q is not a mktemp name beside the destination", tmp)
	}
	if g.modeSeen.Perm() != 0o600 || !g.modeSeen.IsRegular() {
		t.Errorf("the temporary file was %v when the write opened it, want a regular file 0600 made by mktemp", g.modeSeen)
	}
	if extra := leftovers(t, dir, "hauntty-agent"); len(extra) != 0 {
		t.Errorf("left behind beside the destination: %v", extra)
	}

	// Two installs do not reuse a name.
	g2 := &installGuest{t: t}
	if err := guestInstall(g2.sh, g2.write, dest, []byte("again"), 0o755); err != nil {
		t.Fatal(err)
	}
	if g2.wrote[0] == tmp {
		t.Errorf("two installs wrote through the same temporary name %q", tmp)
	}
}

// The reason for mktemp. A temporary name that can be predicted, such as
// <dest>.hauntty-new, is one any user of a guest's /tmp can create first, as
// a symlink; the agent, which is root, would then write the binary to
// wherever it points.
func TestGuestInstallDoesNotWriteThroughAPlantedName(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "hauntty-agent")
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("root's own file"), 0o600); err != nil {
		t.Fatal(err)
	}
	planted := dest + ".hauntty-new"
	if err := os.Symlink(victim, planted); err != nil {
		t.Fatal(err)
	}
	g := &installGuest{t: t}
	if err := guestInstall(g.sh, g.write, dest, []byte("the new build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "root's own file" {
		t.Fatalf("the install wrote through the planted symlink: the file it points to now holds %q", got)
	}
	if got, _ := os.ReadFile(dest); string(got) != "the new build" {
		t.Errorf("destination holds %q", got)
	}
	if target, err := os.Readlink(planted); err != nil || target != victim {
		t.Errorf("the planted name was touched: %q, %v", target, err)
	}
}

// The name of the temporary file is an answer from inside the guest, and the
// daemon then writes to it as root. Anything mktemp could not have printed
// for this destination is refused before a byte is written.
func TestGuestInstallRefusesAMktempAnswerItDidNotAskFor(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "hauntty-agent")
	prefix := filepath.Join(dir, ".hauntty-new.")
	for name, answer := range map[string]string{
		"another file":           "/etc/cron.d/hauntty\n",
		"the predictable name":   dest + ".hauntty-new\n",
		"a path that climbs out": prefix + "abc123/../../../etc/passwd\n",
		"a suffix with a slash":  prefix + "abc/def\n",
		"two lines":              prefix + "abc123\n/etc/passwd\n",
		"a second word":          prefix + "abc123 /etc/passwd\n",
		"too short to be random": prefix + "ab\n",
		"the template itself":    prefix + "\n",
		"another directory":      "/tmp/.hauntty-new.abc123\n",
		"nothing":                "",
		"a very long suffix":     prefix + strings.Repeat("a", 64) + "\n",
		"shell text":             prefix + "abc123;id\n",
	} {
		t.Run(name, func(t *testing.T) {
			g := &installGuest{t: t, mktemp: func() (string, string, int, error) { return answer, "", 0, nil }}
			err := guestInstall(g.sh, g.write, dest, []byte("x"), 0o755)
			if err == nil || !strings.Contains(err.Error(), "mktemp answered") {
				t.Fatalf("err = %v, want the answer refused", err)
			}
			if len(g.wrote) != 0 {
				t.Fatalf("wrote to %v on an answer that was refused", g.wrote)
			}
			if len(g.scripts) != 1 {
				t.Fatalf("ran %d scripts; nothing may run with a refused name in it: %q", len(g.scripts), g.scripts)
			}
		})
	}
}

// What a failed step leaves: an error that names the step, no write after a
// failed mktemp, and no temporary file after a failed write or rename.
func TestGuestInstallFailuresLeaveNothingBehind(t *testing.T) {
	t.Run("mktemp fails", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "hauntty-agent")
		g := &installGuest{t: t, mktemp: func() (string, string, int, error) {
			return "", "mktemp: failed to create file via template: Read-only file system\n", 1, nil
		}}
		err := guestInstall(g.sh, g.write, dest, []byte("x"), 0o755)
		if err == nil || !strings.Contains(err.Error(), "create a temporary file") || !strings.Contains(err.Error(), "Read-only file system") {
			t.Fatalf("err = %v", err)
		}
		if len(g.wrote) != 0 {
			t.Fatalf("fell back to writing %v without a mktemp file", g.wrote)
		}
	})
	t.Run("the write fails", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "hauntty-agent")
		g := &installGuest{t: t, failWrite: errors.New("guest agent: no space left on device")}
		err := guestInstall(g.sh, g.write, dest, []byte("x"), 0o755)
		if err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Fatalf("err = %v", err)
		}
		if extra := leftovers(t, dir); len(extra) != 0 {
			t.Errorf("left behind after a failed write: %v", extra)
		}
	})
	t.Run("the rename fails", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, "hauntty-agent")
		// mv onto a directory does not fail: it moves the file into it.
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		g := &installGuest{t: t}
		err := guestInstall(g.sh, g.write, dest, []byte("x"), 0o755)
		if err == nil || !strings.Contains(err.Error(), "install into "+dest) || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("err = %v", err)
		}
		if extra := leftovers(t, dir, "hauntty-agent"); len(extra) != 0 {
			t.Errorf("left behind after a failed rename: %v", extra)
		}
		if extra := leftovers(t, dest); len(extra) != 0 {
			t.Errorf("the file was moved INTO the directory: %v", extra)
		}
	})
}

func TestGuestTempTemplate(t *testing.T) {
	for dest, want := range map[string]string{
		"/tmp/hauntty-agent":       "/tmp/.hauntty-new.XXXXXX",
		"/hauntty":                 "/.hauntty-new.XXXXXX",
		"/opt/my dir/it's/hauntty": "/opt/my dir/it's/.hauntty-new.XXXXXX",
		"-rf":                      "./.hauntty-new.XXXXXX",
		"rel/hauntty":              "./rel/.hauntty-new.XXXXXX",
	} {
		if got := guestTempTemplate(dest); got != want {
			t.Errorf("guestTempTemplate(%q) = %q, want %q", dest, got, want)
		}
	}
	// A destination with shell text in it: the name mktemp makes is accepted
	// and the scripts stay one word per path.
	dir := filepath.Join(t.TempDir(), "it's a $(dir)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "hauntty")
	g := &installGuest{t: t}
	if err := guestInstall(g.sh, g.write, dest, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "ok" {
		t.Errorf("destination holds %q", got)
	}
	if st, _ := os.Stat(dest); st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644", st.Mode().Perm())
	}
}
