package sshx

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestSSHRunNeverPromptsAndReportsWhatSSHSaid(t *testing.T) {
	h := newStubHost(t)
	h.on("ssh", "uname", stubReply{Stdout: "Linux x86_64\n"})
	h.on("ssh", "denied", stubReply{Stderr: "Warning: Permanently added the host key.\nops@node01: Permission denied (publickey).\n", Exit: 255})
	h.on("ssh", "false", stubReply{Exit: 1})

	out, err := sshRun(h.name, "uname -sm")
	if err != nil || out != "Linux x86_64\n" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	call := h.calls()[0]
	want := append(append([]string{}, sshArgsBefore...), h.name, "uname -sm")
	if !reflect.DeepEqual(call.Args, want) {
		t.Errorf("ssh was run with %q\n            want %q", call.Args, want)
	}

	// ssh's own complaint is in the error, last line only: an agent that
	// captures just the error must not be left with "exit status 255".
	_, err = sshRun(h.name, "denied")
	var se *sSHError
	if !errors.As(err, &se) || se.Stderr != "ops@node01: Permission denied (publickey)." {
		t.Fatalf("err = %#v, want an SSHError carrying ssh's last line", err)
	}
	if !strings.Contains(err.Error(), "exit status 255") || !strings.Contains(err.Error(), "Permission denied") {
		t.Errorf("message = %q", err.Error())
	}
	if !exitStatus255(err) {
		t.Error("exit status 255 is not recognised through the SSHError")
	}

	// The remote command's own failure is not ssh's failure.
	_, err = sshRun(h.name, "false")
	if err == nil || exitStatus255(err) || errors.As(err, &se) {
		t.Errorf("a remote exit 1 with no stderr: err = %#v, want a bare exit error that is not 255", err)
	}
}

func TestRetryableSSH(t *testing.T) {
	retry := []error{
		errors.New("exit status 255"), // ssh said nothing
		&sSHError{Err: errors.New("exit status 255"), Stderr: "ssh: connect to host node01 port 22: Connection refused"},
		&sSHError{Err: errors.New("exit status 255"), Stderr: "kex_exchange_identification: read: Connection reset by peer"},
		&sSHError{Err: errors.New("exit status 255"), Stderr: "ssh: connect to host node01 port 22: Operation timed out"},
	}
	for _, err := range retry {
		if !retryableSSH(err) {
			t.Errorf("retryableSSH(%v) = false, want a retry", err)
		}
	}
	final := []string{
		"ops@node01: Permission denied (publickey).",
		"Host key verification failed.",
		"ssh: Could not resolve hostname node01: nodename nor servname provided",
		"ssh: connect to host node01 port 22: No route to host",
	}
	for _, msg := range final {
		if retryableSSH(&sSHError{Err: errors.New("exit status 255"), Stderr: msg}) {
			t.Errorf("retryableSSH(%q) = true: retrying only delays this message", msg)
		}
	}
}
