package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"reflect"

	"github.com/sch0tten/hauntty/internal/protocol"
	"github.com/sch0tten/hauntty/internal/testenv"
)

// runTrustSh runs GuestTrustFuncs(digests) followed by body under /bin/sh.
func runTrustSh(t *testing.T, digests []string, body string) (string, int) {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", GuestTrustFuncs(digests)+body).CombinedOutput()
	rc := 0
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		rc = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("sh: %v", err)
	}
	return strings.TrimSpace(string(out)), rc
}

func writeExe(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// A guest user can create /tmp/hauntty, and whatever the hypervisor runs
// over the agent runs as root. Only a vouched-for digest or a root-only
// file may run; a planted file, a symlink, or a file swapped after the check
// never does.
func TestGuestTrustRule(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	good := filepath.Join(dir, "good")
	goodSum := writeExe(t, good, "#!/bin/sh\necho ran-good \"$@\"\n")
	planted := filepath.Join(dir, "planted")
	writeExe(t, planted, "#!/bin/sh\ntouch "+marker+"\n")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	digests := []string{goodSum, "not-a-digest; touch " + marker}

	// Classification.
	if out, rc := runTrustSh(t, digests, `__ht_trust `+shellQuote(good)); rc != 0 || out != "digest "+goodSum {
		t.Errorf("vouched-for file: %q rc=%d", out, rc)
	}
	if out, rc := runTrustSh(t, digests, `__ht_trust `+shellQuote(planted)); rc == 0 || !strings.HasPrefix(out, "untrusted ") {
		t.Errorf("planted user file must be untrusted: %q rc=%d", out, rc)
	}
	if out, rc := runTrustSh(t, digests, `__ht_trust `+shellQuote(link)); rc == 0 || out != "" {
		t.Errorf("a symlink is never a candidate: %q rc=%d", out, rc)
	}
	// The system shell is root-owned, not writable by others, in root-owned
	// directories. /bin/sh itself is a symlink on Debian and Ubuntu (to dash,
	// often through /bin -> usr/bin), and the rule refuses symlinks, so the
	// fixture is the file the name resolves to.
	if os.Geteuid() != 0 {
		sh, err := filepath.EvalSymlinks("/bin/sh")
		if err != nil {
			t.Fatal(err)
		}
		if out, rc := runTrustSh(t, nil, `__ht_trust `+shellQuote(sh)); rc != 0 || !strings.HasPrefix(out, "root ") {
			t.Errorf("%s should classify root-only: %q rc=%d", sh, out, rc)
		}
		if sh != "/bin/sh" {
			if out, rc := runTrustSh(t, nil, `__ht_trust /bin/sh`); rc == 0 || out != "" {
				t.Errorf("/bin/sh is a symlink here and must not be a candidate: %q rc=%d", out, rc)
			}
		}
	}

	// Running: a vouched-for file runs from a private copy, with its args.
	if out, rc := runTrustSh(t, digests, `__ht_run `+shellQuote(good)+` digest - --json`); rc != 0 || out != "ran-good --json" {
		t.Errorf("digest run: %q rc=%d", out, rc)
	}
	// Swapped after the check: refused (125), the new bytes never run.
	if out, rc := runTrustSh(t, digests, `__ht_run `+shellQuote(planted)+` digest -`); rc != 125 {
		t.Errorf("swapped file: %q rc=%d, want 125", out, rc)
	}
	// A user file claimed "root" is re-checked at run time and refused.
	if _, rc := runTrustSh(t, digests, `__ht_run `+shellQuote(planted)+` root -`); rc != 125 {
		t.Errorf("non-root file run as root kind: rc=%d, want 125", rc)
	}
	if _, rc := runTrustSh(t, digests, `__ht_run `+shellQuote(planted)+` untrusted -`); rc != 125 {
		t.Errorf("untrusted kind: rc=%d, want 125", rc)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("an untrusted binary (or an injected digest) was executed")
	}
}

func TestPickGuestHauntty(t *testing.T) {
	self := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	out := "untrusted " + other + " /tmp/hauntty\nroot " + other + " /usr/local/bin/hauntty\ndigest " + self + " /tmp/hauntty-agent\n"
	if b := pickGuestHauntty(out, self); b == nil || b.Path != "/tmp/hauntty-agent" || !b.Current || b.Trust != protocol.TrustDigest {
		t.Errorf("current build must win: %+v", b)
	}
	if b := pickGuestHauntty("untrusted "+self+" /tmp/hauntty\nroot "+other+" /usr/local/bin/hauntty\n", self); b == nil || b.Path != "/usr/local/bin/hauntty" || b.Trust != protocol.TrustRoot {
		t.Errorf("a planted file with the right digest is untrusted only if the probe said so; trusted one first: %+v", b)
	}
	if b := pickGuestHauntty("untrusted "+self+" /tmp/hauntty\n", self); b == nil || b.Trust != protocol.TrustUntrusted || b.Current {
		t.Errorf("untrusted-only: %+v", b)
	}
	if b := pickGuestHauntty("", self); b != nil {
		t.Errorf("nothing: %+v", b)
	}
	// An untrusted candidate never becomes a runnable command.
	cmd := GuestBinCommand([]string{self}, &protocol.GuestBin{Path: "/tmp/x", Trust: "weird"}, "version")
	if !strings.Contains(cmd, "__ht_run '/tmp/x' untrusted - version") {
		t.Errorf("unknown trust must run as untrusted (refused): %s", cmd)
	}
}

// The private copy was a plain `cp` after a check
// made in another RPC, so a guest user who swapped the file for a FIFO made
// root's cp block forever (or, for a device, fill /tmp). The read is now an
// fd that must be a regular file, capped, and killed after __ht_cpto seconds.
func TestGuestTrustCopyIsBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := exec.Command("mkfifo", fifo).Run(); err != nil {
		t.Skip("mkfifo:", err)
	}
	dst := filepath.Join(dir, "copy")
	start := time.Now()
	if out, rc := runTrustSh(t, nil, `__ht_cpto=1; __ht_read `+shellQuote(fifo)+` `+shellQuote(dst)); rc == 0 {
		t.Errorf("a FIFO was copied: %q", out)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Errorf("reading a FIFO took %v — the timeout did not fire", el)
	}
	// A device behind the path (the swap a symlink check cannot see once the
	// fd is open) is refused by the fd check, or at worst by the cap.
	if _, err := os.Stat("/dev/zero"); err == nil {
		if out, rc := runTrustSh(t, nil, `__ht_cpto=5; __ht_read /dev/zero `+shellQuote(dst)); rc == 0 {
			t.Errorf("/dev/zero was copied: %q", out)
		}
		if st, err := os.Stat(dst); err == nil && st.Size() > 64<<20+1 {
			t.Errorf("copy grew past the cap: %d", st.Size())
		}
	}
	// Over the cap: refused.
	big := filepath.Join(dir, "big")
	writeExe(t, big, "#!/bin/sh\necho 0123456789\n")
	if _, rc := runTrustSh(t, nil, `__ht_cap=8; __ht_read `+shellQuote(big)+` `+shellQuote(dst)); rc == 0 {
		t.Error("a file over the cap was accepted")
	}
	// A FIFO at run time is refused by kind digest without blocking.
	start = time.Now()
	if _, rc := runTrustSh(t, nil, `__ht_cpto=1; __ht_run `+shellQuote(fifo)+` digest -`); rc != 125 {
		t.Errorf("FIFO run: rc=%d, want 125", rc)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Errorf("running a FIFO took %v", el)
	}
}

