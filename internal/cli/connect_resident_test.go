package cli

import (
	"strings"
	"testing"
)

// --resident-inventory is a flag of a daemon that connect starts. With
// --sid nothing is started, so the two are refused together before any
// host is reached; and a host whose daemon already runs gets a note, not a
// restart.
func TestConnectResidentInventoryIsForADaemonItStarts(t *testing.T) {
	o := &connectOptions{}
	cmd := newConnectCmd(o)
	if f := cmd.Flags().Lookup("resident-inventory"); f == nil || f.DefValue != "false" {
		t.Fatalf("connect --resident-inventory: %+v, want a flag that is off unless asked", f)
	}
	err := (&connectOptions{residentInventory: true, sid: "0badc0de"}).run([]string{"ops@node01.invalid"})
	if err == nil || !strings.Contains(err.Error(), "--resident-inventory") || !strings.Contains(err.Error(), "--sid") {
		t.Errorf("--resident-inventory with --sid: %v, want a refusal that names both", err)
	}
	note := residentNotStartedNote("ops@node01.invalid")
	for _, want := range []string{"ops@node01.invalid", "already running", "never implicit"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note for a reused daemon lacks %q: %s", want, note)
		}
	}
}
