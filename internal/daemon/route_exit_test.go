package daemon

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// TestHelperRouteDaemon is not a test: re-executed by routeExitDaemon, it is
// a daemon in a process of its own, built the way the `daemon` verb builds
// one. A daemon ends by returning from Start; what the tests here hold is
// that the process then exits 0 and leaves nothing behind, which only a
// process of its own can show.
func TestHelperRouteDaemon(t *testing.T) {
	base := os.Getenv("HAUNTTY_TEST_ROUTE_BASE")
	if base == "" {
		t.Skip("helper process for the daemon-exit tests")
	}
	d := New(base)
	d.PrimaryName = "prime"
	d.OrphanGrace = 0
	if err := d.Start(); err != nil {
		fmt.Println("ERR", err)
		os.Exit(3)
	}
	os.Exit(0)
}

// routeExitDaemon is a helper daemon process and what it printed when it
// started: the HAUNTTY_* lines the bootstrap reads, by name and in order.
type routeExitDaemon struct {
	cmd   *exec.Cmd
	boot  map[string]string
	order []string
	done  chan error
}

// routeStartExitDaemon starts the helper and reads its start lines.
func routeStartExitDaemon(t *testing.T) *routeExitDaemon {
	t.Helper()
	base := testenv.ShortDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRouteDaemon$")
	cmd.Env = append(os.Environ(), "HAUNTTY_TEST_ROUTE_BASE="+base)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &routeExitDaemon{cmd: cmd, boot: map[string]string{}, done: make(chan error, 1)}
	sc := bufio.NewScanner(stdout)
	guard := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok || !strings.HasPrefix(k, "HAUNTTY_") {
			continue
		}
		p.boot[k] = v
		p.order = append(p.order, k)
		if k == "HAUNTTY_SOCK" {
			break
		}
	}
	guard.Stop()
	go func() {
		for sc.Scan() {
		}
		p.done <- cmd.Wait()
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		if link := p.boot["HAUNTTY_SOCK"]; link != "" {
			os.Remove(link)
		}
	})
	if p.boot["HAUNTTY_SOCK"] == "" {
		t.Fatalf("the helper daemon did not start; it printed %v", p.boot)
	}
	return p
}

// exited waits for the helper to end and returns its exit status.
func (p *routeExitDaemon) exited(t *testing.T) int {
	t.Helper()
	select {
	case err := <-p.done:
		if err == nil {
			return 0
		}
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			return ee.ExitCode()
		}
		t.Fatalf("wait: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon process was still running 15 s later")
	}
	return -1
}

// dial connects to the helper once it accepts connections.
func (p *routeExitDaemon) dial(t *testing.T) *routeClient {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := protocol.DialDaemonTimeout(p.boot["HAUNTTY_SOCK"], time.Second)
		if err == nil {
			t.Cleanup(func() { conn.Close() })
			return &routeClient{t: t, conn: conn, enc: protocol.NewEncoder(conn), dec: protocol.NewDecoder(conn)}
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial the helper daemon: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// What a daemon prints when it starts is read by the client that started it
// over ssh: the SID, the primary's name, and the published socket name, in
// that order, each on its own line.
func TestDaemonAnnouncesItselfForTheBootstrap(t *testing.T) {
	p := routeStartExitDaemon(t)
	if got := strings.Join(p.order, " "); got != "HAUNTTY_SID HAUNTTY_NAME HAUNTTY_SOCK" {
		t.Errorf("start lines = %q", got)
	}
	sid := p.boot["HAUNTTY_SID"]
	if !isHexSID(sid) || p.boot["HAUNTTY_NAME"] != "prime" || p.boot["HAUNTTY_SOCK"] != protocol.SocketPath(sid) {
		t.Errorf("announced %v", p.boot)
	}
	list := p.dial(t).do(&protocol.Request{Op: protocol.OpList})
	if len(list.Sessions) != 1 || list.Sessions[0].SID != sid || list.Sessions[0].Name != "prime" || !list.Sessions[0].Primary {
		t.Errorf("list = %+v, want the announced primary", list.Sessions)
	}
}

// Killing the primary session is stopping the daemon: the request is
// acknowledged, every session's shell ends, the process exits 0, and neither
// the socket nor its published name is left behind for a client to find.
// While another session is alive it takes stop_daemon to do that.
func TestKillingThePrimaryStopsTheDaemonCleanly(t *testing.T) {
	t.Parallel()
	p := routeStartExitDaemon(t)
	c := p.dial(t)
	sp := c.do(&protocol.Request{Op: protocol.OpSpawn, Name: "side"})
	routeMustOp(t, sp, protocol.OpOK, "spawn")
	list := c.do(&protocol.Request{Op: protocol.OpList})
	var pids []int
	for _, s := range list.Sessions {
		pids = append(pids, s.PID)
	}
	if len(pids) != 2 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}

	// By name: the daemon resolves it to the primary's SID. With another
	// session alive the kill has to say that it means to stop the daemon.
	if r := c.do(&protocol.Request{Op: protocol.OpKill, SID: "prime"}); r.Op != protocol.OpError || r.ErrorCode != "primary_has_sessions" {
		t.Fatalf("kill of the primary beside a spawned session = %+v, want error primary_has_sessions", r)
	}
	if list := c.do(&protocol.Request{Op: protocol.OpList}); len(list.Sessions) != 2 {
		t.Fatalf("after the refused kill the daemon has %+v, want both sessions", list.Sessions)
	}
	routeMustOp(t, c.do(&protocol.Request{Op: protocol.OpKill, SID: "prime", StopDaemon: true}), protocol.OpOK, "kill prime with stop_daemon")
	// The daemon ends the connection it answered on; the answer came first.
	if frames := c.closed(10 * time.Second); len(frames) != 0 {
		t.Errorf("frames after the kill was acknowledged: %+v", frames)
	}
	if rc := p.exited(t); rc != 0 {
		t.Errorf("the daemon exited %d after its primary was killed, want 0", rc)
	}
	routeAssertGone(t, p, pids)
}

// SIGTERM is the same clean stop.
func TestSIGTERMStopsTheDaemonCleanly(t *testing.T) {
	t.Parallel()
	p := routeStartExitDaemon(t)
	list := p.dial(t).do(&protocol.Request{Op: protocol.OpList})
	if len(list.Sessions) != 1 {
		t.Fatalf("sessions = %+v", list.Sessions)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if rc := p.exited(t); rc != 0 {
		t.Errorf("the daemon exited %d on SIGTERM, want 0", rc)
	}
	routeAssertGone(t, p, []int{list.Sessions[0].PID})
}

// routeAssertGone checks what a stopped daemon must not leave: its published
// name, anything answering there, and the shells of its sessions.
func routeAssertGone(t *testing.T, p *routeExitDaemon, shells []int) {
	t.Helper()
	link := p.boot["HAUNTTY_SOCK"]
	if routeExists(link) {
		t.Errorf("the published name %s outlived the daemon", link)
	}
	if _, err := protocol.DialDaemonTimeout(link, time.Second); err == nil {
		t.Errorf("something still answers at %s", link)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range shells {
		for pidAlive(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("a session shell (pid %d) outlived the daemon", pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
