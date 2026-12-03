package sshx

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Run executes command on host through the system ssh, the way every remote
// step of hauntty does: the target is checked first, ssh runs in batch mode
// (no password or host-key prompt) with a connect timeout, and stdout is
// returned while ssh's stderr goes to the terminal and into the error. It is
// for verbs outside this package that act on a host over plain ssh
// (uninstall).
func Run(host, command string) (string, error) { return sshRun(host, command) }

// sshRun executes a command on the remote host via ssh and returns stdout.
func sshRun(host, command string) (string, error) {
	if err := CheckTarget(host); err != nil {
		return "", err
	}
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", host, command)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	// ssh's own complaint ("Host key verification failed", "Permission
	// denied (publickey)") goes to the terminal and into the error: a caller
	// that captures only the error would otherwise see a bare "exit status
	// 255".
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	err := cmd.Run()
	if err != nil {
		if msg := lastLine(stderr.String()); msg != "" {
			err = &sSHError{Err: err, Stderr: msg}
		}
	}
	return stdout.String(), err
}

// sSHError is a failed ssh invocation carrying ssh's own last stderr line.
type sSHError struct {
	Err    error
	Stderr string
}

func (e *sSHError) Error() string { return e.Err.Error() + ": " + e.Stderr }

func (e *sSHError) Unwrap() error { return e.Err }

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// exitStatus255 reports ssh's own failure code (as opposed to the remote
// command's exit status).
func exitStatus255(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 255
}

// retryableSSH is true for transport failures (refused, reset, timed out),
// false when ssh got far enough to name an auth or host-key problem — retrying
// those only delays the real message.
func retryableSSH(err error) bool {
	var se *sSHError
	if !errors.As(err, &se) {
		return true
	}
	m := strings.ToLower(se.Stderr)
	for _, fatal := range []string{"permission denied", "host key", "could not resolve", "no route"} {
		if strings.Contains(m, fatal) {
			return false
		}
	}
	return true
}
