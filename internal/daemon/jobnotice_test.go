package daemon

import "regexp"

// jobControlNotice is the line bash prints when the kernel refuses the
// setpgid a job's first process makes to put itself in its own group. On a
// loaded macOS host (bash 3.2) the child's call races the parent's call for
// the same new group and is refused now and then:
//
//	bash: child setpgid (4242 to 4242): Operation not permitted
//
// The child prints it on its own stderr before it runs anything, which in a
// session is the command's stderr record (docs/architecture.md, "The
// record"). It is bash's, not the command's, and the job runs in its own
// group all the same. A test that holds a command's stderr to what the
// command wrote drops it, and nothing else.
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
