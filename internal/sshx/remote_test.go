package sshx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// The remote operations of the bootstrap, each against the stand-in ssh and
// scp (stubssh_test.go): what is sent to the host, and what is made of its
// answer. A host's answer is input, so the hostile answers are here too.

const testVersion = "hauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)"

// sshArgsBefore is what every plain remote command is run with: never a
// password or host-key prompt, a bounded connect, and "--" in front of the
// destination so that it can never be read as an option.
var sshArgsBefore = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--"}

const stageDir = "/tmp/hauntty-stage.Ab12Cd"

// Discovery: the primary session of a daemon that already runs.
func TestFindExistingSession(t *testing.T) {
	list := "  22bb33cc  build       ops@node01 (192.0.2.11)  seq=17  [alive]  cwd=/srv  created=2026-12-01T01:00:00Z\n" +
		"* 33cc44dd  node01      ops@node01 (192.0.2.11)  seq=200 [alive]  cwd=/home/ops  created=2026-12-01T01:00:00Z\n"

	h := newStubHost(t).on("ssh", "__ht list", stubReply{Stdout: list})
	sid, err := findExistingSession(h.name, RemoteBinary)
	if err != nil || sid != "33cc44dd" {
		t.Fatalf("sid=%q err=%v, want the primary", sid, err)
	}
	if cmds := h.remote(); !guarded(cmds[0]) || !strings.HasSuffix(cmds[0], "__ht list 2>/dev/null || true'") {
		t.Errorf("discovery was not the guarded list: %q", cmds[0])
	}

	// No daemon, and a host with no binary at all, are "no sessions": a
	// daemon may be started. An unreachable host is not.
	for _, out := range []string{"", "no active sessions\n"} {
		h = newStubHost(t).on("ssh", "__ht list", stubReply{Stdout: out})
		if sid, err := findExistingSession(h.name, RemoteBinary); sid != "" || !errors.Is(err, errNoSessions) {
			t.Errorf("list %q: sid=%q err=%v, want errNoSessions", out, sid, err)
		}
	}
	h = newStubHost(t).on("ssh", "__ht list", stubReply{Stderr: "ssh: connect to host node01 port 22: Connection refused\n", Exit: 255})
	if sid, err := findExistingSession(h.name, RemoteBinary); sid != "" || err == nil || errors.Is(err, errNoSessions) {
		t.Errorf("unreachable host: sid=%q err=%v, want the ssh failure, never \"no sessions\"", sid, err)
	}
}

func TestStartRemoteDaemon(t *testing.T) {
	boot := "HAUNTTY_SID=0badc0de\nHAUNTTY_NAME=infra\nHAUNTTY_SOCK=" + protocol.DefaultSocketDir + "/hauntty-0badc0de.sock\n"

	h := newStubHost(t).on("ssh", "daemon --foreground", stubReply{Stdout: boot})
	sid, err := startRemoteDaemon(h.name, RemoteBinary, "infra")
	if err != nil || sid != "0badc0de" {
		t.Fatalf("sid=%q err=%v", sid, err)
	}
	cmd := h.remote()[0]
	if !guarded(cmd) || !strings.Contains(cmd, "__ht_ok && { rm -f ~/.hauntty/boot.out; nohup "+RemoteBinary+" daemon --foreground --base-dir ~/.hauntty --name infra > ~/.hauntty/boot.out 2>&1 < /dev/null &") {
		t.Errorf("start command: %s", cmd)
	}

	// Without a name the daemon picks one.
	h = newStubHost(t).on("ssh", "daemon --foreground", stubReply{Stdout: boot})
	if _, err := startRemoteDaemon(h.name, RemoteBinary, ""); err != nil {
		t.Fatal(err)
	}
	if cmd := h.remote()[0]; strings.Contains(cmd, "--name") {
		t.Errorf("an unnamed start passed --name: %s", cmd)
	}

	// The daemon started and printed its SID, and the command line that
	// read the boot output still failed: the daemon is there, so its SID is
	// the answer (the forward is then proven with a real request).
	h = newStubHost(t).on("ssh", "daemon --foreground", stubReply{Stdout: boot, Exit: 1})
	if sid, err := startRemoteDaemon(h.name, RemoteBinary, ""); err != nil || sid != "0badc0de" {
		t.Errorf("sid=%q err=%v, want the SID that was printed", sid, err)
	}

	// Nothing started.
	h = newStubHost(t).on("ssh", "daemon --foreground", stubReply{Stderr: "hauntty: /tmp/hauntty on this host is not a regular file owned by this account, so it was not run.\n", Exit: 126})
	if sid, err := startRemoteDaemon(h.name, RemoteBinary, ""); sid != "" || err == nil || !strings.Contains(err.Error(), "not a regular file owned by this account") {
		t.Errorf("sid=%q err=%v, want the guard's refusal", sid, err)
	}
	h = newStubHost(t).on("ssh", "daemon --foreground", stubReply{Stdout: "listen unix: bind: permission denied\n"})
	if sid, err := startRemoteDaemon(h.name, RemoteBinary, ""); sid != "" || err == nil || !strings.Contains(err.Error(), "bind: permission denied") {
		t.Errorf("sid=%q err=%v, want an error that shows what the daemon printed", sid, err)
	}
}

