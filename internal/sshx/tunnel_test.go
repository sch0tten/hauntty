package sshx

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// A forwarder is an ssh process with the socket path in its OWN arguments.
// A shell whose command text mentions the path must never match: it would be
// signalled as if it were a forwarder, and it may be the caller's own.
func TestTunnelMatches(t *testing.T) {
	sock := "/tmp/hauntty-22bb33cc.sock"
	cases := []struct {
		name string
		comm string
		args []string
		want bool
	}{
		{"ssh -N forwarder (older client)", "ssh", []string{"ssh", "-N", "-f", "-L", sock + ":" + sock, "ops@node01"}, true},
		{"ssh lease forwarder", "ssh", []string{"ssh", "-f", "-L", sock + ":" + sock, "ops@node01", "/tmp/hauntty lease 22bb33cc"}, true},
		{"bash -c mentioning the path", "bash", []string{"bash", "-c", "pgrep -af " + sock}, false},
		{"pgrep itself", "pgrep", []string{"pgrep", "-f", "ssh.*" + sock}, false},
		{"ssh to another sid", "ssh", []string{"ssh", "-N", "-L", "/tmp/hauntty-deadbeef.sock:/tmp/hauntty-deadbeef.sock", "h"}, false},
	}
	for _, c := range cases {
		if got := tunnelMatches(c.comm, c.args, sock); got != c.want {
			t.Errorf("%s: tunnelMatches = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestHelperFakeSSH is not a test: it is the body of the fake forwarder
// below, run as a copy of this test binary named "ssh".
func TestHelperFakeSSH(t *testing.T) {
	if os.Getenv("HX_FAKE_SSH") != "1" {
		t.Skip("helper process")
	}
	time.Sleep(time.Minute) // ended by the test; the minute only bounds a leak
	os.Exit(0)
}

// tunnelPIDs must find a forwarder-shaped process on this platform: a
// process named "ssh" whose arguments carry the socket path (a copy of this
// test binary; copied system binaries are killed by macOS code signing). A
// platform whose process table is not read would find nothing, and every
// reap would be a no-op.
func TestTunnelPIDsFindsLiveProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	src, err := os.ReadFile(self)
	if err != nil {
		t.Skip(err)
	}
	fake := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(fake, src, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(fake, "-test.run=TestHelperFakeSSH", protocol.SocketPath("feedf00d"))
	cmd.Env = append(os.Environ(), "HX_FAKE_SSH=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		pids := tunnelPIDs("feedf00d")
		if len(pids) == 1 && pids[0] == cmd.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnelPIDs = %v, want [%d]", pids, cmd.Process.Pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if fwd := forwarders("feedf00d"); len(fwd) != 1 || fwd[0].Start == 0 {
		t.Errorf("forwarders = %+v, want the one process with a start time to order it by", fwd)
	}
	if got := tunnelPIDs("00000000"); len(got) != 0 {
		t.Errorf("unrelated SID matched %v", got)
	}
}

// startTestForwarder leaves a stand-in forwarder for sid running, the way
// `ssh -f -L` does, and returns its pid.
func startTestForwarder(t *testing.T, h *stubHost, sid string) int {
	t.Helper()
	sock := protocol.SocketPath(sid)
	out, err := exec.Command("ssh", "-f", "-L", sock+":"+homeSocket(sid), "--", h.name, "hold "+sid).CombinedOutput()
	if err != nil {
		t.Fatalf("stand-in forwarder: %v: %s", err, out)
	}
	pids := h.forwarders()
	return pids[len(pids)-1]
}

// KillTunnel ends the forwarders of one SID and no other process: not the
// forwarder of another SID, and not the process that asked.
func TestKillTunnelEndsOnlyThatSIDsForwarders(t *testing.T) {
	h := newStubHost(t).on("ssh", "hold", stubReply{Forward: fwdHold})
	mine := startTestForwarder(t, h, "71ee0001")
	other := startTestForwarder(t, h, "71ee0002")
	t.Cleanup(func() { KillTunnel("71ee0002") })

	if got := tunnelPIDs("71ee0001"); len(got) != 1 || got[0] != mine {
		t.Fatalf("tunnelPIDs = %v, want [%d]", got, mine)
	}
	KillTunnel("71ee0001")
	waitGone(t, mine, "the forwarder of the killed SID")
	if !processRuns(other) {
		t.Error("the forwarder of another SID was ended too")
	}
	if got := tunnelPIDs("71ee0001"); len(got) != 0 {
		t.Errorf("forwarders left after KillTunnel: %v", got)
	}
}

// Each connect to a host that is already forwarded leaves the previous
// forwarder behind, connected to nothing. Pruning keeps the newest, the one
// that holds the local socket now, and ends the others.
func TestPruneDuplicateTunnelsKeepsTheNewest(t *testing.T) {
	const sid = "71ee0003"
	h := newStubHost(t).on("ssh", "hold", stubReply{Forward: fwdHold})
	t.Cleanup(func() { KillTunnel(sid) })

	first := startTestForwarder(t, h, sid)
	if n := PruneDuplicateTunnels(sid); n != 0 || !processRuns(first) {
		t.Fatalf("one forwarder: pruned %d, running=%v; want it left alone", n, processRuns(first))
	}
	// Start times are compared; on Linux they tick every 10 ms.
	time.Sleep(150 * time.Millisecond)
	second := startTestForwarder(t, h, sid)
	time.Sleep(150 * time.Millisecond)
	third := startTestForwarder(t, h, sid)

	if n := PruneDuplicateTunnels(sid); n != 2 {
		t.Errorf("pruned %d forwarders, want 2", n)
	}
	waitGone(t, first, "the oldest forwarder")
	waitGone(t, second, "the second forwarder")
	if !processRuns(third) {
		t.Error("the newest forwarder was ended: the socket it holds is the live one")
	}
}
