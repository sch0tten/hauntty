package daemon

import (
	"strings"
	"testing"
	"time"
)

func TestClipLine(t *testing.T) {
	if got := clipLine("short"); got != "short" {
		t.Errorf("a short line changed: %q", got)
	}
	long := strings.Repeat("x", maxCarriedLine+123)
	got := clipLine(long)
	if !strings.HasPrefix(got, strings.Repeat("x", maxCarriedLine)) || !strings.Contains(got, "123 more bytes not shown") || len(got) > maxCarriedLine+64 {
		t.Errorf("long line: %d bytes, tail %q", len(got), got[len(got)-40:])
	}
}

// A command that sends megabytes to the terminal without ever ending a line
// must not make the peek buffer hold all of it.
func TestPTYLineIsCapped(t *testing.T) {
	c, sess := newTestController(t)
	// 300 KiB of 'a' and no newline, then a marker line.
	res := runCmd(t, c, sess, 1, "head -c 307200 /dev/zero | tr '\\0' a; echo; echo MARKER-AFTER", false, 20*time.Second)
	if d := waitDone(t, res, 15*time.Second); d.RC == nil || *d.RC != 0 {
		t.Fatalf("command failed: %+v", d)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := sess.Peek(50)
		longest, sawMarker := 0, false
		for _, l := range lines {
			if len(l) > longest {
				longest = len(l)
			}
			if strings.Contains(l, "MARKER-AFTER") {
				sawMarker = true
			}
		}
		if sawMarker {
			if longest > maxPTYLine {
				t.Fatalf("peek holds a line of %d bytes, cap is %d", longest, maxPTYLine)
			}
			if longest < maxPTYLine/2 {
				t.Fatalf("the long line is missing altogether (longest %d)", longest)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the output after the long line never reached peek")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
