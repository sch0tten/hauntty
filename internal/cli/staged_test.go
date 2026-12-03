package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/sshx"
	"github.com/sch0tten/hauntty/internal/testenv"
)

func TestStageDecision(t *testing.T) {
	client := "hauntty v0.11.4 (abc1234, 2026-12-01T00:00:00Z)"
	cases := []struct {
		daemon string
		want   bool
	}{
		{"hauntty v0.10.0 (d7d9dd2, 2026-11-15T20:22:59Z)", true},
		{client, false},
		{"hauntty v0.11.4 (abc1234, 2026-12-02T00:00:00Z)", false}, // rebuilt same commit
		{"hauntty v0.12.0 (fff0000, 2027-01-01T00:00:00Z)", false}, // newer daemon
		{"", false},
	}
	for _, c := range cases {
		if got, why := stageDecision(c.daemon, client); got != c.want {
			t.Errorf("stageDecision(%q) = %v (%s), want %v", c.daemon, got, why, c.want)
		}
	}
	if got, _ := stageDecision("hauntty v0.10.0 (d7d9dd2, x)", "hauntty dev"); got {
		t.Error("a dev client must never stage")
	}
}

func TestRemotePlatformAndStagedName(t *testing.T) {
	for in, want := range map[string]string{"Linux x86_64": "linux/amd64", "Linux aarch64": "linux/arm64", "Darwin arm64": "darwin/arm64"} {
		goos, goarch, err := remotePlatform(in)
		if err != nil || goos+"/"+goarch != want {
			t.Errorf("remotePlatform(%q) = %s/%s %v", in, goos, goarch, err)
		}
	}
	if _, _, err := remotePlatform("SunOS sparc"); err == nil {
		t.Error("unknown platform accepted")
	}
	n := stagedName("1000", "v0.11.4-3-gabc/../x", strings.Repeat("ab", 32))
	if n != "/tmp/hauntty-staged-1000-v0.11.4-3-gabc_.._x-abababab" {
		t.Errorf("stagedName = %q", n)
	}
	// Never the paths a running daemon or a guest deploy owns.
	if strings.HasPrefix("/tmp/hauntty", stagedDirPrefix) || n == sshx.RemoteBinary || strings.HasPrefix(n, "/tmp/hauntty-agent") {
		t.Error("staged path collides with connect's or guest deploy's")
	}
}

func TestParseStagedProbe(t *testing.T) {
	sum := strings.Repeat("c", 64)
	uname, uid, have, err := parseStagedProbe([]string{"Linux x86_64", "1000", sum + "  /tmp/hauntty", "garbage"})
	if err != nil || uname != "Linux x86_64" || uid != "1000" || have[sum] != "/tmp/hauntty" || len(have) != 1 {
		t.Errorf("probe = %q %q %v %v", uname, uid, have, err)
	}
	if _, _, _, err := parseStagedProbe([]string{"Linux"}); err == nil {
		t.Error("short probe accepted")
	}
}

func TestStagedCommandGuards(t *testing.T) {
	c := stagedCommand(&protocol.StagedInfo{Path: "/tmp/hauntty-staged-1000-v-x", SHA256: "deadbeef"}, "kernel --self --json")
	for _, want := range []string{`[ ! -O "$p" ]`, `[ -L "$p" ]`, `'deadbeef'`, "exit 97", `HAUNTTY_GUEST_PARALLEL= "$p" kernel --self --json`, "HAUNTTY_JSON_PRETTY=0"} {
		if !strings.Contains(c, want) {
			t.Errorf("staged command lacks %q: %s", want, c)
		}
	}
}

// stagingDaemon is a fake daemon that answers the staging exchange: the
// probe, a push, and the guarded run of the staged binary.
type stagingDaemon struct {
	version string // list's daemon_version ("" = a build at stagedMinDaemon)
	execs   int
	mu      sync.Mutex
	files   map[string]string // path -> sha256
	outputs map[int][]string
	seq     int
	pushes  int
	runOut  string
}

