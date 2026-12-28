package cli

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUntilScriptLoopsUntilMet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	// Fails twice, then succeeds: the loop must stop at attempt 3.
	cond := fmt.Sprintf(`n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q; echo "try $n"; [ "$n" -ge 3 ]`, counter, counter)
	out, err := exec.Command("/bin/sh", "-c", untilScript(cond, 100*time.Millisecond, 10*time.Second)).Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var r untilResult
	if err := parseUntil(&r, strings.Split(strings.TrimRight(string(out), "\n"), "\n")); err != nil {
		t.Fatal(err)
	}
	if !r.Met || r.Attempts != 3 || r.LastRC == nil || *r.LastRC != 0 || len(r.LastOutput) != 1 || r.LastOutput[0] != "try 3" {
		t.Errorf("verdict = %+v", r)
	}

	// Never met: stops at the deadline, reports the last failure; an `exit`
	// inside the condition ends only that attempt.
	// The loop's clock is whole seconds (`date +%s`): a 1 s deadline started
	// late in a second expires after one attempt, which failed this test on a
	// loaded runner. With 2 s there is always room for a second attempt.
	out, _ = exec.Command("/bin/sh", "-c", untilScript("echo nope; exit 7", 200*time.Millisecond, 2*time.Second)).Output()
	var r2 untilResult
	if err := parseUntil(&r2, strings.Split(strings.TrimRight(string(out), "\n"), "\n")); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r2.Met || r2.Attempts < 2 || *r2.LastRC != 7 || r2.LastOutput[0] != "nope" {
		t.Errorf("not-met verdict = %+v", r2)
	}
	if err := parseUntil(&untilResult{}, []string{"bash: syntax error"}); err == nil {
		t.Error("no verdict line accepted")
	}
	if secondsArg(1500*time.Millisecond) != "1.500" || secondsArg(2*time.Second) != "2" {
		t.Error("secondsArg")
	}
}
