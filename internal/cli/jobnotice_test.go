package cli

import (
	"regexp"
	"strings"
	"testing"
)

// jobControlNotice is the line bash prints when the kernel refuses the
// setpgid a job's first process makes to put itself in its own group. On a
// loaded macOS host (bash 3.2) the child's call races the parent's call for
// the same new group and is refused now and then:
//
//	bash: child setpgid (4242 to 4242): Operation not permitted
//
// The child prints it on its own stderr before it runs anything, which in a
// session is the command's stderr record (docs/architecture.md, "The
// record"). It is bash's, not the command's. A test that holds a command's
// stderr to what the command wrote drops it, and nothing else.
var jobControlNotice = regexp.MustCompile(`^(\S*/)?bash: child setpgid \(\d+ to \d+\): Operation not permitted$`)

// ownLines returns lines without bash's job-control notices, and how many
// there were.
func ownLines(lines []string) (own []string, notices int) {
	own = []string{}
	for _, l := range lines {
		if jobControlNotice.MatchString(l) {
			notices++
			continue
		}
		own = append(own, l)
	}
	return own, notices
}

// ownText is ownLines for text that ends each line with a newline.
func ownText(s string) string {
	if s == "" {
		return s
	}
	own, _ := ownLines(strings.Split(strings.TrimSuffix(s, "\n"), "\n"))
	if len(own) == 0 {
		return ""
	}
	return strings.Join(own, "\n") + "\n"
}

// recordLines reads one stream of a command's record through `hauntty read`.
func recordLines(t *testing.T, ref, seq, stream string) []string {
	t.Helper()
	stdout, stderr, err := runCLI(t, "read", "-s", ref, "--seq", seq, "--stream", stream)
	if err != nil {
		t.Fatalf("read --seq %s --stream %s: %v\n%s", seq, stream, err, stderr)
	}
	_, body, ok := strings.Cut(stdout, "---\n")
	if !ok {
		t.Fatalf("read --seq %s printed no header: %q", seq, stdout)
	}
	if body == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(body, "\n"), "\n")
}