// "root" only looked at the immediate parent, and
// the file ran in place after a separate check. Every ancestor of the
// resolved path must be root-owned and writable by root alone (a sticky dir
// is acceptable only as the immediate parent), and the run is a private copy
// whose digest matches the one the probe classified.
//
// Files a test creates are owned by the test user, so __ht_uid stands in for
// root here; production scripts keep it 0.
func TestGuestTrustRootKindAncestors(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("as root every file is root-owned")
	}
	asMe := `__ht_uid=$(id -u); `
	base := trustTestBase(t, asMe)
	mk := func(rel string, mode os.FileMode) string {
		p := filepath.Join(base, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	okDir := mk("a/b", 0o755)
	bin := filepath.Join(okDir, "hauntty")
	sum := writeExe(t, bin, "#!/bin/sh\necho ran-root \"$@\"\n")
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(bin)); rc != 0 {
		t.Fatalf("a file under %s, which trustTestBase accepted, is not root-only: %q", base, out)
	}
	// Runs from a private copy; the digest must match the classified one.
	if out, rc := runTrustSh(t, nil, asMe+`__ht_run `+shellQuote(bin)+` root `+sum+` --json`); rc != 0 || out != "ran-root --json" {
		t.Errorf("root run: %q rc=%d", out, rc)
	}
	if out, rc := runTrustSh(t, nil, asMe+`__ht_run `+shellQuote(bin)+` root `+strings.Repeat("c", 64)); rc != 125 {
		t.Errorf("root run with a different classified digest: %q rc=%d, want 125", out, rc)
	}
	// A group-writable ancestor two levels up: not root-only.
	mk("a", 0o775)
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(bin)); rc == 0 {
		t.Errorf("group-writable ancestor accepted: %q", out)
	}
	// Sticky + world-writable is fine as the IMMEDIATE parent...
	mk("a", 0o755)
	mk("a/b", os.ModeSticky|0o777)
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(bin)); rc != 0 {
		t.Errorf("sticky immediate parent refused: %q", out)
	}
	// ...but not further up.
	mk("a/b", 0o755)
	mk("a", os.ModeSticky|0o777)
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(bin)); rc == 0 {
		t.Errorf("sticky world-writable grandparent accepted: %q", out)
	}
	mk("a", 0o755)
	// A symlinked directory is judged by where it resolves.
	link := filepath.Join(base, "via")
	if err := os.Symlink(okDir, link); err != nil {
		t.Fatal(err)
	}
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(filepath.Join(link, "hauntty"))); rc != 0 {
		t.Errorf("resolved path refused: %q", out)
	}
	mk("a", 0o777)
	if out, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(filepath.Join(link, "hauntty"))); rc == 0 {
		t.Errorf("a symlinked dir hid a world-writable ancestor: %q", out)
	}
	mk("a", 0o755)
}

