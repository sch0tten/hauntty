package cli

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sch0tten/hauntty/internal/census/censustest"
	"github.com/sch0tten/hauntty/internal/protocol"
)

// Fewer fixed calls: connect inside the first real command, a
// misspelt flag answered with the nearest ones, the guide offered once.

// withConnect is --connect / --name as a test gives them; the stand-in
// for ssh a test installs is put back after it.
func withConnect(t *testing.T, hosts, name string) *connectFlags {
	t.Helper()
	savedFn := connectOneFn
	t.Cleanup(func() { connectOneFn = savedFn })
	return &connectFlags{hosts: hosts, name: name}
}

func TestConnectInsideTheFirstCommand(t *testing.T) {
	var cf *connectFlags
	o := withCensusFlags(t)
	// The sessions --connect stands for are known before anything connects.
	cf = withConnect(t, "ops@hv1.lab.test,hv2", "x")
	hosts, each, err := cf.plannedSessions("", "")
	if err != nil || each != "x-hv1,x-hv2" || strings.Join(hosts, " ") != "ops@hv1.lab.test hv2" {
		t.Fatalf("planned = %v %q %v", hosts, each, err)
	}
	// Connecting prints connect's own lines and uses the caller's prefix only.
	var mu sync.Mutex // the hosts are connected concurrently
	var asked []string
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		mu.Lock()
		asked = append(asked, target+"→"+name)
		mu.Unlock()
		if target == "hv3" {
			return nil, errors.New("ssh: connect to host hv3 port 22: Connection refused")
		}
		status := "started"
		if target == "hv2" {
			status = "reused"
		}
		return &connectOutcome{Target: target, SID: fmt.Sprintf("%08x", len(target)*0x1111111), Name: name, Status: status}, nil
	}
	var cerr error
	out := censustest.CaptureStdout(t, func() { cerr = cf.connectFirst(hosts) })
	if cerr != nil {
		t.Fatal(cerr)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "HAUNTTY_NAME=x-hv1 HAUNTTY_SID=") || !strings.HasSuffix(lines[0], " host=ops@hv1.lab.test status=started") ||
		!strings.HasSuffix(lines[1], " host=hv2 status=reused") {
		t.Errorf("connect lines:\n%s", out)
	}
	for _, a := range asked {
		if !strings.Contains(a, "→x-") {
			t.Errorf("--connect named a session outside the caller's prefix: %s", a)
		}
	}
	if n := connectCmd.Flags().Lookup("name").Value.String(); n != "" {
		t.Errorf("connect's own --name was left set to %q", n)
	}
	// A host that cannot be connected fails the call before anything else
	// runs, naming the ones that did connect.
	cf = withConnect(t, "hv1,hv3", "x")
	hosts, _, _ = cf.plannedSessions("", "")
	censustest.CaptureStdout(t, func() { cerr = cf.connectFirst(hosts) })
	var ce *codedError
	if !errors.As(cerr, &ce) || ce.Code != "connect_failed" || !strings.Contains(ce.Msg, "1 of 2 hosts") || !strings.Contains(ce.Hint, "--connect hv1 --name x") {
		t.Errorf("a host that does not connect: %v", cerr)
	}
	// Refusals, each with what to run.
	for name, tt := range map[string]struct{ hosts, prefix, each, session, want string }{
		"no --name":           {"hv1", "", "", "", "add --name <name>"},
		"--name alone":        {"", "x", "", "", "add --connect"},
		"with --each":         {"hv1", "x", "x-hv1", "", "drop --each / -s"},
		"with -s":             {"hv1", "x", "", "x-hv1", "drop --each / -s"},
		"a name that is none": {"hv1", "X Y", "", "", "--name:"},
		"one host twice":      {"hv1,ops@hv1", "x", "", "", "hv1"},
		"no host":             {" , ", "x", "", "", "at least one host"},
	} {
		cf = withConnect(t, tt.hosts, tt.prefix)
		if _, _, err := cf.plannedSessions(tt.each, tt.session); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cf = withConnect(t, "", "")
	if hosts, each, err := cf.plannedSessions("x-hv1", ""); err != nil || hosts != nil || each != "" {
		t.Errorf("no --connect: %v %q %v", hosts, each, err)
	}
	// The four verbs of the flow take it; an inventory call with --connect is
	// a LIVE census (never "the newest saved one"), validated before connecting.
	for _, c := range []*cobraCmd{inventoryCmd, execCmd, kernelCmd, waitCmd} {
		if c.Flags().Lookup("connect") == nil || c.Flags().Lookup("name") == nil {
			t.Errorf("%s has no --connect / --name", c.Name())
		}
	}
	*o = *withCensusFlags(t)
	o.scope = withScope(t, "", "")
	t.Setenv("HOME", t.TempDir())
	cf = withConnect(t, "hv1,hv2", "x")
	_, each, _ = cf.plannedSessions("", "")
	o.asks, o.queries, o.session, o.from, o.each, o.connect.hosts = []string{"unit x.service state=active"}, nil, "", "", each, cf.hosts
	if err := o.validate(nil); err != nil || o.fromLast != nil || o.from != "" || len(o.ask.Units) != 1 {
		t.Errorf("inventory --connect --ask: from=%q last=%v units=%v err=%v", o.from, o.fromLast, o.ask.Units, err)
	}
}

