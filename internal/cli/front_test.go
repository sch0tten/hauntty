package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census"
	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// One front door: targets, the caller's own sessions, ask, run.

func TestCallerIdentityNamesTheSessions(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "harness-7")
	one := autoPrefix()
	if callerID() != "agent-one" || !strings.HasPrefix(one, "auto-") || len(one) != len("auto-")+8 {
		t.Fatalf("caller %q, prefix %q", callerID(), one)
	}
	// The same caller, the same sessions; another caller, never the same.
	if autoPrefix() != one {
		t.Error("one caller got two prefixes")
	}
	t.Setenv("HAUNTTY_CALLER", "agent-two")
	two := autoPrefix()
	if two == one {
		t.Error("two callers share a session prefix")
	}
	a, _ := perHostName(one, "ops@hv1.lab.test")
	b, _ := perHostName(two, "ops@hv1.lab.test")
	if a == b || a != one+"-hv1" {
		t.Errorf("two callers on one host: %q and %q", a, b)
	}
	// Without HAUNTTY_CALLER the harness's session id identifies the caller.
	t.Setenv("HAUNTTY_CALLER", "")
	if callerID() != "harness-7" {
		t.Errorf("caller = %q, want the harness session id", callerID())
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if id := callerID(); !strings.HasPrefix(id, "tty-session-") && !strings.HasPrefix(id, "ppid-") {
		t.Errorf("caller with no id in the environment = %q", id)
	}
}

func TestSweepClosesOnlyTheCallersIdleSessions(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	mine := autoPrefix()
	now := time.Now()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339) }
	ses := func(sid, name string, primary bool, idle time.Duration, running int) protocol.SessionInfo {
		return protocol.SessionInfo{SID: sid, Name: name, Host: "h", User: "ops", Primary: primary, Alive: true, LastActive: at(idle), RunningSeq: running}
	}
	alone := onceDaemon(t) // my idle primary, nobody else: closed (the daemon with it)
	alone.Sessions = []protocol.SessionInfo{ses(alone.SID, mine+"-hv1", true, time.Hour, 0)}
	shared := onceDaemon(t)
	idleSID, freshSID, busySID, otherSID := testSID(t), testSID(t), testSID(t), testSID(t)
	shared.Sessions = []protocol.SessionInfo{
		ses(shared.SID, "theirs", true, time.Hour, 0),             // not mine
		ses(idleSID, mine+"-hv2", false, 20*time.Minute, 0),       // mine, idle: closed
		ses(freshSID, mine+"-hv2b", false, time.Minute, 0),        // mine, in use
		ses(busySID, mine+"-hv2c", false, time.Hour, 4),           // mine, a command is running
		ses(otherSID, "auto-00000000-hv2", false, 9*time.Hour, 0), // another caller's auto session
	}
	held := onceDaemon(t) // my idle primary, but somebody lives on its daemon: left
	guest := testSID(t)
	held.Sessions = []protocol.SessionInfo{ses(held.SID, mine+"-hv3", true, time.Hour, 0), ses(guest, "somebody", false, time.Minute, 0)}

	// A session carrying this caller's prefix on a daemon this client never
	// bound: its name says "mine", but a daemon's report selects nothing.
	foreign := onceDaemon(t)
	foreign.Unbound = true
	foreign.Sessions = []protocol.SessionInfo{ses(foreign.SID, mine+"-hv9", true, time.Hour, 0)}
	bindScriptedDaemons(t)

	closed := sweepIdle(15*time.Minute, now)
	if len(foreign.alive()) != 1 {
		t.Error("the sweep closed a session this client never bound")
	}
	if got := strings.Join(closed, " "); !strings.Contains(got, mine+"-hv1") || !strings.Contains(got, mine+"-hv2") || len(closed) != 2 {
		t.Errorf("swept %q, want my two idle sessions", got)
	}
	if got := strings.Join(shared.alive(), " "); got != "theirs "+mine+"-hv2b "+mine+"-hv2c auto-00000000-hv2" {
		t.Errorf("after the sweep the shared daemon has %q", got)
	}
	if len(alone.alive()) != 0 || len(held.alive()) != 2 {
		t.Errorf("alone: %v, held: %v", alone.alive(), held.alive())
	}
	// A session is a target when it is written @name; a bare name is a host,
	// even when another caller's session carries it. Hosts and sessions do
	// not mix.
	ft, _ := parseTargets([]string{"@theirs"}, nil)
	if each, connect, _, err := frontSessions(ft); err != nil || each != "theirs" || connect != "" {
		t.Errorf("a live session as a target: each=%q connect=%q (%v)", each, connect, err)
	}
	ft, _ = parseTargets([]string{"theirs"}, nil)
	if each, connect, _, err := frontSessions(ft); err != nil || each != "" || connect != "theirs" {
		t.Errorf("a bare name that another caller's session carries was routed into it: each=%q connect=%q (%v)", each, connect, err)
	}
	ft, _ = parseTargets([]string{"@theirs", "web01"}, nil)
	if _, _, _, err := frontSessions(ft); err == nil || !strings.Contains(err.Error(), "mix session names and hosts") {
		t.Errorf("mixed targets: %v", err)
	}
	// A host: the caller's own session on it, by name — never somebody's.
	ft, _ = parseTargets([]string{"web01", "hv9/vm-001"}, nil)
	if each, connect, prefix, err := frontSessions(ft); err != nil || each != "" || connect != "web01,hv9" || prefix != mine {
		t.Errorf("hosts: each=%q connect=%q prefix=%q (%v)", each, connect, prefix, err)
	}
	if out := mustCLI(t, "gc", "--idle", "1s"); !strings.HasPrefix(out, "closed 1 idle session(s) of yours ("+mine+"-…, idle over 1s): "+mine+"-hv2b") {
		t.Errorf("gc said %q", out)
	}
}

