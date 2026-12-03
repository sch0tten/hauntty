package sshx

import (
	"fmt"
	"strings"
)

// Every value this package hands to ssh, scp or a remote shell is checked
// here first. Most of them are typed by the operator, but not all: `upgrade`
// can fall back to the user and host a daemon reports about itself, and it
// restarts a daemon under the name the old one reported. A value chosen by
// the remote must not be able to become an ssh option or a second command.

// CheckTarget reports whether target can be passed to ssh or scp as the
// destination. It refuses an empty target, one that begins with "-" (ssh
// would read it as an option) and one with whitespace or control characters.
// Callers also pass "--" before the destination, so this is the second of two
// independent guards.
func CheckTarget(target string) error {
	if target == "" {
		return fmt.Errorf("empty ssh target")
	}
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("ssh target %q begins with '-'", target)
	}
	for _, c := range target {
		if c <= ' ' || c == 0x7f {
			return fmt.Errorf("ssh target %q contains whitespace or a control character", target)
		}
	}
	return nil
}

// checkSessionName applies the daemon's session-name rule (lowercase letters,
// digits and hyphens, starting with a letter, at most 32 characters) to a
// name that is about to be embedded in a remote command line. The rule is
// repeated here, not imported, because this package must not depend on the
// daemon; TestSessionNameRuleMatchesDaemon in package cli keeps the two in step.
func checkSessionName(name string) error {
	if len(name) == 0 || len(name) > 32 || name[0] < 'a' || name[0] > 'z' {
		return fmt.Errorf("invalid session name %q", name)
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return fmt.Errorf("invalid session name %q", name)
		}
	}
	return nil
}

// CheckSessionName is checkSessionName for the consistency test in package cli.
func CheckSessionName(name string) error { return checkSessionName(name) }

// checkPlatform applies to the operating system and the architecture a host
// reported about itself (`uname -sm`) before they become part of a local
// file name: the binary to copy to that host is looked up beside the client
// as hauntty-<os>-<arch>. Unchecked, a host that answered with a path
// ("Linux x/../../.ssh/id_ed25519") chose which of the operator's files was
// copied to it. Both must be plain names: letters, digits, '.', '_' and '-'
// (`uname -s` on Cygwin prints "CYGWIN_NT-10.0"), at most 64 characters.
func checkPlatform(goos, goarch string) error {
	for _, v := range []string{goos, goarch} {
		ok := len(v) > 0 && len(v) <= 64
		for _, c := range v {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
				ok = false
			}
		}
		if !ok {
			return fmt.Errorf("the host reported a platform that is not a name (%q, %q): no binary is looked up by it", goos, goarch)
		}
	}
	return nil
}