// trustTestBase returns a scratch directory none of whose ancestors is
// writable by anyone but its owner, which is what the root-only rule demands
// of a path. The default temp dir qualifies on macOS but not on Linux, where
// it is /tmp, so the user's cache and home directories are tried next.
// Linux is the platform guests run, so there the rule has to be exercised:
// in CI no qualifying directory is a failure; elsewhere it is a skip that
// says why.
func trustTestBase(t *testing.T, asMe string) string {
	t.Helper()
	qualifies := func(dir string) bool {
		probe := filepath.Join(dir, "probe")
		writeExe(t, probe, "#!/bin/sh\n")
		_, rc := runTrustSh(t, nil, asMe+`__ht_rootonly `+shellQuote(probe))
		return rc == 0
	}
	if dir := t.TempDir(); qualifies(dir) {
		return dir
	}
	// Not os.UserCacheDir / os.UserHomeDir: TestMain has pointed $HOME into
	// the test root, which is under /tmp and so can never qualify.
	parents := testenv.HostScratchParents()
	for _, parent := range parents {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			continue
		}
		dir, err := os.MkdirTemp(parent, "hauntty-trust-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		if qualifies(dir) {
			return dir
		}
	}
	msg := "no scratch directory without an ancestor writable by others (tried the temp dir, the cache dir and the home dir)"
	if os.Getenv("CI") != "" {
		t.Fatal(msg)
	}
	t.Skip(msg)
	return ""
}

// The image-embedded path stays searched, after the two /tmp destinations,
// and a digest-current binary anywhere beats an older one found first.
func TestImageEmbeddedPathIsSearchedAndCurrentWins(t *testing.T) {
	if !reflect.DeepEqual(guestHaunttyPaths, []string{"/tmp/hauntty-agent", "/tmp/hauntty", "/usr/local/bin/hauntty"}) {
		t.Fatalf("guest search path changed: %v", guestHaunttyPaths)
	}
	self := strings.Repeat("a", 64)
	old := strings.Repeat("b", 64)
	out := "root " + old + " /tmp/hauntty-agent\nroot " + self + " /usr/local/bin/hauntty\n"
	bin := pickGuestHauntty(out, self)
	if bin == nil || bin.Path != "/usr/local/bin/hauntty" || !bin.Current || bin.Trust != protocol.TrustRoot {
		t.Errorf("picked %+v, want the digest-current image-embedded binary", bin)
	}
	// No current one: the first trusted candidate, marked not current.
	bin = pickGuestHauntty("root "+old+" /usr/local/bin/hauntty\n", self)
	if bin == nil || bin.Current || bin.Path != "/usr/local/bin/hauntty" {
		t.Errorf("picked %+v", bin)
	}
}

