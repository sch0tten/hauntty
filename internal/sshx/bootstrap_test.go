package sshx

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The order and the stopping points of Bootstrap, driven through the steps
// seam: which remote operation runs after which, what a failed one prevents,
// and what the result says happened. The operations themselves are tested
// against the stand-in ssh in the test file of the source file each is in.

// flowHost is a host as Bootstrap sees it through its steps.
type flowHost struct {
	goos, goarch string // what the host reports ("" = this platform)
	platformErr  error
	stale        bool  // the remote binary is missing or another version
	probeErr     error // the version probe itself failed
	deployErr    error
	running      string // primary SID of a daemon already there
	findErr      error
	startSID     string
	startErr     error
	forwardErr   error

	calls        []string
	probedWith   string // local binary handed to the version probe
	deployedFile string // local file handed to deploy
}

// steps is the set of operations that records what was asked of the host.
func (f *flowHost) steps() bootstrapSteps {
	return bootstrapSteps{
		platform: func(string) (string, string, error) {
			f.calls = append(f.calls, "platform")
			if f.platformErr != nil {
				return "", "", f.platformErr
			}
			if f.goos == "" {
				return runtime.GOOS, runtime.GOARCH, nil
			}
			return f.goos, f.goarch, nil
		},
		needsDeploy: func(_, _, localBinary string) (bool, error) {
			f.calls = append(f.calls, "needsDeploy")
			f.probedWith = localBinary
			if f.probeErr != nil {
				return true, f.probeErr
			}
			return f.stale, nil
		},
		deploy: func(_, localBinary, remotePath string) error {
			f.calls = append(f.calls, "deploy:"+remotePath)
			f.deployedFile = localBinary
			return f.deployErr
		},
		findSession: func(string, string) (string, error) {
			f.calls = append(f.calls, "findSession")
			if f.findErr != nil {
				return "", f.findErr
			}
			if f.running == "" {
				return "", errNoSessions
			}
			return f.running, nil
		},
		start: func(_, _, name string, flags DaemonFlags) (string, error) {
			f.calls = append(f.calls, "start:"+name+flags.args())
			if f.startErr != nil {
				return "", f.startErr
			}
			return f.startSID, nil
		},
		forward: func(host, sid string) (*BootstrapResult, error) {
			f.calls = append(f.calls, "forward:"+sid)
			if f.forwardErr != nil {
				return nil, f.forwardErr
			}
			return &BootstrapResult{SID: sid, SockPath: protocol.SocketPath(sid), Host: host}, nil
		},
	}
}

func (f *flowHost) ran(step string) bool {
	for _, c := range f.calls {
		if c == step || strings.HasPrefix(c, step+":") {
			return true
		}
	}
	return false
}

