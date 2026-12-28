package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A restart starts the next daemon with what this one was started with, and
// the client learns that from list: resident_inventory says the flag was
// given, whether or not a poller could start (here it cannot reach libvirt).
func TestListReportsTheResidentInventoryFlag(t *testing.T) {
	for _, asked := range []bool{true, false} {
		h := routeStartWith(t, time.Minute, func(d *Daemon) {
			d.ResidentInventory = asked
			d.ResidentInterval = time.Hour
			d.residentDial = func(bool) (residentLibvirt, bool, error) {
				return nil, false, errors.New("no libvirt in this test")
			}
		})
		r := h.dial(t).do(&protocol.Request{Op: protocol.OpList})
		routeMustOp(t, r, protocol.OpSessions, "list")
		if r.ResidentInventory != asked {
			t.Errorf("started with --resident-inventory=%v, list reports %v", asked, r.ResidentInventory)
		}
	}
}
