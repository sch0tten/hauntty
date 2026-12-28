package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// ------------------------------------------------------------------ plan

func TestPlanHostListsEverySessionAndRunningCommands(t *testing.T) {
	snap := snapshotFromInfos([]protocol.SessionInfo{
		{SID: "s2", Name: "deploy", CWD: "/srv", RunningSeq: 7, RunningFor: 180},
		{SID: "s1", Name: "infra", CWD: "/home/u", Primary: true},
		{SID: "s3", Name: "build", CWD: "/tmp"},
	})
	if snap[0].Name != "infra" || !snap[0].Primary || snap[1].Name != "deploy" || snap[2].Name != "build" {
		t.Fatalf("snapshot must list the primary first, then in order: %+v", snap)
	}
	h := fleetHost{Target: "node03", Sock: "/tmp/x.sock", Version: "hauntty v0.11.4 (aaaaaaa, 2026-11-30T00:00:00Z)", Snapshot: snap, Sessions: 3}
	r := planHost(h, false)
	if r.Status != "stale" || len(r.Sessions) != 3 || r.RunningCommands != 1 || !r.WouldRefuse || r.ReachedVia != "forward" {
		t.Fatalf("plan = %+v", r)
	}
	if r = planHost(h, true); r.WouldRefuse {
		t.Errorf("--force must not refuse: %+v", r)
	}
	h.Version = VersionString()
	if r = planHost(h, false); r.Status != "up_to_date" || len(r.Sessions) != 0 {
		t.Errorf("up to date host: %+v", r)
	}
	if r = planHost(fleetHost{Target: "x", Note: "unreachable: boom"}, false); r.Status != "unreachable" {
		t.Errorf("unreachable: %+v", r)
	}

	// A daemon with no target recorded on this client reports a host name.
	// That name is not an ssh target of the operator's: it is shown, and the
	// host is not upgraded through it.
	guessed := planHost(fleetHost{Target: "ops@db01", Guessed: true, Sock: "/tmp/x.sock", Version: "hauntty v0.1.0", Snapshot: snap}, false)
	if guessed.Status != "unreachable" || guessed.ErrorCode != "target_not_recorded" || !guessed.TargetGuessed ||
		!strings.Contains(guessed.Error, "ops@db01") || !strings.Contains(guessed.Hint, "hauntty upgrade <user@host>") {
		t.Errorf("a target guessed from a reported host name: %+v", guessed)
	}

	// The JSON carries every session and the not-preserved statement.
	rep := upgradeReport{ClientVersion: VersionString(), NotPreserved: notPreservedNote,
		Hosts: []upgradeHostReport{planHost(fleetHost{Target: "node03", Sock: "s", Version: "hauntty v0.1.0", Snapshot: snap}, false)}}
	rep.Summary = summarizeUpgrade(rep.Hosts)
	b, _ := json.Marshal(rep)
	for _, want := range []string{`"name":"deploy"`, `"running_seq":7`, `"would_refuse":true`, `"not_preserved":"`, `environment variables`, `"stale":1`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("plan JSON lacks %s: %s", want, b)
		}
	}
}

func TestSnapshotFromRemoteList(t *testing.T) {
	snap := snapshotFromRemote([]sshx.RemoteSession{
		{SID: "b", Name: "deploy", RunningSeq: 3}, {SID: "a", Name: "infra", Primary: true, CWD: "/x"},
	})
	if len(snap) != 2 || snap[0].SID != "a" || snap[1].RunningSeq != 3 || primaryName(snap, "fb") != "infra" {
		t.Fatalf("remote snapshot = %+v", snap)
	}
	if primaryName([]upgradeSession{{SID: "a", Primary: true}}, "fb") != "fb" {
		t.Error("an unnamed primary takes the fallback name")
	}
}

// ------------------------------------------------- real daemons (subprocess)

