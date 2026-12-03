package daemon

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A guest census from an older hauntty (no units / k8s areas) is filled in
// over the agent with the same collectors, and its legacy blind spot goes.
func TestSupplementGuestCensus(t *testing.T) {
	nested := &protocol.InventoryInfo{Hostname: "db01", Sources: []protocol.SourceInfo{{Area: "ports", Status: "ok"}}}
	protocol.BuildVisibility(nested)
	if nested.Visibility.Complete {
		t.Fatal("a legacy census must start incomplete")
	}
	var calls []string
	run := func(name string, args ...string) (string, string, error) {
		cmd := name + " " + strings.Join(args, " ")
		calls = append(calls, cmd)
		switch {
		case strings.Contains(cmd, "command -v systemctl"):
			return "/usr/bin/systemctl\n", "", nil
		case strings.Contains(cmd, "getent passwd '1001'"):
			return "mlsvc\n", "", nil
		case strings.HasPrefix(cmd, "systemctl list-units --type=service"):
			return "qdrant-exporter.service loaded active running X\nuser@1001.service loaded active running UM\n", "", nil
		case strings.HasPrefix(cmd, "systemctl --user --machine=mlsvc@ list-units --type=service"):
			return "jupyter.service loaded active running J\n", "", nil
		case strings.HasPrefix(cmd, "sh -c for p in"):
			return "crictl=\nkubectl=\n", "", nil
		}
		return "", "", nil
	}
	supplementGuestCensus(nested, run)
	if !nested.Visibility.Complete {
		t.Errorf("supplemented census still incomplete: %v", nested.Visibility.BlindSpots)
	}
	running, _ := protocol.UnitCounts(nested)
	if running != 2 {
		t.Errorf("units = %+v", nested.Units)
	}
	for _, s := range nested.Sources[1:] {
		if !strings.Contains(s.Note, "guest agent") {
			t.Errorf("supplemented source not marked: %+v", s)
		}
	}
	// A current guest census is left alone: no agent round trips.
	calls = nil
	current := &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}, {Area: "containers/k8s", Status: "absent"}}}
	supplementGuestCensus(current, run)
	if len(calls) != 0 {
		t.Errorf("current census re-probed: %v", calls)
	}
}