func TestBootstrapOnAHostThatHasNothing(t *testing.T) {
	f := &flowHost{stale: true, startSID: "0badc0de"}
	res, err := f.steps().bootstrap("ops@node01.invalid", BootstrapOptions{Binary: "/bin/true", Name: "infra"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"platform", "needsDeploy", "deploy:" + RemoteBinary, "findSession", "start:infra", "forward:0badc0de"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("steps = %v\n   want %v", f.calls, want)
	}
	if res.SID != "0badc0de" || res.Host != "ops@node01.invalid" || !res.Started || !res.Deployed || res.DeploySkipped {
		t.Errorf("result = %+v, want a started daemon on a freshly deployed binary", res)
	}
}

func TestBootstrapReusesARunningDaemon(t *testing.T) {
	// Up to date: nothing is copied and nothing is started.
	f := &flowHost{running: "aaaa1111"}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true", Name: "ignored-here"})
	if err != nil {
		t.Fatal(err)
	}
	if f.ran("deploy") || f.ran("start") {
		t.Errorf("an up-to-date host with a daemon was changed: %v", f.calls)
	}
	if res.SID != "aaaa1111" || res.Started || res.Deployed || res.DeploySkipped {
		t.Errorf("result = %+v, want the running daemon reused, nothing deployed", res)
	}

	// Another version on disk: the binary is replaced, the daemon is not
	// restarted (a restart ends every session, so it is never implicit).
	f = &flowHost{running: "aaaa1111", stale: true}
	res, err = f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.ran("deploy") || f.ran("start") {
		t.Errorf("skewed host: steps = %v, want a deploy and no start", f.calls)
	}
	if res.Started || !res.Deployed {
		t.Errorf("result = %+v, want Deployed and not Started", res)
	}
}

func TestBootstrapStartsOnAnUpToDateBinaryWithoutCopying(t *testing.T) {
	f := &flowHost{startSID: "0badc0de"}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	if f.ran("deploy") {
		t.Errorf("the remote binary is this version and was copied anyway: %v", f.calls)
	}
	if !res.Started || res.Deployed {
		t.Errorf("result = %+v, want Started and not Deployed", res)
	}
}

// A version probe that fails means the binary is most likely not there. It
// must lead to a deploy, never to "nothing to do".
func TestBootstrapDeploysWhenTheVersionProbeFails(t *testing.T) {
	f := &flowHost{probeErr: errors.New("exit status 127"), startSID: "0badc0de"}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.ran("deploy") || !res.Deployed {
		t.Errorf("no deploy after a failed version probe: %v %+v", f.calls, res)
	}
}

// Each failed step ends the bootstrap there. The one that matters most: when
// asking the host for its sessions fails, no daemon is started, because that
// failure does not mean there is none.
func TestBootstrapStopsAtTheFailedStep(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name     string
		host     flowHost
		opts     BootstrapOptions
		wantIn   string
		mustSkip []string
	}{
		{"platform", flowHost{platformErr: boom}, BootstrapOptions{}, "detect remote platform", []string{"needsDeploy", "deploy", "findSession", "start", "forward"}},
		{"deploy", flowHost{stale: true, deployErr: boom}, BootstrapOptions{}, "deploy: boom", []string{"findSession", "start", "forward"}},
		{"discovery", flowHost{findErr: boom}, BootstrapOptions{}, "boom", []string{"start", "forward"}},
		{"discovery under --no-deploy", flowHost{findErr: boom}, BootstrapOptions{NoDeploy: true}, "boom", []string{"platform", "needsDeploy", "deploy", "start", "forward"}},
		{"start", flowHost{startErr: boom}, BootstrapOptions{}, "start daemon: boom", []string{"forward"}},
		{"forward to a new daemon", flowHost{startSID: "0badc0de", forwardErr: boom}, BootstrapOptions{}, "boom", nil},
		{"forward to a running daemon", flowHost{running: "aaaa1111", forwardErr: boom}, BootstrapOptions{}, "boom", []string{"start"}},
		{"forward under --no-deploy", flowHost{running: "aaaa1111", forwardErr: boom}, BootstrapOptions{NoDeploy: true}, "boom", []string{"platform", "deploy", "start"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.host
			c.opts.Binary = "/bin/true"
			res, err := f.steps().bootstrap("node01.invalid", c.opts)
			if err == nil || !errors.Is(err, boom) || !strings.Contains(err.Error(), c.wantIn) {
				t.Fatalf("err = %v, want one that wraps the step's error and says %q", err, c.wantIn)
			}
			if res != nil {
				t.Errorf("a failed bootstrap returned a result: %+v", res)
			}
			for _, step := range c.mustSkip {
				if f.ran(step) {
					t.Errorf("%s ran after the failure: %v", step, f.calls)
				}
			}
		})
	}
}

// A host of another platform gets the binary built for it, and the version
// comparison still runs this client's own binary (the cross binary cannot be
// executed here).
func TestBootstrapShipsTheBinaryOfTheRemotePlatform(t *testing.T) {
	dir := t.TempDir()
	client := filepath.Join(dir, "hauntty")
	cross := filepath.Join(dir, "hauntty-plan9-mips")
	for _, p := range []string{client, cross} {
		if err := os.WriteFile(p, []byte("x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := &flowHost{goos: "plan9", goarch: "mips", stale: true, startSID: "0badc0de"}
	if _, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: client}); err != nil {
		t.Fatal(err)
	}
	if f.deployedFile != cross {
		t.Errorf("deployed %q, want the cross binary %q", f.deployedFile, cross)
	}
	if f.probedWith != client {
		t.Errorf("version compared against %q, want this client %q", f.probedWith, client)
	}

	// No binary for that platform: nothing is copied and nothing is started;
	// the error says which file is missing.
	f = &flowHost{goos: "plan9", goarch: "arm", stale: true, startSID: "0badc0de"}
	_, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: client})
	var missing *missingCrossBinaryError
	if !errors.As(err, &missing) || missing.OS != "plan9" || missing.Arch != "arm" || !strings.Contains(err.Error(), "deploy to node01.invalid") {
		t.Fatalf("err = %v, want a MissingCrossBinaryError for plan9/arm naming the host", err)
	}
	if len(f.calls) != 1 {
		t.Errorf("steps after a missing cross binary: %v, want only the platform probe", f.calls)
	}
}

