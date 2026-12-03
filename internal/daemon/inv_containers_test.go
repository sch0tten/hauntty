package daemon

import (
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A census area must not report a blind spot over an empty host. Docker with
// its daemon disabled is absent, and that is decided by artifact (the socket,
// the running dockerd), never by asking a CLI.

func TestDockerNoSocketIsAbsentByArtifact(t *testing.T) {
	sys := containerTarget{runtime: "docker", scope: "system", socket: "/var/run/docker.sock", cli: "docker"}

	// The node03 shape: CLI installed, docker.service/docker.socket disabled.
	note, proceed := dockerNoSocket(sys, true, false)
	if proceed || !strings.Contains(note, "docker CLI installed, daemon not running") || !strings.Contains(note, sys.socket) {
		t.Errorf("cli, no daemon: %q proceed=%v", note, proceed)
	}
	if note, proceed := dockerNoSocket(sys, false, false); proceed || note != "docker not installed, no socket" {
		t.Errorf("nothing: %q proceed=%v", note, proceed)
	}
	// A dockerd that runs without the default socket listens elsewhere: the
	// CLI tiers must still ask (and report a blind spot if they cannot).
	if _, proceed := dockerNoSocket(sys, true, true); !proceed {
		t.Error("running dockerd must not be called absent")
	}
	user := containerTarget{runtime: "docker", scope: "user", socket: "/run/user/1000/docker.sock", cli: "docker", hostFlag: true}
	if note, proceed := dockerNoSocket(user, true, false); proceed || !strings.Contains(note, "no rootless dockerd") {
		t.Errorf("rootless: %q proceed=%v", note, proceed)
	}

	// The status that reaches the census is "absent", which is never a blind spot.
	inv := &protocol.InventoryInfo{Sources: []protocol.SourceInfo{{Area: "units", Status: "ok"}}}
	addSource(inv, "containers/docker-system", "", "absent", note)
	protocol.BuildVisibility(inv)
	if !inv.Visibility.Complete {
		t.Errorf("absent docker made the census incomplete: %+v", inv.Visibility)
	}
}

func TestDockerdRunningByOwner(t *testing.T) {
	procs := []procEntry{{pid: 10, uid: 0}, {pid: 11, uid: 1000}}
	if !dockerdRunning(procs, 0) || !dockerdRunning(procs, 1000) || dockerdRunning(procs, 1001) {
		t.Error("dockerdRunning must match the owner uid")
	}
	if dockerdRunning(nil, 0) {
		t.Error("no processes, no dockerd")
	}
}
