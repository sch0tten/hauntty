package sshx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/testenv"
)

// The daemon start waits for the line it needs, not a fixed second: a
// daemon that prints its session ID after more than a second is still
// found. A daemon that exits without printing one ends the wait at once.
// It runs the real start script under /bin/sh, against a stand-in binary
// and a scratch home directory.
func TestDaemonStartWaitsForTheSIDLine(t *testing.T) {
	home := testenv.ShortDir(t)
	bin := filepath.Join(home, "hauntty")

	writeScript(t, bin, `sleep 2; echo HAUNTTY_SID=5eed0001; echo HAUNTTY_NAME=slow`)
	start := time.Now()
	out, errOut, rc := runAsLoginShell(t, home, daemonStartCmd(bin, ""))
	if sid, err := parseSID(out); err != nil || sid != "5eed0001" {
		t.Fatalf("a daemon that took 2 s: out=%q stderr=%q rc=%d (%v)", out, errOut, rc, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the start took %s", took)
	}

	writeScript(t, bin, `echo "listen unix: bind: address already in use"; exit 1`)
	start = time.Now()
	out, _, _ = runAsLoginShell(t, home, daemonStartCmd(bin, ""))
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a daemon that exited at once was waited on for %s", took)
	}
	if _, err := parseSID(out); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("the error does not show what the daemon printed: %v", err)
	}
}

// A host that ran a daemon before has that daemon's boot output in the state
// directory. The start must report the session ID of the daemon it started,
// never the one a previous daemon left there: the old output is removed
// before the new daemon is started, not by the new daemon's own redirection,
// which happens some time after the wait for the line has begun.
func TestDaemonStartDoesNotReportAnEarlierDaemonsSID(t *testing.T) {
	home := testenv.ShortDir(t)
	bin := filepath.Join(home, "hauntty")
	state := filepath.Join(home, ".hauntty")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	writeScript(t, bin, `sleep 0.3; echo HAUNTTY_SID=5eed0001`)
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(state, "boot.out"), []byte("HAUNTTY_SID=0badc0de\nHAUNTTY_NAME=earlier\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, errOut, rc := runAsLoginShell(t, home, daemonStartCmd(bin, ""))
		if sid, err := parseSID(out); err != nil || sid != "5eed0001" {
			t.Fatalf("start %d over an earlier daemon's boot output: sid %q, out=%q stderr=%q rc=%d (%v)", i, sid, out, errOut, rc, err)
		}
	}
	c := daemonStartCmd(bin, "")
	if rm, start := strings.Index(c, "rm -f ~/.hauntty/boot.out"), strings.Index(c, "nohup "); rm < 0 || start < 0 || rm > start {
		t.Errorf("the earlier boot output is not removed before the daemon is started: %s", c)
	}
}
