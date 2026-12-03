package daemon

import (
	"context"
	"io"
	"os/exec"
	"time"
)

// subprocWaitDelay bounds how long Run and Wait go on waiting for a command's
// output after the command itself is gone. A context deadline kills only the
// direct child. If that child was sudo or su, or left a job behind, a
// descendant still holds the output pipe, and without this bound Run blocks
// until the descendant exits: a census with a deadline that never returns.
const subprocWaitDelay = 2 * time.Second

// commandContext is exec.CommandContext with that bound set. Every external
// command the daemon runs on its own behalf goes through it.
func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = subprocWaitDelay
	return cmd
}

// outputCapped starts cmd and returns at most limit bytes of its stdout.
// over is true when the command had more to say; the pipe is then closed, so
// a writer blocked on it fails with EPIPE and exits. Killing is not an
// option here: the child can be sudo, which this user may not signal.
// The command's exit status is returned separately, because past the limit
// it only says that the writer was cut off.
func outputCapped(cmd *exec.Cmd, limit int64) (data []byte, over bool, waitErr, err error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, nil, err
	}
	data, rerr := io.ReadAll(io.LimitReader(stdout, limit+1))
	stdout.Close()
	waitErr = cmd.Wait()
	if rerr != nil {
		return nil, false, waitErr, rerr
	}
	if int64(len(data)) > limit {
		return nil, true, waitErr, nil
	}
	return data, false, waitErr, nil
}
