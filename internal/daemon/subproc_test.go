package daemon

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A deadline kills the direct child only. Here the child leaves a job holding
// the output pipe, as sudo or su does; Run must still return.
func TestCommandContextReturnsWhenADescendantHoldsThePipe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	cmd := commandContext(ctx, "/bin/sh", "-c", "sleep 20 & sleep 20")
	var out strings.Builder
	cmd.Stdout = &out

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a command killed at its deadline reported success")
		}
		if d := time.Since(start); d > subprocWaitDelay+5*time.Second {
			t.Errorf("returned after %s", d)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run is still blocked 15 s after a 200 ms deadline")
	}
}

// A writer with more output than the limit must be cut off, not waited for.
func TestOutputCappedEndsAnEndlessWriter(t *testing.T) {
	type result struct {
		data []byte
		over bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, over, _, err := outputCapped(exec.Command("/bin/sh", "-c", "while :; do echo 0123456789abcdef; done"), 4096)
		done <- result{data, over, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		if !r.over || r.data != nil {
			t.Errorf("over=%v with %d bytes returned, want over and no data", r.over, len(r.data))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("outputCapped is still waiting for a writer that never stops")
	}

	data, over, werr, err := outputCapped(exec.Command("/bin/sh", "-c", "printf abc"), 4096)
	if err != nil || werr != nil || over || string(data) != "abc" {
		t.Errorf("small output: data=%q over=%v werr=%v err=%v", data, over, werr, err)
	}
}