// With no binary named, the one that is deployed is the running client.
func TestBootstrapDeploysItselfByDefault(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	f := &flowHost{stale: true, startSID: "0badc0de"}
	if _, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.probedWith != self || f.deployedFile != self {
		t.Errorf("probed with %q, deployed %q; want this executable %q for both", f.probedWith, f.deployedFile, self)
	}
}

// --no-deploy on a host with a running daemon costs one probe: no platform
// question, no version comparison, no copy, whatever the remote binary is.
func TestNoDeployReusesRunningDaemonWithoutCopying(t *testing.T) {
	f := &flowHost{running: "aaaa1111", stale: true}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true", NoDeploy: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"platform", "needsDeploy", "deploy"} {
		if f.ran(step) {
			t.Errorf("--no-deploy with a running daemon ran %s: %v", step, f.calls)
		}
	}
	if !res.DeploySkipped || res.Started || res.SID != "aaaa1111" {
		t.Errorf("result = %+v, want DeploySkipped on aaaa1111", res)
	}
}

// The flags of a daemon reach the start step of a daemon that is started,
// and nothing at all when one is found running: it is reused as it is.
func TestBootstrapPassesTheDaemonFlagsOnlyToADaemonItStarts(t *testing.T) {
	flags := DaemonFlags{ResidentInventory: true}
	f := &flowHost{stale: true, startSID: "0badc0de"}
	if _, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true", Name: "infra", Daemon: flags}); err != nil {
		t.Fatal(err)
	}
	if !f.ran("start:infra --resident-inventory") {
		t.Errorf("a started daemon did not get its flags: %v", f.calls)
	}
	f = &flowHost{running: "0badc0de"}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true", Name: "infra", Daemon: flags})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "start:") {
			t.Errorf("a running daemon was started again for a flag: %v", f.calls)
		}
	}
	if res.Started {
		t.Errorf("result = %+v: the daemon was found running, and its flags are its own", res)
	}
	if got := (DaemonFlags{}).args(); got != "" {
		t.Errorf("no flag asked, and the start line gets %q", got)
	}
}

// With no daemon running one has to be started, and that needs a binary:
// --no-deploy does not prevent the copy then.
func TestNoDeployStillDeploysWhenNoDaemonRuns(t *testing.T) {
	f := &flowHost{stale: true, startSID: "0badc0de"}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true", Name: "x-node01", NoDeploy: true})
	if err != nil {
		t.Fatal(err)
	}
	if !f.ran("deploy") || !f.ran("start:x-node01") {
		t.Fatalf("no daemon running: the binary must be deployed and a daemon started under the name: %v", f.calls)
	}
	if !res.Started || !res.Deployed || res.DeploySkipped {
		t.Errorf("result = %+v, want Started and Deployed", res)
	}
}