func TestProbeRemote(t *testing.T) {
	out := "  22bb33cc  build   ops@node01 (192.0.2.11)  seq=7  [alive]  cwd=/srv/build  created=2026-12-01T01:00:00Z  idle=1s  running=seq 7 (3m0s)\n" +
		"* 33cc44dd  node01  ops@node01 (192.0.2.11)  seq=40  [alive]  cwd=/home/ops  created=2026-12-01T01:00:00Z  idle=2m\n" +
		"__HAUNTTY_VERSION__\n" + testVersion + "\n"

	h := newStubHost(t).on("ssh", "__HAUNTTY_VERSION__", stubReply{Stdout: out})
	st, err := ProbeRemote(h.name)
	if err != nil {
		t.Fatal(err)
	}
	if st.PrimarySID != "33cc44dd" || st.PrimaryName != "node01" || st.Sessions != 2 || st.BinaryVersion != testVersion || st.DaemonVersion != testVersion {
		t.Errorf("state = %+v", st)
	}
	if len(st.List) != 2 || st.List[0].RunningSeq != 7 || st.List[0].CWD != "/srv/build" || !st.List[1].Primary {
		t.Errorf("sessions = %+v", st.List)
	}
	if cmd := h.remote()[0]; !guarded(cmd) || !strings.HasSuffix(cmd, "__ht list 2>&1; echo __HAUNTTY_VERSION__; __ht version 2>&1; echo __HAUNTTY_VERBOSE__; __ht list -v 2>&1'") {
		t.Errorf("probe command: %s", cmd)
	}

	// The last command of the probe failed but the host answered: the
	// answer is used. A host that could not be reached is an error, never
	// "no daemon".
	h = newStubHost(t).on("ssh", "__HAUNTTY_VERSION__", stubReply{Stdout: out, Exit: 1})
	if st, err := ProbeRemote(h.name); err != nil || st.PrimarySID != "33cc44dd" {
		t.Errorf("answered with exit 1: %+v, %v", st, err)
	}
	h = newStubHost(t).on("ssh", "__HAUNTTY_VERSION__", stubReply{Stderr: "ssh: connect to host node01 port 22: Connection refused\n", Exit: 255})
	if st, err := ProbeRemote(h.name); err == nil || st.PrimarySID != "" {
		t.Errorf("unreachable host: %+v, %v; want an error", st, err)
	}
}

func TestStopRemoteDaemon(t *testing.T) {
	h := newStubHost(t).on("ssh", "__ht kill", stubReply{Stdout: "killed 33cc44dd\n"})
	if err := StopRemoteDaemon(h.name, "33cc44dd"); err != nil {
		t.Fatal(err)
	}
	if cmd := h.remote()[0]; !guarded(cmd) || !strings.Contains(cmd, "__ht kill 33cc44dd --daemon") {
		t.Errorf("stop command: %s", cmd)
	}

	h = newStubHost(t).on("ssh", "__ht kill", stubReply{Stdout: "session 33cc44dd runs seq 12: refused\n", Exit: 1})
	err := StopRemoteDaemon(h.name, "33cc44dd")
	if err == nil || !strings.Contains(err.Error(), "stop daemon 33cc44dd") || !strings.Contains(err.Error(), "runs seq 12: refused") {
		t.Errorf("err = %v, want the failure with what the host printed", err)
	}
}