func TestRunChangeGuard(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	// Every case is refused before anything connects; a connect would be a
	// failure of this test, and is never a real one.
	savedFn := connectOneFn
	t.Cleanup(func() { connectOneFn = savedFn })
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		t.Errorf("a refused run connected to %s", target)
		return nil, os.ErrPermission
	}
	for args, want := range map[string]string{
		"hv1/vm-{001-003} uptime": "is more than one machine: say what the command is before it runs there",
		"hv1/* uptime":            "is more than one machine",
		"web01 web02 uptime":      "add --read-only when it only reads, or --change",
		"hv1/vm-001 hv1/vm-002 --read-only --change uptime": "a command is one or the other",
		"*/vm-001 --change reboot":                          "a change to everything must name what everything is",
		"web01":                                             "run takes the machines first, then one command",
	} {
		_, _, err := runCLI(t, append([]string{"run"}, strings.Fields(args)...)...)
		if err == nil || !strings.Contains(err.Error()+" "+hintOf(err), want) {
			t.Errorf("run %s: %v, want %q", args, err, want)
		}
	}
	// The verbs exist with the flags their help names.
	for verb, flags := range map[string][]string{"ask": {"once", "idle", "hosts-file", "max-age", "level", "json"},
		"run": {"once", "read-only", "change", "script", "stdin-file", "timeout", "cwd", "by-line", "per-machine"}, "gc": {"idle"}} {
		c, _, err := rootCmd.Find([]string{verb})
		if err != nil || c == rootCmd {
			t.Fatalf("no verb %s", verb)
		}
		for _, f := range flags {
			if c.Flags().Lookup(f) == nil {
				t.Errorf("%s has no --%s", verb, f)
			}
		}
	}
	if targets, queries := splitTargetsAndQueries([]string{"hv1/*", "web01", "port tcp/22", "not unit x.service"}); len(targets) != 2 || len(queries) != 2 {
		t.Errorf("targets %v, queries %v", targets, queries)
	}
	if _, _, err := runCLI(t, "ask", "web01", "hv1/*"); err == nil || !strings.Contains(err.Error(), "ask takes the machines first, then the questions") {
		t.Errorf("ask with no question: %v", err)
	}
}

func hintOf(err error) string {
	if ce, ok := asCodedError(err); ok {
		return ce.Hint
	}
	return ""
}