// Without --no-deploy a version mismatch is still a copy, daemon or not.
func TestDefaultBootstrapStillDeploysOnMismatch(t *testing.T) {
	f := &flowHost{running: "aaaa1111", stale: true}
	res, err := f.steps().bootstrap("node01.invalid", BootstrapOptions{Binary: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.ran("deploy") || res.DeploySkipped || res.Started {
		t.Errorf("default connect must keep deploying on mismatch and reuse the daemon: calls=%v res=%+v", f.calls, res)
	}
}

// The whole bootstrap of a host that has never seen hauntty, with the real
// steps and the stand-in ssh: every remote command, in order.
func TestBootstrapFromNothingOverSSH(t *testing.T) {
	const sid = "5eed0001"
	local := filepath.Join(t.TempDir(), "hauntty")
	writeScript(t, local, `echo "`+testVersion+`"`)

	h := newStubHost(t)
	h.on("ssh", "uname -sm", stubReply{Stdout: unameOfThisPlatform()})
	h.on("ssh", "__ht version", stubReply{Stdout: "sh: 1: /tmp/hauntty: not found\n", Exit: 127})
	h.on("ssh", "mktemp -d", stubReply{Stdout: stageDir + "\n"})
	h.on("scp", "", stubReply{})
	h.on("ssh", "mv -f", stubReply{})
	h.on("ssh", "__ht list", stubReply{})
	h.on("ssh", "daemon --foreground", stubReply{Stdout: "HAUNTTY_SID=" + sid + "\nHAUNTTY_NAME=infra\n"})
	h.onOwnSocket(sid)
	h.on("ssh", "__ht lease", stubReply{Forward: fwdServe})
	t.Cleanup(func() { KillTunnel(sid) })

	res, err := BootstrapWith(h.name, BootstrapOptions{Binary: local, Name: "infra"})
	if err != nil {
		t.Fatal(err)
	}
	if res.SID != sid || res.SockPath != protocol.SocketPath(sid) || res.Host != h.name || !res.Started || !res.Deployed {
		t.Errorf("result = %+v", res)
	}
	var order []string
	for _, c := range h.calls() {
		_, text := stubTarget(c.Prog, c.Args)
		for _, step := range []string{"uname -sm", "__ht version", "mktemp -d", "mv -f", "__ht list", "daemon --foreground", "HAUNTTY_PRIVATE", "__ht lease"} {
			if c.Prog == "ssh" && strings.Contains(text, step) {
				order = append(order, step)
			}
		}
		if c.Prog == "scp" {
			order = append(order, "scp")
			if c.Args[2] != local {
				t.Errorf("scp copied %q, want the client binary %q", c.Args[2], local)
			}
		}
	}
	want := []string{"uname -sm", "__ht version", "mktemp -d", "scp", "mv -f", "__ht list", "daemon --foreground", "HAUNTTY_PRIVATE", "__ht lease"}
	if !reflect.DeepEqual(order, want) {
		t.Errorf("remote steps = %v\n        want %v", order, want)
	}
}

// The session ID a host reports names the local socket the forward replaces.
// A caller that refuses the ID stops the bootstrap before that happens,
// whether the daemon was found, found under --no-deploy, or just started.
func TestBootstrapForwardsOnlyAnAcceptedSID(t *testing.T) {
	refused := errors.New("that ID is another host's")
	cases := []struct {
		name string
		host flowHost
		opts BootstrapOptions
		sid  string
	}{
		{"a running daemon", flowHost{running: "aaaa1111"}, BootstrapOptions{}, "aaaa1111"},
		{"a running daemon under --no-deploy", flowHost{running: "aaaa1111"}, BootstrapOptions{NoDeploy: true}, "aaaa1111"},
		{"a daemon just started", flowHost{stale: true, startSID: "0badc0de"}, BootstrapOptions{}, "0badc0de"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.host
			var asked []string
			c.opts.Binary = "/bin/true"
			c.opts.AcceptSID = func(sid string) error {
				asked = append(asked, sid)
				return refused
			}
			res, err := f.steps().bootstrap("node01.invalid", c.opts)
			if !errors.Is(err, refused) || res != nil {
				t.Fatalf("res = %+v, err = %v; want the refusal and no result", res, err)
			}
			if !reflect.DeepEqual(asked, []string{c.sid}) {
				t.Errorf("asked about %v, want %s once", asked, c.sid)
			}
			if f.ran("forward") {
				t.Errorf("a refused ID was forwarded: %v", f.calls)
			}

			// Accepted, the same host is forwarded as before.
			g := c.host
			c.opts.AcceptSID = func(string) error { return nil }
			if res, err := g.steps().bootstrap("node01.invalid", c.opts); err != nil || res.SID != c.sid || !g.ran("forward") {
				t.Errorf("accepted: res = %+v, err = %v, steps %v", res, err, g.calls)
			}
		})
	}
}