// TestHelperDaemonProcess is not a test: re-executed by startTestDaemon, it
// runs a real daemon in its own process (killing a primary ends the process).
func TestHelperDaemonProcess(t *testing.T) {
	base := os.Getenv("HAUNTTY_TEST_DAEMON_BASE")
	if base == "" {
		t.Skip("helper process for the upgrade tests")
	}
	daemon.SetVersion("hauntty v0.0.1 (test, 2026-12-01T00:00:00Z)")
	d := daemon.New(base)
	d.PrimaryName = os.Getenv("HAUNTTY_TEST_DAEMON_NAME")
	d.OrphanGrace = 0
	// Started as `daemon --resident-inventory` is. The test host has no
	// libvirt socket, so no poller starts; list still reports the flag.
	d.ResidentInventory = os.Getenv("HAUNTTY_TEST_DAEMON_RESIDENT") == "1"
	if err := d.Start(); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// testDaemonStartTimeout bounds the wait for a test daemon's three start
// lines.
const testDaemonStartTimeout = 20 * time.Second

// startTestDaemon starts a real daemon in a subprocess and returns its
// primary SID and socket.
func startTestDaemon(t *testing.T, name string) (string, string) {
	t.Helper()
	return startTestDaemonEnv(t, name)
}

// startTestDaemonResident is startTestDaemon for a daemon started with
// --resident-inventory.
func startTestDaemonResident(t *testing.T, name string) (string, string) {
	t.Helper()
	return startTestDaemonEnv(t, name, "HAUNTTY_TEST_DAEMON_RESIDENT=1")
}

func startTestDaemonEnv(t *testing.T, name string, env ...string) (string, string) {
	t.Helper()
	base := testenv.ShortDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDaemonProcess$")
	cmd.Env = append(append(os.Environ(), "HAUNTTY_TEST_DAEMON_BASE="+base, "HAUNTTY_TEST_DAEMON_NAME="+name), env...)
	stdout, _ := cmd.StdoutPipe()
	// The daemon's log and, if it does not start, its goroutines: a start
	// that hangs is asked for a stack dump before it is killed, so the
	// failure says where it was.
	errPath := filepath.Join(t.TempDir(), "daemon.stderr")
	errFile, err := os.Create(errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()
	cmd.Stderr = errFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var sid, sock string
	sc := bufio.NewScanner(stdout)
	deadline := time.AfterFunc(testDaemonStartTimeout, func() {
		cmd.Process.Signal(syscall.SIGQUIT)
		time.Sleep(2 * time.Second)
		cmd.Process.Kill()
	})
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "HAUNTTY_SID="); ok {
			sid = v
		}
		if v, ok := strings.CutPrefix(line, "HAUNTTY_SOCK="); ok {
			sock = v
			break
		}
	}
	deadline.Stop()
	go func() {
		for sc.Scan() {
		}
	}()
	if sock == "" {
		cmd.Wait()
		log, _ := os.ReadFile(errPath)
		if len(log) > 16<<10 {
			log = log[len(log)-16<<10:]
		}
		t.Fatalf("test daemon did not start within %v; its stderr:\n%s", testDaemonStartTimeout, log)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
		}
		os.Remove(sock) // the daemon's well-known link, if it left it
	})
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return sid, sock
}

// testExec runs cmd in a session and waits for its rc.
func testExec(t *testing.T, sock, sid, cmd string) int {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	enc, dec := protocol.NewEncoder(conn), protocol.NewDecoder(conn)
	enc.Encode(&protocol.Request{Op: protocol.OpExec, SID: sid, Cmd: cmd})
	for {
		var r protocol.Response
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("exec %q: %v", cmd, err)
		}
		if r.Op == protocol.OpError {
			t.Fatalf("exec %q: %s", cmd, r.Error)
		}
		if r.Op == protocol.OpDone {
			return *r.RC
		}
	}
}

// testStart starts cmd in a session without waiting for it; returns its seq.
func testStart(t *testing.T, sock, sid, cmd string) int {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpExec, SID: sid, Cmd: cmd})
	if err != nil || resp.Op != protocol.OpAck {
		t.Fatalf("start %q: %+v %v", cmd, resp, err)
	}
	return resp.Seq
}

