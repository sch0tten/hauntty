package cli

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A completion candidate lands on the operator's command line, and every
// part of it was reported by a daemon. Only a well-formed session ID or name
// is offered, and the description beside it is printable ASCII.
func TestCompletionOffersOnlyWellFormedRefs(t *testing.T) {
	d := startScriptedDaemon(t, nil)
	d.Sessions = []protocol.SessionInfo{
		{SID: d.SID, Name: "main", Host: "node01", User: "ops", CWD: "/home/ops", Primary: true, Alive: true},
		{SID: "0badc0de", Name: "x;reboot", Host: "node01", User: "ops", CWD: "/srv"},
		{SID: "$(reboot)", Name: "build", Host: "node01", User: "ops"},
		{SID: "0000aaaa", Name: "tabs", Host: "node\t01\x1b[2J", User: "o\nps", CWD: "/srv/\x07é"},
	}
	useStateDir(t)
	bindScriptedDaemons(t) // the operator created these sessions: their IDs and names are refs

	// A daemon the operator created nothing through: its socket's ID is a
	// ref, the name and the spawned session it reports are not offered.
	other := startScriptedDaemon(t, nil)
	other.Unbound = true
	other.Sessions = []protocol.SessionInfo{
		{SID: other.SID, Name: "claimed", Host: "node02", User: "ops", CWD: "/", Primary: true, Alive: true},
		{SID: "0000bbbb", Name: "also-claimed", Host: "node02", User: "ops", CWD: "/"},
	}
	all, _ := completeSessionIDs(nil, nil, "")
	var theirs []string
	for _, c := range all {
		if strings.Contains(c, "claimed") || strings.Contains(c, "0000bbbb") {
			theirs = append(theirs, c)
		}
	}
	if len(theirs) != 1 || theirs[0] != other.SID+"\tclaimed ops@node02:/" {
		t.Errorf("of a daemon nothing was bound through, completion offers %q, want only its socket's ID", theirs)
	}
	var mine []string
	for _, c := range all { // other tests' daemons may be listed too
		if strings.Contains(c, d.SID) || strings.Contains(c, "0badc0de") || strings.Contains(c, "reboot") || strings.Contains(c, "0000aaaa") || strings.Contains(c, "build") {
			mine = append(mine, c)
		}
	}
	want := map[string]bool{
		d.SID + "\tmain ops@node01:/home/ops":      true,
		"main\t" + d.SID + " ops@node01:/home/ops": true,
		"0badc0de\t ops@node01:/srv":               true, // the ID is fine; the name is not offered, nor shown
		"0000aaaa\ttabs o?ps@node?01?[2J:/srv/???": true,
		"tabs\t0000aaaa o?ps@node?01?[2J:/srv/???": true,
	}
	if len(mine) != len(want) {
		t.Errorf("candidates = %q, want %d of them", mine, len(want))
	}
	for _, c := range mine {
		if !want[c] {
			t.Errorf("unexpected candidate %q", c)
		}
		word, desc, _ := strings.Cut(c, "\t")
		if !looksLikeSIDRef(word) && word != "main" && word != "tabs" {
			t.Errorf("candidate word %q is neither a session ID nor a valid name", word)
		}
		for _, r := range desc {
			if r < 0x20 || r > 0x7e {
				t.Errorf("description of %q carries a non-printable byte: %q", word, desc)
			}
		}
	}

	// Completion filters by prefix, on IDs and on names.
	got, _ := completeSessionIDs(nil, nil, "ta")
	if len(got) != 1 || !strings.HasPrefix(got[0], "tabs\t") {
		t.Errorf("prefix %q completed to %q", "ta", got)
	}
}
