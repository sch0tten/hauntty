package daemon

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// pullCode is the error_code a host pull of path is answered with.
func pullCode(t *testing.T, sess *Session, path string) string {
	t.Helper()
	var buf bytes.Buffer
	servePull(protocol.NewEncoder(&buf), sess, &protocol.Request{Op: protocol.OpPull, Path: path})
	var resp protocol.Response
	if err := protocol.NewDecoder(&buf).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp.ErrorCode
}

// "The file is not there" is an errno, not a phrase: a client that takes
// back a change removes a file on the strength of it.
func TestAPullSaysWhichErrnoItMet(t *testing.T) {
	sess, dir := xferSession(t)
	odd := filepath.Join(dir, "no such file or directory")
	if err := os.WriteFile(odd, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := pullCode(t, sess, odd); code != "" {
		t.Errorf("a file that is there: %q", code)
	}
	if code := pullCode(t, sess, filepath.Join(dir, "absent")); code != protocol.ErrFileAbsent {
		t.Errorf("a file that is not there: %q", code)
	}
	// A component that is a file, and a directory: neither is absence.
	if code := pullCode(t, sess, filepath.Join(odd, "x")); code != "" {
		t.Errorf("not a directory on the way: %q", code)
	}
	if code := pullCode(t, sess, dir); code != "" {
		t.Errorf("a directory: %q", code)
	}
	if os.Geteuid() != 0 {
		shut := filepath.Join(dir, "shut")
		if err := os.WriteFile(shut, []byte("x"), 0o000); err != nil {
			t.Fatal(err)
		}
		if code := pullCode(t, sess, shut); code != protocol.ErrFileDenied {
			t.Errorf("a file the account may not read: %q", code)
		}
	}
}

// The agent has no errno field: its open error ends with the errno's text,
// after the path and the mode. Only that whole ending counts.
func TestAGuestPullSaysWhichErrnoItMet(t *testing.T) {
	h := newFakeHypervisor(t)
	h.addGuest("web01")
	_, _, err := pullFromGuest(h.conn(), &protocol.Request{VM: "web01", Path: "/srv/absent"})
	if guestErrorCode(err) != protocol.ErrFileAbsent {
		t.Errorf("a file that is not there: %v (code %q)", err, guestErrorCode(err))
	}
	for text, want := range map[string]string{
		"failed to open file '/etc/x' (mode: 'r'): No such file or directory":                                                                         protocol.ErrFileAbsent,
		"internal error: unable to execute QEMU agent command 'guest-file-open': failed to open file '/etc/x' (mode: 'r'): No such file or directory": protocol.ErrFileAbsent,
		"failed to open file '/etc/x' (mode: 'r'): Permission denied":                                                                                 protocol.ErrFileDenied,
		"failed to open file '/etc/x' (mode: 'r'): Input/output error":                                                                                "",
		"failed to open file '/etc/other' (mode: 'r'): No such file or directory":                                                                     "",
		"cannot connect to '/run/libvirt/sock': No such file or directory":                                                                            "",
		"Domain not found: no domain, it does not exist":                                                                                              "",
	} {
		if got := protocol.AgentOpenErrno("/etc/x", text); got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
		if got := guestErrorCode(agentOpenError("/etc/x", errors.New(text))); got != want {
			t.Errorf("as an error, %s: %q, want %q", text, got, want)
		}
	}
}