// runBoundedSh runs GuestTrustFuncs followed by body under /bin/sh and
// fails the test if the script is still running after within: the functions
// under test exist so that it never is.
func runBoundedSh(t *testing.T, within time.Duration, env []string, body string) (string, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", GuestTrustFuncs(nil)+body)
	cmd.Env = append(os.Environ(), env...)
	// stdout only: it is what a caller reads the digest from. A shell may
	// report the job its watchdog killed on stderr.
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = time.Second
	start := time.Now()
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the script was still running after %v (%v): %q %q", within, err, out.String(), errOut.String())
	}
	return strings.TrimSpace(out.String()), time.Since(start)
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// The digest that classifies a guest candidate was `sha256sum PATH`, in
// place: of a file any guest user may own, so of any size. It is now read
// with the bounds of the private copy, and a file over the cap has no
// digest (and so can be neither vouched for nor root-trusted).
func TestGuestFirstDigestIsBoundedInSize(t *testing.T) {
	dir := t.TempDir()
	content := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1024 bytes
	exact := filepath.Join(dir, "exact")
	over := filepath.Join(dir, "over")
	empty := filepath.Join(dir, "empty")
	for path, data := range map[string][]byte{exact: content, over: append(content[:len(content):len(content)], 'x'), empty: nil} {
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const set = "__ht_cap=1024; "
	if got, _ := runBoundedSh(t, 20*time.Second, nil, set+"__ht_sum "+shellQuote(exact)); got != sumOf(content) {
		t.Errorf("a file of exactly the cap: digest %q, want %s", got, sumOf(content))
	}
	if got, _ := runBoundedSh(t, 20*time.Second, nil, set+"__ht_sum "+shellQuote(over)); got != "" {
		t.Errorf("a file one byte over the cap got a digest: %q", got)
	}
	if got, _ := runBoundedSh(t, 20*time.Second, nil, set+"__ht_sum "+shellQuote(empty)); got != sumOf(nil) {
		t.Errorf("an empty file: digest %q, want %s", got, sumOf(nil))
	}
	// Through the classification: over the cap is "untrusted" with no
	// digest, even when it is the caller's own file in a private directory
	// (which the root rule would otherwise accept under __ht_uid).
	if got, _ := runBoundedSh(t, 20*time.Second, nil, set+"__ht_uid=$(id -u); __ht_trust "+shellQuote(over)+"; true"); got != "untrusted -" {
		t.Errorf("classification of a file over the cap: %q, want \"untrusted -\"", got)
	}
	// Under the default cap the digest is the file's, as before.
	if got, _ := runBoundedSh(t, 20*time.Second, nil, "__ht_sum "+shellQuote(over)); got != sumOf(append(content[:len(content):len(content)], 'x')) {
		t.Errorf("under the default cap: digest %q", got)
	}
}

// What is not a regular file has no digest, and asking costs no time: an
// unbounded `sha256sum` on a FIFO would block for ever, as root, in the
// guest.
func TestGuestFirstDigestRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := exec.Command("mkfifo", fifo).Run(); err != nil {
		t.Skip("mkfifo:", err)
	}
	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, []byte("content"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"a FIFO": fifo, "a directory": dir, "a symlink to a regular file": link, "a missing path": filepath.Join(dir, "none"), "a device": "/dev/zero"} {
		got, took := runBoundedSh(t, 20*time.Second, nil, "__ht_sum "+shellQuote(path))
		if got != "" {
			t.Errorf("%s got a digest: %q", name, got)
		}
		if took > 5*time.Second {
			t.Errorf("%s took %v to refuse", name, took)
		}
	}
	// guestSHA256's script is the same bounded read.
	if got, _ := runBoundedSh(t, 20*time.Second, nil, "\n"+strings.TrimPrefix(guestSumScript(regular), GuestTrustFuncs(nil))); got != sumOf([]byte("content")) {
		t.Errorf("guestSumScript: %q", got)
	}
	if got, took := runBoundedSh(t, 20*time.Second, nil, "\n"+strings.TrimPrefix(guestSumScript(fifo), GuestTrustFuncs(nil))); got != "" || took > 5*time.Second {
		t.Errorf("guestSumScript on a FIFO: %q after %v", got, took)
	}
}

