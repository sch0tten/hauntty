package daemon

import (
	"testing"
	"time"
)

// ListSessions must put the primary first even when spawned sessions were
// created earlier and sort before it: an old client forwards the first
// SID-shaped row of `list`, and a spawned SID has no socket.
func TestListSessionsPrimaryFirst(t *testing.T) {
	c := NewController(t.TempDir())
	t0 := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	c.AddSession(&Session{SID: "00000001", Created: t0})                      // spawned, oldest
	c.AddSession(&Session{SID: "00000002", Created: t0.Add(2 * time.Second)}) // spawned
	c.AddSession(&Session{SID: "ffffffff", Created: t0.Add(1 * time.Second)}) // primary
	c.AddSession(&Session{SID: "00000003", Created: t0.Add(3 * time.Second)}) // spawned
	c.PrimarySID = "ffffffff"

	for i := 0; i < 20; i++ { // map iteration order varies run to run
		infos := c.ListSessions()
		got := make([]string, len(infos))
		for j, s := range infos {
			got[j] = s.SID
		}
		want := []string{"ffffffff", "00000001", "00000002", "00000003"}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("ListSessions order = %v, want %v", got, want)
			}
		}
		if !infos[0].Primary {
			t.Fatalf("first row not marked primary: %+v", infos[0])
		}
	}
}