// testStartHeld starts a command that runs until release is called, and
// returns once the daemon lists the session as running it. A command that
// runs "long enough" (sleep 2) is a guess: on a loaded machine it can end
// before the refusal it stands for is checked.
func testStartHeld(t *testing.T, sock, sid string) (seq int, release func()) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "release")
	seq = testStart(t, sock, sid, "until [ -e "+shellQuote(gate)+" ]; do sleep 0.05; done")
	release = func() { os.WriteFile(gate, nil, 0o600) }
	t.Cleanup(release)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, snap, err := snapshotDaemon(sock); err == nil {
			for _, s := range runningIn(snap) {
				if s.SID == sid && s.RunningSeq == seq {
					return seq, release
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("seq %d is not listed as running on %s", seq, sid)
		}
	}
}

// An upgrade re-creates EVERY session by name, in its cwd — not just
// the primary — and refuses while a command runs.
func TestUpgradeDaemonRecreatesEverySession(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	home := t.TempDir()
	t.Setenv("HOME", home) // the sessions' home, and where a lost cwd lands
	saved, savedReap := bootstrapHost, reapAfterKill
	t.Cleanup(func() { bootstrapHost, reapAfterKill = saved, savedReap })
	reapAfterKill = func() {}
	var newName string
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		newName = name
		sid, sock := startTestDaemon(t, name)
		return &sshx.BootstrapResult{SID: sid, SockPath: sock, Host: host, Started: true}, nil
	}

	psid, sock := startTestDaemon(t, "infra")
	dirA := filepath.Join(home, "work a") // a space: the cd must be quoted
	dirB := filepath.Join(home, "gone")
	os.MkdirAll(dirA, 0o755)
	os.MkdirAll(dirB, 0o755)
	exSID, _, err := ensureNamedSession(sock, "deploy", nil)
	if err != nil {
		t.Fatal(err)
	}
	mbSID, _, err := ensureNamedSession(sock, "build", nil)
	if err != nil {
		t.Fatal(err)
	}
	for sid, dir := range map[string]string{psid: dirA, exSID: dirA, mbSID: dirB} {
		if rc := testExec(t, sock, sid, "cd "+shellQuote(dir)); rc != 0 {
			t.Fatalf("cd %s: rc %d", dir, rc)
		}
	}
	_, before, err := snapshotDaemon(sock)
	if err != nil || len(before) != 3 {
		t.Fatalf("before: %+v %v", before, err)
	}
	os.RemoveAll(dirB)
	// What this client had bound through the daemon's socket: the primary
	// under the name the daemon gave it, and "deploy", which the operator
	// named. "build" was created from elsewhere and is not bound here.
	bindSession(t, sessionBinding{PSID: psid, Target: "testhost", SID: psid, Name: "infra", NamedBy: namedByDaemon})
	bindSession(t, sessionBinding{PSID: psid, SID: exSID, Name: "deploy"})

	// A running command: refused, nothing restarted.
	seq, release := testStartHeld(t, sock, exSID)
	_, err = upgradeDaemon("testhost", sock, "", "", false, restartFlags{})
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "session_running" || !strings.Contains(ce.Msg, "deploy (seq") {
		t.Fatalf("want session_running naming deploy, got %v", err)
	}
	if _, still, err := snapshotDaemon(sock); err != nil || len(still) != 3 {
		t.Fatalf("a refused upgrade must not touch the daemon: %v %v", still, err)
	}
	release()
	conn, _ := net.Dial("unix", sock)
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpWait, SID: exSID, Seq: seq, TimeoutS: 10})
	conn.Close()

	out, err := upgradeDaemon("testhost", sock, "", "", false, restartFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if newName != "infra" {
		t.Errorf("the primary must keep its name, bootstrapped as %q", newName)
	}
	if len(out.Restored) != 3 || len(out.Lost) != 0 {
		t.Fatalf("restored=%+v lost=%+v", out.Restored, out.Lost)
	}
	byName := map[string]restoredSession{}
	for _, r := range out.Restored {
		byName[r.Name] = r
	}
	cwdOf := map[string]string{}
	for _, s := range before {
		cwdOf[s.Name] = s.CWD
	}
	if r := byName["infra"]; !r.Primary || !r.CWDRestored || r.CWD != cwdOf["infra"] || r.OldSID != psid {
		t.Errorf("primary: %+v", r)
	}
	if r := byName["deploy"]; r.Primary || !r.CWDRestored || r.SID == exSID {
		t.Errorf("deploy: %+v", r)
	}
	if r := byName["build"]; r.CWDRestored || !strings.Contains(r.Note, "home directory") {
		t.Errorf("build's cwd no longer exists, must be reported: %+v", r)
	}

	// The names that were refs before the restart are refs after it, bound
	// through the new socket to the sessions' new IDs, each still marked
	// with who chose it. A name that was not bound is not bound by having
	// been re-created.
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	moved := st.Daemons[out.Result.SID]
	if moved == nil || moved.Target != "testhost" ||
		moved.Names["infra"] != namedByDaemon || moved.Names["deploy"] != namedByOperator || !containsString(moved.SIDs, byName["deploy"].SID) {
		t.Errorf("record of the new socket: %+v", moved)
	}
	if moved != nil && (moved.Names["build"] != "" || containsString(moved.SIDs, byName["build"].SID)) {
		t.Errorf("a name nobody had bound was bound by the restart: %+v", moved)
	}
	if conn, sid, err := resolveSession("deploy"); err != nil || sid != byName["deploy"].SID {
		t.Errorf("-s deploy after the restart: sid %q, %v", sid, err)
	} else {
		conn.Close()
	}
	if _, _, err := resolveSession("build"); err == nil {
		t.Error("-s build resolved although the name was never bound on this client")
	}

	// The new daemon, as an agent will see it.
	_, now, err := snapshotDaemon(out.Result.SockPath)
	if err != nil || len(now) != 3 {
		t.Fatalf("after: %+v %v", now, err)
	}
	got := map[string]upgradeSession{}
	for _, s := range now {
		got[s.Name] = s
	}
	if !got["infra"].Primary || got["infra"].CWD != cwdOf["infra"] || got["deploy"].CWD != cwdOf["deploy"] {
		t.Errorf("names/cwds not re-created: %+v", now)
	}
	if got["build"].CWD == "" || got["build"].CWD == cwdOf["build"] {
		t.Errorf("build must be back in its home dir, not the deleted cwd: %+v", got["build"])
	}
	// The old daemon is gone.
	if _, _, err := snapshotDaemon(sock); err == nil {
		t.Error("the old daemon still answers")
	}
}

