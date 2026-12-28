package daemon

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Public key lines of the shape the agent takes (not real keys).
const (
	testKeyA = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ops@infra.example"
	testKeyB = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGtestkeyBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB deploy@infra.example"
)

// privateMarker is the first line of a private key file, built so that no
// secrets scanner takes this test for one.
var privateMarker = "-----BEGIN OPENSSH " + "PRIVATE" + " KEY-----"

// A user's keys through the agent's own ssh calls: added once, read back,
// removed; the result is what the guest has after the call.
func TestGuestSSHKeysThroughTheAgent(t *testing.T) {
	h := newFakeHypervisor(t)
	agent := h.addGuest("app01").agent
	req := func(action string, keys ...string) (*protocol.GuestResult, error) {
		r := &protocol.Request{VM: "app01", SSHAction: action, SSHUser: "ops", SSHKeys: keys}
		if err := checkSSHKeysRequest(r); err != nil {
			return nil, err
		}
		return sshKeysInGuest(h.conn(), r)
	}
	res, err := req("get")
	if err != nil || len(res.SSHKeys) != 0 {
		t.Fatalf("a user with no keys: %+v %v", res, err)
	}
	res, err = req("add", testKeyA)
	if err != nil || strings.Join(res.SSHKeys, "|") != testKeyA {
		t.Fatalf("add: %+v %v", res, err)
	}
	// Added twice: still one line.
	if res, err = req("add", testKeyA, testKeyB); err != nil || len(res.SSHKeys) != 2 {
		t.Fatalf("add again: %+v %v", res, err)
	}
	st, err := os.Stat(agent.hostPath("/home/ops/.ssh/authorized_keys"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("authorized_keys: %v %v", st, err)
	}
	if res, err = req("remove", testKeyA); err != nil || strings.Join(res.SSHKeys, "|") != testKeyB {
		t.Fatalf("remove: %+v %v", res, err)
	}
	// No guest-exec and no guest-file-*: the agent's own calls only.
	for _, c := range agent.calls {
		if strings.HasPrefix(c.name, "guest-exec") || strings.HasPrefix(c.name, "guest-file") {
			t.Errorf("guest-ssh-keys made a %s call", c.name)
		}
	}
	agent.requireSafe(t)
}

// What the agent permits is read: an image that disables the ssh calls is
// refused with the code the client falls back on, and an image that blocks
// guest-exec and guest-file-* is still reached.
func TestGuestSSHKeysReadsTheAgentsGate(t *testing.T) {
	h := newFakeHypervisor(t)
	blocked := h.addGuest("db01").agent
	blocked.disable(fakeRHELBlocked...)
	r := &protocol.Request{VM: "db01", SSHAction: "add", SSHUser: "ops", SSHKeys: []string{testKeyA}}
	if res, err := sshKeysInGuest(h.conn(), r); err != nil || len(res.SSHKeys) != 1 {
		t.Fatalf("exec and files blocked, ssh calls on: %+v %v", res, err)
	}
	off := h.addGuest("gw01").agent
	off.disable("guest-ssh-add-authorized-keys")
	_, err := sshKeysInGuest(h.conn(), &protocol.Request{VM: "gw01", SSHAction: "add", SSHUser: "ops", SSHKeys: []string{testKeyA}})
	var ge guestError
	if !errors.As(err, &ge) || guestErrorCode(err) != protocol.ErrGuestSSHDisabled {
		t.Fatalf("disabled: %v (code %q)", err, guestErrorCode(err))
	}
	if off.count("guest-ssh-add-authorized-keys") != 0 {
		t.Error("a disabled command was sent")
	}
	if _, err := sshKeysInGuest(h.conn(), &protocol.Request{VM: "gw01", SSHAction: "get", SSHUser: "nobody-here"}); err == nil || !strings.Contains(err.Error(), "failed to lookup user") {
		t.Errorf("an unknown user: %v", err)
	}
}

// sshGetOf is a get for ops in a guest whose agent answers err or reply.
func sshGetOf(t *testing.T, prepare func(a *fakeAgent)) (*protocol.GuestResult, error) {
	t.Helper()
	h := newFakeHypervisor(t)
	prepare(h.addGuest("app01").agent)
	return sshKeysInGuest(h.conn(), &protocol.Request{VM: "app01", SSHAction: "get", SSHUser: "ops"})
}

// A user with no authorized_keys file has no keys. The agent answers that
// with an error; it, and no other error, is an empty list.
func TestGuestSSHKeysNoFileIsNoKeys(t *testing.T) {
	res, err := sshGetOf(t, func(*fakeAgent) {})
	if err != nil || res.SSHKeys == nil || len(res.SSHKeys) != 0 {
		t.Fatalf("no .ssh: %+v %v", res, err)
	}
	// An undo on such a guest: nothing to remove, nothing created.
	h := newFakeHypervisor(t)
	agent := h.addGuest("app01").agent
	if res, err = sshKeysInGuest(h.conn(), &protocol.Request{VM: "app01", SSHAction: "remove", SSHUser: "ops", SSHKeys: []string{testKeyA}}); err != nil || len(res.SSHKeys) != 0 {
		t.Fatalf("remove with no file: %+v %v", res, err)
	}
	if _, err := os.Stat(agent.hostPath("/home/ops/.ssh")); !os.IsNotExist(err) {
		t.Errorf("a remove created .ssh: %v", err)
	}
	// A file that is there and cannot be read is an error.
	if os.Geteuid() != 0 {
		if res, err := sshGetOf(t, func(a *fakeAgent) {
			if err := os.MkdirAll(a.hostPath("/home/ops/.ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.hostPath("/home/ops/.ssh/authorized_keys"), []byte(testKeyA), 0); err != nil {
				t.Fatal(err)
			}
		}); err == nil {
			t.Errorf("an unreadable file: %+v", res)
		}
	}

	const cmd = "guest-ssh-get-authorized-keys"
	const file = "/home/ops/.ssh/authorized_keys"
	internal := uint32(libvirt.ErrInternalError)
	for name, tc := range map[string]struct {
		err    error
		absent bool
	}{
		"GLib's quotes":        {agentError(cmd, "failed to read '"+file+"': Failed to open file “"+file+"”: No such file or directory"), true},
		"an older GLib's":      {agentError(cmd, "failed to read '"+file+"': Failed to open file '"+file+"': No such file or directory"), true},
		"an unknown user":      {agentError(cmd, "failed to lookup user 'ops': No such file or directory"), false},
		"permission denied":    {agentError(cmd, "failed to read '"+file+"': Failed to open file “"+file+"”: Permission denied"), false},
		"another file":         {agentError(cmd, "failed to read '/etc/passwd': Failed to open file “/etc/passwd”: No such file or directory"), false},
		"two different files":  {agentError(cmd, "failed to read '"+file+"': Failed to open file “/x/.ssh/authorized_keys”: No such file or directory"), false},
		"text after the errno": {agentError(cmd, "failed to read '"+file+"': Failed to open file “"+file+"”: No such file or directory (retry)"), false},
		"the hypervisor's own": {libvirt.Error{Code: internal, Message: "Failed to connect socket to '/var/run/libvirt/libvirt-sock': No such file or directory"}, false},
		"not an agent's error": {errors.New("x: failed to read '" + file + "': Failed to open file “" + file + "”: No such file or directory"), false},
		"another libvirt code": {libvirt.Error{Code: internal + 1, Message: "x: failed to read '" + file + "': Failed to open file “" + file + "”: No such file or directory"}, false},
	} {
		if got := noAuthorizedKeysFile(tc.err); got != tc.absent {
			t.Errorf("%s: absent=%v, want %v (%v)", name, got, tc.absent, tc.err)
		}
	}
}

// The reply is refused past its bound, never cut: a list with keys left out
// would say of a key that it is not there. A reply without a list is an
// error too.
func TestGuestSSHKeysReplyIsBounded(t *testing.T) {
	keysFile := func(n int) func(*fakeAgent) {
		return func(a *fakeAgent) {
			if err := os.MkdirAll(a.hostPath("/home/ops/.ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.hostPath("/home/ops/.ssh/authorized_keys"), []byte(strings.Repeat(testKeyB+"\n", n)+testKeyA+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Under the bound, every key is there, however many.
	res, err := sshGetOf(t, keysFile(1000))
	if err != nil || len(res.SSHKeys) != 1001 {
		t.Errorf("1001 keys: %v, or some left out", err)
	}
	res, err = sshGetOf(t, keysFile(4000))
	if err == nil || guestErrorCode(err) != protocol.ErrGuestReplyTooLarge {
		n := 0
		if res != nil {
			n = len(res.SSHKeys)
		}
		t.Errorf("a reply past the bound: %d keys, %v (code %q)", n, err, guestErrorCode(err))
	}
	for _, reply := range []string{`{}`, `{"return":{}}`, `{"return":{"keys":null}}`, `{"return":{"keys":"x"}}`, `[]`} {
		if res, err := sshGetOf(t, func(a *fakeAgent) { a.replies["guest-ssh-get-authorized-keys"] = reply }); err == nil {
			t.Errorf("%s read as %d keys", reply, len(res.SSHKeys))
		}
	}
}

// Refused before libvirt is opened: every field is checked where it is used.
func TestGuestSSHKeysRefusals(t *testing.T) {
	for name, r := range map[string]protocol.Request{
		"no action":     {VM: "app01", SSHUser: "ops"},
		"bad action":    {VM: "app01", SSHAction: "reset", SSHUser: "ops", SSHKeys: []string{testKeyA}},
		"bad user":      {VM: "app01", SSHAction: "get", SSHUser: "../root"},
		"get with keys": {VM: "app01", SSHAction: "get", SSHUser: "ops", SSHKeys: []string{testKeyA}},
		"add no keys":   {VM: "app01", SSHAction: "add", SSHUser: "ops"},
		"private key":   {VM: "app01", SSHAction: "add", SSHUser: "ops", SSHKeys: []string{privateMarker}},
		"two lines":     {VM: "app01", SSHAction: "add", SSHUser: "ops", SSHKeys: []string{testKeyA + "\n" + testKeyB}},
	} {
		if err := checkSSHKeysRequest(&r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A file written over the agent can be put back: its previous bytes, read
// before the write, written again, are the file as it was.
func TestGuestFileWriteKeepsWhatAnUndoNeeds(t *testing.T) {
	h := newFakeHypervisor(t)
	agent := h.addGuest("app01").agent
	dest := agent.hostPath("/srv/rsyslog.conf")
	before := []byte("*.info /var/log/messages\n# no trailing newline at the end")
	if err := os.WriteFile(dest, before, 0o640); err != nil {
		t.Fatal(err)
	}
	_, prev, err := pullFromGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/rsyslog.conf"})
	if err != nil || !bytes.Equal(prev, before) {
		t.Fatalf("pull: %q %v", prev, err)
	}
	if _, err := pushToGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/rsyslog.conf", Data: []byte("*.* @@192.0.2.4:514\n"), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := pushToGuest(h.conn(), &protocol.Request{VM: "app01", Path: "/srv/rsyslog.conf", Data: prev, Mode: 0o640}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	st, _ := os.Stat(dest)
	if err != nil || !bytes.Equal(got, before) || st.Mode().Perm() != 0o640 {
		t.Errorf("after the undo write: %q mode %v (%v)", got, st.Mode().Perm(), err)
	}
	if extra := leftovers(t, agent.hostPath("/srv"), "rsyslog.conf"); len(extra) != 0 {
		t.Errorf("left in the guest: %v", extra)
	}
	agent.requireSafe(t)
}