// One host is the plain one-target form, through exec's own path in the
// caller's session: `rc=… lines=…` and the output, the declaration recorded
// with the command, and a busy session of the caller's waited on, with the
// wait stated in the header.
func TestRunOneHostAgainstARealDaemon(t *testing.T) {
	withAgentOut(t)
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	sid, sock := startTestDaemon(t, "x-hv1")
	bindSession(t, sessionBinding{PSID: sid, Target: "ops@hv1", SID: sid, Name: "x-hv1"})
	out, _, err := runCLI(t, "run", "@x-hv1", "--read-only", "echo hello; echo world")
	if err != nil || !strings.HasPrefix(out, "rc=0 lines=2 ") || !strings.HasSuffix(out, "\nhello\nworld\n") || strings.Count(out, "\n") != 3 {
		t.Fatalf("run on one host: %v\n%q", err, out)
	}
	lastCmd := func() string {
		conn, err := protocol.DialDaemon(sock)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		resp, err := protocol.SendRequest(conn, &protocol.Request{Op: protocol.OpList})
		if err != nil || len(resp.Sessions) == 0 {
			t.Fatalf("list: %v", err)
		}
		return resp.Sessions[0].LastCmd
	}
	if got := lastCmd(); !strings.HasPrefix(got, ": 'hauntty run --read-only'") {
		t.Errorf("the session recorded %q as the command's first line, want the declaration", got)
	}
	// The session is busy with a command of the caller's: run waits for it.
	if _, _, err := runCLI(t, "exec", "-s", "x-hv1", "-w=false", "sleep 2"); err != nil {
		t.Fatal(err)
	}
	out, _, err = runCLI(t, "run", "@x-hv1", "echo after")
	if err != nil || !strings.HasPrefix(out, "rc=0 lines=1 ") || !strings.Contains(out, " queued_behind=2 waited=") || !strings.HasSuffix(out, "\nafter\n") {
		t.Fatalf("a run behind a busy session: %v\n%q", err, out)
	}
	waited, err := time.ParseDuration(strings.Fields(strings.SplitN(out, "waited=", 2)[1])[0])
	if err != nil || waited < time.Second {
		t.Errorf("waited %v (%v): the command ahead ran for 2 s", waited, err)
	}
}

// One guest reached by a fan-out prints what one exec prints, and says how
// it ran there.
func TestOneGuestIsThePlainForm(t *testing.T) {
	withAgentOut(t)
	rc := 0
	out := censustest.CaptureStdout(t, func() {
		printEachOne(eachResult{Target: "hv1/vm-014", Via: "guest-agent", RC: &rc, StdoutLines: 2, Stdout: []string{"a", "b"}})
	})
	if out != "rc=0 lines=2 target=hv1/vm-014 via=guest-agent user=root\na\nb\n" {
		t.Errorf("one guest:\n%q", out)
	}
	out = censustest.CaptureStdout(t, func() {
		printEachOne(eachResult{Target: "hv1/vm-015", Via: "guest-agent", ErrorCode: "agent_unreachable", Error: "no agent"})
	})
	if out != "rc=-1 lines=0 target=hv1/vm-015 error=agent_unreachable reason=\"no agent\"\n" {
		t.Errorf("one guest not reached:\n%q", out)
	}
}

// A collection in which a host's census failed is never saved, never a
// baseline, never reused; one in which only guests were unread is saved
// and reused, and every answer from it still names them unread.
func TestOnlyACollectionOfEveryHostIsSaved(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	newFakeFleet(t,
		&fakeHost{name: "hv1", ports: []protocol.PortInfo{{Proto: "tcp", Addr: "0.0.0.0", Port: 22, Comm: "sshd", User: "root"}}},
		&fakeHost{name: "hv9", censusErr: "daemon went away"},
	)
	out, _, _ := runCLI(t, "ask", "@x-hv1", "@x-hv9", "port tcp/22")
	censustest.MustContain(t, out, "saved=-", `unread reason="census failed: census_failed: daemon went away": 1   hv9`)
	if b := baselineOf("@x-hv1 @x-hv9"); b != nil {
		t.Errorf("a collection in which hv9 failed is a baseline: %s", b.JSON)
	}
	if _, err := findLastCensus(); err == nil {
		t.Error("a collection in which hv9 failed is the newest saved census")
	}
	out, _, _ = runCLI(t, "ask", "@x-hv1", "@x-hv9", "port tcp/80")
	censustest.MustNotContain(t, out, "source=saved")
}

func TestACollectionWithUnreadGuestsAnswersWithThem(t *testing.T) {
	fleetOne(t)
	mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/22")
	if b := baselineOf("@x-hv1/web-*"); b == nil {
		t.Fatal("a collection whose only gaps are guests is not saved")
	}
	out := mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/80")
	censustest.MustContain(t, out, "source=saved", "unread: 2   hv1/web-{3,4}", `unread reason="the domain is shut off": 1   hv1/web-3`)
}

