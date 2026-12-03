package cli

import (
	"fmt"
	"os"

	"github.com/sch0tten/hauntty/internal/daemon"
)

// connect and spawn print KEY=value lines on stdout, and the documented way
// to consume them is `eval`. A session ID or name on those lines was reported
// by a daemon on the remote host, so it is the remote's to choose: a host
// that is compromised, or simply not what the operator thinks it is, could
// answer with a name such as `x;cmd` and have cmd run in the operator's shell.
//
// Nothing a daemon reports reaches those lines without matching the shape the
// daemon itself is only ever allowed to produce: eight lowercase hex digits
// for a session ID, daemon.ValidateName for a name. Neither alphabet contains
// a character a shell interprets.

// envSID returns sid if it is shaped like a session ID, and an error naming
// the source otherwise. There is no useful line to print without one.
func envSID(sid, source string) (string, error) {
	if !looksLikeSIDRef(sid) {
		return "", fmt.Errorf("%s reported a malformed session id %q; refusing to print it", source, sid)
	}
	return sid, nil
}

// envName returns name if it is a valid session name and "" otherwise, with a
// note on stderr: the session is still addressable by its ID, so a bad name
// costs the caller the NAME line and nothing else.
func envName(name, source string) string {
	if name == "" {
		return ""
	}
	if err := daemon.ValidateName(name); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s reported a session name that is not a valid name (%q); not printed, address the session by its ID\n", source, name)
		return ""
	}
	return name
}
