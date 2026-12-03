package daemon

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Two callers find the shell dead at once. The second does not rebuild it
// again, and it does not take the shell as restored before the first
// rebuild has finished: it waits, and gets that rebuild's result.
func TestAConcurrentRestartWaitsForTheResult(t *testing.T) {
	s := &Session{SID: "aaaaaaaa"}
	entered, release := make(chan struct{}), make(chan struct{})
	starts := 0
	saved := restartShell
	restartShell = func(string) (*exec.Cmd, *os.File, chan struct{}, error) {
		starts++
		close(entered)
		<-release
		return nil, nil, nil, errors.New("no shell")
	}
	t.Cleanup(func() { restartShell = saved })

	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- s.restart() }()
	<-entered
	go func() { second <- s.restart() }()
	select {
	case err := <-second:
		t.Fatalf("the second caller returned %v while the first rebuild was still running", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-first; err == nil {
		t.Error("the failed rebuild reported success")
	}
	if err := <-second; err == nil || err.Error() != "no shell" {
		t.Errorf("the second caller got %v, want the first rebuild's error", err)
	}
	if starts != 1 {
		t.Errorf("%d rebuilds, want 1", starts)
	}
}
