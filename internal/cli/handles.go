package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
)

// Handles: the names of answers ([a3]) and of proofs ([c1]).
//
// A handle is a record, not a query: it holds the answer as it was printed
// (its lines, its machines, the ones not read and why), the caller that made
// it, and when the census behind it was taken. Nothing is evaluated again
// when it is used, so a handle names exactly what its output printed, also
// when the collection behind it was a narrowed one that is not saved.
//
// One file per user, ~/.hauntty/census/handles.json, written under a lock
// (handles.lock): two calls never print the same handle. Numbers are unique
// per user, and a handle is resolved only for the caller that made it.

// handleRecord is one named answer or proof.
type handleRecord struct {
	Handle string `json:"handle"`
	Caller string `json:"caller"`
	Taken  string `json:"taken"`            // when the census behind it was taken (RFC 3339)
	Census string `json:"census,omitempty"` // the saved census it was answered from ("" = not saved)
	// Hosts maps a host's machine path, as the answer prints it, to the
	// target that reached it (an ssh name, or @session). A handle used as a
	// target reaches its machines through these again; a host that is not
	// here (a census asked offline) cannot be a target.
	Hosts  map[string]string `json:"hosts,omitempty"`
	Answer *census.AskAnswer `json:"answer,omitempty"` // an answer (a…)
	Change *changeRecord     `json:"change,omitempty"` // a proof (c…)
	// Plan is set on the answer of `hauntty ensure`'s plan: the change spec it
	// checked and each machine's verdict, what --rehearse and --yes act on.
	Plan *ensurePlan `json:"plan,omitempty"`
}

// handleStore is the whole file.
type handleStore struct {
	Next    map[string]int `json:"next"` // the last number given, per letter
	Records []handleRecord `json:"records"`
}

// handleKeep is how many records are kept: the oldest go first.
const handleKeep = 300

func handleStorePath() string {
	root, err := censusRoot()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "handles.json")
}

// handlesCorruptError says the handle file exists and cannot be read as a
// store. Failing closed is the only safe answer: numbers taken from an empty
// store would start again at 1 and give an [a1] of an earlier output a new
// meaning, so nothing is allocated, nothing is resolved, and the file is left
// where it is for the person to move away.
type handlesCorruptError struct {
	Path string
	Err  error
}

func (e *handlesCorruptError) Error() string {
	return fmt.Sprintf("%s is not a readable handle file (%v): no handle is given or resolved until it is moved away, because numbering would start again at 1 and an [a1] of an earlier output could then name another answer", e.Path, e.Err)
}

// readHandleStore reads the store at path: a file that is not there, or holds
// nothing, is an empty store; a file that is there and is not a store is the
// error, never an empty store.
func readHandleStore(path string) (handleStore, error) {
	hs := handleStore{Next: map[string]int{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return hs, nil // never written: numbering starts at 1
		}
		return hs, err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return hs, nil
	}
	if err := json.Unmarshal(raw, &hs); err != nil {
		return handleStore{Next: map[string]int{}}, &handlesCorruptError{Path: path, Err: err}
	}
	if hs.Next == nil {
		hs.Next = map[string]int{}
	}
	return hs, nil
}

// loadHandleStore is the store for a read-only caller: no handles at all when
// the file cannot be read as one, so a reference to one fails closed.
func loadHandleStore(path string) handleStore {
	hs, _ := readHandleStore(path)
	return hs
}