// The --yes result: refused while a command runs (unless --force), then
// upgraded with sessions_restored[] in the JSON.
func TestExecuteUpgradeReport(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real daemons")
	}
	useStateDir(t) // rememberTarget writes targets.json
	saved, savedReap := bootstrapHost, reapAfterKill
	t.Cleanup(func() { bootstrapHost, reapAfterKill = saved, savedReap })
	reapAfterKill = func() {}
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		sid, sock := startTestDaemon(t, name)
		return &sshx.BootstrapResult{SID: sid, SockPath: sock, Host: host, Started: true}, nil
	}
	psid, sock := startTestDaemon(t, "p1")
	xsid, _, err := ensureNamedSession(sock, "x1", nil)
	if err != nil {
		t.Fatal(err)
	}
	seq, release := testStartHeld(t, sock, xsid)

	plan := func() upgradeHostReport {
		ver, snap, err := snapshotDaemon(sock)
		if err != nil {
			t.Fatal(err)
		}
		return planHost(fleetHost{Target: "testhost", Sock: sock, PrimarySID: psid, Version: ver, Snapshot: snap}, false)
	}
	r := plan()
	if r.Status != "stale" || !r.WouldRefuse || r.RunningCommands != 1 {
		t.Fatalf("plan: %+v", r)
	}
	executeUpgrade(&r, false, restartFlags{})
	if r.Status != "refused" || r.ErrorCode != "session_running" || r.Hint == "" {
		t.Fatalf("a running command must refuse the host: %+v", r)
	}
	release()
	conn, _ := net.Dial("unix", sock)
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpWait, SID: xsid, Seq: seq, TimeoutS: 10})
	conn.Close()

	r = plan()
	executeUpgrade(&r, false, restartFlags{})
	if r.Status != "upgraded" || len(r.SessionsRestored) != 2 || r.NowRunning == "" {
		t.Fatalf("upgrade: %+v", r)
	}
	b, _ := json.Marshal(upgradeReport{Executed: true, Hosts: []upgradeHostReport{r}, NotPreserved: notPreservedNote, Summary: summarizeUpgrade([]upgradeHostReport{r})})
	for _, want := range []string{`"status":"upgraded"`, `"sessions_restored":[{"name":"p1"`, `"name":"x1"`, `"cwd_restored":true`, `"upgraded":1`, `"sessions_restored":2`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("result JSON lacks %s: %s", want, b)
		}
	}
}