func (d *stagingDaemon) serve(t *testing.T) string {
	dir := testenv.ShortDir(t)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				enc, dec := protocol.NewEncoder(c), protocol.NewDecoder(c)
				for {
					var req protocol.Request
					if dec.Decode(&req) != nil {
						return
					}
					d.mu.Lock()
					switch req.Op {
					case protocol.OpList:
						enc.Encode(&protocol.Response{Op: protocol.OpSessions, DaemonVersion: orStr(d.version, "hauntty v0.10.0 (d7d9dd2, 2026-11-15T20:22:59Z)")})
					case protocol.OpExec:
						d.execs++
						d.seq++
						var out []string
						rc := 0
						switch {
						case req.Cmd == stagedProbe:
							out = []string{"Linux x86_64", "1000"}
							for p, sum := range d.files {
								out = append(out, sum+"  "+p)
							}
						case strings.HasPrefix(req.Cmd, "p="):
							if !req.Subshell || req.IfBusy != "fail" {
								out, rc = []string{"must run as a subshell that refuses a busy session"}, 1
							} else {
								out = []string{d.runOut}
							}
						}
						d.outputs[d.seq] = out
						enc.Encode(&protocol.Response{Op: protocol.OpAck, Seq: d.seq})
						enc.Encode(&protocol.Response{Op: protocol.OpDone, Seq: d.seq, RC: &rc, StdoutLines: len(out)})
					case protocol.OpRead:
						enc.Encode(&protocol.Response{Op: protocol.OpData, DataLines: d.outputs[req.Seq]})
					case protocol.OpPush:
						d.pushes++
						sum := sha256.Sum256(req.Data)
						h := hex.EncodeToString(sum[:])
						d.files[req.Path] = h
						enc.Encode(&protocol.Response{Op: protocol.OpOK, File: &protocol.FileInfo{Path: req.Path, Size: int64(len(req.Data)), Mode: req.Mode, SHA256: h}})
					default:
						enc.Encode(&protocol.Response{Op: protocol.OpError, Error: "unknown op"})
					}
					d.mu.Unlock()
				}
			}(c)
		}
	}()
	return sock
}

func TestRunStagedPushesOnceThenReuses(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "hauntty-linux-amd64")
	os.WriteFile(bin, []byte("#!/bin/sh\necho fake\n"), 0o755)
	sum := sha256.Sum256([]byte("#!/bin/sh\necho fake\n"))
	digest := hex.EncodeToString(sum[:])
	saved := localBinary
	localBinary = func(goos, goarch string) (string, string, error) {
		if goos != "linux" || goarch != "amd64" {
			return "", "", fmt.Errorf("unexpected platform %s/%s", goos, goarch)
		}
		return bin, digest, nil
	}
	t.Cleanup(func() { localBinary = saved })

	d := &stagingDaemon{files: map[string]string{}, outputs: map[int][]string{}, runOut: `{"hostname":"node03"}`}
	sock := d.serve(t)

	out, info, err := runStaged(sock, "aaaa1111", "inventory --self --json", 0)
	if err != nil {
		t.Fatal(err)
	}
	if out != `{"hostname":"node03"}` || !info.Pushed || !strings.HasPrefix(info.Path, "/tmp/hauntty-staged-1000-") || info.SHA256 != digest {
		t.Fatalf("first run: out=%q info=%+v", out, info)
	}
	// Second run: the digest is already there — no bytes move.
	_, info2, err := runStaged(sock, "aaaa1111", "inventory --self --json", 0)
	if err != nil || info2.Pushed || info2.Path != info.Path || d.pushes != 1 {
		t.Errorf("second run re-pushed: %+v pushes=%d err=%v", info2, d.pushes, err)
	}
	// /tmp/hauntty is never reused, even when it is this
	// build — another agent's connect can mv -f a different binary over it
	// between the check and the run. Stage to the staged path instead.
	d2 := &stagingDaemon{files: map[string]string{"/tmp/hauntty": digest}, outputs: map[int][]string{}, runOut: "{}"}
	_, info3, err := runStaged(d2.serve(t), "aaaa1111", "kernel --self --json", 0)
	if err != nil || !strings.HasPrefix(info3.Path, stagedDirPrefix) || !info3.Pushed || d2.pushes != 1 {
		t.Errorf("connect's /tmp/hauntty must not be reused: %+v err=%v", info3, err)
	}

	// A daemon below stagedMinDaemon queues instead of refusing a busy
	// shell (and an older one lacks subshell exec): nothing is probed,
	// pushed or run through it.
	for _, old := range []string{"hauntty v0.9.3 (aaaaaaa, 2026-10-01T00:00:00Z)", "hauntty v0.7.1 (bbbbbbb, x)", "hauntty dev"} {
		d3 := &stagingDaemon{version: old, files: map[string]string{}, outputs: map[int][]string{}}
		_, _, err = runStaged(d3.serve(t), "aaaa1111", "kernel --self --json", 0)
		var ce *codedError
		if !errors.As(err, &ce) || ce.Code != "daemon_too_old" || d3.execs != 0 || d3.pushes != 0 {
			t.Errorf("%s: err=%v execs=%d pushes=%d", old, err, d3.execs, d3.pushes)
		}
	}
}