// updateHandles runs fn on the store under the lock and writes what it left
// when it returns true. Every allocation of a number goes through here. A
// handle file that is not a store is the error: fn is not called and nothing
// is written.
func updateHandles(fn func(*handleStore) bool) error {
	path := handleStorePath()
	if path == "" {
		return fmt.Errorf("no state directory")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := lockState(filepath.Join(filepath.Dir(path), "handles.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	hs, err := readHandleStore(path)
	if err != nil {
		return err // nothing is written over a file that is not a store
	}
	if !fn(&hs) {
		return nil
	}
	if over := len(hs.Records) - handleKeep; over > 0 {
		hs.Records = hs.Records[over:]
	}
	raw, err := json.Marshal(hs)
	if err != nil {
		return err
	}
	return writePrivate(path, append(raw, '\n'))
}

// allocate gives a record the next number of its letter.
func (hs *handleStore) allocate(letter string, rec handleRecord) string {
	n := hs.Next[letter]
	for _, r := range hs.Records {
		if strings.HasPrefix(r.Handle, letter) {
			if k, err := strconv.Atoi(r.Handle[len(letter):]); err == nil && k > n {
				n = k
			}
		}
	}
	n++
	hs.Next[letter] = n
	rec.Handle = letter + strconv.Itoa(n)
	hs.Records = append(hs.Records, rec)
	return rec.Handle
}

// findHandle is a record by its name, whoever made it.
func findHandle(name string) (handleRecord, bool) {
	hs := loadHandleStore(handleStorePath())
	for i := len(hs.Records) - 1; i >= 0; i-- {
		if hs.Records[i].Handle == name {
			return hs.Records[i], true
		}
	}
	return handleRecord{}, false
}

// myHandle is a record of THIS caller's: a handle made by another caller
// is refused by name, never resolved.
func myHandle(name string) (handleRecord, error) {
	if _, err := readHandleStore(handleStorePath()); errors.As(err, new(*handlesCorruptError)) {
		return handleRecord{}, fmt.Errorf("{{%s}}: %w", name, err)
	}
	rec, ok := findHandle(name)
	switch {
	case !ok:
		return rec, fmt.Errorf("{{%s}}: no such handle (hauntty inventory --handles lists yours)", name)
	case rec.Caller != autoPrefix():
		return rec, fmt.Errorf("{{%s}} was made by another caller, not by you: a handle is resolved only for the caller whose output printed it", name)
	}
	return rec, nil
}

// handleAge is how long ago the census behind a record was taken.
func (r handleRecord) age(now time.Time) (time.Duration, bool) {
	t, err := time.Parse(time.RFC3339, r.Taken)
	if err != nil {
		return 0, false
	}
	return now.Sub(t), true
}

// nameAnswers gives every answer of a call a handle of its own and records
// it. hosts maps the hosts' machine paths to the targets that reached them
// (nil when the census was not taken through targets). Nothing is printed
// with a handle that was not recorded. printed, when set, is how the answers are
// about to be printed in the ask v2 text: a record then holds the lines as that
// text writes them, so that {{a1.2}} is the second line the caller read.
func nameAnswers(r *census.AskResult, file string, hosts map[string]string, printed *census.FactOpts) {
	recs := make([]handleRecord, len(r.Asks))
	for i := range r.Asks {
		a := r.Asks[i]
		if printed != nil {
			a = census.PrintedAnswer(a, *printed)
		}
		a.Handle = ""
		recs[i] = handleRecord{Caller: autoPrefix(), Taken: r.Taken, Census: file, Hosts: hosts, Answer: &a}
	}
	names := make([]string, len(r.Asks))
	err := updateHandles(func(hs *handleStore) bool {
		for i := range recs {
			names[i] = hs.allocate("a", recs[i])
		}
		return len(recs) > 0
	})
	if err != nil {
		if errors.As(err, new(*handlesCorruptError)) {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err) // the answers are printed unnamed
		}
		return
	}
	for i := range r.Asks {
		r.Asks[i].Handle = names[i]
	}
}

// recordProof names a proof [cN]; "" when it cannot be recorded. hosts maps
// the hosts' machine paths to the targets that reached them, so that its
// machine lists can be targets ({{c1}}).
func recordProof(rec changeRecord, taken string, hosts map[string]string) string {
	name := ""
	err := updateHandles(func(hs *handleStore) bool {
		name = hs.allocate("c", handleRecord{Caller: autoPrefix(), Taken: taken, Hosts: hosts, Change: &rec})
		return true
	})
	if err != nil {
		if errors.As(err, new(*handlesCorruptError)) {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err) // the proof is printed unnamed
		}
		return ""
	}
	return name
}

// printHandles lists this caller's handles, newest last.
func printHandles() {
	hs, err := readHandleStore(handleStorePath())
	if errors.As(err, new(*handlesCorruptError)) {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err) // nothing is listed: no handle can be trusted
		return
	}
	me := autoPrefix()
	listed := 0
	now := time.Now()
	for _, r := range hs.Records {
		if r.Caller != me {
			continue
		}
		age := "unknown"
		if d, ok := r.age(now); ok {
			age = ageText(d)
		}
		switch {
		case r.Answer != nil:
			fmt.Printf("%s level=%s %s   age=%s\n", r.Handle, r.Answer.Level, r.Answer.Query, age)
		case r.Change != nil:
			fmt.Printf("%s proof of %s   age=%s\n", r.Handle, census.FlatQuote(r.Change.Command), age)
		default:
			continue
		}
		listed++
	}
	if listed == 0 {
		fmt.Println("# no handles of yours yet: every answer is named ([a1] …), and hauntty fill writes {{a1}} out")
	}
}

// answerMachines is the machines an answer names as a whole: its total
// line, else the union of its lines.
func answerMachines(a census.AskAnswer) []string {
	if a.Total != nil {
		return a.Total.Machines
	}
	set := map[string]bool{}
	for _, l := range a.Answers {
		for _, m := range l.Machines {
			set[m] = true
		}
	}
	out := sortedKeys(set)
	census.SortMachines(out)
	return out
}

// answerUnread is every machine an answer could not say anything about:
// not read at all, not read above, and not read for the part asked.
func answerUnread(a census.AskAnswer) []string {
	set := map[string]bool{}
	for _, m := range append(append([]string{}, a.Unread...), a.UnreadAbove...) {
		set[m] = true
	}
	for _, n := range a.NotRead {
		for _, m := range n.Machines {
			set[m] = true
		}
	}
	out := sortedKeys(set)
	census.SortMachines(out)
	return out
}
