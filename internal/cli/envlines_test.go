package cli

import (
	"strings"
	"testing"
)

// The KEY=value lines of connect and spawn are consumed with eval, and the
// values on them come from the remote daemon.
func TestEnvLinesRefuseWhatAShellWouldInterpret(t *testing.T) {
	hostile := []string{
		"x;touch /tmp/owned",
		"x$(id)",
		"x`id`",
		"x y",
		"x\nHAUNTTY_SID=deadbeef",
		"x'",
		`x"`,
		"x&",
		"x|y",
		"X",
		"-o",
		strings.Repeat("a", 33),
	}
	for _, name := range hostile {
		if got := envName(name, "test"); got != "" {
			t.Errorf("envName(%q) = %q, want it dropped", name, got)
		}
		if _, err := envSID(name, "test"); err == nil {
			t.Errorf("envSID(%q) accepted", name)
		}
		line, err := formatConnectLine(&connectOutcome{Target: "node01", SID: "aaaa1111", Name: name, Status: "started"})
		if err != nil {
			t.Fatalf("a bad name must cost the NAME field only: %v", err)
		}
		if line != "HAUNTTY_SID=aaaa1111 host=node01 status=started" {
			t.Errorf("name %q leaked into %q", name, line)
		}
		if _, err := formatConnectLine(&connectOutcome{Target: "node01", SID: name, Status: "started"}); err == nil {
			t.Errorf("formatConnectLine accepted SID %q", name)
		}
	}

	for _, sid := range []string{"", "aaaa111", "aaaa11111", "AAAA1111", "aaaa111g"} {
		if _, err := envSID(sid, "test"); err == nil {
			t.Errorf("envSID(%q) accepted", sid)
		}
	}

	if got := envName("spectral-willow", "test"); got != "spectral-willow" {
		t.Errorf("a valid name was dropped: %q", got)
	}
	if got, err := envSID("0a1b2c3d", "test"); err != nil || got != "0a1b2c3d" {
		t.Errorf("a valid SID was refused: %q %v", got, err)
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("ops@node01:/srv/app"); got != "ops@node01:/srv/app" {
		t.Errorf("plain text changed: %q", got)
	}
	if got := printable("a\x1b[2Jb\nc\x00\u202e"); strings.ContainsAny(got, "\x1b\n\x00") || len(got) != len("a\x1b[2Jb\nc\x00\u202e") {
		t.Errorf("control characters survived: %q", got)
	}
}