// A run whose guest list failed on one host never says every selected
// guest was covered (text or --json).
func TestRunNeverCoversAHostWhoseGuestListFailed(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	newFakeFleet(t,
		&fakeHost{name: "hv1", guests: []fakeGuest{{name: "db-1", inv: guestInv("db-1", 22)}}},
		&fakeHost{name: "hv2", listErr: "libvirt: connection reset", guests: []fakeGuest{{name: "web-1", inv: guestInv("web-1", 22)}}},
	)
	out, _, err := runCLI(t, "run", "@x-hv1/db-1", "@x-hv2/web-1", "--change", "touch /x")
	censustest.MustContain(t, out, "-- coverage hv2: guest list failed", "-- not all running guests covered")
	censustest.MustNotContain(t, out, "every selected guest covered")
	if err == nil {
		t.Error("exit 0")
	}
	out, _, _ = runCLI(t, "run", "@x-hv1/db-1", "@x-hv2/web-1", "--change", "--json", "touch /x")
	if !strings.HasPrefix(out, "{") || !strings.Contains(out, `"all_running_guests":false`) {
		t.Errorf("--json: %s", out)
	}
}

// pkgWhereFleet is six guests with openssl of their own (3.5.9 on vm-003,
// 3.0.13 elsewhere) and, on vm-004…vm-006, inside two differently named
// containers too (3.5.9; the worker of vm-006 has 3.0.11).
func pkgWhereFleet(t *testing.T) *fakeFleet {
	t.Helper()
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	var gs []fakeGuest
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("vm-%03d", i)
		inv := guestInv(name, 22)
		own := "3.0.13-0ubuntu3.11"
		if i == 3 {
			own = "3.5.9-1~deb13u1"
		}
		inv.Packages = []protocol.PackageInfo{{Name: "openssl", Version: own, Manager: "dpkg", Status: "installed"}}
		if i >= 4 {
			for _, c := range []string{"api", "worker"} {
				v := "3.5.9-1~deb13u1"
				if c == "worker" && i == 6 {
					v = "3.0.11-1~deb12u2"
				}
				inv.Containers = append(inv.Containers, protocol.ContainerInfo{Runtime: "podman", Scope: "system", ID: fmt.Sprintf("%06d%s", i, c), Name: c,
					Image: "registry.test/" + c + ":1", State: "running",
					Packages: []protocol.PackageInfo{{Name: "openssl", Version: v, Manager: "dpkg", Status: "installed"}}})
			}
		}
		gs = append(gs, fakeGuest{name: name, inv: inv})
	}
	return newFakeFleet(t, &fakeHost{name: "hv1", guests: gs})
}

// A grouped answer never hides that its facts are inside containers: a group
// never mixes in-container facts with the machine's own (two lines, each with
// its machines and facts=), and ctr= / scope= stay on the line, as *(n) when
// the group's facts differ in it. An answer by fact keeps them too.
func TestAGroupedAnswerSaysItsFactsAreInContainers(t *testing.T) {
	pkgWhereFleet(t)
	out := mustCLI(t, "ask", "@x-hv1/vm-*", "pkg openssl by version")
	censustest.MustContain(t, out, "total=12 on 6\n",
		"] 3/6 pkg version=3.5.9-1~deb13u1 name=openssl mgr=dpkg ctr=*(2) scope=podman/system facts=5   on: hv1/vm-{004,005,006}\n",
		"] 1/6 pkg version=3.5.9-1~deb13u1 name=openssl mgr=dpkg facts=1   on: hv1/vm-003\n",
		"] 5/6 pkg version=3.0.13-0ubuntu3.11 name=openssl mgr=dpkg facts=5   on: hv1/vm-{001,002,004,005,006}\n",
		"] 1/6 pkg version=3.0.11-1~deb12u2 name=openssl mgr=dpkg ctr=worker scope=podman/system facts=1   on: hv1/vm-006\n")
	out = mustCLI(t, "ask", "@x-hv1/vm-*", "pkg openssl version<3.5")
	censustest.MustContain(t, out, "] 1/6 pkg openssl version=3.0.11-1~deb12u2 mgr=dpkg ctr=worker scope=podman/system   on: hv1/vm-006\n",
		"] 5/6 pkg openssl version=3.0.13-0ubuntu3.11 mgr=dpkg   on: hv1/vm-{001,002,004,005,006}\n")
	// Absence counts a machine that has the fact anywhere, a container
	// included; ctr= asks about the machine itself.
	out = mustCLI(t, "ask", "@x-hv1/vm-*", "not pkg openssl version>=3.5")
	censustest.MustContain(t, out, "2/6 not pkg openssl version>=3.5   on: hv1/vm-{001,002}\n")
	out = mustCLI(t, "ask", "@x-hv1/vm-*", "not pkg openssl version>=3.5 ctr=")
	censustest.MustContain(t, out, "5/6 not pkg openssl version>=3.5 ctr=   on: hv1/vm-{001,002,004,005,006}\n")
	// The same rule on another kind: a rootless container's scope differs
	// from a rootful one's, and is never dropped from `ctr by image`.
	res := askOne(t, census.Doc{Fleet: synthFleet(12, false), Reach: censustest.SynthReach}, "", "ctr state=running by state")
	for _, l := range res.Asks[0].Answers {
		if !strings.Contains(l.Fact, " scope=") {
			t.Errorf("a ctr line grouped by state lost its scope: %s", l.Fact)
		}
	}
}

