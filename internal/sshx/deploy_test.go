package sshx

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The deploy decision: the remote binary is asked for its version through
// the owner guard, and anything but an identical answer means deploy.
func TestVersionProbeDecidesTheDeploy(t *testing.T) {
	local := filepath.Join(t.TempDir(), "hauntty")
	writeScript(t, local, `[ "$1" = version ] && echo "`+testVersion+`"`)
	broken := filepath.Join(t.TempDir(), "hauntty")
	writeScript(t, broken, `exit 3`)

	cases := []struct {
		name    string
		reply   stubReply
		local   string
		want    bool
		wantErr bool
	}{
		{"same version", stubReply{Stdout: testVersion + "\n"}, local, false, false},
		{"another version", stubReply{Stdout: "hauntty v0.12.0 (fffffff, 2026-11-30T00:00:00Z)\n"}, local, true, false},
		{"the remote said nothing", stubReply{}, local, true, false},
		{"no binary on the host", stubReply{Stdout: "sh: 1: /tmp/hauntty: not found\n", Exit: 127}, local, true, true},
		{"refused by the owner guard", stubReply{Stderr: "hauntty: /tmp/hauntty on this host is not a regular file owned by this account, so it was not run.\n", Exit: 126}, local, true, true},
		{"this client cannot say its version", stubReply{Stdout: testVersion + "\n"}, broken, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newStubHost(t).on("ssh", "__ht version", c.reply)
			got, err := checkNeedsDeploy(h.name, RemoteBinary, c.local)
			if got != c.want || (err != nil) != c.wantErr {
				t.Errorf("checkNeedsDeploy = %v, %v; want %v, error=%v", got, err, c.want, c.wantErr)
			}
			cmds := h.remote()
			if len(cmds) != 1 || !guarded(cmds[0]) || !strings.HasSuffix(cmds[0], "__ht version 2>&1'") {
				t.Errorf("the version probe was not the guarded invocation: %q", cmds)
			}
		})
	}
}

// A deploy is three remote steps: a private staging directory, the copy into
// it, and a guarded rename over the destination.
func TestDeployStagesCopiesAndInstalls(t *testing.T) {
	h := newStubHost(t)
	h.on("ssh", "mktemp -d", stubReply{Stdout: stageDir + "\n"})
	h.on("scp", "", stubReply{})
	h.on("ssh", "mv -f", stubReply{})
	if err := deploy(h.name, "/opt/build/hauntty-linux-arm64", RemoteBinary); err != nil {
		t.Fatal(err)
	}
	calls := h.calls()
	if len(calls) != 3 || calls[0].Prog != "ssh" || calls[1].Prog != "scp" || calls[2].Prog != "ssh" {
		t.Fatalf("calls = %+v, want ssh, scp, ssh", calls)
	}
	cmds := h.remote()
	if cmds[0] != "/bin/sh -c 'umask 077 && mktemp -d /tmp/hauntty-stage.XXXXXX'" {
		t.Errorf("staging directory made with %q: it must be mktemp under umask 077, never a fixed name", cmds[0])
	}
	wantSCP := []string{"-q", "--", "/opt/build/hauntty-linux-arm64", h.name + ":" + stageDir + "/hauntty"}
	if !reflect.DeepEqual(calls[1].Args, wantSCP) {
		t.Errorf("scp %q\nwant %q", calls[1].Args, wantSCP)
	}
	install := cmds[1]
	for _, want := range []string{
		"[ ! -O " + RemoteBinary + " ]", // another account's file is refused, not replaced
		"chmod 755 " + stageDir + "/hauntty && mv -f " + stageDir + "/hauntty " + RemoteBinary,
		"&& rmdir " + stageDir,
	} {
		if !strings.Contains(install, want) {
			t.Errorf("install step lacks %q:\n%s", want, install)
		}
	}
}

// The staging directory's name comes back from the host and is then put on a
// command line. Anything but what mktemp can print stops the deploy before
// that name is used for anything.
func TestDeployRefusesAStagingDirectoryTheHostMadeUp(t *testing.T) {
	for _, answer := range []string{
		"/tmp/hauntty-stage.Ab12Cd; touch /tmp/owned",
		"/tmp/hauntty-stage.Ab12Cd/../../home/ops/.ssh",
		"/home/ops/.ssh",
		"$(id)",
		"",
		"/tmp/hauntty-stage.Ab12Cd\n/etc",
	} {
		h := newStubHost(t)
		h.on("ssh", "mktemp -d", stubReply{Stdout: answer + "\n"})
		h.on("scp", "", stubReply{})
		h.on("ssh", "", stubReply{})
		err := deploy(h.name, "/opt/build/hauntty", RemoteBinary)
		if err == nil || !strings.Contains(err.Error(), "unexpected answer") {
			t.Errorf("answer %q: err = %v, want it refused", answer, err)
		}
		if n := len(h.calls()); n != 1 {
			t.Errorf("answer %q: %d calls, want only the mktemp (the name must not reach scp or a shell): %+v", answer, n, h.calls())
		}
	}
}

