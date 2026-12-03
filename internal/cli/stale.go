package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A command that may change something makes the censuses taken through its
// sessions stale — for every reader.
//
// `hauntty run` without --read-only, and an `exec` fan-out (which declares
// nothing), record the time they ran through each session in
// ~/.hauntty/census/CHANGED. A saved census taken through one of those
// sessions before that time no longer says what is there: the front door
// (ask, fill <targets>) collects again; every other reader (fill without
// targets, inventory --ask / --from last, exec --on-ask) refuses it and
// names the call that takes a fresh one. Nothing answers from it silently:
// a change that cannot be recorded here is said on stderr when it runs.

func changedPath() string {
	root, err := censusRoot()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "CHANGED")
}

func loadChanged() map[string]string {
	m := map[string]string{}
	if p := changedPath(); p != "" {
		if raw, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(raw, &m) // unreadable: nothing is known stale (the front records still are)
		}
	}
	return m
}

// markChanged records that a command which may change something runs
// through these sessions now. A mark that cannot be written is said on
// stderr, before the command runs: a reader would otherwise answer from a
// census that predates the change without a word, and the person or agent
// running the change is the one who can still act on it.
//
// The change is recorded twice: on the caller's front-door records
// (markStale), which the front door reads, and in CHANGED, which every
// reader reads. A failure of either is said, once.
func markChanged(refs []string) {
	staleErr := markStale(refs)
	if len(refs) == 0 {
		return
	}
	if err := errors.Join(staleErr, writeChanged(refs, time.Now())); err != nil {
		fmt.Fprintf(os.Stderr, "hauntty: warning: the change through %s is not recorded (%s): a census saved before now is not known to be stale and can still answer; do not reuse one — collect again (hauntty ask <targets> '<query>' --once, or hauntty inventory without --from)\n",
			shown(strings.Join(refs, ",")), oneLineErr(err))
	}
}

// oneLineErr is err's text on one line: errors.Join separates with
// newlines, and a warning is one line.
func oneLineErr(err error) string {
	return strings.ReplaceAll(err.Error(), "\n", "; ")
}

// writeChanged sets the time of a change through each of refs in CHANGED,
// under its lock.
func writeChanged(refs []string, now time.Time) error {
	p := changedPath()
	if p == "" {
		return fmt.Errorf("no client state directory")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	unlock, err := lockState(p + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	m := loadChanged()
	at := now.UTC().Format(time.RFC3339Nano)
	for _, r := range refs {
		m[censusLabel([]string{r})] = at
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := writePrivate(p, append(raw, '\n')); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

// censusStale says whether a saved census was taken through a session that
// a command which may change something ran through afterwards: the session,
// and when. A file that is not a saved census (its name is not a census
// timestamp) is not judged.
func censusStale(file string) (ref, at string, stale bool) {
	base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), ".json"), ".flat")
	if !isCensusName(base) {
		return "", "", false
	}
	saved, err := time.Parse(censusTSLayout, base)
	if err != nil {
		return "", "", false
	}
	changed := loadChanged()
	for _, tok := range strings.Split(filepath.Base(filepath.Dir(file)), "+") {
		v := changed[tok]
		if v == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil && t.After(saved) {
			return tok, t.Format(time.RFC3339), true
		}
	}
	return "", "", false
}

// staleError refuses a stale census, naming the call that takes a fresh one.
func staleError(file, what, remedy string) error {
	ref, at, stale := censusStale(file)
	if !stale {
		return nil
	}
	return &codedError{Code: "census_stale",
		Msg:  fmt.Sprintf("the saved census %s was taken before a command that may change something ran through session %s (at %s): it no longer says what is there, so %s cannot use it", file, ref, at, what),
		Hint: remedy}
}