// The agent profile's ask (ask v2): a header of counts (no path, no reach:
// they are in --json), the machines not read named once, by reason, before
// the answers, and each question line saying how many machines match and
// naming that block. --all prints the v1 text.
func TestAgentAskPrintsCountsAndSharesTheUnreadBlock(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	out := mustCLI(t, "ask", "@x-hv1/*", "port tcp/*", "not port tcp/22", "vm")
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "# hauntty ask v2 taken=") || !strings.Contains(lines[0], " machines=5 read=3 unread=2 source=collected asks=3") {
		t.Errorf("header: %q", lines[0])
	}
	censustest.MustNotContain(t, lines[0], "saved=", "reach=", "/")
	censustest.MustContain(t, out,
		"[u1] unread 2, not checked (say so) — no qemu-guest-agent answering: hv1/web-4; the domain is shut off: hv1/web-3\n# [a1]",
		"# [a1] port tcp/*   3 of 3 read [u1]\n[a1.1] 1 tcp/5432 svc5432 user=root bind=any   on: hv1/db-1\n",
		"# [a2] not port tcp/22   1 of 3 read [u1]\n1 not port tcp/22   on: hv1/db-1\n",
		// A vm line is the hypervisor's: every listed domain is read for it,
		// a shut-off one included.
		"# [a3] vm   5 of 5 domains\n[a3.1] 1 state=\"shut off\"   on: hv1/web-3\n[a3.2] 4 state=running   on: hv1/db-1 hv1/web-{1,2,4}\n")
	censustest.MustNotContain(t, out, "[a3.u]", "total=", "the same machines")
	if strings.Count(out, "no qemu-guest-agent answering") != 1 {
		t.Errorf("the shared block is printed more than once:\n%s", out)
	}
	// Each answer still names its own unread machines for fill, and its
	// lines are the printed ones: {{a1.1}} is the first line read.
	rec, _ := findHandle("a2")
	if strings.Join(answerUnread(*rec.Answer), " ") != "hv1/web-3 hv1/web-4" {
		t.Errorf("{{a2.u}}: %v", answerUnread(*rec.Answer))
	}
	rec, _ = findHandle("a1")
	if l := rec.Answer.Answers[0]; l.Fact != "tcp/5432 svc5432 user=root bind=any" || strings.Join(l.Machines, " ") != "hv1/db-1" {
		t.Errorf("{{a1.1}} is %+v, the first printed line is tcp/5432", l)
	}
	out = mustCLI(t, "ask", "@x-hv1/*", "port tcp/22")
	censustest.MustContain(t, out, " source=saved age=", "[u1] unread 2, ", "# [a4] port tcp/22   2 of 3 read [u1]\n2 tcp/22 svc22 user=root bind=any   on: hv1/web-{1,2}\n")
	// --all: the v1 text, every field of every line.
	out = mustCLI(t, "ask", "@x-hv1/*", "port tcp/22", "--all")
	censustest.MustContain(t, out, "# hauntty ask v1 ", "# [a5] port tcp/22   read=3 unread=2   total=2 on 2\n", "2/3 port tcp/22 svc22 ",
		"[a5.u] unread: 2   hv1/web-{3,4}   (not checked: say so)\n")
	rec, _ = findHandle("a5")
	if l := rec.Answer.Answers[0]; !strings.HasPrefix(l.Fact, "port tcp/22 svc22 ") {
		t.Errorf("with --all, {{a5.1}} is the v1 line: %+v", l)
	}
}

