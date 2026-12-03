package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
)

// The census is the buffer: an agent never handles a
// file name. `--from last` is the newest census this user saved, and it is
// the default whenever `inventory --ask …` or `exec --on-ask …` is given
// with no --each, no -s and no --from.
//
// Every census the client saves leaves a note beside the census tree —
// ~/.hauntty/census/LAST — saying which file it is and which sessions took
// it, so that a later command can ask it, or act through the same sessions,
// without being told either.

// lastCensus is what LAST records.
type lastCensus struct {
	Flat     string   `json:"flat"`
	JSON     string   `json:"json"`
	Label    string   `json:"label"`
	Sessions []string `json:"sessions,omitempty"` // the refs the census was taken through (--each, or -s)
	Guests   bool     `json:"guests,omitempty"`   // it nested the guests
	Taken    string   `json:"taken"`
	Reach    string   `json:"reach,omitempty"`
	// Caller is who took it (autoPrefix: a hash of the caller's identity):
	// its sessions are run through implicitly only by the same caller.
	Caller string `json:"caller,omitempty"`
}

// invMaxAgeDefault is how old the implicit census may be for a QUESTION.
// (A fan-out's --on-ask acts, and has the stricter fanMaxAgeDefault.)
const invMaxAgeDefault = time.Hour

func lastCensusPath() (string, error) {
	root, err := censusRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "LAST"), nil
}

// rememberLastCensus records the census just saved as the newest one.
func rememberLastCensus(flat, label string, sessions []string, doc census.Doc, guests bool) {
	p, err := lastCensusPath()
	if err != nil || flat == "" {
		return
	}
	l := lastCensus{Flat: flat, JSON: strings.TrimSuffix(flat, ".flat") + ".json", Label: label, Sessions: sessions, Guests: guests, Taken: doc.Taken(), Reach: doc.Reach, Caller: autoPrefix()}
	if raw, err := json.Marshal(l); err == nil {
		_ = writePrivate(p, append(raw, '\n')) // not recorded: the newest file is then found by scanning (findLastCensus)
	}
}

// age is how long ago the census was taken (ok false when it does not say).
func (l lastCensus) age(now time.Time) (time.Duration, bool) {
	t, err := time.Parse(time.RFC3339, l.Taken)
	if err != nil {
		return 0, false
	}
	return now.Sub(t), true
}

// censusCommand is the live call that takes this census again.
func (l lastCensus) censusCommand() string {
	sessions := "<your sessions>"
	if len(l.Sessions) > 0 {
		sessions = strings.Join(l.Sessions, ",")
	}
	cmd := "hauntty inventory --each " + sessions
	if l.Guests || len(l.Sessions) == 0 {
		cmd += " --guests"
	}
	return cmd
}

// ageText is a duration as a header states it: 40s, 12m, 3h10m.
func ageText(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

// findLastCensus is the newest census this user saved: the one LAST names,
// or — when LAST is missing or names a file that is gone — the newest file
// of any label (its sessions are then unknown). The error says what to run.
func findLastCensus() (lastCensus, error) {
	none := &codedError{Code: "census_missing",
		Msg:  "no census is saved yet, so there is nothing to ask — take one, with the questions in it",
		Hint: "hauntty inventory --connect <host>[,<host>…] --name <x> --guests --ask '<query>'   (or, with sessions: --each <session>,<session>)"}
	p, err := lastCensusPath()
	if err != nil {
		return lastCensus{}, none
	}
	if raw, rerr := os.ReadFile(p); rerr == nil {
		var l lastCensus
		if json.Unmarshal(raw, &l) == nil && l.JSON != "" && fileExists(l.JSON) {
			return l, nil
		}
	}
	dirs, _ := os.ReadDir(filepath.Dir(p))
	best := ""
	label := ""
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		all := savedCensuses(filepath.Join(filepath.Dir(p), d.Name()))
		if len(all) > 0 && filepath.Base(all[len(all)-1]) > filepath.Base(best) && fileExists(all[len(all)-1]+".json") {
			best, label = all[len(all)-1], d.Name()
		}
	}
	if best == "" {
		return lastCensus{}, none
	}
	l := lastCensus{Flat: best + ".flat", JSON: best + ".json", Label: label, Taken: flatHeaderField(best+".flat", "taken"), Reach: flatHeaderField(best+".flat", "reach")}
	return l, nil
}

// freshLastCensus is findLastCensus, refused when the census is older than
// maxAge (0 accepts none): what it says may no longer be so, and the remedy
// is one command.
func freshLastCensus(maxAge time.Duration, what string) (lastCensus, error) {
	l, err := findLastCensus()
	if err != nil {
		return l, err
	}
	age, ok := l.age(time.Now())
	switch {
	case !ok:
		return l, &codedError{Code: "census_stale", Msg: fmt.Sprintf("the newest saved census (%s) does not say when it was taken, so %s cannot rely on it", l.Flat, what),
			Hint: l.censusCommand() + " --ask '<query>'"}
	case age > maxAge:
		return l, &codedError{Code: "census_stale",
			Msg:  fmt.Sprintf("the newest saved census is %s old (taken=%s, %s), older than --max-age %s: the fleet may have changed", ageText(age), l.Taken, l.Flat, maxAge),
			Hint: fmt.Sprintf("%s --ask '<query>'   (a fresh census; or accept this one: --max-age %s)", l.censusCommand(), (age + time.Minute).Round(time.Minute))}
	}
	if err := staleError(l.JSON, what, l.censusCommand()+" --ask '<query>'   (a fresh census)"); err != nil {
		return l, err
	}
	return l, nil
}
