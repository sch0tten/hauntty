package sshx

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The cross binary for a host is looked up beside the client by the
// platform's name, under the name `make build-all` gives it, with the name
// older builds used for Linux as a second try, and through a symlinked
// client into the directory the binaries were built in.
func TestFindCrossBinary(t *testing.T) {
	build := t.TempDir()
	touch := func(name string) string {
		t.Helper()
		p := filepath.Join(build, name)
		if err := os.WriteFile(p, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	client := touch("hauntty")
	linuxArm := touch("hauntty-linux-arm64")
	legacyAmd := touch("hauntty_amd64")
	touch("hauntty_arm64") // the current name wins over the old one
	darwinArm := touch("hauntty-darwin-arm64")

	for _, c := range []struct{ goos, goarch, want string }{
		{"linux", "arm64", linuxArm},
		{"linux", "amd64", legacyAmd},
		{"darwin", "arm64", darwinArm},
	} {
		if got, err := FindCrossBinary(client, c.goos, c.goarch); err != nil || got != c.want {
			t.Errorf("FindCrossBinary(%s/%s) = %q, %v; want %q", c.goos, c.goarch, got, err, c.want)
		}
	}
	// The old name was only ever a Linux binary.
	if got, err := FindCrossBinary(client, "darwin", "amd64"); err == nil {
		t.Errorf("darwin/amd64 resolved to %q: hauntty_amd64 is a Linux binary", got)
	}

	// A client installed as a symlink finds the binaries where it was built,
	// and the error for a missing one names the directory that was asked first.
	bin := t.TempDir()
	link := filepath.Join(bin, "hauntty")
	if err := os.Symlink(client, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(linuxArm) // the temp directory is itself behind a symlink on macOS
	if err != nil {
		t.Fatal(err)
	}
	if got, err := FindCrossBinary(link, "linux", "arm64"); err != nil || got != resolved {
		t.Errorf("through a symlinked client: %q, %v; want %q", got, err, resolved)
	}
	_, err = FindCrossBinary(link, "linux", "riscv64")
	var missing *missingCrossBinaryError
	if !errors.As(err, &missing) || missing.Dir != bin || missing.Want != filepath.Join(bin, "hauntty-linux-riscv64") {
		t.Errorf("missing binary: %+v (%v)", missing, err)
	}
}

// The platform is what the host printed for `uname -sm`, and it becomes
// part of a local file name. A host that answers with a path must not get to
// choose which of the operator's files is copied to it.
func TestAHostCannotChooseTheFileThatIsCopiedToIt(t *testing.T) {
	base := t.TempDir()
	for _, d := range []string{"bin", "keys"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	client := filepath.Join(base, "bin", "hauntty")
	writeScript(t, client, `echo "`+testVersion+`"`)
	secret := filepath.Join(base, "keys", "id_ed25519")
	if err := os.WriteFile(secret, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, uname := range []string{
		"Linux x/../../keys/id_ed25519",
		"x/../../keys/id_ed25519 x/../../keys/id_ed25519",
		"Linux /../keys/id_ed25519",
	} {
		h := newStubHost(t)
		h.on("ssh", "uname -sm", stubReply{Stdout: uname + "\n"})
		// What a client that believed the answer goes on to do:
		h.on("ssh", "__ht version", stubReply{Exit: 127})
		h.on("ssh", "mktemp -d", stubReply{Stdout: stageDir + "\n"})
		h.on("scp", "", stubReply{})
		h.on("ssh", "", stubReply{})

		res, err := BootstrapWith(h.name, BootstrapOptions{Binary: client})
		if err == nil || res != nil {
			t.Errorf("uname %q: bootstrap went ahead: %+v", uname, res)
		}
		for _, c := range h.calls() {
			if c.Prog == "scp" {
				t.Errorf("uname %q made the client copy %q to the host", uname, c.Args[2])
			}
		}
		if len(h.calls()) != 1 {
			t.Errorf("uname %q: %d calls, want the bootstrap to end at the platform probe", uname, len(h.calls()))
		}
		if err != nil && !strings.Contains(err.Error(), "not a name") {
			t.Errorf("uname %q: err = %v, want it to say the platform is not a name", uname, err)
		}
	}
}

// A platform this client has no name for passes through as the host said it,
// so the error names what the host is and the file that would serve it.
func TestAnUnknownPlatformIsNamedInTheError(t *testing.T) {
	goos, goarch := parseUnameSM("FreeBSD riscv64\n")
	if goos != "freebsd" || goarch != "riscv64" {
		t.Fatalf("parseUnameSM = %s/%s", goos, goarch)
	}
	_, err := FindCrossBinary(filepath.Join(t.TempDir(), "hauntty"), goos, goarch)
	if err == nil || !strings.Contains(err.Error(), "freebsd/riscv64") || !strings.Contains(err.Error(), "hauntty-freebsd-riscv64") {
		t.Errorf("err = %v", err)
	}
}

// unameOfThisPlatform is what `uname -sm` prints on a host this test binary
// itself could run on, so no cross binary is needed.
func unameOfThisPlatform() string {
	kernel := map[string]string{"linux": "Linux", "darwin": "Darwin"}[runtime.GOOS]
	machine := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		machine = "arm64"
	}
	return kernel + " " + machine + "\n"
}

// Right after a reboot sshd can refuse the first connection. The platform
// probe, the first thing connect runs, is retried for that: twice at most,
// and never when ssh named a problem a retry cannot fix.
func TestPlatformProbeRetriesOnlyATransportFailure(t *testing.T) {
	t.Parallel() // a retry waits three seconds
	refused := stubReply{Stderr: "ssh: connect to host node01 port 22: Connection refused\n", Exit: 255}

	t.Run("refused once", func(t *testing.T) {
		t.Parallel()
		h := newStubHost(t).on("ssh", "uname -sm", refused, stubReply{Stdout: "Linux aarch64\n"})
		goos, goarch, err := detectRemotePlatform(h.name)
		if err != nil || goos != "linux" || goarch != "arm64" {
			t.Fatalf("got %s/%s, %v", goos, goarch, err)
		}
		if n := len(h.calls()); n != 2 {
			t.Errorf("%d connections, want the refused one and one retry", n)
		}
	})
	t.Run("refused every time", func(t *testing.T) {
		t.Parallel()
		h := newStubHost(t).on("ssh", "uname -sm", refused)
		if _, _, err := detectRemotePlatform(h.name); err == nil || !strings.Contains(err.Error(), "Connection refused") {
			t.Fatalf("err = %v", err)
		}
		if n := len(h.calls()); n != 3 {
			t.Errorf("%d connections, want the first and two retries", n)
		}
	})
	t.Run("authentication failure", func(t *testing.T) {
		t.Parallel()
		h := newStubHost(t).on("ssh", "uname -sm", stubReply{Stderr: "ops@node01: Permission denied (publickey).\n", Exit: 255})
		if _, _, err := detectRemotePlatform(h.name); err == nil || !strings.Contains(err.Error(), "Permission denied") {
			t.Fatalf("err = %v", err)
		}
		if n := len(h.calls()); n != 1 {
			t.Errorf("%d connections after an authentication failure, want 1", n)
		}
	})
	t.Run("the remote command failed", func(t *testing.T) {
		t.Parallel()
		h := newStubHost(t).on("ssh", "uname -sm", stubReply{Stderr: "sh: uname: not found\n", Exit: 127})
		if _, _, err := detectRemotePlatform(h.name); err == nil {
			t.Fatal("no error")
		}
		if n := len(h.calls()); n != 1 {
			t.Errorf("%d connections after the remote command failed, want 1", n)
		}
	})
}

func TestParseUnameSM(t *testing.T) {
	cases := map[string][2]string{
		"Linux x86_64\n":  {"linux", "amd64"},
		"Linux aarch64\n": {"linux", "arm64"},
		"Darwin arm64\n":  {"darwin", "arm64"},
		"Darwin x86_64\n": {"darwin", "amd64"},
		"x86_64\n":        {"linux", "amd64"}, // a bare `uname -m` answer
	}
	for in, want := range cases {
		os, arch := parseUnameSM(in)
		if os != want[0] || arch != want[1] {
			t.Errorf("parseUnameSM(%q) = %s/%s, want %s/%s", in, os, arch, want[0], want[1])
		}
	}
}

func TestMissingCrossBinaryMessage(t *testing.T) {
	dir := t.TempDir()
	_, err := FindCrossBinary(filepath.Join(dir, "hauntty"), "linux", "amd64")
	var mc *missingCrossBinaryError
	if !errors.As(err, &mc) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"hauntty-linux-amd64", "make build-all", dir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
}
