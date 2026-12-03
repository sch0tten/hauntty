package sshx

import (
	"strings"
	"testing"
)

func TestCheckTarget(t *testing.T) {
	for _, ok := range []string{"node01", "ops@node01", "ops@node01.example.internal", "ops@192.0.2.10", "ops@[2001:db8::1]", "jump-alias_1"} {
		if err := CheckTarget(ok); err != nil {
			t.Errorf("CheckTarget(%q) = %v, want accepted", ok, err)
		}
	}
	for _, bad := range []string{"", "-oProxyCommand=id", "-o", "--", "ops@node01 -oProxyCommand=id", "node01\n", "node01\tx", "node\x00"} {
		if err := CheckTarget(bad); err == nil {
			t.Errorf("CheckTarget(%q) accepted", bad)
		}
	}
}

// Values that can come from a remote daemon's report must be refused before
// they reach a command line, without any ssh being run.
func TestRemoteReportedValuesAreCheckedBeforeUse(t *testing.T) {
	if _, err := sshRun("-oProxyCommand=touch /tmp/x", "true"); err == nil {
		t.Error("sshRun accepted an option-shaped target")
	}
	if err := deploy("-oProxyCommand=touch /tmp/x", "/nonexistent", "/tmp/hauntty"); err == nil {
		t.Error("deploy accepted an option-shaped target")
	}
	for _, name := range []string{"x; id", "x$(id)", "x'", "X", "-n", strings.Repeat("a", 33)} {
		if _, err := startRemoteDaemon("node01.invalid", "/tmp/hauntty", name); err == nil || !strings.Contains(err.Error(), "invalid session name") {
			t.Errorf("startRemoteDaemon accepted name %q (err %v)", name, err)
		}
	}
	for _, sid := range []string{"", "../../etc", "aaaa1111; id", "AAAA1111"} {
		if err := StopRemoteDaemon("node01.invalid", sid); err == nil || !strings.Contains(err.Error(), "not a session ID") {
			t.Errorf("StopRemoteDaemon accepted SID %q (err %v)", sid, err)
		}
		if _, err := forwardSocket("node01.invalid", sid, homeSocket("aaaa1111")); err == nil || !strings.Contains(err.Error(), "not a session ID") {
			t.Errorf("forwardSocket accepted SID %q (err %v)", sid, err)
		}
	}
}

func TestCheckPlatform(t *testing.T) {
	for _, ok := range [][2]string{
		{"linux", "amd64"}, {"darwin", "arm64"}, {"freebsd", "amd64"}, {"linux", "armv7l"},
		{"sunos", "sun4v"}, {"cygwin_nt-10.0", "x86_64"}, {"linux", "ppc64le"},
	} {
		if err := checkPlatform(ok[0], ok[1]); err != nil {
			t.Errorf("checkPlatform(%q, %q) = %v, want accepted", ok[0], ok[1], err)
		}
	}
	for _, bad := range [][2]string{
		{"", "amd64"}, {"linux", ""}, {"linux", "a/b"}, {"a/b", "amd64"}, {"linux", "x/../../.ssh/id_ed25519"},
		{`linux`, `a\b`}, {"linux", "amd64\x00"}, {"li nux", "amd64"}, {"linux", strings.Repeat("a", 65)},
		{"linux", "amd64;id"}, {"linux", "$(id)"},
	} {
		if err := checkPlatform(bad[0], bad[1]); err == nil {
			t.Errorf("checkPlatform(%q, %q) accepted", bad[0], bad[1])
		}
		if got, err := FindCrossBinary("/opt/hauntty/hauntty", bad[0], bad[1]); err == nil {
			t.Errorf("FindCrossBinary(%q, %q) = %q, want it refused", bad[0], bad[1], got)
		}
	}
}