func TestStagingSupported(t *testing.T) {
	for v, want := range map[string]bool{
		"hauntty v0.10.0 (d7d9dd2, x)":      true,
		"hauntty v0.10.0-7-gf28ad20 (f, x)": true,
		"hauntty v0.11.0 (c, x)":            true,
		"hauntty v1.0.0 (c, x)":             true,
		"hauntty v0.9.9 (c, x)":             false,
		"hauntty v0.7.2 (c, x)":             false,
		"":                                  false,
		"hauntty dev":                       false,
	} {
		if got, why := stagingSupported(v); got != want {
			t.Errorf("stagingSupported(%q) = %v (%s), want %v", v, got, why, want)
		}
	}
}

// The guard's -O and sha256sum followed symlinks, so a
// symlink planted at the staged path could be swapped between check and run.
func TestStagedCommandRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	body := "#!/bin/sh\necho ran\n"
	os.WriteFile(real, []byte(body), 0o755)
	sum := sha256.Sum256([]byte(body))
	link := filepath.Join(dir, "hauntty-staged-link")
	os.Symlink(real, link)
	run := func(p string) (string, int) {
		out, err := exec.Command("/bin/sh", "-c", stagedCommand(&protocol.StagedInfo{Path: p, SHA256: hex.EncodeToString(sum[:])}, "x")).CombinedOutput()
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		return string(out), 0
	}
	if out, rc := run(real); rc != 0 || !strings.Contains(out, "ran") {
		t.Errorf("own regular file: rc=%d %s", rc, out)
	}
	if out, rc := run(link); rc != stagedBadDigestRC || strings.Contains(out, "ran") {
		t.Errorf("symlink must be refused with %d: rc=%d %s", stagedBadDigestRC, rc, out)
	}
	if !strings.Contains(stagedProbe, `[ ! -L "$f" ]`) || strings.Contains(stagedProbe, "/tmp/hauntty ") {
		t.Errorf("probe must skip symlinks and never offer /tmp/hauntty: %s", stagedProbe)
	}
}

