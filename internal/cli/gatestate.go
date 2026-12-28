package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sch0tten/hauntty/internal/osguard"
)

// What the harness gate remembers between one call of an agent and the next
// lives in two places inside the client state directory.
//
// A session is handed the brief the first time it calls hauntty, and never
// again. So that it can say which sessions have had it, the gate keeps one
// empty file per session under gate/, named after a digest of the session's
// id: the id itself is a token of someone else's session and has no business
// in a file name. Creating the file and finding out that it was already there
// are one open(2), so two calls of the same session that race still leave
// exactly one of them told it is the first.
//
// Every answer the gate gave is written to gate.jsonl, one JSON object per
// line: when, for which session, on which event, what it did and by which
// rule. The command it read, its arguments and its targets are never part of
// a line. The log grows without a bound of its own and is the operator's to
// truncate; `hauntty clean` keeps the records from growing for ever.

const (
	gateDirName      = "gate"       // the records' directory inside the state directory
	gateLogName      = "gate.jsonl" // the log's file name inside the state directory
	gateRecordSuffix = ".brief"
	gateRecordMaxAge = 7 * 24 * time.Hour
)

// gateRow is one line of the gate log. The field order is the key order of the line.
type gateRow struct {
	TS      string `json:"ts"`
	Caller  string `json:"caller"`
	Harness string `json:"harness"`
	Event   string `json:"event"`
	Action  string `json:"action"`
	Rule    string `json:"rule,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// gateRecordPath is the record of the harness session with that id:
// <state dir>/gate/<16 hex>.brief. An empty id, or no state directory, is an
// error: a record that names no session would be claimed by the first caller
// that asked for it.
func gateRecordPath(sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("no harness session id to make a record for")
	}
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(sessionID))
	name := hex.EncodeToString(sum[:])[:16] + gateRecordSuffix
	return filepath.Join(dir, gateDirName, name), nil
}

// claimBrief creates the session's record if it does not exist. first is true
// when this call created it, false (and err nil) when it already existed. Any
// other failure is (false, err). The check and the creation are one open(2)
// with O_EXCL, so of two callers racing, one is told it was the first.
func claimBrief(sessionID string) (first bool, err error) {
	path, err := gateRecordPath(sessionID)
	if err != nil {
		return false, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { // MkdirAll leaves an existing directory's mode alone
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil // the brief went to this session already
		}
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// forgetBrief removes the session's record. removed is false (and err nil)
// when there was none. It is called when the harness compacts or clears the
// session's context: the brief may be gone from it, so the next call brings
// it again.
func forgetBrief(sessionID string) (removed bool, err error) {
	path, err := gateRecordPath(sessionID)
	if err != nil {
		return false, err
	}
	if err := osguard.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// pruneGateRecords removes the records (*.brief files directly in the gate
// directory) whose modification time is more than gateRecordMaxAge before now.
// Nothing else in the directory is touched. Errors are ignored: a record that
// will not go is at worst one brief delivered twice, and `clean` has no more
// to say about it.
func pruneGateRecords(now time.Time) {
	dir, err := stateDir()
	if err != nil {
		return
	}
	gate := filepath.Join(dir, gateDirName)
	all, err := os.ReadDir(gate)
	if err != nil {
		return
	}
	for _, e := range all {
		if e.IsDir() || !strings.HasSuffix(e.Name(), gateRecordSuffix) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(fi.ModTime()) <= gateRecordMaxAge {
			continue
		}
		osguard.Remove(filepath.Join(gate, e.Name()))
	}
}

// logGate appends row to the gate log as one JSON object and a newline, with
// TS set to now in UTC formatted with time.RFC3339Nano. It returns the error
// when the line could not be written; a line either is in the log whole or is
// not in it, which is why it is written with one Write.
func logGate(row gateRow, now time.Time) error {
	dir, err := stateDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	row.TS = now.UTC().Format(time.RFC3339Nano)
	js, err := json.Marshal(row)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, gateLogName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // the write's error is the one worth returning
	if _, err := f.Write(append(js, '\n')); err != nil {
		return fmt.Errorf("append to the gate log %s: %w", path, err)
	}
	return nil
}
