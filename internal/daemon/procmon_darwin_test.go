//go:build darwin

package daemon

import (
	"testing"
)

// The system gives no evidence of what a sleeping process is blocked in, so
// a command that does read the terminal is idle here: never waiting_input,
// which would have input typed at it on a guess, and never unknown, which
// is for a process that could not be read.
func TestSampleNeverReportsWaitingInput(t *testing.T) {
	pid, ptmx, cleanup := startTestBash(t)
	defer cleanup()
	pm := NewProcMonitor(pid)
	if _, err := pm.Sample(); err != nil {
		t.Fatalf("prime sample: %v", err)
	}

	ptmx.Write([]byte("cat\n"))
	st := settle(t, pm, ClassIdle, ClassWaitingInput, ClassUnknown)
	if len(st.Foreground) != 1 {
		t.Errorf("foreground = %+v, want cat", st.Foreground)
	}
}

// kernelView has nothing to add on macOS: the classification there comes
// from the process table alone.
func kernelView(*CommandStatus) string { return "  (no further view on this platform)\n" }