// The read's watchdog is stopped without having to catch anything. A shell
// can run a trap that arrives just before `wait` only after the wait, and
// can lose a signal that arrives while it installs the trap; a stop that
// relied on either would hold the digest, and the agent command around it,
// for the whole __ht_cpto. A shell started with SIGTERM ignored, which no
// trap can catch, stands in for every such loss: the digest still comes back
// at once.
func TestGuestStreamStopsItsWatchdogWithoutItsCooperation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "candidate")
	if err := os.WriteFile(file, []byte("content"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	script := GuestTrustFuncs(nil) + "__ht_cpto=30; __ht_sum " + shellQuote(file)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `trap '' TERM; exec /bin/sh -c "$1"`, "sh", script)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = time.Second
	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %q", err, errOut.String())
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the digest took %v: the watchdog was only stopped when its 30 s ran out", took)
	}
	if got := strings.TrimSpace(out.String()); got != sumOf([]byte("content")) {
		t.Errorf("digest %q, want %s", got, sumOf([]byte("content")))
	}
}

// What a stopped watchdog can leave behind, the sleep it was in, holds none
// of the caller's descriptors: a caller reading the output (the command
// substitution of a digest, the agent's pipe around a run) would otherwise
// wait for it. A `sleep` that lasts 6 s whatever it is asked stands in for
// the second it may have left.
func TestGuestStreamLeavesNothingHoldingTheCallersOutput(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "candidate")
	sum := writeExe(t, file, "#!/bin/sh\necho ran \"$@\"\n")
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\nexec /bin/sleep 6\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, tc := range map[string]struct{ body, want string }{
		"a digest": {"__ht_sum " + shellQuote(file), sum},
		"a run":    {"__ht_run " + shellQuote(file) + " digest - version 2>&1", "ran version"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", GuestTrustFuncs([]string{sum})+tc.body)
			cmd.Env = env
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			cmd.WaitDelay = 30 * time.Second
			start := time.Now()
			if err := cmd.Run(); err != nil {
				t.Fatalf("%v: %q", err, out.String())
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("the output was held open for %v after the script ended: a sleep left by the watchdog holds it", took)
			}
			if got := strings.TrimSpace(out.String()); got != tc.want {
				t.Errorf("output %q, want %q", got, tc.want)
			}
		})
	}
}

// The time bound. A path can pass the checks and then stop answering (a
// file swapped for a FIFO after the size check, a mount whose server is
// gone). The read is killed after __ht_cpto seconds, and the digest of the
// part that was read is never reported as the file's. A `head` that hangs
// stands in for the read that does.
func TestGuestFirstDigestIsBoundedInTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "candidate")
	if err := os.WriteFile(file, []byte("content"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Writes part of the file, then hangs.
	if err := os.WriteFile(filepath.Join(bin, "head"), []byte("#!/bin/sh\nprintf con\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	got, took := runBoundedSh(t, 30*time.Second, env, "__ht_cpto=1; __ht_sum "+shellQuote(file))
	if got != "" {
		t.Errorf("a read that was killed at its deadline produced a digest: %q (of part of the file)", got)
	}
	if took > 10*time.Second {
		t.Errorf("the digest took %v with a 1 s bound: the watchdog did not fire", took)
	}
	// The same file with a head that works has its digest.
	if got, _ := runBoundedSh(t, 20*time.Second, nil, "__ht_cpto=1; __ht_sum "+shellQuote(file)); got != sumOf([]byte("content")) {
		t.Errorf("digest %q, want %s", got, sumOf([]byte("content")))
	}
}