func TestDeployCleansUpAfterAFailedStep(t *testing.T) {
	cleanup := "/bin/sh -c 'rm -f " + stageDir + "/hauntty; rmdir " + stageDir + "'"

	t.Run("no staging directory", func(t *testing.T) {
		h := newStubHost(t).on("ssh", "mktemp -d", stubReply{Stderr: "mktemp: failed to create directory\n", Exit: 1})
		err := deploy(h.name, "/opt/build/hauntty", RemoteBinary)
		if err == nil || !strings.Contains(err.Error(), "create staging directory") {
			t.Fatalf("err = %v", err)
		}
		if n := len(h.calls()); n != 1 {
			t.Errorf("%d calls after mktemp failed, want 1", n)
		}
	})
	t.Run("the copy failed", func(t *testing.T) {
		h := newStubHost(t)
		h.on("ssh", "mktemp -d", stubReply{Stdout: stageDir + "\n"})
		h.on("scp", "", stubReply{Stderr: "scp: write remote: No space left on device\n", Exit: 1})
		h.on("ssh", "rm -f", stubReply{})
		err := deploy(h.name, "/opt/build/hauntty", RemoteBinary)
		if err == nil || !strings.HasPrefix(err.Error(), "scp: ") {
			t.Fatalf("err = %v", err)
		}
		cmds := h.remote()
		if len(cmds) != 2 || cmds[1] != cleanup {
			t.Errorf("after a failed copy the host was sent %q\nwant the staging directory removed: %q", cmds[1:], cleanup)
		}
	})
	t.Run("the install was refused", func(t *testing.T) {
		h := newStubHost(t)
		h.on("ssh", "mktemp -d", stubReply{Stdout: stageDir + "\n"})
		h.on("scp", "", stubReply{})
		h.on("ssh", "mv -f", stubReply{Stderr: "hauntty: /tmp/hauntty on this host belongs to another account and cannot be replaced.\n", Exit: 126})
		h.on("ssh", "rm -f", stubReply{})
		err := deploy(h.name, "/opt/build/hauntty", RemoteBinary)
		if err == nil || !strings.Contains(err.Error(), "install "+RemoteBinary) || !strings.Contains(err.Error(), "belongs to another account") {
			t.Fatalf("err = %v, want the install failure with the host's reason", err)
		}
		cmds := h.remote()
		if len(cmds) != 3 || cmds[2] != cleanup {
			t.Errorf("after a refused install the host was sent %q\nwant the staging directory removed: %q", cmds, cleanup)
		}
	})
}

func TestNeedsDeployDecision(t *testing.T) {
	v1 := "hauntty v0.12.0 (149266d, 2026-08-07T02:30:25Z)"
	v2 := "hauntty v0.12.1 (abc1234, 2026-08-07T12:00:00Z)"
	cases := []struct {
		remote, local string
		want          bool
	}{
		{"", "", true},                       // empty-empty must deploy, never "same"
		{"", v1, true},                       // unknown remote
		{v1, "", true},                       // unknown local
		{v1, v1, false},                      // genuinely same
		{v1, v2, true},                       // mismatch
		{" " + v1 + "\n", v1, false},         // whitespace-insensitive
		{"hauntty dev", "hauntty dev", true}, // both unstamped → can't tell → deploy
	}
	for _, c := range cases {
		if got := needsDeployDecision(c.remote, c.local); got != c.want {
			t.Errorf("needsDeployDecision(%q, %q) = %v, want %v", c.remote, c.local, got, c.want)
		}
	}
}

func TestValidStageDir(t *testing.T) {
	for _, ok := range []string{"/tmp/hauntty-stage.aB3xYz", "/tmp/hauntty-stage.0123456789"} {
		if !validStageDir(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "/tmp/hauntty-stage.", "/tmp/hauntty-stage.ab/../x", "/tmp/hauntty-stage.ab; id", "/tmp/other.abcdef", "/tmp/hauntty-stage.ab cd", "/tmp/hauntty-stage.abcdefghijklmnopq"} {
		if validStageDir(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
