package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// ending says how a command ended, in the corpus and in session.log. The
// empty value is the ordinary case: the command returned and rc is its exit
// code. Every other value names an ending the command did not choose; rc is
// then -1, except for endedTimedOut after the command's process group was
// signalled, where rc is what the shell reported for the signal.
type ending string

const (
	endedExit         ending = ""              // the command returned
	endedTimedOut     ending = "timed_out"     // its -t deadline ended it
	endedWithdrawn    ending = "withdrawn"     // its deadline passed while it was queued; it never started
	endedShellExited  ending = "shell_exited"  // the session shell exited or was replaced while it ran
	endedNotStarted   ending = "not_started"   // the shell never ran it
	endedSessionEnded ending = "session_ended" // the session was killed, or the daemon stopped, while it ran
)

// CorpusEntry is one line of corpus.jsonl: one command that ended. There is
// a line for every command a session was sent, including those that ended
// without an exit code of their own (Ended says how).
type CorpusEntry struct {
	SID         string  `json:"sid"`
	Host        string  `json:"host"`
	User        string  `json:"user"`
	IP          string  `json:"ip,omitempty"`
	Seq         int     `json:"seq"`
	Timestamp   string  `json:"ts"`
	CWD         string  `json:"cwd"`
	Cmd         string  `json:"cmd"`
	RC          int     `json:"rc"`
	StdoutLines int     `json:"stdout_lines"`
	StderrLines int     `json:"stderr_lines"`
	ElapsedS    float64 `json:"elapsed_s"`
	// Ended is absent when the command returned. Otherwise one of
	// timed_out, withdrawn, shell_exited, not_started, session_ended.
	Ended string `json:"ended,omitempty"`
}

// appendCorpusEntry writes the line of one ended command to the corpus log.
func appendCorpusEntry(baseDir string, sess *Session, seq int, cmd string, rc int, cwd string, stdoutLines, stderrLines int, elapsed time.Duration, how ending) error {
	entry := CorpusEntry{
		SID:         sess.SID,
		Host:        sess.Hostname,
		User:        sess.User,
		IP:          sess.IP,
		Seq:         seq,
		Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
		CWD:         cwd,
		Cmd:         cmd,
		RC:          rc,
		StdoutLines: stdoutLines,
		StderrLines: stderrLines,
		ElapsedS:    elapsed.Seconds(),
		Ended:       string(how),
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	corpusPath := filepath.Join(baseDir, "corpus.jsonl")
	f, err := os.OpenFile(corpusPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, stateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = f.Write(data)
	return err
}
