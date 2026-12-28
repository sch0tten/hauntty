package daemon

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Writing a file into a guest and renaming it into place.
//
// Everything over the agent runs as root, and the usual destination is the
// guest's /tmp, which every guest user can write to. The agent opens a path
// the way fopen does: it follows a symlink. A temporary file under a name
// that can be predicted could therefore be planted first, as a link, and
// root's bytes would go wherever it points unless the guest's kernel has
// fs.protected_symlinks on. So the name comes from mktemp in the guest:
// created by root, exclusively, with a random suffix, mode 0600, beside the
// destination so that the rename stays atomic.

// guestTempSuffix is the random part of the template; guestTempName is what
// precedes it.
const (
	guestTempName   = ".hauntty-new."
	guestTempSuffix = "XXXXXX"
)

// guestSh runs a script under /bin/sh in the guest (agentSh on a domain).
type guestSh func(script string, deadline time.Duration) (stdout, stderr string, rc int, err error)

// guestWrite writes a file in the guest (agentWriteFile on a domain).
type guestWrite func(path string, data []byte) error

// guestTempTemplate is the mktemp template for a file to be renamed to dest.
func guestTempTemplate(dest string) string {
	t := path.Join(path.Dir(dest), guestTempName+guestTempSuffix)
	if !strings.HasPrefix(t, "/") {
		t = "./" + t // never a word that could read as an option
	}
	return t
}

// checkGuestTemp accepts what mktemp can have printed for dest's template
// and nothing else. The answer comes from inside the guest and becomes the
// path the daemon then writes to, as root.
func checkGuestTemp(dest, answer string) (string, error) {
	tmpl := guestTempTemplate(dest)
	prefix := strings.TrimSuffix(tmpl, guestTempSuffix)
	name := strings.TrimSuffix(answer, "\n")
	random, ok := strings.CutPrefix(name, prefix)
	if !ok || len(random) < len(guestTempSuffix) || len(random) > 16 {
		return "", fmt.Errorf("the guest's mktemp answered %q, which is not a file made from %s", clip(answer, 120), tmpl)
	}
	for _, c := range random {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return "", fmt.Errorf("the guest's mktemp answered %q, which is not a file made from %s", clip(answer, 120), tmpl)
		}
	}
	return name, nil
}

// guestInstall writes data to a temporary file that mktemp creates beside
// dest in the guest, gives it mode, and renames it over dest. On any failure
// after the temporary file exists, it is removed.
func guestInstall(sh guestSh, write guestWrite, dest string, data []byte, mode uint32) error {
	return guestInstallAs(sh, write, dest, data, mode, nil, false)
}

// guestInstallAs is guestInstall with the owner, group and mode the file has
// before the rename (nil: root's, and mode), and with noFollow a destination
// that is a symlink refused instead of replaced.
func guestInstallAs(sh guestSh, write guestWrite, dest string, data []byte, mode uint32, attrs *protocol.FileAttrs, noFollow bool) error {
	out, errOut, rc, err := sh("umask 077; mktemp "+shellQuote(guestTempTemplate(dest)), 15*time.Second)
	if err != nil || rc != 0 {
		return shFailure("create a temporary file beside "+dest+" in the guest", rc, errOut, err)
	}
	tmp, err := checkGuestTemp(dest, out)
	if err != nil {
		return err
	}
	// Best effort, on the way out of a failed install: the failure that got
	// us there is the one the caller reports.
	remove := func() { _, _, _, _ = sh("rm -f "+shellQuote(tmp), 15*time.Second) }
	if err := write(tmp, data); err != nil {
		remove()
		return err
	}
	// mv onto a directory would succeed, by putting the file inside it
	// under its temporary name.
	script := ""
	if noFollow {
		script = fmt.Sprintf("if [ -L %s ]; then echo 'the destination is a symlink: it is not replaced' >&2; exit 1; fi; ", shellQuote(dest))
	}
	script += fmt.Sprintf("if [ -d %s ]; then echo 'the destination is a directory' >&2; exit 1; fi; ", shellQuote(dest))
	if attrs != nil {
		mode = attrs.Mode
		// Before chmod: a chown clears the setuid and setgid bits.
		script += fmt.Sprintf("chown %d:%d %s && ", attrs.UID, attrs.GID, shellQuote(tmp))
	}
	script += fmt.Sprintf("chmod %04o %s && mv -f %s %s", mode, shellQuote(tmp), shellQuote(tmp), shellQuote(dest))
	if _, errOut, rc, err := sh(script, 30*time.Second); err != nil || rc != 0 {
		remove()
		return shFailure("install into "+dest, rc, errOut, err)
	}
	return nil
}

// shFailure words a guest shell line that did not succeed: the transport's
// error, wrapped, when the line could not be run, else its exit status and
// the first line it wrote to stderr.
func shFailure(what string, rc int, errOut string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: rc=%d %s", what, rc, firstLine(errOut))
}

// agentInstall is guestInstall over a domain's guest agent.
func agentInstall(l agentCaller, dom libvirt.Domain, dest string, data []byte, mode uint32) error {
	return agentInstallAs(l, dom, dest, data, mode, nil, false)
}

// agentInstallAs is guestInstallAs over a domain's guest agent.
func agentInstallAs(l agentCaller, dom libvirt.Domain, dest string, data []byte, mode uint32, attrs *protocol.FileAttrs, noFollow bool) error {
	return guestInstallAs(
		func(script string, deadline time.Duration) (string, string, int, error) {
			out, errOut, rc, _, err := agentSh(l, dom, script, deadline)
			return out, errOut, rc, err
		},
		func(path string, data []byte) error { return agentWriteFile(l, dom, path, data) },
		dest, data, mode, attrs, noFollow)
}