// A hauntty-<os>-<arch> beside the client is staged on a host only if it is
// this client's build, and that is read from the binary's bytes: release
// builds use -trimpath, which leaves the linker flags out of the build info.
func TestCheckBuildStamp(t *testing.T) {
	sv, sc, sd := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = sv, sc, sd })
	Version, Commit, BuildDate = "v0.11.4", "abc1234", "2026-12-01T00:00:00Z"

	mine := stampOf("v0.11.4", "abc1234", "2026-12-01T00:00:00Z")
	pad := strings.Repeat("\x00code\x7f", 50)
	bin := func(stamps ...string) []byte { return []byte(pad + strings.Join(stamps, pad) + pad) }

	if err := checkBuildStamp("hauntty-linux-amd64", bin(mine), mine); err != nil {
		t.Errorf("the same build is refused: %v", err)
	}
	other := stampOf("v0.11.4", "abc1234", "2026-12-02T00:00:00Z")
	err := checkBuildStamp("hauntty-linux-amd64", bin(other), mine)
	var ce *codedError
	if !errors.As(err, &ce) || ce.Code != "stale_cross_binary" || !strings.Contains(ce.Msg, "2026-12-02T00:00:00Z") || !strings.Contains(ce.Hint, "make build-all") {
		t.Errorf("another build is accepted, or the refusal does not name it: %v", err)
	}
	// A version that only begins like this client's is another build.
	if err := checkBuildStamp("x", bin(stampOf("v0.11.41", "abc1234", "2026-12-01T00:00:00Z")), mine); err == nil {
		t.Error("v0.11.41 passed for v0.11.4")
	}
	if err := checkBuildStamp("x", bin(), mine); err == nil || !strings.Contains(err.Error(), "carries no build stamp") {
		t.Errorf("a binary with no stamp passed for a stamped client: %v", err)
	}
	// A client built without the Makefile has no stamp: it takes only a
	// binary that has none either.
	if err := checkBuildStamp("x", bin(), ""); err != nil {
		t.Errorf("no stamp on either side: %v", err)
	}
	if err := checkBuildStamp("x", bin(mine), ""); err == nil {
		t.Error("a stamped binary passed for a client with no stamp")
	}
	// The opening words alone, or a stamp cut short, are not a stamp.
	if _, _, _, ok := findStamp([]byte(pad + "hauntty|build|" + pad + "hauntty|build|v1|c|")); ok {
		t.Error("a fragment was read as a stamp")
	}
	if v, c, d, ok := findStamp(bin("hauntty|build|", mine)); !ok || v != "v0.11.4" || c != "abc1234" || d != "2026-12-01T00:00:00Z" {
		t.Errorf("findStamp = %q %q %q %v", v, c, d, ok)
	}

	// The real reader, on a real binary: this test binary has no stamp.
	self, _ := os.Executable()
	sb := BuildStamp
	t.Cleanup(func() { BuildStamp = sb })
	BuildStamp = ""
	if err := verifyBuildStamp(self); err != nil {
		t.Errorf("a test binary against a client with no stamp: %v", err)
	}
	BuildStamp = mine
	if err := verifyBuildStamp(self); err == nil {
		t.Error("a binary with no stamp passed for a stamped client")
	}
}

// The check above is only worth something if the binaries the Makefile makes
// carry the stamp. tools/ci/reproducible.sh builds them with the real flags
// and then runs this test against them; without its two variables there is
// nothing to check and the test says so.
func TestMakeArtifactsCarryTheStampOfTheirBuild(t *testing.T) {
	dir, stamp := os.Getenv("HAUNTTY_ARTIFACT_DIR"), os.Getenv("HAUNTTY_ARTIFACT_STAMP")
	if dir == "" || stamp == "" {
		t.Skip("run by tools/ci/reproducible.sh (make check-reproducible) against the binaries it builds")
	}
	v, c, d, ok := findStamp([]byte(stamp))
	if !ok || stampOf(v, c, d) != stamp {
		t.Fatalf("the Makefile's stamp %q is not in the form this client reads", stamp)
	}
	for _, name := range []string{"hauntty", "hauntty-linux-amd64", "hauntty-linux-arm64", "hauntty-darwin-arm64"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkBuildStamp(name, data, stamp); err != nil {
			t.Errorf("%s, built by the Makefile, is refused by a client of the same build: %v", name, err)
		}
		if err := checkBuildStamp(name, data, stampOf(v+"-other", c, d)); err == nil {
			t.Errorf("%s is accepted by a client of another build", name)
		}
		if gv, gc, gd, ok := findStamp(data); !ok || gv != v || gc != c || gd != d {
			t.Errorf("%s: the stamp read from it is %q %q %q (%v), want %q %q %q", name, gv, gc, gd, ok, v, c, d)
		}
	}
}
