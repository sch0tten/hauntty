package cli

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
)

// Notes that teach: where the tool sees one of the brief's rules broken at
// the moment it happens, it says so in one line on stderr, with the remedy,
// and goes on: a note never refuses. Each note is printed at most once per
// call, never in the script profile (exactly the classic behaviour), and
// never on stdout, so a --json document and the lines an answer prints are
// unchanged.
//
// What the tool cannot see is not noted: a pipe after hauntty (`| head`) is
// on the caller's side of stdout, and a report typed by hand is a file the
// tool never reads.

// teachOut is where notes go when set (a test seam); else os.Stderr as it
// is when the note is printed.
var teachOut io.Writer

var (
	teachMu      sync.Mutex
	teachPrinted = map[string]bool{}
)

// teach prints the note of kind once per call.
func teach(kind, format string, a ...any) {
	if currentProfile() == profileScript {
		return
	}
	teachMu.Lock()
	defer teachMu.Unlock()
	if teachPrinted[kind] {
		return
	}
	teachPrinted[kind] = true
	w := teachOut
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "hauntty: note: "+format+"\n", a...)
}

// resetTeach forgets which notes were printed (a new call, in tests).
func resetTeach() {
	teachMu.Lock()
	teachPrinted = map[string]bool{}
	teachMu.Unlock()
}

// askAgainWindow: a second collection of the same targets this soon after
// the first is a question the first call could have carried.
const askAgainWindow = 2 * time.Minute

// noteAskAgain is said when an ask collects targets that this caller's
// previous ask on exactly these targets collected less than askAgainWindow
// ago (rule: every question in one ask): that ask could have carried the
// question. A census another verb took (changed, fill: it takes no
// question, or not this one), one of other targets, and one a change of
// the caller's has made stale since are not: no note.
func noteAskAgain(key string, now time.Time) {
	var newest time.Time
	for _, r := range loadFrontRecords() {
		if r.Key != key || r.Stale || r.Verb != "ask" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, r.Taken); err == nil && t.After(newest) {
			newest = t
		}
	}
	if newest.IsZero() {
		return
	}
	if age := now.Sub(newest); age >= 0 && age < askAgainWindow {
		teach("ask-again", "your ask on these targets collected %s ago and this one collects again: put every question in one hauntty ask (a follow-up from its census needs no sweep)", ageText(age))
	}
}

// noteChange is said when run --change is sent without --verify, or to
// machines the caller typed that one of its answers names (rule: a change
// with a handle and --verify).
func noteChange(verified, typed bool, list []string) {
	if typed {
		if h := answerNaming(list, time.Now()); h != "" {
			teach("change-handle", "these %d machine(s) are your answer [%s]: target '{{%s}}', so the change goes to exactly what the answer named", len(list), h, h)
		}
	}
	if !verified {
		teach("change-verify", "this change has no proof: add --verify (the query of the answer its targets came from) or --verify='<query>'")
	}
}

// answerNaming is the handle of this caller's newest answer (or line of an
// answer), no older than an answer used as a target may be, whose machines
// are exactly list; "" when none.
func answerNaming(list []string, now time.Time) string {
	if len(list) == 0 {
		return ""
	}
	want := sameSet(list)
	hs := loadHandleStore(handleStorePath())
	me := autoPrefix()
	for i := len(hs.Records) - 1; i >= 0; i-- {
		r := hs.Records[i]
		if r.Caller != me || r.Answer == nil || r.Answer.Error != "" {
			continue
		}
		if age, ok := r.age(now); !ok || age > fanMaxAgeDefault {
			continue
		}
		if sameSet(answerMachines(*r.Answer)) == want {
			return r.Handle
		}
		for j, l := range r.Answer.Answers {
			if sameSet(l.Machines) == want {
				return fmt.Sprintf("%s.%d", r.Handle, j+1)
			}
		}
	}
	return ""
}

func sameSet(ms []string) string {
	out := append([]string(nil), ms...)
	census.SortMachines(out)
	return strings.Join(out, " ")
}

// guestLoopRE is a loop over items in a shell command: what starts one
// process per item when its body runs a program.
var guestLoopRE = regexp.MustCompile(`\bfor\s+\w+\s+in\b|\bwhile\s+(?:IFS=\S*\s+)?read\b|\bxargs\b`)

// guestLoopSlow is the time in one guest above which a looping command is
// worth a note: a command that starts one process per kind answers well
// under it.
const guestLoopSlow = time.Second

// noteGuestLoop is said when a command that loops over items ran in guests
// and the slowest guest took guestLoopSlow or more (rule: one call per kind
// inside a guest).
func noteGuestLoop(text string, results []eachResult) {
	if !guestLoopRE.MatchString(text) {
		return
	}
	var slowest int64
	for _, r := range results {
		if r.Via == "guest-agent" && r.DurationMS > slowest {
			slowest = r.DurationMS
		}
	}
	if time.Duration(slowest)*time.Millisecond < guestLoopSlow {
		return
	}
	teach("guest-loop", "the command loops over items inside each guest (slowest guest %.1fs): one call per kind is faster (one podman inspect on all ids, one systemctl show for all units)", float64(slowest)/1000)
}

// commandText is what a run sends: the command, or the script's text
// (bounded: a note reads no more than it needs).
func commandText(command []string, script string) string {
	switch script {
	case "":
		return strings.Join(command, " ")
	case "-":
		return "" // stdin is the command's to read, not the note's
	}
	f, err := os.Open(script)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	n, _ := io.ReadFull(f, buf)
	return string(buf[:n])
}