// The front door's connect in the agent profile: nothing about a session it
// reused, one line for the sessions it opened, the version-skew note once
// an hour per caller and host, and no next step of its own.
func TestFrontConnectSaysOnlyWhatItOpened(t *testing.T) {
	withAgentOut(t)
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	cf := withConnect(t, "hv1,hv2", autoPrefix())
	hosts, _, err := cf.plannedSessions("", "")
	if err != nil {
		t.Fatal(err)
	}
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		o := &connectOutcome{Target: target, SID: fmt.Sprintf("%08x", len(target)*0x1111111+int(target[2])), Name: name, Status: "reused"}
		if target == "hv1" {
			o.Status = "started"
		} else {
			o.Note = "note: hv2 daemon runs v0.11.4, client v0.12.0-dev (the daemon is older) — hauntty connect hv2 --upgrade"
		}
		return o, nil
	}
	cf.quiet = true
	nextHint = ""
	var out string
	errText := captureStderr(t, func() { out = censustest.CaptureStdout(t, func() { err = cf.connectFirst(hosts) }) })
	if err != nil {
		t.Fatal(err)
	}
	if out != "# sessions: "+autoPrefix()+"-hv1 (yours, opened now)\n" {
		t.Errorf("stdout: %q", out)
	}
	if strings.Count(errText, "daemon runs v0.11.4") != 1 || nextHint != "" {
		t.Errorf("stderr: %q next: %q", errText, nextHint)
	}
	// Again within the hour: the skew note is not repeated, and a call that
	// only reused sessions prints nothing.
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		return &connectOutcome{Target: target, SID: fmt.Sprintf("%08x", len(target)*0x1111111+int(target[2])), Name: name, Status: "reused",
			Note: "note: " + target + " daemon runs v0.11.4, client v0.12.0-dev"}, nil
	}
	errText = captureStderr(t, func() { out = censustest.CaptureStdout(t, func() { err = cf.connectFirst(hosts) }) })
	if out != "" || strings.Contains(errText, "hv2 daemon runs") || strings.Count(errText, "hv1 daemon runs") != 1 {
		t.Errorf("second call: stdout %q stderr %q", out, errText)
	}
}

// A one-shot run reaches guests: the front door opens the session, the
// command runs in the guests named, and the session is closed when the call
// ends. The fan-out it goes through has a --once of its own, which belongs to
// a --connect of its own; the front door's call has neither.
func TestRunOnceReachesGuests(t *testing.T) {
	f := fleetOne(t)
	h := f.hosts[0]
	savedFn, savedReap := connectOneFn, onceReap
	t.Cleanup(func() { connectOneFn, onceReap = savedFn, savedReap })
	onceReap = func([]string) {}
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		// The session this call opens on the host, under the name it chose.
		h.d.mu.Lock()
		h.d.Sessions = []protocol.SessionInfo{{SID: h.d.SID, Name: name, Host: h.name, User: "ops", Primary: true, Alive: true}}
		h.d.mu.Unlock()
		bindScriptedDaemons(t)
		return &connectOutcome{Target: target, SID: h.d.SID, Name: name, Sock: h.d.Sock, Status: "started"}, nil
	}
	for _, targets := range [][]string{{"hv1/web-1"}, {"hv1/db-1", "hv1/web-1"}} {
		f.mu.Lock()
		f.ran = nil
		f.mu.Unlock()
		out, _, err := runCLI(t, append(append([]string{"run"}, targets...), "--once", "--read-only", "true")...)
		if err != nil {
			t.Fatalf("run %v --once: %v\n%s", targets, err, out)
		}
		if got, want := f.ranIn(), strings.Join(targets, " "); got != want {
			t.Errorf("run %v --once ran in %q, want %q", targets, got, want)
		}
		censustest.MustContain(t, out, "# once: 1 session(s) opened and closed by this call, nothing left behind")
	}
}

