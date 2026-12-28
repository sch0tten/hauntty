package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// guest-ssh-keys: a user's authorized keys, through the agent's own
// guest-ssh-{get,add,remove}-authorized-keys.
//
// The agent writes ~user/.ssh/authorized_keys itself, with the owner and
// the modes sshd wants, so no guest-exec and no guest-file-* is involved:
// this reaches a guest whose image blocks both, when it leaves these on.
// What the agent permits is read from guest-info, never assumed; a guest
// whose agent does not have them is refused with error_code
// agent_ssh_disabled, and the client falls back to its shell form.

var (
	guestUserRE = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	// A public key line: a type, base64, an optional comment. Never a
	// private key (its first line is "-----BEGIN …").
	guestKeyRE = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com) [A-Za-z0-9+/]+={0,3}( [ -~]{0,200})?$`)
)

// guestSSHMaxKeys bounds one call.
const guestSSHMaxKeys = 64

// guestSSHMaxReply is the largest get reply that is read. A larger one is
// refused before it is decoded, never cut: a key missing from a cut list
// would be reported as not there. The agent answers with the whole file, and
// has no argument that bounds it, so this holds what the daemon keeps and
// not what crosses the agent channel (libvirt's own limits do that).
const guestSSHMaxReply = 256 << 10

// sshAgentCommand is the agent command of an action.
var sshAgentCommand = map[string]string{
	"get":    "guest-ssh-get-authorized-keys",
	"add":    "guest-ssh-add-authorized-keys",
	"remove": "guest-ssh-remove-authorized-keys",
}

// checkSSHKeysRequest refuses a request whose own fields are not valid,
// before libvirt is opened.
func checkSSHKeysRequest(req *protocol.Request) error {
	if _, ok := sshAgentCommand[req.SSHAction]; !ok {
		return fmt.Errorf("guest-ssh-keys: ssh_action is get, add or remove, not %q", req.SSHAction)
	}
	if !guestUserRE.MatchString(req.SSHUser) {
		return fmt.Errorf("guest-ssh-keys: ssh_user %q is not a user name", req.SSHUser)
	}
	switch {
	case req.SSHAction == "get" && len(req.SSHKeys) > 0:
		return fmt.Errorf("guest-ssh-keys: get takes no keys")
	case req.SSHAction != "get" && len(req.SSHKeys) == 0:
		return fmt.Errorf("guest-ssh-keys: %s takes one key or more", req.SSHAction)
	case len(req.SSHKeys) > guestSSHMaxKeys:
		return fmt.Errorf("guest-ssh-keys: at most %d keys in one call", guestSSHMaxKeys)
	}
	for _, k := range req.SSHKeys {
		if !guestKeyRE.MatchString(k) {
			return fmt.Errorf("guest-ssh-keys: %q is not one public key line", truncateNote(k, 40))
		}
	}
	return nil
}

func truncateNote(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// handleGuestSSHKeys serves guest-ssh-keys.
func handleGuestSSHKeys(req *protocol.Request) (*protocol.GuestResult, error) {
	if err := checkSSHKeysRequest(req); err != nil {
		return nil, err
	}
	c, err := openGuestConn(req.VM)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return sshKeysInGuest(c, req)
}

// agentEnabled reads guest-info: which of these commands the guest's agent
// has enabled.
func agentEnabled(l agentCaller, dom libvirt.Domain, names ...string) (map[string]bool, error) {
	body, err := agentCall(l, dom, map[string]any{"execute": "guest-info"})
	if err != nil {
		return nil, err
	}
	var info struct {
		Return struct {
			Supported []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"supported_commands"`
		} `json:"return"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("guest-info reply: %w", err)
	}
	out := map[string]bool{}
	for _, c := range info.Return.Supported {
		for _, n := range names {
			if c.Name == n && c.Enabled {
				out[n] = true
			}
		}
	}
	return out, nil
}

// noKeysFileRE is the agent's description of a get for a user who has no
// authorized_keys: QEMU's "failed to read '<path>': " and GLib's text of a
// failed open, whose quotes differ between versions, ending in ENOENT's text.
var noKeysFileRE = regexp.MustCompile(`: failed to read '(/[^']*/\.ssh/authorized_keys)': Failed to open file (?:“([^”]*)”|'([^']*)'): No such file or directory$`)

// noAuthorizedKeysFile says whether a failed get is the agent saying that
// the user has no authorized_keys file. qemu-ga gives every failure of the
// call one class (GenericError) and libvirt passes on only the description,
// as an internal error of its own; so the one description is matched whole,
// both paths included. "No such file or directory" alone proves nothing: it
// is also how an unknown user is refused.
func noAuthorizedKeysFile(err error) bool {
	var le libvirt.Error
	if !errors.As(err, &le) || le.Code != uint32(libvirt.ErrInternalError) {
		return false
	}
	m := noKeysFileRE.FindStringSubmatch(le.Message)
	return m != nil && m[1] == m[2]+m[3]
}

// readSSHKeys is a user's authorized keys, as the agent lists them.
func readSSHKeys(l agentCaller, dom libvirt.Domain, user string) ([]string, error) {
	cmd := sshAgentCommand["get"]
	body, err := agentCall(l, dom, map[string]any{"execute": cmd, "arguments": map[string]any{"username": user}})
	switch {
	case noAuthorizedKeysFile(err):
		return []string{}, nil
	case err != nil:
		return nil, fmt.Errorf("%s: %w", cmd, err)
	case len(body) > guestSSHMaxReply:
		return nil, guestError{protocol.ErrGuestReplyTooLarge, fmt.Errorf("%s: the reply is %d bytes, over the %d that are read: %s's authorized_keys is too large to be compared", cmd, len(body), guestSSHMaxReply, user)}
	}
	var got struct {
		Return struct {
			Keys *[]string `json:"keys"`
		} `json:"return"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		return nil, fmt.Errorf("%s reply: %w", cmd, err)
	}
	if got.Return.Keys == nil {
		return nil, fmt.Errorf("%s reply: it has no list of keys", cmd)
	}
	keys := []string{}
	for _, k := range *got.Return.Keys {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// sshKeysInGuest is handleGuestSSHKeys on an open connection.
func sshKeysInGuest(c *virtConn, req *protocol.Request) (*protocol.GuestResult, error) {
	dom, err := c.agentDomain(req.VM)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	cmd := sshAgentCommand[req.SSHAction]
	need := []string{sshAgentCommand["get"]}
	if cmd != need[0] {
		need = append(need, cmd)
	}
	on, err := agentEnabled(c.l, dom, need...)
	if err != nil {
		return nil, err
	}
	for _, n := range need {
		if !on[n] {
			return nil, guestError{code: protocol.ErrGuestSSHDisabled, err: fmt.Errorf("guest %s: the agent does not have %s enabled", req.VM, n)}
		}
	}
	switch req.SSHAction {
	case "add":
		if _, err := agentCall(c.l, dom, map[string]any{"execute": cmd, "arguments": map[string]any{
			"username": req.SSHUser, "keys": req.SSHKeys, "reset": false}}); err != nil {
			return nil, fmt.Errorf("%s: %w", cmd, err)
		}
	case "remove":
		if _, err := agentCall(c.l, dom, map[string]any{"execute": cmd, "arguments": map[string]any{
			"username": req.SSHUser, "keys": req.SSHKeys}}); err != nil {
			return nil, fmt.Errorf("%s: %w", cmd, err)
		}
	}
	// The keys as they are after the call, read back: what the result says
	// is what the guest has, never what was asked.
	keys, err := readSSHKeys(c.l, dom, req.SSHUser)
	if err != nil {
		return nil, err
	}
	return &protocol.GuestResult{VM: req.VM, Transport: "guest-agent", ElapsedS: time.Since(start).Seconds(), SSHKeys: keys}, nil
}
