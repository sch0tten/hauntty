package daemon

import "os"

// Modes of the daemon's own state: ~/.hauntty, the session directories and
// the records in them. They hold command lines and captured output, and the
// account is the only trust boundary hauntty has, so nothing is granted to
// group or other. The session shell creates cmd.N/ and the output files with
// the user's own umask, which hauntty does not change; they are protected by
// the directories above them.
const (
	stateDirMode  = 0o700
	stateFileMode = 0o600
)

// ensureStateDir creates dir, or restricts it if it already exists: MkdirAll
// leaves the mode of an existing directory alone, and a base directory made
// by an earlier version was group-readable.
func ensureStateDir(dir string) error {
	if err := os.MkdirAll(dir, stateDirMode); err != nil {
		return err
	}
	return os.Chmod(dir, stateDirMode)
}

// EnsureStateDir and StateFileMode are for the command that opens the daemon
// log before the daemon exists.
func EnsureStateDir(dir string) error { return ensureStateDir(dir) }

// StateFileMode is the mode of every file the daemon keeps.
const StateFileMode = stateFileMode
