package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// appendSessionLog writes the entry of one ended command to the session log.
// An `ended:` line follows the entry of a command that did not return by
// itself (see ending).
func appendSessionLog(sessionDir string, seq int, cmd string, rc int, cwd string, stdoutLines, stderrLines int, how ending) error {
	logPath := filepath.Join(sessionDir, "session.log")
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, stateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()

	entry := fmt.Sprintf("---\nseq: %d\nts: %s\ncwd: %s\nrc: %d\ncmd: %s\nstdout_lines: %d\nstderr_lines: %d\n",
		seq,
		time.Now().UTC().Format(time.RFC3339Nano),
		cwd,
		rc,
		cmd,
		stdoutLines,
		stderrLines,
	)
	if how != endedExit {
		entry += fmt.Sprintf("ended: %s\n", how)
	}

	_, err = f.WriteString(entry)
	return err
}
