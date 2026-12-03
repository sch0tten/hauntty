package sshx

import "strings"

// problemRow reports whether a line of a remote `hauntty list` is one of the
// rows that stand for a socket with no live daemon behind it: "(stale,
// removed)", "(error: …)", "[stale: forward dead] …", "[unresponsive] …".
//
// The marker is looked for in front of the cwd column only. What follows
// "cwd=" is a directory name, which whoever uses the session chooses: with
// the whole line searched, a session whose working directory was
// "/srv/backup (stale)" was not a session at all.
func problemRow(line string) bool {
	head, _, _ := strings.Cut(line, "  cwd=")
	for _, marker := range []string{"(stale", "(error", "[stale", "[unresponsive"} {
		if strings.Contains(head, marker) {
			return true
		}
	}
	return false
}