// gc --idle 0 closes every session of yours now: an explicit zero is not
// "unset".
func TestGcIdleZeroClosesAllOfYours(t *testing.T) {
	t.Setenv("HAUNTTY_CALLER", "agent-one")
	mine := autoPrefix()
	d := onceDaemon(t)
	d.Sessions = []protocol.SessionInfo{{SID: d.SID, Name: mine + "-hv1", Host: "h", User: "ops", Primary: true, Alive: true,
		LastActive: time.Now().Add(-time.Second).UTC().Format(time.RFC3339)}}
	bindScriptedDaemons(t)
	out := mustCLI(t, "gc", "--idle", "15m")
	censustest.MustContain(t, out, "closed 0 idle session(s)")
	out = mustCLI(t, "gc", "--idle", "0s")
	censustest.MustContain(t, out, "closed 1 idle session(s) of yours ("+mine+"-…, idle over 0s): "+mine+"-hv1\n")
}

// run takes ONE command, the last argument: a stray word before it that no
// session, record or ssh configuration of yours knows is refused before
// anything connects, and a --verify that is a command, not a census query,
// is refused with what --verify takes.
func TestRunRefusesStrayWordsAndCommandVerifies(t *testing.T) {
	fleetOne(t)
	h := handleIn(t, mustCLI(t, "ask", "@x-hv1/{db-1,web-1}", "port tcp/80"))
	saved := connectOneFn
	t.Cleanup(func() { connectOneFn = saved })
	var dialled []string
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		dialled = append(dialled, target)
		return nil, fmt.Errorf("ssh: Could not resolve hostname %s", target)
	}
	_, _, err := runCLI(t, "run", "{{"+h+"}}", "uptime", "--change", "--dry-run", "true")
	if ce, ok := codedOf(err); !ok || ce.Code != "usage" || !strings.Contains(ce.Msg, `"uptime" is not a target you have`) || len(dialled) > 0 {
		t.Errorf("a stray word: %#v, dialled %v", err, dialled)
	}
	const want = "--verify takes a census query (e.g. --verify='unit x.service state=active'); to check with a command, run it afterwards with --read-only"
	for _, args := range [][]string{
		{"run", "@x-hv1/web-1", "--change", "--verify", "test -f /run/x", "touch /run/x"},
		{"run", "@x-hv1/web-1", "--change", "--verify=test -f /run/x", "touch /run/x"},
		{"run", "@x-hv1/web-1", "--change", "--verify=! test -e /run/x", "touch /run/x"},
	} {
		_, _, err := runCLI(t, args...)
		if ce, ok := codedOf(err); !ok || ce.Msg != want {
			t.Errorf("%v: %#v", args, err)
		}
	}
	if len(dialled) > 0 {
		t.Errorf("connected to %v", dialled)
	}
}

// Every next step keeps the scope of its call or is not printed: a dry run
// offers the same call without --dry-run; changed and a failed front-door
// call never end with a census of whole hosts.
func TestNextStepsOfTheFrontDoorKeepTheirScope(t *testing.T) {
	withAgentOut(t)
	fleetOne(t)
	nextHint = ""
	mustCLI(t, "run", "@x-hv1/web-*", "--change", "--dry-run", "touch /x")
	if nextHint != "hauntty run '@x-hv1/web-*' --change 'touch /x'   (the same call, run)" {
		t.Errorf("after a dry run: %q", nextHint)
	}
	mustCLI(t, "ask", "@x-hv1/web-*", "port tcp/22")
	// changed in the agent profile: the times, no file.
	out, _, _ := runCLI(t, "changed", "@x-hv1/web-*")
	if first, _, _ := strings.Cut(out, "\n"); !strings.HasPrefix(first, "# hauntty census diff v1 baseline_taken=") || strings.Contains(first, "/") {
		t.Errorf("changed header: %q", first)
	}
	for _, args := range [][]string{
		{"changed", "@x-hv1/web-*"},
		{"ask", "@x-hv1/zz-*", "port tcp/22"},
		{"run", "@x-hv1/web-1", "--read-only", "true"},
	} {
		nextHint = ""
		_, _, _ = runCLI(t, args...)
		if strings.Contains(nextHint, "inventory --each") {
			t.Errorf("%v: next: %q", args, nextHint)
		}
	}
}
