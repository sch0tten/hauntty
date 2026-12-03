package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sch0tten/hauntty/internal/daemon"
	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// Rules that are easy to break by adding one ordinary-looking line, so the
// source of all five packages is checked for them:
//
//   - The client reaches a daemon only through protocol.DialDaemon, which
//     checks who owns the socket. A bare net.Dial("unix", …) skips that.
//   - The daemon runs external commands only through commandContext, which
//     bounds how long it waits for their output. A bare exec.CommandContext
//     can block a census forever behind a descendant of sudo or su.
//     The one process started without it is a session's shell, which lives
//     as long as the session does.
//   - A signal to a process, the list of processes one is chosen from, and
//     the removal or renaming of a file go through internal/osguard, which
//     confines a test binary to what its own run created (testenv.Main
//     turns that on). A direct syscall.Kill or os.Remove would act on the
//     machine the tests run on if the code around it were wrong.
//   - A daemon socket's well-known name is built only by protocol.SocketPath
//     and SocketGlob, from protocol.SocketDir, and the client's state
//     directory only by stateDir. That is what lets a test run point both
//     somewhere private: a path spelled out in one more place would be the
//     operator's real /tmp or ~/.hauntty again, live sessions included.
func TestSourceInvariants(t *testing.T) {
	const (
		cliDir      = "."
		daemonDir   = "../daemon"
		protocolDir = "../protocol"
		sshxDir     = "../sshx"
		censusDir   = "../census"
	)
	all := []string{cliDir, daemonDir, protocolDir, sshxDir, censusDir}
	rules := []struct {
		dirs    []string
		tests   bool                // the rule holds in _test.go files as well
		banned  []string            // substrings of a code line
		allowed map[string]bool     // dir/file where the banned form is the implementation
		except  map[string][]string // dir/file → literals that contain a banned form and are something else
		why     string
	}{
		{
			dirs:   []string{cliDir, sshxDir, censusDir},
			banned: []string{`net.Dial("unix"`, `net.DialTimeout("unix"`},
			why:    "dial a daemon with protocol.DialDaemon / DialDaemonTimeout (socket owner check)",
		},
		{
			dirs:    []string{daemonDir},
			banned:  []string{"exec.CommandContext("},
			allowed: map[string]bool{"../daemon/subproc.go": true},
			why:     "run external commands with commandContext (bounded wait)",
		},
		{
			dirs:    []string{daemonDir},
			banned:  []string{"exec.Command("},
			allowed: map[string]bool{"../daemon/shell.go": true}, // the session's shell: it has no deadline
			why:     "run external commands with commandContext (bounded wait)",
		},
		{
			dirs:   all,
			tests:  true,
			banned: []string{"syscall.Kill(", "unix.Kill(", "os.FindProcess(", "syscall.Tgkill(", "unix.Tgkill("},
			why:    "signal a process with osguard.Signal / SignalGroup (a test run can then reach only what it started)",
		},
		{
			dirs:   all,
			banned: []string{"os.Remove(", "os.RemoveAll(", "os.Rename("},
			why:    "remove and rename with osguard.Remove / RemoveAll / Rename (a test run can then reach only its own directory)",
		},
		{
			dirs:   all,
			tests:  true,
			banned: []string{`ReadDir("/proc")`, "SysctlKinfoProcSlice(", "AllProcs(", `Glob("/proc/`},
			allowed: map[string]bool{
				// Read-only walks that choose nothing to signal: the
				// descendants of one session's shell, the holder of a
				// listening socket, whether a qemu process runs at all.
				"../daemon/procmon_darwin.go":   true,
				"../daemon/inv_ports_procfs.go": true,
				"../daemon/libvirt.go":          true,
			},
			why: "list processes to act on with osguard.Processes (a test run then sees only its own)",
		},
		{
			dirs:   all,
			tests:  true,
			banned: []string{"osguard.Confine("},
			why:    "only testenv confines a test binary",
		},
		{
			dirs:   all,
			banned: []string{`"/tmp/hauntty-`},
			except: map[string][]string{
				// Paths on the other end of a link, none of them a socket:
				// inside a guest, and on the host a client connects to.
				"../daemon/guest.go": {`"/tmp/hauntty-agent"`},
				"staged.go":          {`"/tmp/hauntty-staged-"`},
				"../sshx/deploy.go":  {`"/tmp/hauntty-stage."`},
			},
			why: "name a daemon socket with protocol.SocketPath / SocketGlob (they follow protocol.SocketDir)",
		},
		{
			dirs:   all,
			tests:  true,
			banned: []string{`"/tmp/hauntty-" +`, `"/tmp/hauntty-%s.sock"`, `"/tmp/hauntty-*.sock"`},
			why:    "name a daemon socket with protocol.SocketPath / SocketGlob (they follow protocol.SocketDir)",
		},
		{
			dirs:    all,
			banned:  []string{"SocketDir ="},
			allowed: map[string]bool{"../protocol/socket.go": true},
			why:     "only a test's TestMain redirects protocol.SocketDir (testenv.Main)",
		},
		{
			dirs:    []string{cliDir, sshxDir, protocolDir, censusDir},
			banned:  []string{`".hauntty"`},
			allowed: map[string]bool{"paths.go": true},
			why:     "the client's state directory is stateDir() (paths.go)",
		},
		{
			dirs:    []string{daemonDir},
			banned:  []string{`".hauntty"`},
			allowed: map[string]bool{"../daemon/daemon.go": true},
			why:     "a daemon's records live under its BaseDir (DefaultBaseDir is the one default)",
		},
		{
			dirs:   all,
			tests:  true,
			banned: []string{`os.MkdirTemp("/tmp"`, `os.CreateTemp("/tmp"`},
			why:    "a test's short-path scratch directory is testenv.ShortDir (inside the run's private root)",
		},
	}
	for _, r := range rules {
		for _, dir := range r.dirs {
			files, err := filepath.Glob(filepath.Join(dir, "*.go"))
			if err != nil || len(files) == 0 {
				t.Fatalf("no Go files in %s: %v", dir, err)
			}
			for _, f := range files {
				if f == "invariants_test.go" || r.allowed[f] {
					continue
				}
				if strings.HasSuffix(f, "_test.go") && !r.tests {
					continue
				}
				src, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				for i, line := range strings.Split(string(src), "\n") {
					if strings.HasPrefix(strings.TrimSpace(line), "//") {
						continue
					}
					for _, lit := range r.except[f] {
						line = strings.ReplaceAll(line, lit, "")
					}
					for _, b := range r.banned {
						if strings.Contains(line, b) {
							t.Errorf("%s:%d uses %s: %s", f, i+1, b, r.why)
						}
					}
				}
			}
		}
	}

	// Every package's tests run inside testenv's private root. A package
	// whose TestMain is missing would run its tests against the real /tmp
	// and $HOME without any test failing, so the wiring itself is checked,
	// and so is what it gives this test binary.
	for _, dir := range all {
		src, err := os.ReadFile(filepath.Join(dir, "main_test.go"))
		if err != nil {
			t.Errorf("%s has no main_test.go: %v", dir, err)
			continue
		}
		if !strings.Contains(string(src), "func TestMain(m *testing.M)") || !strings.Contains(string(src), "testenv.Main(m, &") {
			t.Errorf("%s/main_test.go does not hand its TestMain to testenv.Main", dir)
		}
	}
	// The confinement is turned on where every test binary passes, and the
	// seam itself is the only code with the calls it guards.
	if src, err := os.ReadFile("../testenv/testenv.go"); err != nil || !strings.Contains(string(src), "osguard.Confine(root)") {
		t.Errorf("testenv does not confine the test binary through osguard (%v)", err)
	}
	if src, err := os.ReadFile("../osguard/osguard.go"); err != nil || !strings.Contains(string(src), "syscall.Kill(pid, sig)") || !strings.Contains(string(src), "os.RemoveAll(path)") {
		t.Errorf("internal/osguard is not where signals and removals are made (%v)", err)
	}
	root := testenv.Root()
	if root == "" || protocol.SocketDir == protocol.DefaultSocketDir || !strings.HasPrefix(protocol.SocketPath("22bb33cc"), root+string(filepath.Separator)) {
		t.Errorf("the socket directory is not private to this run: root=%q SocketDir=%q", root, protocol.SocketDir)
	}
	if dir, err := stateDir(); err != nil || !strings.HasPrefix(dir, root+string(filepath.Separator)) {
		t.Errorf("the client state directory is not private to this run: %q (%v)", dir, err)
	}
	if base := daemon.DefaultBaseDir(); !strings.HasPrefix(base, root+string(filepath.Separator)) || daemonCmd.Flags().Lookup("base-dir").Value.String() != base {
		t.Errorf("a daemon's default base directory is not private to this run: %q (--base-dir default %q)", base, daemonCmd.Flags().Lookup("base-dir").Value.String())
	}
	// The far end of a link is a production daemon's own socket, whatever
	// this process uses: the name every release has listened on.
	if got := protocol.DaemonSocketPath("/home/ops/.hauntty", "22bb33cc"); got != "/home/ops/.hauntty/22bb33cc/hauntty.sock" {
		t.Errorf("DaemonSocketPath = %q", got)
	}
}