func TestParsePrimarySID(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      string
		wantErr   bool
		wantNoSes bool
	}{
		{
			name: "primary line with star marker — must skip the marker, not return it",
			input: "* 66ff7700    user@host (192.0.2.17)   seq=5   [alive]  cwd=/home/u  created=2026-06-22T22:31:35Z\n" +
				"  77aa8811    user@host (192.0.2.17)   seq=1   [alive]  cwd=/tmp     created=2026-06-22T22:31:51Z",
			want: "66ff7700",
		},
		{
			// Rows come in no promised order: here the spawned ones are first.
			name: "spawned sessions listed BEFORE the primary — must still pick the primary",
			input: "  11aa22bb  build-a    ops@remote01  seq=9   [alive]\n" +
				"  22bb33cc  deploy       ops@remote01  seq=17  [alive]\n" +
				"* 33cc44dd  remote01   ops@remote01  seq=200 [alive]\n" +
				"  44dd55ee  zone-a     ops@remote01  seq=71  [alive]",
			want: "33cc44dd",
		},
		{
			name:    "spawned-only lines without a primary marker — refuse, never forward a spawned SID",
			input:   "  77aa8811    user@host (192.0.2.17)   seq=1   [alive]  cwd=/tmp  created=2026-06-22T22:31:51Z",
			wantErr: true,
		},
		{
			name:      "no sessions",
			input:     "no active sessions",
			wantErr:   true,
			wantNoSes: true,
		},
		{
			name:      "stale entry is skipped",
			input:     "66ff7700    (stale, removed)",
			wantErr:   true,
			wantNoSes: true,
		},
		{
			name:      "error entry is skipped",
			input:     "66ff7700    (error: connection reset)",
			wantErr:   true,
			wantNoSes: true,
		},
		{
			name: "new-style problem rows are not live sessions",
			input: "66ff7700  [stale: forward dead] the local ssh forward is up, but ...\n" +
				"ab12cd34  [unresponsive] no reply within 5s through host",
			wantErr:   true,
			wantNoSes: true,
		},
		{
			name:  "skip a leading junk line, find the real primary",
			input: "some banner\n* 88119922  user@host  seq=0  [alive]",
			want:  "88119922",
		},
		{
			name:      "bare star marker must never be returned as a SID",
			input:     "* notahexsid  user@host  seq=0  [alive]",
			wantErr:   true,
			wantNoSes: true,
		},
		{
			name:  "empty lines are ignored",
			input: "\n\n* 9922aa33  user@host  seq=2  [alive]\n\n",
			want:  "9922aa33",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePrimarySID(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got SID %q", got)
				}
				if tt.wantNoSes != errors.Is(err, errNoSessions) {
					t.Fatalf("errNoSessions = %v, want %v (err: %v)", errors.Is(err, errNoSessions), tt.wantNoSes, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLooksLikeSID(t *testing.T) {
	valid := []string{"66ff7700", "77aa8811", "00000000", "ffffffff", "9922aa33"}
	for _, s := range valid {
		if !looksLikeSID(s) {
			t.Errorf("looksLikeSID(%q) = false, want true", s)
		}
	}
	invalid := []string{"*", "", "cd32110", "66ff77008", "66FF7700", "g8c2b990", "user@host", "seq=5"}
	for _, s := range invalid {
		if looksLikeSID(s) {
			t.Errorf("looksLikeSID(%q) = true, want false", s)
		}
	}
}

// A host with no local forward is asked for its own daemon state. The remote
// list is produced by the remote BINARY, so the skew line is where a daemon
// older than that binary shows up.
func TestParseRemoteProbe(t *testing.T) {
	out := "  55ee66ff    lib-a             ops@remote01 (198.51.100.32)    seq=3     [alive]  cwd=/home/ops\n" +
		"* 33cc44dd    remote01             ops@remote01 (198.51.100.32)    seq=214   [alive]  cwd=/home/ops\n" +
		"  22bb33cc    deploy                 ops@remote01 (198.51.100.32)    seq=17    [alive]  cwd=/home/ops\n" +
		"__HAUNTTY_VERSION__\n" +
		"hauntty v0.11.4 (8744e49, 2026-08-07T19:07:34Z)\n"
	st := parseRemoteProbe(out)
	if st.PrimarySID != "33cc44dd" || st.PrimaryName != "remote01" || st.Sessions != 3 {
		t.Fatalf("got %+v", st)
	}
	if st.BinaryVersion != "hauntty v0.11.4 (8744e49, 2026-08-07T19:07:34Z)" || st.DaemonVersion != st.BinaryVersion {
		t.Fatalf("versions: %+v", st)
	}

	skew := "  ! daemon runs v0.11.4 (client v0.12.0) — restart to upgrade: hauntty connect x --upgrade\n" +
		"* 33cc44dd    remote01   ops@remote01 (1.2.3.4)  seq=1  [alive]  cwd=/\n" +
		"__HAUNTTY_VERSION__\nhauntty v0.12.0 (04aa066, 2026-10-20T13:10:22Z)\n"
	st = parseRemoteProbe(skew)
	if st.DaemonVersion != "hauntty v0.11.4" || st.BinaryVersion != "hauntty v0.12.0 (04aa066, 2026-10-20T13:10:22Z)" {
		t.Fatalf("skew: %+v", st)
	}

	if len(st.List) != 1 || st.List[0].CWD != "/" || st.List[0].Name != "remote01" || !st.List[0].Primary {
		t.Fatalf("skew list: %+v", st.List)
	}

	// Current format: every session is listed with its cwd (spaces kept)
	// and whether it runs a command — what an upgrade must re-create.
	cur := "* 33cc44dd  infra                 ops@node03 (203.0.113.4)          seq=40    [alive]  cwd=/home/ops/my dir  created=2026-12-01T01:00:00Z  idle=2m\n" +
		"  22bb33cc  ex                    ops@node03 (203.0.113.4)          seq=7     [alive]  cwd=/srv/build   created=2026-12-01T01:00:00Z  idle=1s  running=seq 7 (3m0s)\n" +
		"              last: 2026-12-01 01:02:03 (1m ago)  — make test\n" +
		"  55ee66ff  ops@node03 (203.0.113.4)  seq=1  [alive]  cwd=/tmp\n" +
		"__HAUNTTY_VERSION__\nhauntty v0.11.4 (23a809a, 2026-12-01T02:37:23Z)\n"
	st = parseRemoteProbe(cur)
	if st.Sessions != 3 || len(st.List) != 3 {
		t.Fatalf("current: %+v", st)
	}
	want := []RemoteSession{
		{SID: "33cc44dd", Name: "infra", Primary: true, CWD: "/home/ops/my dir"},
		{SID: "22bb33cc", Name: "ex", CWD: "/srv/build ", RunningSeq: 7}, // a trailing space is part of the path
		{SID: "55ee66ff", CWD: "/tmp"},
	}
	for i, w := range want {
		if st.List[i] != w {
			t.Errorf("session %d = %+v, want %+v", i, st.List[i], w)
		}
	}

	none := "no active sessions\n__HAUNTTY_VERSION__\nhauntty v0.12.0 (04aa066, 2026-10-20T13:10:22Z)\n"
	if st = parseRemoteProbe(none); st.PrimarySID != "" || st.Sessions != 0 {
		t.Fatalf("none: %+v", st)
	}
	if st = parseRemoteProbe("bash: /tmp/hauntty: No such file or directory\n__HAUNTTY_VERSION__\nbash: /tmp/hauntty: No such file or directory\n"); st.PrimarySID != "" || st.BinaryVersion != "" {
		t.Fatalf("missing binary: %+v", st)
	}
}

// The remote `list -v` says whether the daemon was started with
// --resident-inventory, on that daemon's own line. Another daemon's line,
// a session's text and a binary whose list has no -v do not count.
func TestParseRemoteProbeReadsTheResidentInventoryFlag(t *testing.T) {
	list := "* 33cc44dd  infra  ops@node03 (192.0.2.13)  seq=40  [alive]  cwd=/home/ops\n" +
		"__HAUNTTY_VERSION__\nhauntty v0.11.5 (23a809a, 2026-12-06T00:00:00Z)\n"
	for _, c := range []struct {
		name    string
		verbose string
		want    bool
	}{
		{"its daemon line has the word", "  daemon 33cc44dd  v0.11.5  leases=1  orphan-grace=5m0s  resident-inventory\n", true},
		{"its daemon line has not", "  daemon 33cc44dd  v0.11.5  leases=1  orphan-grace=5m0s\n", false},
		{"another daemon's line has it", "  daemon 33cc44dd  v0.11.5  leases=1  orphan-grace=5m0s\n  daemon 44dd55ee  v0.11.5  leases=0  orphan-grace=5m0s  resident-inventory\n", false},
		{"a session's cwd ends in it", "  daemon 33cc44dd  v0.11.5  leases=1  orphan-grace=5m0s\n* 33cc44dd  infra  ops@node03  seq=40  [alive]  cwd=/srv/daemon 33cc44dd resident-inventory\n", false},
		{"a binary with no list -v", "Error: unknown shorthand flag: 'v' in -v\n", false},
	} {
		st := parseRemoteProbe(list + "__HAUNTTY_VERBOSE__\n" + c.verbose)
		if st.PrimarySID != "33cc44dd" || st.ResidentInventory != c.want {
			t.Errorf("%s: %+v, want resident %v", c.name, st, c.want)
		}
	}
	if st := parseRemoteProbe(list); st.ResidentInventory {
		t.Errorf("no verbose part: %+v", st)
	}
}

// What a host prints is input. A line that ends right after "daemon runs "
// carries no version: it must leave the daemon's version unknown, and must
// not take the client down (an index out of range).
func TestParseRemoteProbeSurvivesASkewLineWithNoVersion(t *testing.T) {
	for _, out := range []string{
		"  ! daemon runs \n* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/\n__HAUNTTY_VERSION__\nhauntty v0.12.0 (04aa066, 2026-10-20T13:10:22Z)\n",
		"daemon runs \t \nno active sessions\n__HAUNTTY_VERSION__\n",
		"x daemon runs ",
	} {
		st := parseRemoteProbe(out)
		if strings.HasPrefix(st.DaemonVersion, "hauntty ") && st.DaemonVersion != st.BinaryVersion {
			t.Errorf("parseRemoteProbe(%q): daemon version %q read from a line that names none", out, st.DaemonVersion)
		}
	}
	st := parseRemoteProbe("  ! daemon runs \n* 33cc44dd  node01  ops@node01  seq=1  [alive]  cwd=/\n__HAUNTTY_VERSION__\nhauntty v0.12.0 (04aa066, 2026-10-20T13:10:22Z)\n")
	if st.PrimarySID != "33cc44dd" || st.DaemonVersion != st.BinaryVersion || st.BinaryVersion == "" {
		t.Errorf("the rest of the probe was not read: %+v", st)
	}
}

// The rows that stand for a socket with no daemon behind it are told from
// sessions by a marker after the SID. The same words in a session's working
// directory are part of a directory name: read as a marker there, they made
// the primary invisible (and connect would have started a second daemon
// beside it) and dropped a spawned session from the list an upgrade re-creates.
func TestAProblemMarkerInAWorkingDirectoryIsADirectoryName(t *testing.T) {
	for _, cwd := range []string{"/srv/backup (stale)", "/tmp/(error: disk)", "/data/[stale: 2026]", "/x/[unresponsive]"} {
		list := "* 33cc44dd  node01                ops@node01 (192.0.2.11)              seq=40    [alive]  cwd=" + cwd + "  created=2026-12-01T01:00:00Z  idle=2m\n" +
			"  22bb33cc  build                 ops@node01 (192.0.2.11)              seq=7     [alive]  cwd=" + cwd + "  created=2026-12-01T01:00:00Z  idle=1s\n"
		if sid, err := parsePrimarySID(list); err != nil || sid != "33cc44dd" {
			t.Errorf("cwd %q: parsePrimarySID = %q, %v; want the primary", cwd, sid, err)
		}
		st := parseRemoteProbe(list + "__HAUNTTY_VERSION__\nhauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)\n")
		if st.Sessions != 2 || len(st.List) != 2 || st.List[1].SID != "22bb33cc" || st.List[1].CWD != cwd {
			t.Errorf("cwd %q: probe = %+v, want both sessions with their directory", cwd, st)
		}
	}
	// The rows the markers are for are still not sessions.
	problems := "66ff7700    (stale, removed)\n" +
		"ab12cd34    (error: connection reset)\n" +
		"22bb33cc    [stale: forward dead] the local ssh forward is up, but nothing answers\n" +
		"44dd55ee    [unresponsive] no reply within 5s through node01\n"
	if sid, err := parsePrimarySID(problems); sid != "" || !errors.Is(err, errNoSessions) {
		t.Errorf("problem rows: %q, %v; want no sessions", sid, err)
	}
	if st := parseRemoteProbe(problems + "__HAUNTTY_VERSION__\n"); st.Sessions != 0 || len(st.List) != 0 {
		t.Errorf("problem rows counted as sessions: %+v", st)
	}
}

// The daemon must start under /bin/sh: a login shell that is zsh (macOS)
// would start it at nice 5 through BG_NICE, and everything it runs with it.
func TestDaemonStartsUnderBinSh(t *testing.T) {
	c := daemonStartCmd("/tmp/hauntty", " --name infra")
	if !strings.HasPrefix(c, "/bin/sh -c '") || !strings.Contains(c, "nohup /tmp/hauntty daemon --foreground") || !strings.Contains(c, "--name infra") {
		t.Fatalf("unexpected start command: %s", c)
	}
	// A daemon's flags are fixed text after the name, and carry no quote
	// that could end the /bin/sh -c '…' the line is wrapped in.
	args := DaemonFlags{ResidentInventory: true}.args()
	c = daemonStartCmd("/tmp/hauntty", " --name infra"+args)
	if args != " --resident-inventory" || strings.ContainsAny(args, "'\"$`\\;&|") || !strings.Contains(c, "--base-dir ~/.hauntty --name infra --resident-inventory > ~/.hauntty/boot.out") {
		t.Fatalf("start command with the resident inventory: args %q, line %s", args, c)
	}
}

// The remote stop must pass --daemon (kill refuses a primary while other
// sessions live, which is the very host an upgrade re-creates sessions on),
// and fall back to the plain form for a binary that predates the flag.
func TestStopRemoteDaemonCmd(t *testing.T) {
	got := stopRemoteDaemonCmd("abc123")
	want := "__ht kill abc123 --daemon 2>&1 || __ht kill abc123 2>&1"
	if !strings.HasPrefix(got, "/bin/sh -c '") || !strings.HasSuffix(got, want+"'") {
		t.Errorf("stop command = %q, want the guarded form of %q", got, want)
	}
}

func TestDaemonStartIsGuardedAndKeepsItsOutputInTheStateDir(t *testing.T) {
	home := privateDir(t)
	bin := filepath.Join(home, "hauntty")
	writeScript(t, bin, `echo "HAUNTTY_SID=0a1b2c3d"; echo "args:$*"`)

	out, errOut, rc := runAsLoginShell(t, home, daemonStartCmd(bin, " --name infra"))
	if rc != 0 || !strings.Contains(out, "HAUNTTY_SID=0a1b2c3d") || !strings.Contains(out, "--name infra") {
		t.Fatalf("start: out=%q stderr=%q rc=%d", out, errOut, rc)
	}
	state := filepath.Join(home, ".hauntty")
	if fi, err := os.Stat(state); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state dir: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(state, "boot.out")); err != nil {
		t.Errorf("boot output is not in the state dir: %v", err)
	}

	link := filepath.Join(home, "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	if out, errOut, rc := runAsLoginShell(t, home, daemonStartCmd(link, "")); rc != 126 || out != "" || !strings.Contains(errOut, "was not run") {
		t.Errorf("start through a symlink: out=%q stderr=%q rc=%d", out, errOut, rc)
	}
}
