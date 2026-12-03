//go:build !darwin

package daemon

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// When full attribution was attempted and a listener still has no process,
// the ports source says how many: "attributed everything" and "attributed
// what could be read" must not look the same.
func TestUnattributedNote(t *testing.T) {
	all := []protocol.PortInfo{{Port: 22, PID: 10}, {Port: 80, PID: 20}}
	if got := unattributedNote(all); got != "" {
		t.Errorf("every listener attributed, note = %q", got)
	}
	if got := unattributedNote(nil); got != "" {
		t.Errorf("no listeners, note = %q", got)
	}
	some := []protocol.PortInfo{{Port: 22, PID: 10}, {Port: 8080}, {Port: 9090}}
	if got := unattributedNote(some); !strings.HasPrefix(got, "2 of 3 listener(s) not attributed") {
		t.Errorf("note = %q", got)
	}
}
