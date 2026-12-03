package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeSSH is a stand-in for the ssh command: a script, first on PATH, that
// records the arguments of each call and prints the reply the test queued
// for it. It never runs what it is handed. The command text of a real
// invocation names the paths of live daemons on the machine it would run
// on; executing it here would act on this machine's sessions.
type fakeSSH struct {
	t   *testing.T
	dir string
}

const fakeSSHScript = `#!/bin/sh
# Test stand-in for ssh: records its arguments, prints a queued reply, runs nothing.
d=${0%/*}
n=$(cat "$d/count" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$d/count"
for a in "$@"; do printf '%s\n' "$a"; done > "$d/call.$n"
[ -f "$d/reply.$n" ] && cat "$d/reply.$n"
[ -f "$d/rc.$n" ] && exit "$(cat "$d/rc.$n")"
exit 0
`

// installFakeSSH puts the stand-in first on PATH for the length of the test
// and fails the test unless `ssh` now resolves to it: a test that reached
// the real ssh would open a connection from the developer's account.
func installFakeSSH(t *testing.T) *fakeSSH {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte(fakeSSHScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	if got, err := exec.LookPath("ssh"); err != nil || got != path {
		t.Fatalf("ssh resolves to %q (%v), not to the stand-in %q: refusing to run", got, err, path)
	}
	return &fakeSSH{t: t, dir: dir}
}

// reply queues what call n (from 1) prints on stdout and exits with.
func (f *fakeSSH) reply(n int, stdout string, rc int) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "reply."+strconv.Itoa(n)), []byte(stdout), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "rc."+strconv.Itoa(n)), []byte(strconv.Itoa(rc)), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// calls returns the argument list of every call so far, in order.
func (f *fakeSSH) calls() [][]string {
	f.t.Helper()
	var out [][]string
	for n := 1; ; n++ {
		b, err := os.ReadFile(filepath.Join(f.dir, "call."+strconv.Itoa(n)))
		if err != nil {
			return out
		}
		out = append(out, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"))
	}
}