func TestUnknownFlagNamesTheNearest(t *testing.T) {
	for _, tt := range []struct {
		cmd             *cobraCmd
		arg, mean, hint string
	}{
		{execCmd, "--guest-only", "did you mean --guests-only", `hauntty exec --each x-a --guests --guests-only "uptime"`},
		{execCmd, "--onask", "did you mean --on-ask", "hauntty exec --on-ask 'unit x.service state=active'"},
		{execCmd, "--dryrun", "did you mean --dry-run", "--dry-run"},
		{inventoryCmd, "--asks", "did you mean --ask", "hauntty inventory --each x-a,x-b --guests --ask 'port tcp/22'"},
		{inventoryCmd, "--save", "a census is always saved, there is no flag for it", "hauntty inventory --each x-a,x-b --guests --ask 'port tcp/22'"},
		{inventoryCmd, "--output=census.txt", "a census is always saved", "hauntty inventory"},
		{execCmd, "--zzz", "exec has no such flag", `hauntty exec -s x-a "uptime"`},
		{inventoryCmd, "--guest", "did you mean --guests", "hauntty inventory --each x-a,x-b --guests"},
		{kernelCmd, "--guests-olny", "did you mean --guests-only", "hauntty kernel --each x-a,x-b --guests"},
	} {
		err := unknownFlagError(tt.cmd, fmt.Errorf("unknown flag: %s", tt.arg))
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "usage" || !strings.Contains(ce.Msg, "unknown flag "+tt.arg) || !strings.Contains(ce.Msg, tt.mean) || !strings.Contains(ce.Hint, tt.hint) {
			t.Errorf("%s %s: %v / %s", tt.cmd.Name(), tt.arg, err, ce.Hint)
		}
	}
	// Any other flag error is left alone.
	plain := errors.New(`invalid argument "x" for "-t, --timeout" flag`)
	if got := unknownFlagError(execCmd, plain); !errors.Is(got, plain) || got.Error() != plain.Error() {
		t.Errorf("another flag error was rewritten: %v", got)
	}
	// In the agent profile it is one line with the command that works.
	withAgentOut(t)
	line := ErrorLine(unknownFlagError(execCmd, errors.New("unknown flag: --guest-only")))
	if line != `error: usage: unknown flag --guest-only — did you mean --guests-only? — next: hauntty exec --each x-a --guests --guests-only "uptime"` {
		t.Errorf("agent line: %s", line)
	}
	// Every example names a verb and flags that exist.
	for key, ex := range flowExamples {
		words := censustest.ShellWords(ex)
		verb, _, _ := strings.Cut(key, " ")
		if words[0] != "hauntty" || words[1] != verb {
			t.Errorf("example for %q is not that verb: %s", key, ex)
			continue
		}
		c, _, err := rootCmd.Find(words[1:2])
		if err != nil {
			t.Errorf("example %q: %v", ex, err)
			continue
		}
		for _, w := range words[2:] {
			if strings.HasPrefix(w, "--") && c.Flags().Lookup(strings.TrimPrefix(w, "--")) == nil {
				t.Errorf("example %q uses %s, which %s does not have", ex, w, verb)
			}
		}
	}
}

// The first screen of each flow verb's --help has the flow's flags.
func TestFlowVerbsHelpFirstScreen(t *testing.T) {
	first := func(long string) string {
		lines := strings.Split(long, "\n")
		if len(lines) > 24 {
			lines = lines[:24]
		}
		return strings.Join(lines, "\n")
	}
	censustest.MustContain(t, first(inventoryCmd.Long), "--connect", "--ask", "--from last", "--diff", "--on-ask", "saved=")
	censustest.MustContain(t, first(execCmd.Long), "--connect", "--on-ask", "--on '", "--guests-only", "--dry-run", "rc=")
	censustest.MustContain(t, first(kernelCmd.Long), "--connect", "--each", "--guests", "--on", "--guests-only", "--dry-run")
	censustest.MustContain(t, first(waitCmd.Long), "--connect", "--each", "--until", "--on", "--guests-only", "--dry-run")
}

func TestGuideIsOfferedOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	if got := guideOffer(now); got != "hauntty guide   (the rules of this build; read it once)" {
		t.Fatalf("the first command of a session: %q", got)
	}
	if got := guideOffer(now); got != "" {
		t.Errorf("offered twice within the hour: %q", got)
	}
	if got := guideOffer(now.Add(2 * time.Hour)); got == "" {
		t.Error("an hour later, with no guide read, it is offered again")
	}
	// A guide that was printed: no offer for an hour.
	t.Setenv("HOME", t.TempDir())
	censustest.CaptureStdout(t, func() { guideCmd.RunE(guideCmd, nil) })
	if got := guideOffer(time.Now()); got != "" {
		t.Errorf("offered right after the guide was read: %q", got)
	}
	if got := guideOffer(time.Now().Add(61 * time.Minute)); got == "" {
		t.Error("an hour after the guide was read it is offered again")
	}
	// It takes the place of the flow's next step: one line, never two.
	withAgentOut(t)
	t.Setenv("HOME", t.TempDir()) // a home in which no guide was read
	out := censustest.CaptureStdout(t, func() {
		beginOutput([]string{"list"})
		fmt.Println("x-hv1 …")
		nextHint = "hauntty inventory --each x-hv1 --guests"
		endOutput(nil)
	})
	if strings.Count(out, "next: ") != 1 || !strings.HasSuffix(out, "next: hauntty guide   (the rules of this build; read it once)\n") {
		t.Errorf("the first command's output:\n%s", out)
	}
	out = censustest.CaptureStdout(t, func() {
		beginOutput([]string{"list"})
		fmt.Println("x-hv1 …")
		nextHint = "hauntty inventory --each x-hv1 --guests"
		endOutput(nil)
	})
	if !strings.HasSuffix(out, "next: hauntty inventory --each x-hv1 --guests\n") {
		t.Errorf("the second command's output:\n%s", out)
	}
	// --no-hints: nothing, and the offer is not spent.
	t.Setenv("HOME", t.TempDir())
	out = censustest.CaptureStdout(t, func() { beginOutput([]string{"list"}); fmt.Println("x"); endOutput(noHintsCmd()) })
	if strings.Contains(out, "next:") || guideOffer(time.Now()) == "" {
		t.Errorf("--no-hints: %q", out)
	}
}

// --connect through the whole command line, against a real daemon: only the
// ssh step is a stand-in (connectOneFn, which no test may run for real). The
// connect line comes first, the command runs in the session it names, and
// --once leaves nothing behind.
func TestConnectThroughTheCommandLine(t *testing.T) {
	withAgentOut(t)
	sid, sock := startTestDaemon(t, "x-hv1")
	savedFn, savedReap := connectOneFn, onceReap
	t.Cleanup(func() { connectOneFn, onceReap = savedFn, savedReap })
	onceReap = func([]string) {}
	var asked []string
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		asked = append(asked, target+"→"+name)
		// What the real connect records: the session it hands back is bound.
		bindSession(t, sessionBinding{PSID: sid, Target: "ops@" + target, SID: sid, Name: name})
		return &connectOutcome{Target: target, SID: sid, Name: name, Sock: sock, Status: "reused"}, nil
	}
	out, _, err := runCLI(t, "exec", "--connect", "hv1", "--name", "x", "echo through")
	if err != nil {
		t.Fatalf("exec --connect: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "HAUNTTY_NAME=x-hv1 HAUNTTY_SID="+sid) || !strings.HasPrefix(lines[1], "rc=0 lines=1 ") || lines[2] != "through" {
		t.Errorf("exec --connect printed:\n%s", out)
	}
	if strings.Join(asked, " ") != "hv1→x-hv1" {
		t.Errorf("connect was asked for %v", asked)
	}
	// --once: the session this call "started" is closed when it ends, and a
	// daemon whose primary it was is stopped.
	connectOneFn = func(target, name string, _ hostConnect) (*connectOutcome, error) {
		return &connectOutcome{Target: target, SID: sid, Name: "x-hv1", Sock: sock, Status: "started"}, nil
	}
	out, _, err = runCLI(t, "exec", "--connect", "hv1", "--name", "x", "--once", "echo once")
	if err != nil || !strings.Contains(out, "once\n") || !strings.Contains(out, "# once: 1 session(s) opened and closed by this call, nothing left behind") {
		t.Fatalf("exec --connect --once: %v\n%s", err, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := protocol.DialDaemon(sock)
		if err != nil {
			return // the daemon is gone
		}
		c.Close()
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the daemon --once started is still answering")
}