// The no-forward path used the PLAN's snapshot (taken over
// ssh minutes earlier); a command started since then was killed unrefused,
// and a session spawned since then was not re-created. It lists again right
// before the stop, like upgradeDaemon.
func TestUpgradeViaRemoteCLIReprobes(t *testing.T) {
	savedProbe, savedStop, savedBoot := probeRemote, stopRemoteDaemon, bootstrapHost
	t.Cleanup(func() { probeRemote, stopRemoteDaemon, bootstrapHost = savedProbe, savedStop, savedBoot })
	var stopped []string
	stopRemoteDaemon = func(host, sid string) error { stopped = append(stopped, sid); return nil }
	var probe sshx.RemoteState
	var probeErr error
	probeRemote = func(string) (sshx.RemoteState, error) { return probe, probeErr }
	booted := 0
	bootstrapHost = func(host, bin, name string, flags sshx.DaemonFlags) (*sshx.BootstrapResult, error) {
		booted++
		return nil, errors.New("test: bootstrap reached")
	}

	// The plan saw an idle host; now a command runs → refused, never stopped.
	probe = sshx.RemoteState{PrimarySID: "p", List: []sshx.RemoteSession{
		{SID: "p", Name: "infra", Primary: true}, {SID: "q", Name: "deploy", RunningSeq: 9}}}
	out, err := upgradeViaRemoteCLI("h", false, restartFlags{})
	if ce := (*codedError)(nil); !errors.As(err, &ce) || ce.Code != "session_running" || len(stopped) != 0 || booted != 0 {
		t.Fatalf("a command started since the plan must refuse: %v stopped=%v", err, stopped)
	}
	if out == nil || len(out.Before) != 2 || out.Before[1].Name != "deploy" {
		t.Errorf("the refusal reports the fresh snapshot: %+v", out)
	}
	// --force kills it; the stop uses the fresh primary SID.
	if _, err := upgradeViaRemoteCLI("h", true, restartFlags{}); err == nil || len(stopped) != 1 || stopped[0] != "p" || booted != 1 {
		t.Errorf("--force: err=%v stopped=%v booted=%d", err, stopped, booted)
	}
	// The re-probe failing is not a licence to stop blind.
	probeErr = errors.New("ssh: boom")
	if _, err := upgradeViaRemoteCLI("h", true, restartFlags{}); err == nil || !strings.Contains(err.Error(), "list sessions before the restart") || len(stopped) != 1 {
		t.Errorf("probe failure: err=%v stopped=%v", err, stopped)
	}
	// The daemon ended since the plan: nothing to stop, a plain bootstrap.
	probeErr, probe = nil, sshx.RemoteState{}
	if _, err := upgradeViaRemoteCLI("h", false, restartFlags{}); err == nil || len(stopped) != 1 || booted != 2 {
		t.Errorf("no daemon now: err=%v stopped=%v booted=%d", err, stopped, booted)
	}
}
